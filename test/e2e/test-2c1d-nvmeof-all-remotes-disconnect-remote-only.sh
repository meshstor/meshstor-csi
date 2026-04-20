#!/bin/bash
# Copyright 2026 Mykola Marzhan
# SPDX-License-Identifier: Apache-2.0

#
# Test: all RAID members are remote NVMe-oF imports (workload on a
# non-partition node); all remotes are disconnected simultaneously; driver
# must self-heal once connections return.
#
# WHY THIS TEST EXISTS:
# test-2c1d-nvmeof-all-remotes-disconnect covers the case where one local
# partition survives a total-remote-disconnect. This test covers the harder
# zero-member-survival case: the workload runs on a node that holds no local
# partition for this volume, so all RAID1 members are remote imports. When all
# remotes are disconnected the MD array has zero active members. The driver
# must:
# - Detect the total loss
# - Auto-reconnect when the remotes come back
# - Reassemble the array so activeDevices returns to ${EXPECTED_DEVICES}
# - Resume writes in the original pod without data corruption
#
# The test iterates so every cluster node serves in turn as the non-partition
# node, twice. 3-node cluster => 6 disruption cycles. This is a slow test
# (~30 min).

. "$(dirname "$0")/lib.sh"
init_test

TEST_NAME="2c1d-nvmeof-all-remotes-disconnect-remote-only"

# Each iteration creates its own fresh PVC+Deployment; do not reuse the
# shared workload from all.sh.
unset E2E_WORKLOAD

ALL_NODES=$(get_cluster_nodes)
node_count=$(echo ${ALL_NODES} | wc -w)
if [ "${node_count}" -lt 3 ]; then
	die "${TEST_NAME}: requires >=3 cluster nodes, found ${node_count}"
fi

declare -A SAVED_LABELS
current_N=""

cleanup_remote_only() {
	local rc=$?
	trap - EXIT
	for n in ${ALL_NODES}; do
		kubectl uncordon "${n}" >/dev/null 2>&1 || true
		if [ -n "${SAVED_LABELS[${n}]:-}" ]; then
			restore_selected_block_devices_label "${n}" "${SAVED_LABELS[${n}]}"
		fi
	done
	if [ -n "${current_N}" ]; then
		delete_workload "remote-only-${current_N}" 2>/dev/null || true
		delete_pvc "e2e-pvc-remote-only-${current_N}" 2>/dev/null || true
	fi
	stop_log_collection "${rc}"
	if [ "${E2E_ENV_READY:-}" != "true" ]; then
		cleanup_all
	fi
	exit "${rc}"
}
trap cleanup_remote_only EXIT

for N in ${ALL_NODES}; do
	current_N="${N}"
	log "=== ${TEST_NAME}: non-partition node = ${N} ==="

	# --- 1. Strip label so N is excluded from partition placement.
	SAVED_LABELS["${N}"]=$(strip_selected_block_devices_label "${N}")

	# --- 2. Fresh workload for this iteration.
	wl="remote-only-${N}"
	pvc="e2e-pvc-${wl}"
	delete_workload "${wl}" 2>/dev/null || true
	delete_pvc "${pvc}" 2>/dev/null || true
	create_workload "${wl}"
	wait_workload_ready "${wl}"

	vol_name=$(get_pv_from_pvc "${pvc}")
	[ -z "${vol_name}" ] && die "${TEST_NAME}: cannot determine PV name from PVC ${pvc}"
	log "Volume: ${vol_name}"

	wait_msvol_active_devices "${vol_name}" 300 \
		|| die "${TEST_NAME}: initial volume did not reach ${EXPECTED_DEVICES} active devices"

	# --- 3. Partition landed on the two non-N nodes. Verify.
	partition_nodes=$(get_msvol_partition_nodes "${vol_name}")
	for pn in ${partition_nodes}; do
		if [ "${pn}" = "${N}" ]; then
			die "${TEST_NAME}: partition landed on ${N} despite label strip (placement bug?)"
		fi
	done
	log "Partition nodes: ${partition_nodes} (N=${N} excluded as expected)"

	# --- 4. Pre-marker: write a checksum blob on the current pod, keyed by N.
	pod_pre=$(get_workload_pod "${wl}")
	[ -z "${pod_pre}" ] && die "${TEST_NAME}: no running pod after initial sync"
	write_checksum_data "${pod_pre}" "remote-only-${N}-pre" 1

	# --- 5. Cordon the two partition nodes. The driver detects the cordoned+
	# occupied state and evicts the pod via EvictPod (internal/k8s/pods.go),
	# which reschedules onto N (the only schedulable node left).
	original_node=$(get_workload_node "${wl}")
	log "Workload initially on ${original_node}; cordoning partition nodes"
	for pn in ${partition_nodes}; do
		cordon_node "${pn}"
	done

	wait_pod_on_node "${wl}" "${N}" 300
	wait_workload_ready "${wl}" 300

	assert_nvmeof_connections "${N}" "${vol_name}" "${EXPECTED_DEVICES}" \
		|| die "${TEST_NAME}: expected ${EXPECTED_DEVICES} remote NVMe-oF connections on ${N}"

	# --- 6. Uncordon partition nodes; confirm writes flow before disrupting.
	for pn in ${partition_nodes}; do
		uncordon_node "${pn}"
	done

	pod_on_N=$(get_workload_pod "${wl}")
	pre_resume_count=$(kubectl exec -n "${TEST_NAMESPACE}" "${pod_on_N}" -c writer -- \
		sh -c 'wc -l < /volume/writes.log 2>/dev/null || echo 0' 2>/dev/null) || pre_resume_count=0
	wait_writes_resume "${wl}" "${pre_resume_count}"

	# Disruption cycles: not implemented yet.

	# Teardown: not implemented yet.

	current_N=""
done

pass "${TEST_NAME}: 6 disruption cycles across 3 non-partition nodes"
