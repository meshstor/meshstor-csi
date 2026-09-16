#!/bin/bash
# Copyright 2026 Mykola Marzhan
# SPDX-License-Identifier: Apache-2.0

#
# Test: a replicaCount=1, stripeWidth=2 volume whose post-relocation
#       fail+remove drain loses the marked member's same-column sibling
#       between the mark and its completion.
#
# WHY THIS TEST EXISTS:
# After relocation the array on the new node holds two copies of every
# column: the imported originals and the fresh locals. The replicaCount=1
# drain marks one imported member Replacing on one Probe and fails+removes
# it on the next. If that member's same-column local sibling fails and
# leaves in between, the marked member is its column's LAST in_sync copy
# while the array still counts as excess and synced. mdadm refuses that
# --fail ("array will be failed"), and a column-blind driver retries it on
# every Probe: the entry never leaves Replacing, the array-wide cancel never
# fires, hasReplacing blocks every new partition request for the volume,
# and the column that lost its sibling never heals
# (internal/volume/replacement.go, cancelReplacementIfObsolete and
# completeFailRemove).
#
# HOW THIS TEST REPRODUCES IT (deterministically):
# The mark-to-completion window is one Probe (~10s). The moment an
# original-node member shows Replacing, the test writes "frozen" to the
# array's sync_action: a pure hold with no data pass, which the driver's
# AreDeviceMembersSynced reads as "sync in progress", so completion waits.
# Under that hold it fails and removes the marked member's same-column local
# sibling with mdadm through the CSI pod (the same injection wipe_one_column
# uses), verified against the live raid slots so the wrong member is never
# touched, then writes "idle" to release the hold.
#
# The sibling is failed only once the CR has recorded it Synced: a row the
# stats poll has not yet moved past Created keeps that state when its member
# leaves the array (only mounted states map to Missing), is counted as a live
# copy by the reconciler, and is reclaimed only after memberMissingTimeout.
# The StorageClass pins that timeout to the driver's 60s floor so the
# post-injection heal stays within the test's budget either way.
#
# This test catches:
# - The marked member stays Replacing after its column lost its sibling.
# - "failed to fail member" repeats on every Probe (the wedge).
# - The column guard's cancel never fires.
# - The volume never converges onto the new node afterwards.
# - Data corruption across the interrupted drain.

. "$(dirname "$0")/lib.sh"
init_test

TEST_NAME="1c2d-drain-sibling-fail"
SC_NAME="mesh-tcp-1c2d-drain-sibling-fail-e2e"
wl_name="1c2d-drain-sibling-fail"
pvc="e2e-pvc-${wl_name}"

new_node=""
md_name=""
md_sub=""

# ---------- cleanup on exit ----------
cleanup_drain_sibling_fail() {
	# Release the sync_action hold if the test died while holding it, so the
	# array can be torn down normally.
	if [ -n "${md_name}" ] && [ -n "${new_node}" ]; then
		local pod
		pod=$(kubectl get pods -n "${CSI_NAMESPACE}" -l "${CSI_NODE_SELECTOR}" \
			--field-selector="spec.nodeName=${new_node}" \
			-o jsonpath='{.items[0].metadata.name}' 2>/dev/null) || pod=""
		[ -n "${pod}" ] && kubectl exec -n "${CSI_NAMESPACE}" "${pod}" -c csi-plugin -- \
			sh -c "echo idle > /sys/block/${md_name}/${md_sub}/sync_action" >/dev/null 2>&1 || true
	fi
	all_nodes=$(kubectl get nodes -o jsonpath='{.items[*].metadata.name}' 2>/dev/null)
	for n in ${all_nodes}; do
		kubectl uncordon "${n}" 2>/dev/null || true
	done
	delete_workload "${wl_name}" 2>/dev/null || true
	delete_pvc "${pvc}" 2>/dev/null || true
	delete_storageclass "${SC_NAME}" 2>/dev/null || true
}
_TEST_CLEANUP_FN=cleanup_drain_sibling_fail

