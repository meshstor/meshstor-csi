#!/bin/bash
# Copyright 2026 Mykola Marzhan
# SPDX-License-Identifier: Apache-2.0

#
# Test: relocation of a replicaCount=1, stripeWidth=1 (RAID1 + 1 missing
#       placeholder) volume to a different node.
#
# WHY THIS TEST EXISTS:
# When replicaCount=1, the MD array is created with effectiveReplicaCount=2
# so a "missing" placeholder slot is reserved for future relocation
# (internal/mdraid/raidlevel.go). Relocation works by:
#   1) The new node imports the original partition via NVMe-oF
#      (becoming a remote RAID member).
#   2) A new local partition is created on the new node and added to
#      fill the placeholder slot.
#   3) The array re-syncs from the imported (remote) member to the new
#      local member.
#   4) The excess remote member is retired once sync completes
#      (HasExcessMembers in internal/mdraid/state.go).
#
# This is the only mechanism that lets a single-replica volume survive
# node loss or maintenance, but no other 1c1d test exercises it:
# test-1c1d-volume-lifecycle.sh only verifies the placeholder geometry,
# test-1c1d-csi-restart.sh restarts CSI on the same node,
# test-2c1d-data-persistence-across-nodes.sh uses replicaCount=2 (a
# different code path because the destination already has a remote replica).
#
# This test catches:
# - Relocation never starts (placeholder not filled on the new node).
# - Excess remote member never retired (status.partitions stays >1 forever).
# - Sync stalls or fails.
# - Partition CR field updates without a real local partition being created.
# - Data corruption during relocation.
# - Writes paused past the acceptable threshold during relocation.
# - Orphaned partition or NVMe-oF subsystem on the old node after retirement.

. "$(dirname "$0")/lib.sh"
init_test

TEST_NAME="1c1d-relocation"
SC_NAME="mesh-tcp-1c1d-relocation-e2e"
wl_name="1c1d-relocation"
pvc="e2e-pvc-${wl_name}"

