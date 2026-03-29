#!/bin/bash
# Copyright 2026 Mykola Marzhan
# SPDX-License-Identifier: Apache-2.0

#
# Test: data persists across pod restarts with numberOfCopies=1.
#
# WHY THIS TEST EXISTS:
# The existing test-data-persistence.sh runs with numberOfCopies=2, where
# the RAID1 array has two fully synced members. When the pod is killed
# and recreated, NodeStageVolume re-assembles the array from 2 real
# devices. But numberOfCopies=1 has a fundamentally different re-assembly
# path: the RAID1 has 1 real device + 1 "missing" placeholder, and
# re-assembly must correctly identify this as a healthy (not degraded)
# array and mount the XFS filesystem without reformatting.
#
# A subtle bug in the re-assembly path could cause:
# - mdadm refusing to assemble a "degraded" array (treating the
#   placeholder as a real missing member)
# - NodeStageVolume triggering mkfs.xfs on what it thinks is a new
#   volume, wiping existing data
# - The array being assembled with wrong member count, corrupting data
# - XFS mount failing because the RAID is in an unexpected state
#
# This test writes a marker file, kills the pod, and verifies the marker
# survives - proving the single-copy RAID re-assembly and remount works.

. "$(dirname "$0")/lib.sh"
init_test

TEST_NAME="1c1d-data-persistence"
SC_NAME="mesh-tcp-1c1d-persist-e2e"
wl_name="1c1d-persist"
pvc="e2e-pvc-${wl_name}"

# ---------- cleanup ----------
cleanup_persist() {
	delete_workload "${wl_name}" 2>/dev/null || true
	delete_pvc "${pvc}" 2>/dev/null || true
	delete_storageclass "${SC_NAME}" 2>/dev/null || true
}
if [ -z "${E2E_ENV_READY:-}" ]; then
	# shellcheck disable=SC2154
	trap '_e=$?; stop_log_collection "$_e"; cleanup_persist; cleanup_all; exit "$_e"' EXIT
else
	trap '_e=$?; stop_log_collection "$_e"; cleanup_persist; exit "$_e"' EXIT
fi

# ---------- create single-copy volume ----------
create_storageclass "${SC_NAME}" 1 1

cat <<EOF | kubectl apply -n "${TEST_NAMESPACE}" -f - >&2
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: ${pvc}
  labels:
    meshstor-e2e: workload
spec:
  accessModes: [ReadWriteOnce]
  storageClassName: ${SC_NAME}
  resources:
    requests:
      storage: ${PVC_SIZE}
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: e2e-workload-${wl_name}
  labels:
    app: e2e-workload-${wl_name}
    meshstor-e2e: workload
spec:
  replicas: 1
  selector:
    matchLabels:
      app: e2e-workload-${wl_name}
  template:
    metadata:
      labels:
        app: e2e-workload-${wl_name}
        meshstor-e2e: workload
    spec:
      containers:
      - name: writer
        image: ${WORKLOAD_IMAGE}
        command: ["/bin/sh", "-c"]
        args:
        - |
          i=0
          while true; do
            i=\$((i+1))
            if ! printf '%d %s\n' "\$i" "\$(date +%s%N)" >> /volume/writes.log; then
              printf 'WRITE_ERROR %d %s\n' "\$i" "\$(date +%s%N)" >> /volume/errors.log
            fi
            sleep 0.1
          done
        volumeMounts:
        - name: data
          mountPath: /volume
      volumes:
      - name: data
        persistentVolumeClaim:
          claimName: ${pvc}
EOF

wait_workload_ready "${wl_name}" 300

pod=$(get_workload_pod "${wl_name}")
[ -z "${pod}" ] && die "No running pod found"

# ---------- write marker ----------
marker="1C1D_PERSIST_$(date +%s)"
log "Writing marker: ${marker}"
kubectl exec -n "${TEST_NAMESPACE}" "${pod}" -c writer -- \
	sh -c "echo '${marker}' > /volume/marker.txt"

pre_writes=$(kubectl exec -n "${TEST_NAMESPACE}" "${pod}" -c writer -- \
	sh -c 'wc -l < /volume/writes.log 2>/dev/null || echo 0' 2>/dev/null) || pre_writes=0
log "Writes before pod kill: ${pre_writes}"

# ---------- kill the pod ----------
log "Deleting pod ${pod} (deployment will recreate it)"
kubectl delete pod -n "${TEST_NAMESPACE}" "${pod}" --grace-period=0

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

# Verify writes.log from the old pod still exists.
post_writes=$(kubectl exec -n "${TEST_NAMESPACE}" "${new_pod}" -c writer -- \
	sh -c 'wc -l < /volume/writes.log 2>/dev/null || echo 0' 2>/dev/null) || post_writes=0
log "Writes after restart: ${post_writes} (before: ${pre_writes})"

if [ "${post_writes}" -ge "${pre_writes}" ]; then
	pass "${TEST_NAME}: writes.log preserved and continuing"
else
	fail "${TEST_NAME}: writes.log lost data - ${pre_writes} lines before, ${post_writes} after"
fi

# ---------- cleanup ----------
cleanup_persist