ok=true
check() {
	local desc="$1" value="$2" condition="$3"
	if eval "${condition}"; then
		log "  OK: ${desc} = ${value}"
	else
		log "  FAIL: ${desc} = '${value}' (condition: ${condition})"
		ok=false
	fi
}

# ==========================================================================
#  Phase 1: Setup — create 1c2d volume and capture initial state
# ==========================================================================

snapshot_resources "before-1c2d-drain-sibling-fail"

# replicaCount=1, stripeWidth=2 needs one node with two sector-matched drives.
require_sector_capacity 2 1
MMT=60 # driver-enforced floor for memberMissingTimeout (internal/k8s/types.go)
create_storageclass "${SC_NAME}" 1 2 "" "" "" "${MMT}"
create_workload "${wl_name}" "${SC_NAME}"
wait_pvc_bound "${pvc}"
wait_workload_ready "${wl_name}" 360

vol_name=$(get_pv_from_pvc "${pvc}")
[ -z "${vol_name}" ] && die "Cannot determine PV name from PVC"
log "Volume: ${vol_name}"

wait_msvol_phase "${vol_name}" "Synced" 300 \
	|| die "${TEST_NAME}: volume did not reach Synced phase"
wait_msvol_sync "${vol_name}" "100" 300 \
	|| die "${TEST_NAME}: sync did not reach 100%"

original_node=$(get_workload_node "${wl_name}")
[ -z "${original_node}" ] && die "Cannot determine workload node"
log "Original node: ${original_node}"

original_partition_count=$(snapshot_msvol_partition_nodes "${vol_name}" | grep -c . || echo 0)
[ "${original_partition_count}" = "2" ] \
	|| die "${TEST_NAME}: expected 2 initial partitions, got ${original_partition_count}"

volume_capacity=$(msvol_capacity_bytes "${vol_name}")
[ -z "${volume_capacity}" ] && die "Cannot read spec.capacity"
per_partition_bytes=$((volume_capacity / 2))

# ==========================================================================
#  Phase 2: Cluster precondition — destination node needs >=2 free drives
# ==========================================================================

all_node_names=$(kubectl get nodes \
	-o jsonpath='{range .items[*]}{.metadata.name} {.spec.unschedulable}{"\n"}{end}' 2>/dev/null \
	| awk '$2 != "true" {print $1}')

candidate_node=""
for n in ${all_node_names}; do
	[ "${n}" = "${original_node}" ] && continue

	drives_ok=0
	while IFS= read -r msnd_name; do
		[ -z "${msnd_name}" ] && continue
		msnd_node=$(kubectl get msnd "${msnd_name}" \
			-o jsonpath='{.spec.node}' 2>/dev/null) || continue
		[ "${msnd_node}" = "${n}" ] || continue
		free_human=$(kubectl get msnd "${msnd_name}" \
			-o jsonpath='{.status.biggestUsableFreeSpace}' 2>/dev/null) || continue
		[ -z "${free_human}" ] && continue
		free_bytes=$(parse_human_size "${free_human}") || free_bytes=0
		if [ "${free_bytes}" -ge "${per_partition_bytes}" ] 2>/dev/null; then
			drives_ok=$((drives_ok + 1))
		fi
	done <<<"$(kubectl get msnd -o jsonpath='{range .items[*]}{.metadata.name}{"\n"}{end}' 2>/dev/null)"

	log "  node ${n}: ${drives_ok} drives with >=${per_partition_bytes} free bytes"
	if [ "${drives_ok}" -ge 2 ]; then
		candidate_node="${n}"
		break
	fi
done

if [ -z "${candidate_node}" ]; then
	die "${TEST_NAME}: no candidate node has 2 free drives; cluster is too small to test 1c2d relocation"
fi
log "Candidate destination: ${candidate_node}"

# ==========================================================================
#  Phase 3: Pre-relocation data write
# ==========================================================================

pod=$(get_workload_pod "${wl_name}")
[ -z "${pod}" ] && die "Cannot find workload pod"

