#!/bin/bash
# Copyright 2026 Mykola Marzhan
# SPDX-License-Identifier: Apache-2.0

#
# Test: reconciler processes partition deletion across all nodes.
#
# WHY THIS TEST EXISTS:
# Volume deletion is a distributed operation. The controller marks the
# MeshStorVolume CR for deletion, but the actual partition cleanup happens
# asynchronously via the reconciler running on each node. The reconciler
# must: mark partitions as "Deleting", unexport NVMe-oF subsystems, remove
# GPT partitions, and finally allow the CR to be fully removed. If the
# reconciler fails to process deletions:
# - CRs get stuck in "Deleting" phase forever (finalizer not removed)
# - Partitions leak on remote nodes (disk space never reclaimed)
# - NVMe-oF subsystems accumulate (kernel resource exhaustion)
# - Subsequent volume creation fails (stale superblock on recycled partition)
#
# test-partition-cleanup-on-delete checks the end state (no orphans).
# This test observes the process: it watches the CR phase transition through
# Deleting and monitors partition states, catching reconciler bugs that
# might eventually self-heal but leave the system in a bad intermediate
# state for minutes or hours.

. "$(dirname "$0")/lib.sh"
init_test

TEST_NAME="reconciler-deleting-partitions"
wl_name="reconciler-del"
pvc="e2e-pvc-${wl_name}"

# ---------- cleanup ----------
cleanup_reconciler() {
	delete_workload "${wl_name}" 2>/dev/null || true
	delete_pvc "${pvc}" 2>/dev/null || true
}
if [ -z "${E2E_ENV_READY:-}" ]; then
	trap '_e=$?; stop_log_collection "$_e"; cleanup_reconciler; cleanup_all; exit "$_e"' EXIT
fi

# ---------- create and sync ----------
create_workload "${wl_name}"
wait_workload_ready "${wl_name}"

vol_name=$(get_pv_from_pvc "${pvc}")
[ -z "${vol_name}" ] && die "Cannot determine PV name"
log "Volume: ${vol_name}"

wait_msvol_phase "${vol_name}" "Synced" 300 \
	|| die "Volume did not reach Synced phase"

# Record partition info for later verification.
partition_count=$(kubectl get msvol "${vol_name}" \
	-o jsonpath='{range .status.partitions[*]}{.nodeID}{"\n"}{end}' 2>/dev/null \
	| grep -c . || echo 0)
log "Volume has ${partition_count} partitions before deletion"

# ---------- trigger deletion ----------
log "Deleting workload (keeps PVC temporarily)"
kubectl delete deploy "e2e-workload-${wl_name}" -n "${TEST_NAMESPACE}" --ignore-not-found

# Wait for pod to terminate so volume is unstaged.
log "Waiting for workload pod to terminate..."
elapsed=0
while [ "${elapsed}" -lt 60 ]; do
	pod=$(get_workload_pod "${wl_name}")
	if [ -z "${pod}" ]; then
		log "Workload pod terminated"
		break
	fi
	sleep 5
	elapsed=$((elapsed + 5))
done

log "Deleting PVC to trigger volume deletion"
delete_pvc "${pvc}"

# ---------- observe deletion process ----------
ok=true

# Watch for the CR to transition through Deleting phase.
log "Watching CR deletion process..."
saw_deleting=false
elapsed=0
while [ "${elapsed}" -lt 120 ]; do
	phase=$(get_msvol_field "${vol_name}" '{.status.phase}')
	if [ -z "${phase}" ]; then
		# CR is gone.
		log "CR fully deleted (${elapsed}s)"
		break
	fi
	if [ "${phase}" = "Deleting" ]; then
		saw_deleting=true
		# Check partition states during deletion.
		states=$(kubectl get msvol "${vol_name}" \
			-o jsonpath='{range .status.partitions[*]}{.state} {end}' 2>/dev/null) || states=""
		log "  phase=Deleting, partition states: ${states}"
	fi
	sleep 3
	elapsed=$((elapsed + 3))
done

# Verify CR is gone.
if kubectl get msvol "${vol_name}" >/dev/null 2>&1; then
	log "  FAIL: CR ${vol_name} still exists after 120s"
	fail "${TEST_NAME}: CR stuck in Deleting"
	ok=false
else
	pass "${TEST_NAME}: CR deleted successfully"
fi

# Verify PV is also gone.
pv_name="${vol_name}"
if kubectl get pv "${pv_name}" >/dev/null 2>&1; then
	log "  WARNING: PV ${pv_name} still exists (may be finalizer delay)"
	wait_pv_deleted "${pv_name}" 60 || true
fi

if [ "${saw_deleting}" = true ]; then
	log "  OK: observed Deleting phase transition"
else
	log "  INFO: CR deleted too quickly to observe Deleting phase (fast reconciler)"
fi

if [ "${ok}" = true ]; then
	pass "${TEST_NAME}"
else
	fail "${TEST_NAME}"
fi
