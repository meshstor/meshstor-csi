#!/bin/bash
# Copyright 2026 Mykola Marzhan
# SPDX-License-Identifier: Apache-2.0

#
# Test: repeated create/delete cycles with numberOfCopies=1.
#
# WHY THIS TEST EXISTS:
# A single create/delete test proves the happy path works once. But
# resource leaks only surface after multiple cycles: stale MD superblocks
# on reused partitions, GPT partition table entries not fully cleared,
# or NVMe-oF namespace IDs not freed for reuse. The numberOfCopies=1
# path is especially vulnerable because the placeholder "missing" RAID
# slot could leave metadata artifacts that confuse subsequent mdadm
# operations on the same drive.
#
# This test creates and fully deletes a single-copy volume 3 times in
# sequence, verifying each cycle succeeds cleanly. It catches:
# - MD superblock residue causing mdadm --create to fail on reuse
# - GPT partition table corruption after repeated add/remove cycles
# - CR finalizer not completing, blocking subsequent volume creation
# - Partition UUID collisions across create/delete cycles
# - MeshStorNodeDevice capacity not being reclaimed after deletion

. "$(dirname "$0")/lib.sh"
init_test

TEST_NAME="1c1d-idempotent-delete"
SC_NAME="mesh-tcp-1c1d-idem-e2e"
wl_name_prefix="1c1d-idem"
CYCLES=3

# ---------- cleanup ----------
cleanup_idem() {
	local i=1
	while [ "${i}" -le "${CYCLES}" ]; do
		delete_workload "${wl_name_prefix}-${i}" 2>/dev/null || true
		delete_pvc "e2e-pvc-${wl_name_prefix}-${i}" 2>/dev/null || true
		i=$((i + 1))
	done
	delete_storageclass "${SC_NAME}" 2>/dev/null || true
}
if [ -z "${E2E_ENV_READY:-}" ]; then
	# shellcheck disable=SC2154
	trap '_e=$?; stop_log_collection "$_e"; cleanup_idem; cleanup_all; exit "$_e"' EXIT
else
	trap '_e=$?; stop_log_collection "$_e"; cleanup_idem; exit "$_e"' EXIT
fi

# ---------- create StorageClass once ----------
create_storageclass "${SC_NAME}" 1 1

ok=true

i=1
while [ "${i}" -le "${CYCLES}" ]; do
	log "=== Cycle ${i}/${CYCLES} ==="
	wl_name="${wl_name_prefix}-${i}"
	pvc="e2e-pvc-${wl_name}"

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

	vol_name=$(get_pv_from_pvc "${pvc}")
	if [ -z "${vol_name}" ]; then
		log "  FAIL: cycle ${i} - PVC has no PV"
		ok=false
		i=$((i + 1))
		continue
	fi

	wait_msvol_phase "${vol_name}" "Synced" 300
	if [ $? -ne 0 ]; then
		log "  FAIL: cycle ${i} - volume did not reach Synced"
		ok=false
		i=$((i + 1))
		continue
	fi

	active=$(get_msvol_field "${vol_name}" '{.status.activeDevices}')
	if [ "${active}" != "1" ]; then
		log "  FAIL: cycle ${i} - activeDevices=${active}, expected 1"
		ok=false
	fi

	pod=$(get_workload_pod "${wl_name}")
	count=$(kubectl exec -n "${TEST_NAMESPACE}" "${pod}" -c writer -- \
		sh -c 'wc -l < /volume/writes.log 2>/dev/null || echo 0' 2>/dev/null) || count=0
	if [ "${count}" -le 0 ]; then
		log "  FAIL: cycle ${i} - no writes"
		ok=false
	fi
	log "Cycle ${i}: volume synced, writes=${count}"

	delete_workload "${wl_name}"
	delete_pvc "${pvc}"

	wait_msvol_deleted "${vol_name}" 120
	if [ $? -ne 0 ]; then
		log "  FAIL: cycle ${i} - CR not deleted"
		ok=false
	else
		log "Cycle ${i}: volume deleted cleanly"
	fi

	wait_pv_deleted "${vol_name}" 120 || true

	i=$((i + 1))
done

if [ "${ok}" = true ]; then
	pass "${TEST_NAME}: ${CYCLES} create/delete cycles succeeded"
else
	fail "${TEST_NAME}"
fi

# ---------- cleanup ----------
cleanup_idem
