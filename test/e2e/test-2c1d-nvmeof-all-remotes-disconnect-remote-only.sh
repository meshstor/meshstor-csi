#!/bin/bash
# Copyright 2026 Mykola Marzhan
# SPDX-License-Identifier: Apache-2.0

#
# Test: all RAID members are remote NVMe-oF imports (workload pinned to a
# non-partition node); all remotes are disconnected simultaneously; driver
# must evict the pod, reschedule onto the same node, reconnect NVMe-oF and
# rebuild the array without data loss.
#
# WHY THIS TEST EXISTS:
# test-2c1d-nvmeof-all-remotes-disconnect covers the case where one local
# partition survives a total-remote-disconnect. This test covers the
# workload-on-non-partition-node case: the writer runs on a node that holds
# no local partition, so all RAID1 members are remote imports.
#
# When all remotes are disconnected the MD array has zero active members.
# The driver's ProcessMDDevice path detects this (no hasActiveMembers) and
# evicts the pod (internal/volume/raid_lifecycle.go, EvictPodByTargetPath in
# internal/k8s/pods.go). Because the pod is pinned to N via nodeSelector,
# the replacement pod is rescheduled back onto N. By that time the driver's
# reconciler has already re-established the NVMe-oF imports, so NodeStage
# succeeds and the MD array reassembles on N with the remote members.
#
# Pass criteria per cycle:
# - activeDevices returns to ${EXPECTED_DEVICES}
# - Writes resume past the pre-disruption count
# - Pre-marker checksum blob is preserved (data integrity)
# - Cycle-specific marker writes and verifies
#
# The test iterates so every cluster node serves in turn as the non-partition
# node, twice. 3-node cluster => 6 disruption cycles. Slow test (~30 min).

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
	for n in ${ALL_NODES}; do
		if [ -n "${SAVED_LABELS[${n}]:-}" ]; then
			restore_selected_block_devices_label "${n}" "${SAVED_LABELS[${n}]}"
		fi
	done
	if [ -n "${current_N}" ]; then
		delete_workload "remote-only-${current_N}" 2>/dev/null || true
		delete_pvc "e2e-pvc-remote-only-${current_N}" 2>/dev/null || true
	fi
}
_TEST_CLEANUP_FN=cleanup_remote_only