marker="DRAIN_SIBLING_FAIL_$(date +%s)"
log "Writing marker: ${marker}"
kubectl exec -n "${TEST_NAMESPACE}" "${pod}" -c writer -- \
	sh -c "echo '${marker}' > /volume/marker.txt" \
	|| die "${TEST_NAME}: failed to write marker"

write_checksum_data "${pod}" "1c2d-drain-sibling-fail" 1

pre_writes=$(kubectl exec -n "${TEST_NAMESPACE}" "${pod}" -c writer -- \
	sh -c 'wc -l < /volume/writes.log 2>/dev/null || echo 0' 2>/dev/null) || pre_writes=0
log "Writes before relocation: ${pre_writes}"

# ==========================================================================
#  Phase 4: Trigger relocation — cordon original node, force pod reschedule
# ==========================================================================

log "Cordoning original node ${original_node}"
cordon_node "${original_node}"

log "Deleting pod to trigger reschedule"
kubectl delete pod -n "${TEST_NAMESPACE}" "${pod}" --grace-period=0

wait_pod_on_different_node "${wl_name}" "${original_node}" 360 \
	|| die "${TEST_NAME}: pod did not reschedule off ${original_node}"
wait_workload_ready "${wl_name}" 360 \
	|| die "${TEST_NAME}: rescheduled pod did not become ready"

new_node=$(get_workload_node "${wl_name}")
[ -z "${new_node}" ] && die "Cannot determine new workload node"
[ "${new_node}" = "${original_node}" ] \
	&& die "${TEST_NAME}: workload still on original node"
log "Workload rescheduled to node ${new_node}"

# ==========================================================================
#  Phase 5: Catch the drain, fail the marked member's sibling under a hold
# ==========================================================================

# The array is assembled on the new node the moment the pod is Ready; the
# locals join and rebuild afterwards, and the drain starts once they are
# in_sync. Resolve the array by MD UUID (status.nodeName may lag).
elapsed=0
while [ "${elapsed}" -lt 120 ]; do
	md_name=$(find_volume_md_on_node "${new_node}" "${vol_name}") || md_name=""
	[ -n "${md_name}" ] && break
	sleep 2
	elapsed=$((elapsed + 2))
done
[ -z "${md_name}" ] && die "${TEST_NAME}: array for ${vol_name} not assembled on ${new_node} within 120s"
md_sub=$(md_sysfs_subdir "${md_name}")
md_dir="/sys/block/${md_name}/${md_sub}"
log "Array on ${new_node}: ${md_name}"

set_sync_action() {
	exec_on_csi_pod "${new_node}" sh -c "echo $1 > ${md_dir}/sync_action" >/dev/null 2>&1
}

# member_is_in_sync: a kernel member state that carries in_sync and not faulty.
member_is_in_sync() {
	case "$1" in
	*faulty*) return 1 ;;
	*in_sync*) return 0 ;;
	esac
	return 1
}

# Both locals must be recorded Synced in the CR before one of them is failed
# (see the header): force the stats poll rather than wait for kubelet's cadence.
log "Waiting for the CR to record both ${new_node} partitions Synced..."
local_states=""
deadline=$((SECONDS + 300))
while [ "${SECONDS}" -lt "${deadline}" ]; do
	force_ngv "${vol_name}"
	local_states=$(kubectl get msvol "${vol_name}" \
		-o jsonpath="{range .status.partitions[?(@.nodeID=='${new_node}')]}{.state}{\"\n\"}{end}" 2>/dev/null \
		| sort | paste -sd' ' -)
	[ "${local_states}" = "Synced Synced" ] && break
	sleep 2
done
[ "${local_states}" = "Synced Synced" ] \
	|| die "${TEST_NAME}: ${new_node} partitions not recorded Synced within 300s (states: '${local_states}')"