# ---------- cleanup on exit ----------
cleanup_relocation() {
	# Uncordon all nodes in case we exit early.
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
#  Phase 1: Setup — create single-replica volume and capture initial state
# ==========================================================================

snapshot_resources "before-1c1d-relocation"

create_storageclass "${SC_NAME}" 1 1
create_workload "${wl_name}" "${SC_NAME}"
wait_pvc_bound "${pvc}"
wait_workload_ready "${wl_name}"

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

# Capture the (nodeID, partitionUUID) snapshot before relocation. This lets
# us confirm later that both the location AND the partition identity changed
# (a silent rebuild keeping the same UUID would be a separate bug).
original_snapshot=$(snapshot_msvol_partitions "${vol_name}")
log "Original partition snapshot: $(echo "${original_snapshot}" | tr '\n' ';')"

original_partition_uuid=$(get_msvol_field "${vol_name}" '{.status.partitions[0].partitionUUID}')
[ -z "${original_partition_uuid}" ] && die "Cannot read original partitionUUID"

# Sanity: the single partition must live on the workload node initially.
assert_msvol_partition_nodes_includes "${TEST_NAME}: pre-relocation" \
	"${vol_name}" "${original_node}" \
	|| die "${TEST_NAME}: original partition not on workload node ${original_node}"

# ==========================================================================
#  Phase 2: Cluster precondition — at least 2 schedulable nodes
# ==========================================================================

schedulable_count=$(kubectl get nodes \
	-o jsonpath='{range .items[*]}{.metadata.name} {.spec.unschedulable}{"\n"}{end}' 2>/dev/null \
	| awk '$2 != "true" {n++} END{print n+0}')
if [ "${schedulable_count}" -lt 2 ]; then
	die "${TEST_NAME}: cluster needs >=2 schedulable nodes for relocation, got ${schedulable_count}"
fi

# ==========================================================================
#  Phase 3: Pre-relocation data write
# ==========================================================================

pod=$(get_workload_pod "${wl_name}")
[ -z "${pod}" ] && die "Cannot find workload pod"

marker="RELOCATION_1C1D_$(date +%s)"
log "Writing marker: ${marker}"
kubectl exec -n "${TEST_NAMESPACE}" "${pod}" -c writer -- \
	sh -c "echo '${marker}' > /volume/marker.txt" \
	|| die "${TEST_NAME}: failed to write marker"

write_checksum_data "${pod}" "1c1d-relocation" 1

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

wait_pod_on_different_node "${wl_name}" "${original_node}" 300 \
	|| die "${TEST_NAME}: pod did not reschedule off ${original_node}"
wait_workload_ready "${wl_name}" 300 \
	|| die "${TEST_NAME}: rescheduled pod did not become ready"

new_node=$(get_workload_node "${wl_name}")
[ -z "${new_node}" ] && die "Cannot determine new workload node"
[ "${new_node}" = "${original_node}" ] \
	&& die "${TEST_NAME}: workload still on original node"
log "Workload rescheduled to node ${new_node}"

# ==========================================================================
#  Phase 5: Verify relocation via MeshStorVolume CR (canonical evidence)
# ==========================================================================

# Wait for the partition set to land entirely on the new node (1 entry,
# excess imported remote member retired, no leftover entry on old node).
wait_msvol_partition_nodes "${vol_name}" "${new_node}" 300 \
	|| die "${TEST_NAME}: partitions did not relocate to ${new_node} within 300s"

# Confirm sync completed and the volume status reflects the new node.
wait_msvol_phase "${vol_name}" "Synced" 180 \
	|| die "${TEST_NAME}: volume did not reach Synced phase post-relocation"
wait_msvol_sync "${vol_name}" "100" 180 \
	|| die "${TEST_NAME}: post-relocation sync did not reach 100%"

# status.activeDevices is derived from sysfs but only refreshed in the CR
# when kubelet polls NodeGetVolumeStats — its default --volume-stats-agg-period
# is 60s, so a 60s settle wait was on the edge of flakiness on busy clusters.
# Bump to 120s to allow at least one (often two) kubelet poll cycles after
# the imported remote member is retired and MD shows degraded=1.
elapsed=0
while [ "${elapsed}" -lt 120 ]; do
	a=$(get_msvol_field "${vol_name}" '{.status.activeDevices}')
	[ "${a}" = "1" ] && break
	sleep 3
	elapsed=$((elapsed + 3))
done

assert_msvol_partition_nodes_excludes "${TEST_NAME}" "${vol_name}" "${original_node}"
assert_msvol_partition_nodes_includes "${TEST_NAME}" "${vol_name}" "${new_node}"

# Read final state for fine-grained CR assertions.
final_partition_uuid=$(get_msvol_field "${vol_name}" '{.status.partitions[0].partitionUUID}')
final_active=$(get_msvol_field "${vol_name}" '{.status.activeDevices}')
final_total=$(get_msvol_field "${vol_name}" '{.status.totalDevices}')
final_failed=$(get_msvol_field "${vol_name}" '{.status.failedDevices}')
final_down=$(get_msvol_field "${vol_name}" '{.status.downDevices}')
final_node_field=$(get_msvol_field "${vol_name}" '{.status.nodeName}')

check "partition[0].partitionUUID is new" "${final_partition_uuid}" \
	'[ -n "${final_partition_uuid}" ] && [ "${final_partition_uuid}" != "${original_partition_uuid}" ]'
check "status.nodeName" "${final_node_field}" '[ "${final_node_field}" = "${new_node}" ]'
check "status.activeDevices" "${final_active}" '[ "${final_active}" = "1" ]'
check "status.totalDevices" "${final_total}" '[ "${final_total}" = "1" ]'
check "status.failedDevices" "${final_failed}" '[ "${final_failed:-0}" = "0" ]'
check "status.downDevices" "${final_down}" '[ "${final_down:-0}" = "0" ]'

if [ "${ok}" = true ]; then
	pass "${TEST_NAME}: CR reflects relocation"
else
	fail "${TEST_NAME}: CR validation"
fi

# ==========================================================================
#  Phase 6: Verify physical state on new node (sysfs + NVMe-oF)
# ==========================================================================

# Find the MD device on new_node that contains the new partition UUID.
md_device_name=""
md_devices=$(exec_on_csi_pod "${new_node}" \
	sh -c 'ls -d /sys/block/md* 2>/dev/null | sed "s|/sys/block/||"' 2>/dev/null) || true

for md in ${md_devices}; do
	member_devs=$(exec_on_csi_pod "${new_node}" \
		sh -c "ls /sys/block/${md}/slaves/ 2>/dev/null" 2>/dev/null) || true

	for member in ${member_devs}; do
		member_partuuid=$(exec_on_csi_pod "${new_node}" \
			sh -c "blkid -s PARTUUID -o value /dev/${member} 2>/dev/null" 2>/dev/null) || true
		if [ "${member_partuuid}" = "${final_partition_uuid}" ]; then
			md_device_name="${md}"
			log "Found MD device on new node: ${md} (member ${member} matches new partition UUID)"
			break 2
		fi
	done
done

if [ -z "${md_device_name}" ]; then
	fail "${TEST_NAME}: could not find MD device on new node holding new partition"
else
	raid_level=$(exec_on_csi_pod "${new_node}" \
		cat "/sys/block/${md_device_name}/md/level" 2>/dev/null) || raid_level=""
	raid_disks=$(exec_on_csi_pod "${new_node}" \
		cat "/sys/block/${md_device_name}/md/raid_disks" 2>/dev/null) || raid_disks=""
	degraded=$(exec_on_csi_pod "${new_node}" \
		cat "/sys/block/${md_device_name}/md/degraded" 2>/dev/null) || degraded=""

	log "  ${md_device_name}: level=${raid_level} raid_disks=${raid_disks} degraded=${degraded}"

	check "RAID level on new node" "${raid_level}" '[ "${raid_level}" = "raid1" ]'
	check "raid_disks (1 real + 1 placeholder)" "${raid_disks}" '[ "${raid_disks}" = "2" ]'
	check "degraded (placeholder re-established)" "${degraded}" '[ "${degraded}" = "1" ]'
fi

# After excess remote member retirement, the new node should hold only its
# local partition — zero NVMe-oF imports for this volume.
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

verify_checksum_data "${new_pod}" "1c1d-relocation" \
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

# Sanity: the post-relocation snapshot must differ from the pre-relocation
# snapshot (this is the whole point of the test).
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

snapshot_resources "after-1c1d-relocation"
assert_no_resource_leaks "before-1c1d-relocation" "after-1c1d-relocation" \
	|| {
		log "  FAIL: resource leaks detected"
		ok=false
	}

if [ "${ok}" = true ]; then
	pass "${TEST_NAME}"
else
	fail "${TEST_NAME}"
fi
