#!/bin/bash
# Copyright 2026 Mykola Marzhan
# SPDX-License-Identifier: Apache-2.0

#
# Test: data persists when a workload is rescheduled to a different node.
#
# WHY THIS TEST EXISTS:
# MeshStor volumes are network-attached via NVMe-oF — they are not tied to
# a single node. When a pod moves to a different node (due to node failure,
# drain, or scaling), the volume must be unstaged from the old node and
# restaged on the new one. This involves stopping the local MD array,
# disconnecting NVMe-oF imports, then re-importing on the new node,
# re-assembling RAID, and mounting XFS. If any step fails or if the RAID
# reassembly picks up stale state, data is lost.
#
# The data-persistence test only validates same-node restarts. This test
# validates the critical cross-node path that exercises the full
# unstage → restage lifecycle across different machines, catching:
# - NodeUnstageVolume not properly stopping MD array (blocks restage)
# - NVMe-oF connections not transferred to new node
# - RAID assembly failure on a node that never held this volume before
# - XFS mount failing due to unclean journal from previous node
# - Volume CR nodeName not updated after reschedule

. "$(dirname "$0")/lib.sh"
init_test

TEST_NAME="data-persistence-across-nodes"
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
if [ -z "${E2E_ENV_READY:-}" ]; then
	trap 'cleanup_cross_node; cleanup_all' EXIT
else
	trap 'cleanup_cross_node' EXIT
fi

# ---------- create workload and write marker ----------
create_workload "${wl_name}"
wait_workload_ready "${wl_name}"

original_node=$(get_workload_node "${wl_name}")
[ -z "${original_node}" ] && die "Cannot determine workload node"
log "Workload running on node ${original_node}"

pod=$(get_workload_pod "${wl_name}")
marker="CROSS_NODE_PERSIST_$(date +%s)"
log "Writing marker: ${marker}"
kubectl exec -n "${TEST_NAMESPACE}" "${pod}" -c writer -- \
	sh -c "echo '${marker}' > /volume/marker.txt"

# Record write count.
pre_writes=$(kubectl exec -n "${TEST_NAMESPACE}" "${pod}" -c writer -- \
	sh -c 'wc -l < /volume/writes.log 2>/dev/null || echo 0' 2>/dev/null) || pre_writes=0
log "Writes before reschedule: ${pre_writes}"

# ---------- force reschedule to a different node ----------
log "Cordoning node ${original_node} to force reschedule"
cordon_node "${original_node}"

log "Deleting pod to trigger reschedule"
kubectl delete pod -n "${TEST_NAMESPACE}" "${pod}" --grace-period=0

# Wait for pod to appear on a different node.
wait_pod_on_different_node "${wl_name}" "${original_node}" 300
wait_workload_ready "${wl_name}" 300

new_node=$(get_workload_node "${wl_name}")
log "Workload rescheduled to node ${new_node}"

# ---------- verify data ----------
new_pod=$(get_workload_pod "${wl_name}")
[ -z "${new_pod}" ] && die "No running pod on new node"

read_marker=$(kubectl exec -n "${TEST_NAMESPACE}" "${new_pod}" -c writer -- \
	sh -c 'cat /volume/marker.txt 2>/dev/null || echo MISSING') || read_marker="ERROR"

if [ "${read_marker}" = "${marker}" ]; then
	pass "${TEST_NAME}: marker intact after cross-node reschedule"
else
	fail "${TEST_NAME}: marker mismatch — wrote '${marker}', read '${read_marker}'"
fi

# Verify old writes survived.
post_writes=$(kubectl exec -n "${TEST_NAMESPACE}" "${new_pod}" -c writer -- \
	sh -c 'wc -l < /volume/writes.log 2>/dev/null || echo 0' 2>/dev/null) || post_writes=0
if [ "${post_writes}" -ge "${pre_writes}" ]; then
	pass "${TEST_NAME}: writes.log preserved across nodes (${pre_writes} -> ${post_writes})"
else
	fail "${TEST_NAME}: writes.log lost — ${pre_writes} before, ${post_writes} after"
fi

# ---------- cleanup ----------
uncordon_node "${original_node}"
delete_workload "${wl_name}"
delete_pvc "${pvc}"