# replacing_original_member echoes the partitionUUID of the first
# status.partitions[] entry owned by the original node that is in
# StateReplacing, or nothing. The mark is written by the Probe directly
# (RequestVolumePartitionStateUpdate), so it needs no stats poll to appear.
replacing_original_member() {
	kubectl get msvol "${vol_name}" \
		-o jsonpath='{range .status.partitions[*]}{.nodeID}{" "}{.state}{" "}{.partitionUUID}{"\n"}{end}' 2>/dev/null \
		| awk -v n="${original_node}" '$1 == n && $2 == "Replacing" {print $3; exit}'
}

partition_state() {
	kubectl get msvol "${vol_name}" \
		-o jsonpath="{.status.partitions[?(@.partitionUUID=='$1')].state}" 2>/dev/null
}

csi_pod_new=$(kubectl get pods -n "${CSI_NAMESPACE}" -l "${CSI_NODE_SELECTOR}" \
	--field-selector="spec.nodeName=${new_node}" \
	-o jsonpath='{.items[0].metadata.name}' 2>/dev/null) || csi_pod_new=""
[ -z "${csi_pod_new}" ] && die "${TEST_NAME}: no CSI node pod on ${new_node}"

# count_csi_log counts the csi-plugin log lines on the new node that carry
# both the given message and the volume name.
count_csi_log() {
	kubectl logs -n "${CSI_NAMESPACE}" "${csi_pod_new}" -c csi-plugin 2>/dev/null \
		| grep -F "$1" | grep -cF "${vol_name}" || true
}

log "Waiting for the drain to mark an original-node member Replacing..."
caught_uuid=""
marked_dev=""
tried=""
deadline=$((SECONDS + 600))
while [ "${SECONDS}" -lt "${deadline}" ]; do
	uuid=$(replacing_original_member) || uuid=""
	if [ -n "${uuid}" ] && ! echo " ${tried} " | grep -qF " ${uuid} "; then
		tried="${tried} ${uuid}"
		set_sync_action frozen \
			|| die "${TEST_NAME}: cannot write frozen to ${md_dir}/sync_action on ${new_node}"
		# The hold is only good if completion has not passed it yet: the CR
		# still says Replacing AND the kernel still holds the member in_sync.
		state=$(partition_state "${uuid}") || state=""
		marked_dev=$(resolve_md_member_device "${new_node}" "${md_name}" "${uuid}") || marked_dev=""
		marked_state=""
		if [ -n "${marked_dev}" ]; then
			marked_state=$(exec_on_csi_pod "${new_node}" cat "${md_dir}/dev-${marked_dev}/state" 2>/dev/null) || marked_state=""
		fi
		if [ "${state}" = "Replacing" ] && member_is_in_sync "${marked_state}"; then
			caught_uuid="${uuid}"
			break
		fi
		# Completion beat the hold: release it and wait for the next mark.
		log "  missed the window for ${uuid} (CR '${state}', member '${marked_state:-gone}'); releasing the hold"
		set_sync_action idle || true
	fi
	remaining=$(snapshot_msvol_partition_nodes "${vol_name}" | grep -c "^${original_node}$" || true)
	[ "${remaining}" = "0" ] && break
	sleep 1
done
[ -z "${caught_uuid}" ] \
	&& die "${TEST_NAME}: could not hold an original-node member in Replacing (drain finished without us; tried:${tried})"

action=$(exec_on_csi_pod "${new_node}" cat "${md_dir}/sync_action" 2>/dev/null) || action=""
[ "${action}" = "frozen" ] \
	|| die "${TEST_NAME}: sync_action on ${new_node} reads '${action}', expected frozen"
log "Held the drain: ${caught_uuid} is Replacing, ${md_name} sync_action=frozen"

# Resolve the marked member and its same-column local sibling, then confirm
# the pairing against the live raid slots (raid10 n2: column = slot/2 + 1).
yy=$(partition_uuid_seq "${caught_uuid}")
sibling_uuid=$(partition_uuid_for_column "${vol_name}" "${new_node}" "${yy}") || sibling_uuid=""
[ -z "${sibling_uuid}" ] \
	&& die "${TEST_NAME}: no partition for column YY=${yy} on ${new_node} in ${vol_name}"
