#!/bin/bash
# Copyright 2026 Mykola Marzhan
# SPDX-License-Identifier: Apache-2.0

#
# Test: data persists across pod restarts.
#
# WHY THIS TEST EXISTS:
# A storage driver's core promise is durability - data written by one pod
# instance must survive that pod's termination and be readable by its
# replacement. This is the fundamental difference between a PersistentVolume
# and an emptyDir. If this test fails, the driver is not providing persistent
# storage at all; it is just providing scratch space. This test catches:
# - Volumes not actually backed by persistent media (e.g., tmpfs by mistake)
# - MD RAID not assembled correctly on re-stage after pod deletion
# - XFS filesystem corruption after unmount/remount cycle
# - NodeUnstageVolume accidentally wiping data
# - NodeStageVolume failing to re-mount an existing formatted volume

. "$(dirname "$0")/lib.sh"
init_test

TEST_NAME="data-persistence"
wl_name="data-persist"
pvc="e2e-pvc-${wl_name}"

# ---------- cleanup ----------
cleanup_persist() {
	delete_workload "${wl_name}" 2>/dev/null || true
	delete_pvc "${pvc}" 2>/dev/null || true
}
if [ -z "${E2E_ENV_READY:-}" ]; then
	trap '_e=$?; stop_log_collection "$_e"; cleanup_persist; cleanup_all; exit "$_e"' EXIT
fi

# ---------- create workload and write marker ----------
create_workload "${wl_name}"
wait_workload_ready "${wl_name}"

pod=$(get_workload_pod "${wl_name}")
[ -z "${pod}" ] && die "No running pod found"

# Write a deterministic marker that the continuous writer would never produce.
marker="MESHSTOR_PERSISTENCE_TEST_$(date +%s)"
log "Writing marker: ${marker}"
kubectl exec -n "${TEST_NAMESPACE}" "${pod}" -c writer -- \
	sh -c "echo '${marker}' > /volume/marker.txt"

# Also record the current write count as a secondary check.
pre_writes=$(kubectl exec -n "${TEST_NAMESPACE}" "${pod}" -c writer -- \
	sh -c 'wc -l < /volume/writes.log 2>/dev/null || echo 0' 2>/dev/null) || pre_writes=0
log "Writes before pod kill: ${pre_writes}"

# ---------- kill the pod (not the deployment) ----------
log "Deleting pod ${pod} (deployment will recreate it)"
kubectl delete pod -n "${TEST_NAMESPACE}" "${pod}" --grace-period=0

# Wait for replacement pod to be running and writing.
wait_workload_ready "${wl_name}" 300

new_pod=$(get_workload_pod "${wl_name}")
[ -z "${new_pod}" ] && die "No running pod found after restart"
[ "${new_pod}" = "${pod}" ] && die "Same pod name - pod was not actually replaced"
log "New pod: ${new_pod}"

# ---------- verify marker survived ----------
read_marker=$(kubectl exec -n "${TEST_NAMESPACE}" "${new_pod}" -c writer -- \
	sh -c 'cat /volume/marker.txt 2>/dev/null || echo MISSING') || read_marker="ERROR"

if [ "${read_marker}" = "${marker}" ]; then
	pass "${TEST_NAME}: marker file intact after pod restart"
else
	fail "${TEST_NAME}: marker mismatch - wrote '${marker}', read '${read_marker}'"
fi

# Verify the writes.log from the old pod still exists (it should, since the
# new pod appends to it).
post_writes=$(kubectl exec -n "${TEST_NAMESPACE}" "${new_pod}" -c writer -- \
	sh -c 'wc -l < /volume/writes.log 2>/dev/null || echo 0' 2>/dev/null) || post_writes=0
log "Writes after restart: ${post_writes} (before: ${pre_writes})"

if [ "${post_writes}" -ge "${pre_writes}" ]; then
	pass "${TEST_NAME}: writes.log preserved and continuing"
else
	fail "${TEST_NAME}: writes.log lost data - ${pre_writes} lines before, ${post_writes} after"
fi

# ---------- cleanup ----------
delete_workload "${wl_name}"
delete_pvc "${pvc}"
