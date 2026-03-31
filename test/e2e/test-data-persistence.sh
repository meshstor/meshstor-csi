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
#
# The test runs two scenarios:
# 1. numberOfCopies=2 (default): RAID1 with 2 real members, remote re-import
# 2. numberOfCopies=1: RAID1 with 1 real member + placeholder, different
#    re-assembly path where mdadm must not treat the placeholder as degraded

. "$(dirname "$0")/lib.sh"
init_test

TEST_NAME="data-persistence"
SC_NAME_1C="mesh-tcp-1c1d-persist-e2e"

# ---------- cleanup ----------
cleanup_persist() {
	delete_workload "data-persist" 2>/dev/null || true
	delete_pvc "e2e-pvc-data-persist" 2>/dev/null || true
	delete_workload "data-persist-1c" 2>/dev/null || true
	delete_pvc "e2e-pvc-data-persist-1c" 2>/dev/null || true
	delete_storageclass "${SC_NAME_1C}" 2>/dev/null || true
}
if [ -z "${E2E_ENV_READY:-}" ]; then
	# shellcheck disable=SC2154
	trap '_e=$?; stop_log_collection "$_e"; cleanup_persist; cleanup_all; exit "$_e"' EXIT
else
	trap '_e=$?; stop_log_collection "$_e"; cleanup_persist; exit "$_e"' EXIT
fi

# verify_persistence runs the marker-survives-restart check for a given workload.
# Arguments: $1 = workload name, $2 = test label
verify_persistence() {
	local wl="$1" label="$2"
	local pvc="e2e-pvc-${wl}"

	local pod
	pod=$(get_workload_pod "${wl}")
	[ -z "${pod}" ] && die "No running pod found for ${wl}"

	# Write a deterministic marker that the continuous writer would never produce.
	local marker="MESHSTOR_PERSIST_${label}_$(date +%s)"
	log "Writing marker: ${marker}"
	kubectl exec -n "${TEST_NAMESPACE}" "${pod}" -c writer -- \
		sh -c "echo '${marker}' > /volume/marker.txt"

	# Record the current write count as a secondary check.
	local pre_writes
	pre_writes=$(kubectl exec -n "${TEST_NAMESPACE}" "${pod}" -c writer -- \
		sh -c 'wc -l < /volume/writes.log 2>/dev/null || echo 0' 2>/dev/null) || pre_writes=0
	log "Writes before pod kill: ${pre_writes}"

	# Kill the pod (not the deployment).
	log "Deleting pod ${pod} (deployment will recreate it)"
	kubectl delete pod -n "${TEST_NAMESPACE}" "${pod}" --grace-period=0

	# Wait for replacement pod to be running and writing.
	wait_workload_ready "${wl}" 300

	local new_pod
	new_pod=$(get_workload_pod "${wl}")
	[ -z "${new_pod}" ] && die "No running pod found after restart"
	[ "${new_pod}" = "${pod}" ] && die "Same pod name - pod was not actually replaced"
	log "New pod: ${new_pod}"

	# Verify marker survived.
	local read_marker
	read_marker=$(kubectl exec -n "${TEST_NAMESPACE}" "${new_pod}" -c writer -- \
		sh -c 'cat /volume/marker.txt 2>/dev/null || echo MISSING') || read_marker="ERROR"

	if [ "${read_marker}" = "${marker}" ]; then
		pass "${TEST_NAME}: ${label} marker file intact after pod restart"
	else
		fail "${TEST_NAME}: ${label} marker mismatch - wrote '${marker}', read '${read_marker}'"
	fi

	# Verify writes.log from the old pod still exists.
	local post_writes
	post_writes=$(kubectl exec -n "${TEST_NAMESPACE}" "${new_pod}" -c writer -- \
		sh -c 'wc -l < /volume/writes.log 2>/dev/null || echo 0' 2>/dev/null) || post_writes=0
	log "Writes after restart: ${post_writes} (before: ${pre_writes})"

	if [ "${post_writes}" -ge "${pre_writes}" ]; then
		pass "${TEST_NAME}: ${label} writes.log preserved and continuing"
	else
		fail "${TEST_NAME}: ${label} writes.log lost data - ${pre_writes} before, ${post_writes} after"
	fi
}

# ==========================================================================
#  Scenario 1: numberOfCopies=2 (default)
# ==========================================================================

log "=== Scenario 1: numberOfCopies=2 ==="

create_workload "data-persist"
wait_workload_ready "data-persist"

verify_persistence "data-persist" "2c1d"

delete_workload "data-persist"
delete_pvc "e2e-pvc-data-persist"

# ==========================================================================
#  Scenario 2: numberOfCopies=1
# ==========================================================================

log "=== Scenario 2: numberOfCopies=1 ==="

create_storageclass "${SC_NAME_1C}" 1 1
create_pvc "e2e-pvc-data-persist-1c" "${PVC_SIZE}" "${SC_NAME_1C}"
wait_pvc_bound "e2e-pvc-data-persist-1c"

# Create deployment for the existing PVC.
deploy="e2e-workload-data-persist-1c"
cat <<EOF | kubectl apply -n "${TEST_NAMESPACE}" -f - >&2
apiVersion: apps/v1
kind: Deployment
metadata:
  name: ${deploy}
  labels:
    app: ${deploy}
    meshstor-e2e: workload
spec:
  replicas: 1
  selector:
    matchLabels:
      app: ${deploy}
  template:
    metadata:
      labels:
        app: ${deploy}
        meshstor-e2e: workload
    spec:
      containers:
      - name: writer
        image: ${WORKLOAD_IMAGE}
        command: ["/usr/local/bin/timestamp-writer"]
        args: ["/volume/writes.log"]
        volumeMounts:
        - name: data
          mountPath: /volume
      volumes:
      - name: data
        persistentVolumeClaim:
          claimName: e2e-pvc-data-persist-1c
EOF
wait_workload_ready "data-persist-1c"

verify_persistence "data-persist-1c" "1c1d"

# Cleanup handled by trap.
log "All persistence scenarios completed"
