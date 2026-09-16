#!/bin/bash
# Copyright 2026 Mykola Marzhan
# SPDX-License-Identifier: Apache-2.0

#
# Test: relocation of a replicaCount=1, stripeWidth=2 (RAID10 + 2 missing
#       placeholders) volume to a different node.
#
# WHY THIS TEST EXISTS:
# The 1c2d configuration (replicaCount=1, stripeWidth=2) creates a RAID10
# array with 2 real members and 2 missing placeholder slots
# (effectiveReplicaCount=2, total=4). Relocation must fill BOTH placeholder
# slots on the new node — a different code path than 1c1d (which fills 1)
# and from 2c1d (which has no placeholders to fill at all).
#
# This test catches:
# - Relocation never starts on a 1c2d volume.
# - Only one of the two placeholders is filled.
# - Partition placement collides (both new partitions on the same drive).
# - Excess imported members never retired (status.partitions stays >2).
# - RAID10 reassembly on the new node fails.
# - Data corruption during relocation across striped members.

. "$(dirname "$0")/lib.sh"
init_test

TEST_NAME="1c2d-relocation"
SC_NAME="mesh-tcp-1c2d-relocation-e2e"
wl_name="1c2d-relocation"
pvc="e2e-pvc-${wl_name}"

# ---------- cleanup on exit ----------
cleanup_relocation() {
	all_nodes=$(kubectl get nodes -o jsonpath='{.items[*].metadata.name}' 2>/dev/null)
	for n in ${all_nodes}; do
		kubectl uncordon "${n}" 2>/dev/null || true
	done
	delete_workload "${wl_name}" 2>/dev/null || true
	delete_pvc "${pvc}" 2>/dev/null || true
	delete_storageclass "${SC_NAME}" 2>/dev/null || true
}
_TEST_CLEANUP_FN=cleanup_relocation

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

snapshot_resources "before-1c2d-relocation"

# replicaCount=1, stripeWidth=2 needs one node with two sector-matched drives.
# Skip when the cluster's drive mix can't satisfy that at the active sector size.
require_sector_capacity 2 1
create_storageclass "${SC_NAME}" 1 2
create_workload "${wl_name}" "${SC_NAME}"
wait_pvc_bound "${pvc}"
# stripeWidth=2 may need more time if drives are scarce.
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

# Capture (nodeID, partitionUUID) snapshot — both partitions must move.
original_snapshot=$(snapshot_msvol_partitions "${vol_name}")
log "Original partition snapshot: $(echo "${original_snapshot}" | tr '\n' ';')"

original_partition_count=$(snapshot_msvol_partition_nodes "${vol_name}" | grep -c . || echo 0)
[ "${original_partition_count}" = "2" ] \
	|| die "${TEST_NAME}: expected 2 initial partitions, got ${original_partition_count}"

original_uuid_0=$(get_msvol_field "${vol_name}" '{.status.partitions[0].partitionUUID}')
original_uuid_1=$(get_msvol_field "${vol_name}" '{.status.partitions[1].partitionUUID}')
log "Original partition UUIDs: ${original_uuid_0} ${original_uuid_1}"

# Per-partition size estimate from spec.capacity / stripeWidth — used
# to score destination drives in Phase 2.
volume_capacity=$(msvol_capacity_bytes "${vol_name}")
[ -z "${volume_capacity}" ] && die "Cannot read spec.capacity"
per_partition_bytes=$((volume_capacity / 2))
log "Per-partition size estimate: ${per_partition_bytes} bytes"

# ==========================================================================
#  Phase 2: Cluster precondition — destination node needs >=2 free drives
# ==========================================================================

schedulable_count=$(kubectl get nodes \
	-o jsonpath='{range .items[*]}{.metadata.name} {.spec.unschedulable}{"\n"}{end}' 2>/dev/null \
	| awk '$2 != "true" {n++} END{print n+0}')
if [ "${schedulable_count}" -lt 2 ]; then
	die "${TEST_NAME}: cluster needs >=2 schedulable nodes for relocation, got ${schedulable_count}"
fi

# Find a non-original schedulable node with >=2 MSND CRs whose biggestUsableFreeSpace
# meets the per-partition requirement. (Hard fail on purpose — undersized
# CI runners are a configuration bug, not a valid test condition.)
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

marker="RELOCATION_1C2D_$(date +%s)"
log "Writing marker: ${marker}"
kubectl exec -n "${TEST_NAMESPACE}" "${pod}" -c writer -- \
	sh -c "echo '${marker}' > /volume/marker.txt" \
	|| die "${TEST_NAME}: failed to write marker"

write_checksum_data "${pod}" "1c2d-relocation" 1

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
#  Phase 5: Verify relocation via MeshStorVolume CR
# ==========================================================================

# Wait for the partition set to land entirely on the new node — both
# slots filled, both excess imports retired.
wait_msvol_partition_nodes "${vol_name}" "${new_node} ${new_node}" 360 \
	|| die "${TEST_NAME}: partitions did not relocate to ${new_node} within 360s"

