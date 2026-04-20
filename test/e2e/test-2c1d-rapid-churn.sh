#!/bin/bash
# Copyright 2026 Mykola Marzhan
# SPDX-License-Identifier: Apache-2.0

#
# Test: rapid create/delete cycles without waiting for full cleanup.
#
# WHY THIS TEST EXISTS:
# CI/CD pipelines and operators frequently delete and recreate PVCs. If
# cleanup from the previous volume isn't complete when the new one starts,
# partition UUIDs, NVMe-oF namespace IDs, or MD device numbers can collide.
# Unlike the idempotent-delete test which waits for full cleanup between
# cycles, this test deliberately overlaps deletion and creation. This catches:
# - Partition UUID collisions from incomplete cleanup
# - NVMe-oF namespace ID reuse before release
# - MD device name conflicts
# - CR finalizer blocking subsequent creation
# - Resource leaks from interrupted cleanup

. "$(dirname "$0")/lib.sh"
init_test

TEST_NAME="2c1d-rapid-churn"
CHURN_CYCLES=5

# ---------- cleanup ----------
cleanup_churn() {
	local i=1
	while [ "${i}" -le "${CHURN_CYCLES}" ]; do
		delete_workload "churn-${i}" 2>/dev/null || true
		delete_pvc "e2e-pvc-churn-${i}" 2>/dev/null || true
		i=$((i + 1))
	done
}
_TEST_CLEANUP_FN=cleanup_churn

# Record baseline resources. The producer of any preceding disruption test
# is responsible for leaving the shared volume healthy (enforced by the
# universal post-test auto-heal guard in on_test_exit).
snapshot_resources "churn-baseline"

ok=true
i=1
while [ "${i}" -le "${CHURN_CYCLES}" ]; do
	log "=== Churn cycle ${i}/${CHURN_CYCLES} ==="
	wl="churn-${i}"
	pvc="e2e-pvc-${wl}"

	# Create workload.
	create_workload "${wl}"

	# Wait for sync but with a shorter timeout — we're testing speed.
	wait_workload_ready "${wl}" 300 || {
		log "  FAIL: cycle ${i} workload did not become ready"
		ok=false
		delete_workload "${wl}" 2>/dev/null || true
		delete_pvc "${pvc}" 2>/dev/null || true
		i=$((i + 1))
		continue
	}

	vol=$(get_pv_from_pvc "${pvc}")
	if [ -z "${vol}" ]; then
		log "  FAIL: cycle ${i} PVC has no PV"
		ok=false
	else
		wait_msvol_phase "${vol}" "Synced" 300 || {
			log "  FAIL: cycle ${i} volume did not sync"
			ok=false
		}
		log "Cycle ${i}: volume ${vol} synced"
	fi

	# Delete immediately — don't wait for cleanup to complete.
	# wait only on these two PIDs; a bare `wait` would block on the
	# kubectl log tailers started by start_log_collection.
	kubectl delete deploy "e2e-workload-${wl}" -n "${TEST_NAMESPACE}" --ignore-not-found 2>/dev/null &
	del_deploy_pid=$!
	kubectl delete pvc "${pvc}" -n "${TEST_NAMESPACE}" --ignore-not-found 2>/dev/null &
	del_pvc_pid=$!
	wait "${del_deploy_pid}" "${del_pvc_pid}"

	log "Cycle ${i}: deletion initiated (not waiting for completion)"
	i=$((i + 1))
done

# Wait for all cleanups to settle.
log "Waiting 60s for all deletions to complete..."
sleep 60

# Verify no resources leaked.
snapshot_resources "churn-after"
if assert_no_resource_leaks "churn-baseline" "churn-after"; then
	pass "${TEST_NAME}: no resource leaks after ${CHURN_CYCLES} rapid cycles"
else
	fail "${TEST_NAME}: resource leaks detected"
	ok=false
fi

# Verify no orphaned CRs.
remaining_crs=$(kubectl get msvol --no-headers 2>/dev/null | grep -c "churn" || true)
if [ "${remaining_crs}" -gt 0 ]; then
	log "  FAIL: ${remaining_crs} orphaned MeshStorVolume CRs"
	ok=false
else
	log "  OK: no orphaned CRs"
fi

if [ "${ok}" = true ]; then
	pass "${TEST_NAME}"
else
	fail "${TEST_NAME}"
fi

# ---------- cleanup ----------
cleanup_churn
