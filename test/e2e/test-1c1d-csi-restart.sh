#!/bin/bash
# Copyright 2026 Mykola Marzhan
# SPDX-License-Identifier: Apache-2.0

#
# Test: I/O continuity during CSI node restart with numberOfCopies=1.
#
# WHY THIS TEST EXISTS:
# The existing test-csi-restart.sh validates CSI node restart with
# numberOfCopies=2, where the RAID1 array has remote NVMe-oF members
# that stay connected through the restart. But numberOfCopies=1 has no
# remote members - the entire RAID is local with a placeholder slot.
# When the CSI node pod restarts, the local MD device must remain active
# because it is managed by the kernel, not the CSI pod process. However,
# if the CSI pod's startup reconciliation incorrectly tries to
# "fix" the single-copy RAID (e.g., by stopping and reassembling it),
# I/O to the mounted filesystem is interrupted.
#
# This test catches:
# - CSI node startup stopping/reassembling an already-active MD device
# - Reconciler treating the placeholder "missing" member as a failure
#   and attempting unnecessary recovery actions on restart
# - Volume becoming unavailable during the CSI pod restart window
# - Write errors caused by the MD device being momentarily stopped

. "$(dirname "$0")/lib.sh"
init_test

TEST_NAME="1c1d-csi-restart"
SC_NAME="mesh-tcp-1c1d-restart-e2e"
wl_name="1c1d-restart"
pvc="e2e-pvc-${wl_name}"

# ---------- cleanup ----------
cleanup_restart() {
	delete_workload "${wl_name}" 2>/dev/null || true
	delete_pvc "${pvc}" 2>/dev/null || true
	delete_storageclass "${SC_NAME}" 2>/dev/null || true
}
if [ -z "${E2E_ENV_READY:-}" ]; then
	# shellcheck disable=SC2154
	trap '_e=$?; stop_log_collection "$_e"; cleanup_restart; cleanup_all; exit "$_e"' EXIT
else
	trap '_e=$?; stop_log_collection "$_e"; cleanup_restart; exit "$_e"' EXIT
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

node=$(get_workload_node "${wl_name}")
[ -z "${node}" ] && die "Cannot determine workload node"
log "Workload on node ${node}"

# Wait for volume to be fully synced before disruption.
vol_name=$(get_pv_from_pvc "${pvc}")
[ -z "${vol_name}" ] && die "PVC has no PV"
wait_msvol_phase "${vol_name}" "Synced" 300 \
	|| die "Volume did not reach Synced phase"

before=$(capture_state "${wl_name}")
log "Pre-disruption: ${before}"

# ---------- restart CSI node ----------
restart_csi_node_on "${node}"

wait_csi_ready
wait_writes_resume "${wl_name}" "$(write_count "${before}")"

after=$(capture_state "${wl_name}")
log "Post-disruption: ${after}"

assert_no_interruption "${TEST_NAME}" "${before}" "${after}" "${vol_name}"

# ---------- cleanup ----------
cleanup_restart