sibling_dev=$(resolve_md_member_device "${new_node}" "${md_name}" "${sibling_uuid}") || sibling_dev=""
[ -z "${sibling_dev}" ] \
	&& die "${TEST_NAME}: could not uniquely resolve the sibling ${sibling_uuid} on ${new_node}"

marked_slot=$(exec_on_csi_pod "${new_node}" cat "${md_dir}/dev-${marked_dev}/slot" 2>/dev/null) || marked_slot=""
sibling_slot=$(exec_on_csi_pod "${new_node}" cat "${md_dir}/dev-${sibling_dev}/slot" 2>/dev/null) || sibling_slot=""
for slot in "${marked_slot}" "${sibling_slot}"; do
	case "${slot}" in
	"" | *[!0-9]*) die "${TEST_NAME}: unreadable raid slot (marked=${marked_slot:-?} sibling=${sibling_slot:-?})" ;;
	esac
done
[ $((marked_slot / 2)) -eq $((sibling_slot / 2)) ] \
	|| die "${TEST_NAME}: ${marked_dev} (slot ${marked_slot}) and ${sibling_dev} (slot ${sibling_slot}) are not in the same mirror column; refusing to fail the wrong member"
log "Column YY=${yy}: marked member /dev/${marked_dev} (slot ${marked_slot}), local sibling /dev/${sibling_dev} (slot ${sibling_slot})"

refusals_before=$(count_csi_log "failed to fail member")
cancels_before=$(count_csi_log "member is the last in_sync copy of its mirror column")

# Fail + remove are best-effort and idempotent: the driver's faulty-member
# handling may remove the failed member before our --remove runs. Verify the
# end state instead: the sibling must no longer be a holder of the array.
log "Failing and removing the sibling /dev/${sibling_dev} from /dev/${md_name} under the hold"
exec_on_csi_pod "${new_node}" mdadm "--subsys=${md_sub}" --manage "/dev/${md_name}" --fail "/dev/${sibling_dev}" >/dev/null 2>&1 || true
exec_on_csi_pod "${new_node}" mdadm "--subsys=${md_sub}" --manage "/dev/${md_name}" --remove "/dev/${sibling_dev}" >/dev/null 2>&1 || true
elapsed=0
while exec_on_csi_pod "${new_node}" sh -c "[ -e ${md_dir}/dev-${sibling_dev} ]" 2>/dev/null; do
	[ "${elapsed}" -ge 30 ] && die "${TEST_NAME}: sibling /dev/${sibling_dev} still in array /dev/${md_name} 30s after fail/remove"
	sleep 2
	elapsed=$((elapsed + 2))
done
log "Sibling removed; column YY=${yy} now keeps only the marked member"

state=$(partition_state "${caught_uuid}") || state=""
log "Marked member state at release: '${state}'"

set_sync_action idle || die "${TEST_NAME}: cannot release ${md_dir}/sync_action on ${new_node}"
log "Released the hold"

# The column guard releases the marked member on the Probe that notices its
# column keeps no other in_sync copy: back to Synced, no --fail attempted.
elapsed=0
final_state="${state}"
while [ "${elapsed}" -lt 90 ]; do
	final_state=$(partition_state "${caught_uuid}") || final_state=""
	[ "${final_state}" != "Replacing" ] && break
	sleep 2
	elapsed=$((elapsed + 2))
done
check "marked member left Replacing within 90s" "${final_state:-gone}" '[ "${final_state}" != "Replacing" ]'

elapsed=0
cancels_after="${cancels_before}"
while [ "${elapsed}" -lt 90 ]; do
	cancels_after=$(count_csi_log "member is the last in_sync copy of its mirror column")
	[ "${cancels_after}" -gt "${cancels_before}" ] && break
	sleep 2
	elapsed=$((elapsed + 2))
done
check "column guard cancelled the replacement" "${cancels_before}->${cancels_after}" '[ "${cancels_after}" -gt "${cancels_before}" ]'

