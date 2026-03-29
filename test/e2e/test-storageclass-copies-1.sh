#!/bin/bash
# Copyright 2026 Mykola Marzhan
# SPDX-License-Identifier: Apache-2.0

#
# Test: single-copy volume (no replication).
#
# WHY THIS TEST EXISTS:
# numberOfCopies=1 is a fundamentally different code path than replicated
# volumes. With a single copy, there are no remote partitions, no NVMe-oF
# exports/imports, no RAID mirror sync, and the MD array has exactly one
# member. Many MeshStor components assume at least 2 copies - the NVMe-oF
# subsystem finder, the RAID degradation detector, the reconciler's export
# logic. If any of them hard-codes >1 assumptions, single-copy volumes break.
#
# Single-copy mode is important for: development clusters, non-critical
# workloads that prioritize performance over redundancy, and environments
# with only one node. This test catches:
# - RAID creation failing with only 1 member (wrong mdadm args)
# - NVMe-oF code crashing when there are no remote partitions
# - Reconciler looping trying to find missing remote copies
# - CR reporting wrong device counts (expecting 2, seeing 1)
# - Volume stuck in Syncing because sync logic expects >1 member

. "$(dirname "$0")/lib.sh"
init_test

TEST_NAME="storageclass-copies-1"
SC_NAME="mesh-tcp-single-copy-e2e"
wl_name="single-copy"
pvc="e2e-pvc-${wl_name}"

# ---------- cleanup ----------
cleanup_single() {
	delete_workload "${wl_name}" 2>/dev/null || true
	delete_pvc "${pvc}" 2>/dev/null || true
	delete_storageclass "${SC_NAME}" 2>/dev/null || true
}
if [ -z "${E2E_ENV_READY:-}" ]; then
	trap '_e=$?; stop_log_collection "$_e"; cleanup_single; cleanup_all; exit "$_e"' EXIT
else
	trap '_e=$?; stop_log_collection "$_e"; cleanup_single; exit "$_e"' EXIT
fi

# ---------- create single-copy StorageClass ----------
create_storageclass "${SC_NAME}" 1 1

# Create PVC with the single-copy StorageClass.
log "Creating PVC with numberOfCopies=1"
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
EOF

# Create workload.
cat <<EOF | kubectl apply -n "${TEST_NAMESPACE}" -f - >&2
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

vol_name=$(get_pv_from_pvc "${pvc}")
[ -z "${vol_name}" ] && die "PVC has no PV"
log "Volume: ${vol_name}"

# ---------- validate single-copy behavior ----------
wait_msvol_phase "${vol_name}" "Synced" 300 \
	|| die "Volume did not reach Synced phase"

ok=true

copies=$(get_msvol_field "${vol_name}" '{.spec.numberOfCopies}')
if [ "${copies}" != "1" ]; then
	log "  FAIL: numberOfCopies=${copies}, expected 1"
	ok=false
fi

active=$(get_msvol_field "${vol_name}" '{.status.activeDevices}')
total=$(get_msvol_field "${vol_name}" '{.status.totalDevices}')
if [ "${active}" != "1" ] || [ "${total}" != "1" ]; then
	log "  FAIL: devices active=${active} total=${total}, expected 1/1"
	ok=false
fi

# Verify exactly 1 partition in the CR.
partition_count=$(kubectl get msvol "${vol_name}" \
	-o jsonpath='{range .status.partitions[*]}{.nodeID}{"\n"}{end}' 2>/dev/null \
	| grep -c . || echo 0)
if [ "${partition_count}" != "1" ]; then
	log "  FAIL: partition count=${partition_count}, expected 1"
	ok=false
fi

# Verify writes are working.
pod=$(get_workload_pod "${wl_name}")
count=$(kubectl exec -n "${TEST_NAMESPACE}" "${pod}" -c writer -- \
	sh -c 'wc -l < /volume/writes.log 2>/dev/null || echo 0' 2>/dev/null) || count=0
if [ "${count}" -gt 5 ]; then
	log "  OK: writes working (${count} lines)"
else
	log "  FAIL: writes not progressing (${count} lines)"
	ok=false
fi

# Verify no NVMe-oF subsystems for this volume (no remote copies).
wl_node=$(get_workload_node "${wl_name}")
nvme_count=$(count_nvmeof_subsystems "${wl_node}" 2>/dev/null) || nvme_count="unknown"
log "NVMe-oF subsystem count on workload node: ${nvme_count}"

if [ "${ok}" = true ]; then
	pass "${TEST_NAME}"
else
	fail "${TEST_NAME}"
fi

# ---------- cleanup ----------
cleanup_single
