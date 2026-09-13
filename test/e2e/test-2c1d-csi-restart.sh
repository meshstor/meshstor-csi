#!/bin/bash
# Copyright 2026 Mykola Marzhan
# SPDX-License-Identifier: Apache-2.0

#
# Test: restart CSI components with replicaCount=2 (controller, all nodes, single node).
#
# Verifies that restarting each CSI component does not interrupt workload I/O.

. "$(dirname "$0")/lib.sh"

# This test deliberately restarts the CSI controller and node pods (the
# scenario is parameterized over controller / single-node / all-nodes); opt
# out of the harness restart-detection assertion for both roles (see
# assert_no_csi_restarts in lib.sh).
export E2E_ALLOW_CONTROLLER_RESTARTS=true
export E2E_ALLOW_NODE_RESTARTS=true

init_test

run_disruption() {
	local scenario="$1"
	local wl
	wl=$(ensure_workload "${scenario}")

	local node=""
	node=$(get_workload_node "${wl}")
	[ -z "${node}" ] && die "Cannot determine workload node"

	local pvc_local="e2e-pvc-${wl}"
	local vol_local
	vol_local=$(get_pv_from_pvc "${pvc_local}")
	[ -z "${vol_local}" ] && die "${scenario}: cannot resolve PV"
	local pre_snap
	pre_snap=$(snapshot_msvol_partitions "${vol_local}")

	local before
	before=$(capture_state "${wl}")
	log "Pre-disruption (${scenario}): ${before}"

	case "${scenario}" in
	controller) restart_csi_controller ;;
	all-nodes) restart_all_csi_nodes ;;
	single-node) restart_csi_node_on "${node}" ;;
	esac

	wait_csi_ready
	wait_writes_resume "${wl}" "$(write_count "${before}")"

	local after
	after=$(capture_state "${wl}")
	log "Post-disruption (${scenario}): ${after}"

	assert_msvol_partitions_unchanged "${scenario}" "${vol_local}" "${pre_snap}"
	assert_no_interruption "${scenario}" "${before}" "${after}"

	# Verify CR state converged after restart. wait_csi_ready only checks
	# pod readiness; the reconciler's first post-restart tick is probe-
	# driven and can lag the Ready transition. wait_msvol_heal +
	# assert_msvol_healthy together fail closed on a degraded CR, which
	# the previous log-only block silently allowed to pass.
	wait_msvol_heal "${vol_local}" 150 \
		|| fail "${scenario}: CR did not converge to Synced/active=${EXPECTED_DEVICES} within 150s after restart"
	assert_msvol_healthy "${scenario}" "${vol_local}"
}

# ==========================================================================
#  Scenario 0: controller restart during CreateVolume (idempotency)
#
#  Distinct from run_disruption("controller"): that scenario restarts the
#  controller on a healthy, already-provisioned volume. This one restarts
#  the controller while CreateVolume is in flight, exercising the
#  controller's idempotency on retry.
# ==========================================================================

run_during_create() {
	local SC_NAME="mesh-tcp-during-create-e2e"
	local wl_name="during-create"
	local pvc="e2e-pvc-${wl_name}"

	cleanup_during_create() {
		delete_workload "${wl_name}" 2>/dev/null || true
		delete_pvc "${pvc}" 2>/dev/null || true
		delete_storageclass "${SC_NAME}" 2>/dev/null || true
	}
	_TEST_CLEANUP_FN=cleanup_during_create

	create_storageclass "${SC_NAME}" "${REPLICA_COUNT}" "${STRIPE_WIDTH}"
	create_workload "${wl_name}" "${SC_NAME}"

	# Restart controller while CreateVolume is in flight.
	sleep 2
	log "Restarting controller during CreateVolume"
	restart_csi_controller
	wait_csi_ready

	# Recovery: workload must reach Ready and volume must reach Synced.
	wait_workload_ready "${wl_name}" 600 \
		|| die "during-create: workload did not become Ready after restart"

	local vol_name
	vol_name=$(get_pv_from_pvc "${pvc}")
	[ -z "${vol_name}" ] && die "during-create: PV not bound after restart"
	wait_msvol_phase "${vol_name}" "Synced" 300 \
		|| die "during-create: volume did not reach Synced"

	# Idempotency assertions.
	assert_single_msvol_for_pvc "during-create" "${pvc}"
	assert_msvol_healthy "during-create" "${vol_name}"
	assert_no_orphan_partitions "during-create"

	# Data integrity round-trip on the freshly provisioned volume.
	local pod
	pod=$(get_workload_pod "${wl_name}")
	write_checksum_data "${pod}" "during-create" 1
	verify_checksum_data "${pod}" "during-create" \
		|| fail "during-create: post-create data integrity failed"

	cleanup_during_create
	_TEST_CLEANUP_FN=""
	pass "during-create: idempotent CreateVolume across controller restart"
}
run_during_create

run_disruption "controller"
run_disruption "all-nodes"
run_disruption "single-node"

# Combined: restart controller + all nodes simultaneously (simulates rolling update).
run_disruption_combined() {
	local wl
	wl=$(ensure_workload "combined")

	local pvc_local="e2e-pvc-${wl}"
	local vol_local
	vol_local=$(get_pv_from_pvc "${pvc_local}")
	[ -z "${vol_local}" ] && die "combined: cannot resolve PV"
	local pre_snap
	pre_snap=$(snapshot_msvol_partitions "${vol_local}")

	local before
	before=$(capture_state "${wl}")
	log "Pre-disruption (combined): ${before}"

	# Issue both deletes in background subshells so kubectl's blocking
	# wait does not serialize them. Sequential restart is already covered
	# by the preceding run_disruption "controller"/"all-nodes" calls;
	# this scenario only adds coverage if controller and node reconcilers
	# are torn down within the same window (the dangerous state where
	# neither is alive to resolve a partial partition assignment).
	log "Restarting controller + all node pods concurrently"
	restart_csi_controller &
	local pid_ctrl=$!
	restart_all_csi_nodes &
	local pid_nodes=$!
	wait "${pid_ctrl}" "${pid_nodes}" || true

	wait_csi_ready
	wait_writes_resume "${wl}" "$(write_count "${before}")"

	local after
	after=$(capture_state "${wl}")
	log "Post-disruption (combined): ${after}"

	assert_msvol_partitions_unchanged "combined" "${vol_local}" "${pre_snap}"
	assert_no_interruption "combined" "${before}" "${after}"

	wait_msvol_heal "${vol_local}" 150 \
		|| fail "combined: CR did not converge to Synced/active=${EXPECTED_DEVICES} within 150s after combined restart"
	assert_msvol_healthy "combined" "${vol_local}"
}
run_disruption_combined