if [ "${ok}" = true ]; then
	pass "${TEST_NAME}: last-copy member released, no wedge"
else
	fail "${TEST_NAME}: last-copy member held in Replacing"
fi

# ==========================================================================
#  Phase 6: Convergence — the volume still lands entirely on the new node
# ==========================================================================

# Both originals drain and the lost column is re-established locally. The
# CR only learns the removed sibling is gone through NodeGetVolumeStats, so
# force the poll on every sample instead of waiting for kubelet's cadence.
log "Waiting up to 600s for ${vol_name} partitions to settle on ${new_node}"
elapsed=0
while [ "${elapsed}" -lt 600 ]; do
	force_ngv "${vol_name}"
	current=$(snapshot_msvol_partition_nodes "${vol_name}" | paste -sd' ' -)
	[ "${current}" = "${new_node} ${new_node}" ] && break
	sleep 5
	elapsed=$((elapsed + 5))
done
current=$(snapshot_msvol_partition_nodes "${vol_name}" | paste -sd' ' -)
[ "${current}" = "${new_node} ${new_node}" ] \
	|| die "${TEST_NAME}: partitions did not settle on ${new_node} within 600s (now: ${current})"
log "Partitions settled on ${new_node} (${elapsed}s)"

wait_msvol_phase "${vol_name}" "Synced" 180 \
	|| die "${TEST_NAME}: volume did not reach Synced phase after the drain"
wait_msvol_sync "${vol_name}" "100" 180 \
	|| die "${TEST_NAME}: sync did not reach 100% after the drain"

elapsed=0
while [ "${elapsed}" -lt 120 ]; do
	a=$(get_msvol_field "${vol_name}" '{.status.activeDevices}')
	[ "${a}" = "2" ] && break
	sleep 3
	elapsed=$((elapsed + 3))
done

assert_msvol_partition_nodes_excludes "${TEST_NAME}" "${vol_name}" "${original_node}"
assert_msvol_partition_nodes_includes "${TEST_NAME}" "${vol_name}" "${new_node}"

final_active=$(get_msvol_field "${vol_name}" '{.status.activeDevices}')
final_total=$(get_msvol_field "${vol_name}" '{.status.totalDevices}')
final_failed=$(get_msvol_field "${vol_name}" '{.status.failedDevices}')
final_node_field=$(get_msvol_field "${vol_name}" '{.status.nodeName}')
final_states=$(msvol_partition_states "${vol_name}")

check "status.nodeName" "${final_node_field}" '[ "${final_node_field}" = "${new_node}" ]'
check "status.activeDevices" "${final_active}" '[ "${final_active}" = "2" ]'
check "status.totalDevices" "${final_total}" '[ "${final_total}" = "2" ]'
check "status.failedDevices" "${final_failed}" '[ "${final_failed:-0}" = "0" ]'
check "partition states" "${final_states}" '[ "${final_states}" = "Synced Synced" ]'

# The lost column was re-established by the revive's add: it must have landed
# in that column, not in the lowest free slot of whichever column had one.
assert_msvol_columns_match_uuid "${TEST_NAME}" "${vol_name}" "${new_node}"

refusals_after=$(count_csi_log "failed to fail member")
check "no refused --fail retries" "${refusals_before}->${refusals_after}" '[ "${refusals_after}" = "${refusals_before}" ]'

# Physical state: raid10, 4 slots, both placeholders re-established, both
# members on distinct drives, no NVMe-oF imports left for this volume.
raid_level=$(exec_on_csi_pod "${new_node}" cat "${md_dir}/level" 2>/dev/null) || raid_level=""
raid_disks=$(exec_on_csi_pod "${new_node}" cat "${md_dir}/raid_disks" 2>/dev/null) || raid_disks=""
degraded=$(exec_on_csi_pod "${new_node}" cat "${md_dir}/degraded" 2>/dev/null) || degraded=""
log "  ${md_name}: level=${raid_level} raid_disks=${raid_disks} degraded=${degraded}"
check "RAID level on new node" "${raid_level}" '[ "${raid_level}" = "raid10" ]'
check "raid_disks (2 real + 2 placeholders)" "${raid_disks}" '[ "${raid_disks}" = "4" ]'
check "degraded (2 placeholders re-established)" "${degraded}" '[ "${degraded}" = "2" ]'

