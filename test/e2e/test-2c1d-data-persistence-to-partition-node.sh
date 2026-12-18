#!/bin/bash
# Copyright 2026 Mykola Marzhan
# SPDX-License-Identifier: Apache-2.0

#
# Test: data persists when a workload is rescheduled to the node that holds
#       the second partition (one local RAID member, one remote import).
#
# WHY THIS TEST EXISTS:
# When a pod moves to the node that holds the other replica of the volume,
# RAID is assembled with one LOCAL partition and one REMOTE import. This is a
# different code path from the "all-remote" case (test-2c1d-data-persistence-
# across-nodes.sh). The local partition was previously exported via NVMe-oF
# to the old node; now it must be used directly. This test catches:
# - RAID assembly confusion when a member transitions from NVMe-oF target to
#   local use
# - NVMe-oF target not properly released during unstage on the old node
# - MD RAID picking wrong superblock when local member was last updated by a
#   remote node
# - XFS journal replay issues with mixed local/remote members

. "$(dirname "$0")/lib.sh"
init_test

TEST_NAME="2c1d-data-persistence-to-partition-node"
wl_name="to-part-node"
pvc="e2e-pvc-${wl_name}"

# ---------- cleanup ----------
cleanup_to_part_node() {
	all_nodes=$(kubectl get nodes -o jsonpath='{.items[*].metadata.name}' 2>/dev/null)
	for n in ${all_nodes}; do
		kubectl uncordon "${n}" 2>/dev/null || true
	done
	delete_workload "${wl_name}" 2>/dev/null || true
	delete_pvc "${pvc}" 2>/dev/null || true
}
_TEST_CLEANUP_FN=cleanup_to_part_node

# ---------- create workload and write marker ----------
create_workload "${wl_name}"
wait_workload_ready "${wl_name}"

original_node=$(get_workload_node "${wl_name}")
[ -z "${original_node}" ] && die "Cannot determine workload node"
log "Workload running on node ${original_node}"

# Get the volume name and partition nodes.
vol_name=$(get_pv_from_pvc "${pvc}")
[ -z "${vol_name}" ] && die "Cannot determine PV name from PVC"
log "Volume: ${vol_name}"

wait_msvol_phase "${vol_name}" "Synced" 300 \
	|| die "Volume did not reach Synced phase"

pre_snap=$(snapshot_msvol_partitions "${vol_name}")
partition_nodes=$(get_msvol_partition_nodes "${vol_name}")
log "Partition nodes: ${partition_nodes}"

# Find the "other" partition node - the one that is NOT the original node.
target_node=""
for pn in ${partition_nodes}; do
	if [ "${pn}" != "${original_node}" ]; then
		target_node="${pn}"
		break
	fi
done
[ -z "${target_node}" ] && die "Cannot find a partition node different from ${original_node}"
log "Target partition node: ${target_node}"

# The check after the move expects no export of this partition. Seeing the
# export here first proves that the check can see one.
target_uuid=$(echo "${pre_snap}" | awk -v node="${target_node}" '$1 == node {print $2; exit}')
importers=$(partition_importers "${target_node}" "${target_uuid}") || die "Cannot read the exports of ${target_node}"
[ "${importers}" = "${original_node}" ] \
	|| die "Partition ${target_uuid}@${target_node} is exported to '${importers}', expected ${original_node}"

pod=$(get_workload_pod "${wl_name}")
marker="CROSS_NODE_PART_$(date +%s)"
log "Writing marker: ${marker}"
kubectl exec -n "${TEST_NAMESPACE}" "${pod}" -c writer -- \
	sh -c "echo '${marker}' > /volume/marker.txt"

# Record write count.
pre_writes=$(kubectl exec -n "${TEST_NAMESPACE}" "${pod}" -c writer -- \
	sh -c 'wc -l < /volume/writes.log 2>/dev/null || echo 0' 2>/dev/null) || pre_writes=0
log "Writes before reschedule: ${pre_writes}"
write_checksum_data "${pod}" "to-part-node" 1

# ---------- force reschedule to the other partition node ----------
# Cordon every node EXCEPT the target partition node so the pod must land there.
all_nodes=$(kubectl get nodes -o jsonpath='{.items[*].metadata.name}')
nodes_to_cordon=""
for n in ${all_nodes}; do
	if [ "${n}" != "${target_node}" ]; then
		nodes_to_cordon="${nodes_to_cordon} ${n}"
	fi
done

log "Cordoning all nodes except ${target_node}: ${nodes_to_cordon}"
for n in ${nodes_to_cordon}; do
	cordon_node "${n}"
done

log "Deleting pod to trigger reschedule"
kubectl delete pod -n "${TEST_NAMESPACE}" "${pod}" --grace-period=0

# Wait for pod to appear on the target node.
wait_pod_on_different_node "${wl_name}" "${original_node}" 300
wait_workload_ready "${wl_name}" 300

new_node=$(get_workload_node "${wl_name}")
log "Workload rescheduled to node ${new_node}"

if [ "${new_node}" != "${target_node}" ]; then
	fail "${TEST_NAME}: pod landed on ${new_node} - expected partition node ${target_node}"
fi

# ---------- verify data ----------
new_pod=$(get_workload_pod "${wl_name}")
[ -z "${new_pod}" ] && die "No running pod on new node"

read_marker=$(kubectl exec -n "${TEST_NAMESPACE}" "${new_pod}" -c writer -- \
	sh -c 'cat /volume/marker.txt 2>/dev/null || echo MISSING') || read_marker="ERROR"

if [ "${read_marker}" = "${marker}" ]; then
	pass "${TEST_NAME}: marker intact after reschedule to partition node"
else
	fail "${TEST_NAME}: marker mismatch - wrote '${marker}', read '${read_marker}'"
fi

# Verify NVMe-oF topology: 1 local + 1 remote on partition node.
assert_nvmeof_connections "${new_node}" "${vol_name}" 1 \
	|| fail "${TEST_NAME}: expected 1 remote NVMe-oF connection on partition node"

# Verify the new node no longer exports the partition it now uses locally: an
# export left over for the old node would let a second md array write it.
importers=$(partition_importers "${target_node}" "${target_uuid}") || importers="unknown"
if [ -z "${importers}" ]; then
	pass "${TEST_NAME}: ${target_node} no longer exports the partition it uses locally"
else
	fail "${TEST_NAME}: ${target_node} uses partition ${target_uuid} locally but exports it to: ${importers}"
fi

# Verify checksum data integrity.
verify_checksum_data "${new_pod}" "to-part-node" \
	|| fail "${TEST_NAME}: checksum data corrupted after reschedule to partition node"

# Verify old writes survived.
post_writes=$(kubectl exec -n "${TEST_NAMESPACE}" "${new_pod}" -c writer -- \
	sh -c 'wc -l < /volume/writes.log 2>/dev/null || echo 0' 2>/dev/null) || post_writes=0
if [ "${post_writes}" -ge "${pre_writes}" ]; then
	pass "${TEST_NAME}: writes.log preserved across nodes (${pre_writes} -> ${post_writes})"
else
	fail "${TEST_NAME}: writes.log lost - ${pre_writes} before, ${post_writes} after"
fi

assert_msvol_partitions_unchanged "${TEST_NAME}" "${vol_name}" "${pre_snap}"

# ---------- cleanup ----------
for n in ${nodes_to_cordon}; do
	uncordon_node "${n}"
done
delete_workload "${wl_name}"
delete_pvc "${pvc}"
