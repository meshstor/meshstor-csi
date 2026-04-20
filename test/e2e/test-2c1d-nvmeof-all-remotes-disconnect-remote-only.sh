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

	# --- 5. Cordon the two partition nodes and delete the pod so the scheduler
	# reschedules it on N (the only schedulable node left). Cordoning alone
	# does not move the pod — the CSI driver's EvictPod path only triggers
	# on faulty MD members. This matches the reschedule pattern used in
	# test-2c1d-data-persistence-across-nodes.sh.
	original_node=$(get_workload_node "${wl}")
	log "Workload initially on ${original_node}; cordoning partition nodes"
	for pn in ${partition_nodes}; do
		cordon_node "${pn}"
	done

	orig_pod=$(get_workload_pod "${wl}")
	log "Deleting pod ${orig_pod} to trigger reschedule onto ${N}"
	kubectl delete pod -n "${TEST_NAMESPACE}" "${orig_pod}" --grace-period=0 >/dev/null 2>&1 || true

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

	for i in 1 2; do
		cycle_tag="${TEST_NAME}-${N}-${i}"
		log "--- ${cycle_tag}: disruption cycle ${i}/2 ---"

		before_i=$(capture_state "${wl}")
		pre_count_i=$(write_count "${before_i}")
		log "Pre-disruption (cycle ${i}): ${before_i}"

		# --- disconnect ALL remote members.
		pod_i=$(get_workload_pod "${wl}")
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

		# --- observe zero-member failure.
		log "Waiting for activeDevices to drop to 0..."
		elapsed=0
		while [ "${elapsed}" -lt 60 ]; do
			active=$(get_msvol_field "${vol_name}" '{.status.activeDevices}')
			active="${active:-0}"
			if [ "${active}" -eq 0 ]; then
				log "activeDevices=0 after ${elapsed}s"
				break
			fi
			sleep 5
			elapsed=$((elapsed + 5))
		done

		# There must be at least one "write failed" entry while the array has
		# zero members. Check both current and previous logs in case the
		# writer container restarted under sustained I/O errors.
		fail_now=$(kubectl logs -n "${TEST_NAMESPACE}" "${pod_i}" -c writer 2>/dev/null \
			| grep -c "write failed" 2>/dev/null) || fail_now=0
		fail_prev=$(kubectl logs -n "${TEST_NAMESPACE}" "${pod_i}" -c writer --previous 2>/dev/null \
			| grep -c "write failed" 2>/dev/null) || fail_prev=0
		total_failures=$((fail_now + fail_prev))
		if [ "${total_failures}" -eq 0 ]; then
			die "${cycle_tag}: expected at least one 'write failed' entry during zero-member window"
		fi
		log "Observed ${total_failures} 'write failed' entr(ies) during zero-member window"

		# --- wait for auto-reconnect and full rebuild.
		wait_msvol_active_devices "${vol_name}" 300 \
			|| die "${cycle_tag}: RAID did not rebuild to ${EXPECTED_DEVICES} active devices"
		wait_writes_resume "${wl}" "${pre_count_i}"
		assert_nvmeof_connections "${N}" "${vol_name}" "${EXPECTED_DEVICES}" \
			|| die "${cycle_tag}: NVMe-oF connections not restored"

		# --- verify integrity.
		pod_post=$(get_workload_pod "${wl}")
		verify_checksum_data "${pod_post}" "remote-only-${N}-pre" \
			|| fail "${cycle_tag}: pre-marker corrupted after cycle ${i}"
		write_checksum_data "${pod_post}" "remote-only-${N}-${i}" 1
		verify_checksum_data "${pod_post}" "remote-only-${N}-${i}" \
			|| fail "${cycle_tag}: cycle-${i} marker readback failed"

		after_i=$(capture_state "${wl}")
		log "Post-rebuild (cycle ${i}): ${after_i}"

		# assert_no_interruption's default GAP_THRESHOLD (5s) cannot survive a
		# zero-member disconnect window, which routinely lasts tens of seconds.
		# Temporarily bump it for this cycle only; writes must still eventually
		# resume past pre_count_i, and pod UID / restart count are still
		# asserted as strict.
		prev_gap="${GAP_THRESHOLD}"
		GAP_THRESHOLD=120
		assert_no_interruption "${cycle_tag}" "${before_i}" "${after_i}" "${vol_name}"
		GAP_THRESHOLD="${prev_gap}"
	done

	# --- teardown this iteration so the cluster is clean for the next N.
	delete_workload "${wl}"
	delete_pvc "${pvc}"
	restore_selected_block_devices_label "${N}" "${SAVED_LABELS[${N}]}"
	unset 'SAVED_LABELS[${N}]'
	current_N=""
done

pass "${TEST_NAME}: 6 disruption cycles across 3 non-partition nodes"