slaves=$(exec_on_csi_pod "${new_node}" \
	sh -c "ls /sys/block/${md_name}/slaves/ 2>/dev/null" 2>/dev/null) || slaves=""
parent_drives=$(echo "${slaves}" | tr ' ' '\n' | sed 's/p[0-9]\+$//' | sort -u)
parent_count=$(echo "${parent_drives}" | grep -c . || true)
slave_count=$(echo "${slaves}" | tr ' ' '\n' | grep -c . || true)
log "  MD slaves: ${slaves} -> parent drives: $(echo "${parent_drives}" | tr '\n' ' ')"
check "members on distinct drives" "${slave_count}_slaves_${parent_count}_drives" \
	'[ "${slave_count}" = "2" ] && [ "${parent_count}" = "2" ]'

assert_nvmeof_connections "${new_node}" "${vol_name}" 0 \
	|| {
		log "  FAIL: new node still has NVMe-oF imports after the drain"
		ok=false
	}

if [ "${ok}" = true ]; then
	pass "${TEST_NAME}: converged on ${new_node}"
else
	fail "${TEST_NAME}: convergence"
fi

# ==========================================================================
#  Phase 7: Verify data integrity
# ==========================================================================

new_pod=$(get_workload_pod "${wl_name}")
[ -z "${new_pod}" ] && die "No running pod on new node"

read_marker=$(kubectl exec -n "${TEST_NAMESPACE}" "${new_pod}" -c writer -- \
	sh -c 'cat /volume/marker.txt 2>/dev/null || echo MISSING') || read_marker="ERROR"
check "marker file" "${read_marker}" '[ "${read_marker}" = "${marker}" ]'

verify_checksum_data "${new_pod}" "1c2d-drain-sibling-fail" \
	|| {
		log "  FAIL: checksum mismatch after the interrupted drain"
		ok=false
	}

post_writes=$(kubectl exec -n "${TEST_NAMESPACE}" "${new_pod}" -c writer -- \
	sh -c 'wc -l < /volume/writes.log 2>/dev/null || echo 0' 2>/dev/null) || post_writes=0
log "Writes after relocation: ${post_writes} (was ${pre_writes})"
check "writes.log preserved" "${pre_writes}->${post_writes}" '[ "${post_writes}" -ge "${pre_writes}" ]'

condition=$(get_msvol_field "${vol_name}" '{.status.condition}')
if echo "${condition}" | grep -qi "error"; then
	log "  FAIL: volume condition reports error: ${condition}"
	ok=false
fi

if [ "${ok}" = true ]; then
	pass "${TEST_NAME}: data integrity"
else
	fail "${TEST_NAME}: data integrity"
fi

# ==========================================================================
#  Phase 8: Cleanup and leak check
# ==========================================================================

log "Uncordoning all nodes"
for n in $(kubectl get nodes -o jsonpath='{.items[*].metadata.name}'); do
	kubectl uncordon "${n}" 2>/dev/null || true
done

delete_workload "${wl_name}"
delete_pvc "${pvc}"
delete_storageclass "${SC_NAME}"

wait_msvol_deleted "${vol_name}" 120 \
	|| log "  WARNING: msvol ${vol_name} still present after 120s"

snapshot_resources "after-1c2d-drain-sibling-fail"
assert_no_resource_leaks "before-1c2d-drain-sibling-fail" "after-1c2d-drain-sibling-fail" \
	|| {
		log "  FAIL: resource leaks detected"
		ok=false
	}

if [ "${ok}" = true ]; then
	pass "${TEST_NAME}"
else
	fail "${TEST_NAME}"
fi