for N in ${ALL_NODES}; do
	current_N="${N}"
	log "=== ${TEST_NAME}: non-partition node = ${N} ==="

	# --- 1. Strip label so N is excluded from partition placement.
	SAVED_LABELS["${N}"]=$(strip_selected_block_devices_label "${N}")

	# --- 2. Fresh workload, pinned to N via nodeSelector so that when the
	# driver evicts the pod (on zero active members), the replacement lands
	# back on N instead of migrating to a partition holder.
	wl="remote-only-${N}"
	pvc="e2e-pvc-${wl}"
	delete_workload "${wl}" 2>/dev/null || true
	delete_pvc "${pvc}" 2>/dev/null || true
	create_workload "${wl}" "" "" "${N}"

	wait_workload_ready "${wl}" 300

	actual_node=$(get_workload_node "${wl}")
	if [ "${actual_node}" != "${N}" ]; then
		die "${TEST_NAME}: workload landed on ${actual_node}, expected pinned node ${N}"
	fi

	vol_name=$(get_pv_from_pvc "${pvc}")
	[ -z "${vol_name}" ] && die "${TEST_NAME}: cannot determine PV name from PVC ${pvc}"
	log "Volume: ${vol_name}"

	wait_msvol_active_devices "${vol_name}" 300 \
		|| die "${TEST_NAME}: initial volume did not reach ${EXPECTED_DEVICES} active devices"

	# --- 3. Partitions landed on the two non-N nodes. Verify.
	partition_nodes=$(get_msvol_partition_nodes "${vol_name}")
	for pn in ${partition_nodes}; do
		if [ "${pn}" = "${N}" ]; then
			die "${TEST_NAME}: partition landed on ${N} despite label strip (placement bug?)"
		fi
	done
	log "Partition nodes: ${partition_nodes} (N=${N} excluded as expected)"

	assert_nvmeof_connections "${N}" "${vol_name}" "${EXPECTED_DEVICES}" \
		|| die "${TEST_NAME}: expected ${EXPECTED_DEVICES} remote NVMe-oF connections on ${N}"

	pre_snap_N=$(snapshot_msvol_partitions "${vol_name}")
	log "Pre-disruption partition snapshot for ${N}: $(echo "${pre_snap_N}" | tr '\n' ';')"

	# --- 4. Pre-marker: write a checksum blob; it must survive all cycles.
	pod_pre=$(get_workload_pod "${wl}")
	[ -z "${pod_pre}" ] && die "${TEST_NAME}: no running pod after initial sync"
	write_checksum_data "${pod_pre}" "remote-only-${N}-pre" 1

	for i in 1 2; do
		cycle_tag="${TEST_NAME}-${N}-${i}"
		log "--- ${cycle_tag}: disruption cycle ${i}/2 ---"

		pre_pod=$(get_workload_pod "${wl}")
		pre_count=$(kubectl exec -n "${TEST_NAMESPACE}" "${pre_pod}" -c writer -- \
			sh -c 'wc -l < /volume/writes.log 2>/dev/null || echo 0' 2>/dev/null) || pre_count=0
		log "Pre-disruption (cycle ${i}): pod=${pre_pod} writes=${pre_count}"

		# --- disconnect ALL remote members; no local member exists on N.
		disconnect_count=0
		for remote_node in ${partition_nodes}; do
			nqns=$(exec_on_csi_pod "${N}" \
				sh -c "cat /sys/class/nvme/*/subsysnqn 2>/dev/null" \
				| grep "meshstor.*:${remote_node}:" || true)
			for nqn in ${nqns}; do
				log "Disconnecting remote ${remote_node}: ${nqn}"
				disconnect_nvmeof_subsystem "${N}" "${nqn}" || true
				disconnect_count=$((disconnect_count + 1))
			done
		done
		[ "${disconnect_count}" -eq "${EXPECTED_DEVICES}" ] \
			|| die "${cycle_tag}: expected ${EXPECTED_DEVICES} NQNs to disconnect, got ${disconnect_count}"
		log "Disconnected ${disconnect_count} remote NVMe-oF subsystem(s)"

		# --- driver evicts pod; replacement pod is scheduled back on N
		# (nodeSelector); driver re-imports NVMe-oF; NodeStage reassembles MD.
		# Wait for the full recovery: activeDevices back to expected, workload
		# running, writes progressing.
		wait_msvol_active_devices "${vol_name}" 300 \
			|| die "${cycle_tag}: RAID did not rebuild to ${EXPECTED_DEVICES} active devices"

		# wait_workload_replaced asserts that ProcessMDDevice's
		# no-active-members eviction path actually ran: a Running pod with
		# UID != pre_pod must come up. status.activeDevices is unreliable
		# as a disruption signal here -- it is only written by
		# NodeGetVolumeStats, which kubelet does not poll fast enough to
		# catch the brief mounted-but-degraded window between nvme
		# disconnect and eviction. A silent auto-heal regression would
		# leave pre_pod in place and fail this gate.
		wait_workload_replaced "${wl}" "${pre_pod}" 300
		pod_post=$(get_workload_pod "${wl}")

		post_node=$(get_workload_node "${wl}")
		if [ "${post_node}" != "${N}" ]; then
			die "${cycle_tag}: post-recovery pod on ${post_node}, expected ${N}"
		fi

		wait_writes_resume "${wl}" "${pre_count}"
		assert_nvmeof_connections "${N}" "${vol_name}" "${EXPECTED_DEVICES}" \
			|| die "${cycle_tag}: NVMe-oF connections not restored"

		# --- verify integrity.
		verify_checksum_data "${pod_post}" "remote-only-${N}-pre" \
			|| fail "${cycle_tag}: pre-marker corrupted after cycle ${i}"
		write_checksum_data "${pod_post}" "remote-only-${N}-${i}" 1
		verify_checksum_data "${pod_post}" "remote-only-${N}-${i}" \
			|| fail "${cycle_tag}: cycle-${i} marker readback failed"

		assert_msvol_partitions_unchanged "${cycle_tag}" "${vol_name}" "${pre_snap_N}"

		log "Cycle ${i} recovered: pod=${pod_post} node=${post_node}"
	done

	# --- teardown this iteration so the cluster is clean for the next N.
	delete_workload "${wl}"
	delete_pvc "${pvc}"
	restore_selected_block_devices_label "${N}" "${SAVED_LABELS[${N}]}"
	unset 'SAVED_LABELS[${N}]'
	current_N=""
done

pass "${TEST_NAME}: 6 disruption cycles across 3 non-partition nodes"