wait_msvol_phase "${vol_name}" "Synced" 180 \
	|| die "${TEST_NAME}: volume did not reach Synced phase post-relocation"
wait_msvol_sync "${vol_name}" "100" 180 \
	|| die "${TEST_NAME}: post-relocation sync did not reach 100%"

# status.activeDevices is derived from sysfs but only refreshed in the CR
# when kubelet polls NodeGetVolumeStats — its default --volume-stats-agg-period
# is 60s, so a 60s settle wait was on the edge of flakiness on busy clusters.
# Bump to 120s to allow at least one (often two) kubelet poll cycles after
# the imported remote members are retired and MD shows degraded=1.
elapsed=0
while [ "${elapsed}" -lt 120 ]; do
	a=$(get_msvol_field "${vol_name}" '{.status.activeDevices}')
	[ "${a}" = "2" ] && break
	sleep 3
	elapsed=$((elapsed + 3))
done

assert_msvol_partition_nodes_excludes "${TEST_NAME}" "${vol_name}" "${original_node}"
assert_msvol_partition_nodes_includes "${TEST_NAME}" "${vol_name}" "${new_node}"

# Per-column placement: each of new_node's two members must sit in the mirror
# column its UUID names. A column-blind add would leave one column empty and
# the other doubled while the CR still reads two Synced rows; and both locals
# must actually have been seated (no Created row left behind).
assert_msvol_columns_match_uuid "${TEST_NAME}" "${vol_name}" "${new_node}"
created_rows=$(kubectl get msvol "${vol_name}" \
	-o jsonpath="{range .status.partitions[?(@.nodeID=='${new_node}')]}{.state}{\"\n\"}{end}" 2>/dev/null \
	| grep -c '^Created$' || true)
check "unseated Created rows on ${new_node}" "${created_rows}" '[ "${created_rows:-0}" = "0" ]'

# Read final state. (Drive-distinctness is verified in Phase 6 from the
# MD slaves on the host — the MeshStorVolumePartition status struct does
# not expose the host device name.)
final_uuid_0=$(get_msvol_field "${vol_name}" '{.status.partitions[0].partitionUUID}')
final_uuid_1=$(get_msvol_field "${vol_name}" '{.status.partitions[1].partitionUUID}')
final_active=$(get_msvol_field "${vol_name}" '{.status.activeDevices}')
final_total=$(get_msvol_field "${vol_name}" '{.status.totalDevices}')
final_failed=$(get_msvol_field "${vol_name}" '{.status.failedDevices}')
final_down=$(get_msvol_field "${vol_name}" '{.status.downDevices}')
final_node_field=$(get_msvol_field "${vol_name}" '{.status.nodeName}')

check "partition[0].partitionUUID is new" "${final_uuid_0}" \
	'[ -n "${final_uuid_0}" ] && [ "${final_uuid_0}" != "${original_uuid_0}" ] && [ "${final_uuid_0}" != "${original_uuid_1}" ]'
check "partition[1].partitionUUID is new" "${final_uuid_1}" \
	'[ -n "${final_uuid_1}" ] && [ "${final_uuid_1}" != "${original_uuid_0}" ] && [ "${final_uuid_1}" != "${original_uuid_1}" ]'
check "status.nodeName" "${final_node_field}" '[ "${final_node_field}" = "${new_node}" ]'
check "status.activeDevices" "${final_active}" '[ "${final_active}" = "2" ]'
check "status.totalDevices" "${final_total}" '[ "${final_total}" = "2" ]'
check "status.failedDevices" "${final_failed}" '[ "${final_failed:-0}" = "0" ]'
check "status.downDevices" "${final_down}" '[ "${final_down:-0}" = "0" ]'

if [ "${ok}" = true ]; then
	pass "${TEST_NAME}: CR reflects relocation"
else
	fail "${TEST_NAME}: CR validation"
fi

# ==========================================================================
#  Phase 6: Verify physical RAID10 state on new node
# ==========================================================================

# Find an MD device on new_node that contains one of the new partition UUIDs.
md_device_name=""
md_devices=$(list_md_devices "${new_node}") || true

for md in ${md_devices}; do
	member_devs=$(exec_on_csi_pod "${new_node}" \
		sh -c "ls /sys/block/${md}/slaves/ 2>/dev/null" 2>/dev/null) || true

	for member in ${member_devs}; do
		member_partuuid=$(exec_on_csi_pod "${new_node}" \
			sh -c "blkid -s PARTUUID -o value /dev/${member} 2>/dev/null" 2>/dev/null) || true
		if [ "${member_partuuid}" = "${final_uuid_0}" ] || [ "${member_partuuid}" = "${final_uuid_1}" ]; then
			md_device_name="${md}"
			log "Found MD device on new node: ${md}"
			break 2
		fi
	done
