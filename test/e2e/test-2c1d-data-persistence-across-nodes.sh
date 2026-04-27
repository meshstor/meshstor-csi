#!/bin/bash
# Copyright 2026 Mykola Marzhan
# SPDX-License-Identifier: Apache-2.0

#
# Test: data persists when a workload is rescheduled to a node that holds
#       NO partitions for this volume (all RAID members are remote imports).
#
# WHY THIS TEST EXISTS:
# MeshStor volumes are network-attached via NVMe-oF - they are not tied to
# a single node. When a pod moves to a node that has no local partition for
# the volume, all RAID members must be imported remotely. This is the hardest
# cross-node path because the new node has no prior state for this volume.
# This test catches:
# - NodeUnstageVolume not properly stopping MD array (blocks restage)
# - NVMe-oF connections not transferred to new node
# - RAID assembly failure on a node that never held this volume before
# - XFS mount failing due to unclean journal from previous node
# - Volume CR nodeName not updated after reschedule

. "$(dirname "$0")/lib.sh"
init_test

TEST_NAME="2c1d-data-persistence-across-nodes"
wl_name="cross-node"
pvc="e2e-pvc-${wl_name}"

# ---------- cleanup ----------
cleanup_cross_node() {
	# Uncordon all nodes in case we exit early.
	all_nodes=$(kubectl get nodes -o jsonpath='{.items[*].metadata.name}' 2>/dev/null)
	for n in ${all_nodes}; do
		kubectl uncordon "${n}" 2>/dev/null || true
	done
	delete_workload "${wl_name}" 2>/dev/null || true
	delete_pvc "${pvc}" 2>/dev/null || true
}
_TEST_CLEANUP_FN=cleanup_cross_node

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

pod=$(get_workload_pod "${wl_name}")
marker="CROSS_NODE_NO_PART_$(date +%s)"
log "Writing marker: ${marker}"
kubectl exec -n "${TEST_NAMESPACE}" "${pod}" -c writer -- \
	sh -c "echo '${marker}' > /volume/marker.txt"

# Record write count.
pre_writes=$(kubectl exec -n "${TEST_NAMESPACE}" "${pod}" -c writer -- \
	sh -c 'wc -l < /volume/writes.log 2>/dev/null || echo 0' 2>/dev/null) || pre_writes=0
log "Writes before reschedule: ${pre_writes}"
write_checksum_data "${pod}" "cross-node" 1

# ---------- force reschedule to a node WITHOUT any partitions ----------
# Cordon the original node + all partition nodes so the pod lands on a
# node that has no local partition for this volume.
nodes_to_cordon="${original_node}"
for pn in ${partition_nodes}; do
	# Avoid duplicates (original_node might already be a partition node).
	case " ${nodes_to_cordon} " in
	*" ${pn} "*) ;;
	*) nodes_to_cordon="${nodes_to_cordon} ${pn}" ;;
	esac
done

# Verify there is at least one schedulable node left.
all_nodes=$(kubectl get nodes -o jsonpath='{.items[*].metadata.name}')
remaining=""
for n in ${all_nodes}; do
	case " ${nodes_to_cordon} " in
	*" ${n} "*) ;;
	*) remaining="${remaining} ${n}" ;;
	esac
done
[ -z "${remaining}" ] && die "No schedulable nodes would remain after cordoning - need at least 1 node without partitions"

log "Cordoning nodes: ${nodes_to_cordon}"
for n in ${nodes_to_cordon}; do
	cordon_node "${n}"
done

log "Deleting pod to trigger reschedule"
kubectl delete pod -n "${TEST_NAMESPACE}" "${pod}" --grace-period=0

# Wait for pod to appear on a different node.
wait_pod_on_different_node "${wl_name}" "${original_node}" 300
wait_workload_ready "${wl_name}" 300

new_node=$(get_workload_node "${wl_name}")
log "Workload rescheduled to node ${new_node}"

# Verify the new node has no partition for this volume.
has_partition=false
for pn in ${partition_nodes}; do
	if [ "${pn}" = "${new_node}" ]; then
		has_partition=true
		break
	fi
done
if [ "${has_partition}" = "true" ]; then
	fail "${TEST_NAME}: pod landed on partition node ${new_node} - expected a non-partition node"
fi

# ---------- verify data ----------
new_pod=$(get_workload_pod "${wl_name}")
[ -z "${new_pod}" ] && die "No running pod on new node"

read_marker=$(kubectl exec -n "${TEST_NAMESPACE}" "${new_pod}" -c writer -- \
	sh -c 'cat /volume/marker.txt 2>/dev/null || echo MISSING') || read_marker="ERROR"

if [ "${read_marker}" = "${marker}" ]; then
	pass "${TEST_NAME}: marker intact after reschedule to non-partition node"
else
	fail "${TEST_NAME}: marker mismatch - wrote '${marker}', read '${read_marker}'"
fi

# Verify all RAID members are remote imports on the non-partition node.
assert_nvmeof_connections "${new_node}" "${vol_name}" "${REPLICA_COUNT}" \
	|| fail "${TEST_NAME}: expected ${REPLICA_COUNT} remote NVMe-oF connections"

# Verify checksum data integrity.
verify_checksum_data "${new_pod}" "cross-node" \
	|| fail "${TEST_NAME}: checksum data corrupted after cross-node reschedule"

# Verify old writes survived.
post_writes=$(kubectl exec -n "${TEST_NAMESPACE}" "${new_pod}" -c writer -- \
	sh -c 'wc -l < /volume/writes.log 2>/dev/null || echo 0' 2>/dev/null) || post_writes=0
if [ "${post_writes}" -ge "${pre_writes}" ]; then
	pass "${TEST_NAME}: writes.log preserved across nodes (${pre_writes} -> ${post_writes})"
else
	fail "${TEST_NAME}: writes.log lost - ${pre_writes} before, ${post_writes} after"
fi

assert_msvol_partitions_unchanged "${TEST_NAME}-cross-node" "${vol_name}" "${pre_snap}"

# ---------- round-trip: migrate back to original node ----------
log "Testing round-trip migration back to original node"
for n in ${nodes_to_cordon}; do
	uncordon_node "${n}"
done

# Cordon all nodes except the original.
for n in ${all_nodes}; do
	if [ "${n}" != "${original_node}" ]; then
		cordon_node "${n}"
	fi
done

kubectl delete pod -n "${TEST_NAMESPACE}" "${new_pod}" --grace-period=0
wait_pod_on_different_node "${wl_name}" "${new_node}" 300
wait_workload_ready "${wl_name}" 300

rt_node=$(get_workload_node "${wl_name}")
log "Round-trip: workload back on ${rt_node}"

rt_pod=$(get_workload_pod "${wl_name}")
verify_checksum_data "${rt_pod}" "cross-node" \
	|| fail "${TEST_NAME}: checksum data corrupted after round-trip"
assert_msvol_partitions_unchanged "${TEST_NAME}-roundtrip" "${vol_name}" "${pre_snap}"
pass "${TEST_NAME}: round-trip migration data intact"

# Uncordon for cleanup.
for n in ${all_nodes}; do
	kubectl uncordon "${n}" 2>/dev/null || true
done

# ---------- cleanup ----------
delete_workload "${wl_name}"
delete_pvc "${pvc}"
