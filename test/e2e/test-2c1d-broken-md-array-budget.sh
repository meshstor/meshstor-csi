#!/bin/bash
# Copyright 2026 Mykola Marzhan
# SPDX-License-Identifier: Apache-2.0

#
# Test: a PodDisruptionBudget does not keep a pod on a volume that stopped
# working. The pod runs on a node without a partition of its volume, and all
# remote partitions are disconnected at once.
#
# WHY THIS TEST EXISTS:
# The md array then has no working partition left and accepts no write until it
# is stopped and assembled again, for which the pod has to go. A budget of
# minAvailable 1 over a Deployment with one replica never allows an eviction,
# so an eviction alone leaves the volume down until a human deletes the pod.
# The driver deletes the pod itself when the eviction is refused
# (EvictPodByTargetPath in internal/k8s/pods.go).
#
# Pass criteria:
# - The budget allows no eviction before the disconnect
# - A new pod replaces the old one and writes on
# - activeDevices returns to ${EXPECTED_DEVICES}, on the same partitions
# - Data written before the disconnect is preserved
# - The budget is still there and unchanged: only the driver made room
#
# One node, one disruption: a few minutes.

. "$(dirname "$0")/lib.sh"
init_test

TEST_NAME="2c1d-broken-md-array-budget"

# The budget must cover a workload of its own, not the one all.sh shares.
unset E2E_WORKLOAD

ALL_NODES=$(get_cluster_nodes)
node_count=$(echo ${ALL_NODES} | wc -w)
if [ "${node_count}" -lt 3 ]; then
	die "${TEST_NAME}: requires >=3 cluster nodes, found ${node_count}"
fi

N="${ALL_NODES%% *}"
wl="budget-${N}"
pvc="e2e-pvc-${wl}"
budget="e2e-workload-${wl}"
SAVED_LABEL=""

cleanup_budget() {
	kubectl delete pdb "${budget}" -n "${TEST_NAMESPACE}" --ignore-not-found || true
	delete_workload "${wl}" || true
	delete_pvc "${pvc}" || true
	restore_selected_block_devices_label "${N}" "${SAVED_LABEL}"
}
_TEST_CLEANUP_FN=cleanup_budget

# --- 1. A workload pinned to N, all partitions on the other nodes.
SAVED_LABEL=$(strip_selected_block_devices_label "${N}")
create_workload "${wl}" "" "" "${N}"
wait_workload_ready "${wl}" 300

vol_name=$(get_pv_from_pvc "${pvc}")
[ -z "${vol_name}" ] && die "${TEST_NAME}: cannot determine PV name from PVC ${pvc}"
log "Volume: ${vol_name}"
wait_msvol_active_devices "${vol_name}" 300 \
	|| die "${TEST_NAME}: initial volume did not reach ${EXPECTED_DEVICES} active devices"

partition_nodes=$(get_msvol_partition_nodes "${vol_name}")
for partition_node in ${partition_nodes}; do
	[ "${partition_node}" != "${N}" ] \
		|| die "${TEST_NAME}: partition landed on ${N} despite label strip (placement bug?)"
done
log "Partition nodes: ${partition_nodes} (N=${N} excluded as expected)"
pre_snapshot=$(snapshot_msvol_partitions "${vol_name}")

# --- 2. A budget that never allows an eviction of the workload's only pod.
kubectl apply -n "${TEST_NAMESPACE}" -f - >&2 <<BUDGET
apiVersion: policy/v1
kind: PodDisruptionBudget
metadata:
  name: ${budget}
  labels:
    meshstor-e2e: workload
spec:
  minAvailable: 1
  selector:
    matchLabels:
      app: e2e-workload-${wl}
BUDGET

# The API server refuses every eviction, also an allowed one, until Kubernetes
# has processed the budget.
elapsed=0
while true; do
	IFS='|' read -r generation observed healthy allowed <<<"$(kubectl get pdb "${budget}" -n "${TEST_NAMESPACE}" \
		-o jsonpath='{.metadata.generation}|{.status.observedGeneration}|{.status.currentHealthy}|{.status.disruptionsAllowed}')"
	[ "${generation}" = "${observed}" ] && [ "${healthy}" = 1 ] && break
	[ "${elapsed}" -lt 60 ] || die "${TEST_NAME}: Kubernetes did not process the budget within 60s"
	sleep 1
	elapsed=$((elapsed + 1))
done
[ "${allowed}" = 0 ] || die "${TEST_NAME}: the budget allows ${allowed} evictions, expected 0"
log "Budget ${budget} is in force: no eviction allowed"

# --- 3. Data that must survive, then the loss of every partition at once.
pre_pod=$(get_workload_pod "${wl}")
[ -z "${pre_pod}" ] && die "${TEST_NAME}: no running pod after initial sync"
write_checksum_data "${pre_pod}" "budget-pre" 1
pre_count=$(kubectl exec -n "${TEST_NAMESPACE}" "${pre_pod}" -c writer -- \
	sh -c 'wc -l < /volume/writes.log 2>/dev/null || echo 0' 2>/dev/null) || pre_count=0
log "Pre-disruption: pod=${pre_pod} writes=${pre_count}"

disconnect_count=0
for remote_node in ${partition_nodes}; do
	nqns=$(exec_on_csi_pod "${N}" \
		sh -c "cat /sys/class/nvme/*/subsysnqn 2>/dev/null" \
		| grep "meshstor.*:${remote_node}:" || true)
	for nqn in ${nqns}; do
		disconnect_nvmeof_subsystem "${N}" "${nqn}" || true
		disconnect_count=$((disconnect_count + 1))
	done
done
[ "${disconnect_count}" -eq "${EXPECTED_DEVICES}" ] \
	|| die "${TEST_NAME}: expected ${EXPECTED_DEVICES} NQNs to disconnect, got ${disconnect_count}"

# --- 4. The driver removes the pod, and the new one gets the volume back.
wait_workload_replaced "${wl}" "${pre_pod}" 300
wait_msvol_active_devices "${vol_name}" 300 \
	|| die "${TEST_NAME}: RAID did not rebuild to ${EXPECTED_DEVICES} active devices"
wait_writes_resume "${wl}" "${pre_count}" \
	|| die "${TEST_NAME}: writes did not resume"
verify_checksum_data "$(get_workload_pod "${wl}")" "budget-pre" \
	|| fail "${TEST_NAME}: data written before the disconnect is damaged"
assert_msvol_partitions_unchanged "${TEST_NAME}" "${vol_name}" "${pre_snapshot}"

# --- 5. Nobody but the driver made room for the new pod.
min_available=$(kubectl get pdb "${budget}" -n "${TEST_NAMESPACE}" -o jsonpath='{.spec.minAvailable}') || min_available=""
[ "${min_available}" = 1 ] \
	|| die "${TEST_NAME}: the budget is gone or was changed (minAvailable='${min_available}')"

pass "${TEST_NAME}: the pod behind the budget was replaced on ${N}"