done

if [ -z "${md_device_name}" ]; then
	fail "${TEST_NAME}: could not find MD device on new node holding new partitions"
	ok=false
else
	md_sub=$(md_sysfs_subdir "${md_device_name}")
	raid_level=$(exec_on_csi_pod "${new_node}" \
		cat "/sys/block/${md_device_name}/${md_sub}/level" 2>/dev/null) || raid_level=""
	raid_disks=$(exec_on_csi_pod "${new_node}" \
		cat "/sys/block/${md_device_name}/${md_sub}/raid_disks" 2>/dev/null) || raid_disks=""
	degraded=$(exec_on_csi_pod "${new_node}" \
		cat "/sys/block/${md_device_name}/${md_sub}/degraded" 2>/dev/null) || degraded=""

	log "  ${md_device_name}: level=${raid_level} raid_disks=${raid_disks} degraded=${degraded}"

	check "RAID level on new node" "${raid_level}" '[ "${raid_level}" = "raid10" ]'
	check "raid_disks (2 real + 2 placeholders)" "${raid_disks}" '[ "${raid_disks}" = "4" ]'
	check "degraded (2 placeholders re-established)" "${degraded}" '[ "${degraded}" = "2" ]'

	# Verify both partitions on the new node live on distinct physical drives.
	# Each member is a partition name like nvme0n1p3; the parent drive is
	# everything before the trailing pN suffix (sed strips "pN" at the end).
	slaves=$(exec_on_csi_pod "${new_node}" \
		sh -c "ls /sys/block/${md_device_name}/slaves/ 2>/dev/null" 2>/dev/null) || slaves=""
	parent_drives=$(echo "${slaves}" | tr ' ' '\n' | sed 's/p[0-9]\+$//' | sort -u)
	parent_count=$(echo "${parent_drives}" | grep -c . || true)
	slave_count=$(echo "${slaves}" | tr ' ' '\n' | grep -c . || true)
	log "  MD slaves: ${slaves} -> parent drives: $(echo ${parent_drives} | tr '\n' ' ')"
	check "members on distinct drives" "${slave_count}_slaves_${parent_count}_drives" \
		'[ "${slave_count}" = "2" ] && [ "${parent_count}" = "2" ]'
fi

# After excess remote member retirement, the new node should hold only
# its 2 local partitions — zero NVMe-oF imports for this volume.
assert_nvmeof_connections "${new_node}" "${vol_name}" 0 \
	|| {
		log "  FAIL: new node still has NVMe-oF imports after relocation"
		ok=false
	}

if [ "${ok}" = true ]; then
	pass "${TEST_NAME}: physical RAID + NVMe-oF state on new node"
else
	fail "${TEST_NAME}: physical state on new node"
fi

# ==========================================================================
#  Phase 7: Verify data integrity
# ==========================================================================

new_pod=$(get_workload_pod "${wl_name}")
[ -z "${new_pod}" ] && die "No running pod on new node"

read_marker=$(kubectl exec -n "${TEST_NAMESPACE}" "${new_pod}" -c writer -- \
	sh -c 'cat /volume/marker.txt 2>/dev/null || echo MISSING') || read_marker="ERROR"
check "marker file" "${read_marker}" '[ "${read_marker}" = "${marker}" ]'

verify_checksum_data "${new_pod}" "1c2d-relocation" \
	|| {
		log "  FAIL: checksum mismatch after relocation"
		ok=false
	}

post_writes=$(kubectl exec -n "${TEST_NAMESPACE}" "${new_pod}" -c writer -- \
	sh -c 'wc -l < /volume/writes.log 2>/dev/null || echo 0' 2>/dev/null) || post_writes=0
log "Writes after relocation: ${post_writes} (was ${pre_writes})"
check "writes.log preserved" "${pre_writes}->${post_writes}" '[ "${post_writes}" -ge "${pre_writes}" ]'

# A single gap spanning the pod-restart window is expected during
# relocation — writes pause while the workload is rescheduled. Steady-state
# gap detection happens in non-relocation tests; here, write_count progress
# and the marker/checksum checks are the integrity proof.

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

post_snapshot=$(snapshot_msvol_partitions "${vol_name}")
if [ "${original_snapshot}" = "${post_snapshot}" ]; then
	fail "${TEST_NAME}: partition snapshot unchanged — relocation did not occur"
else
	log "  OK: partition snapshot changed (pre: $(echo "${original_snapshot}" | tr '\n' ';'); post: $(echo "${post_snapshot}" | tr '\n' ';'))"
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

snapshot_resources "after-1c2d-relocation"
assert_no_resource_leaks "before-1c2d-relocation" "after-1c2d-relocation" \
	|| {
		log "  FAIL: resource leaks detected"
		ok=false
	}

if [ "${ok}" = true ]; then
	pass "${TEST_NAME}"
else
	fail "${TEST_NAME}"
fi
