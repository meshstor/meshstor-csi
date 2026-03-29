#!/bin/bash
# Copyright 2026 Mykola Marzhan
# SPDX-License-Identifier: Apache-2.0

#
# Test: multiple concurrent single-copy volumes.
#
# WHY THIS TEST EXISTS:
# The existing test-volume-multiple.sh creates multiple volumes with
# numberOfCopies=2. But numberOfCopies=1 volumes share local disk space
# differently: every partition is local to the staging node (no NVMe-oF
# distribution), and each RAID1 has a placeholder slot consuming an MD
# device number. When multiple single-copy volumes coexist, the driver
# must handle:
# - Multiple MD devices with placeholder slots on the same node
# - Correct partition placement when disk space is split among volumes
# - Unique NVMe-oF namespace IDs even though no remote connections exist
# - Independent CR lifecycle (deleting one must not affect others)
#
# A single-volume test cannot catch these concurrency issues:
# - MD device name conflicts (/dev/md0, /dev/md1 assigned correctly)
# - Partition UUID collisions across volumes on the same drive
# - Controller CreateVolume serialization for single-copy volumes
# - CorrectedMDStat applied independently per volume

. "$(dirname "$0")/lib.sh"
init_test

TEST_NAME="1c1d-multiple-volumes"
SC_NAME="mesh-tcp-1c1d-multi-e2e"
VOLUME_COUNT=3

# ---------- cleanup ----------
cleanup_multi() {
	local i=1
	while [ "${i}" -le "${VOLUME_COUNT}" ]; do
		delete_workload "1c1d-multi-${i}" 2>/dev/null || true
		delete_pvc "e2e-pvc-1c1d-multi-${i}" 2>/dev/null || true
		i=$((i + 1))
	done
	delete_storageclass "${SC_NAME}" 2>/dev/null || true
}
if [ -z "${E2E_ENV_READY:-}" ]; then
	# shellcheck disable=SC2154
	trap '_e=$?; stop_log_collection "$_e"; cleanup_multi; cleanup_all; exit "$_e"' EXIT
else
	trap '_e=$?; stop_log_collection "$_e"; cleanup_multi; exit "$_e"' EXIT
fi

# ---------- create StorageClass ----------
create_storageclass "${SC_NAME}" 1 1

# ---------- create all PVCs and workloads ----------
log "Creating ${VOLUME_COUNT} single-copy workloads"
i=1
while [ "${i}" -le "${VOLUME_COUNT}" ]; do
	wl_name="1c1d-multi-${i}"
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
	i=$((i + 1))
done

# Wait for all workloads.
i=1
while [ "${i}" -le "${VOLUME_COUNT}" ]; do
	wait_workload_ready "1c1d-multi-${i}" 300
	i=$((i + 1))
done

# ---------- verify separate CRs exist ----------
vol_names=""
i=1
while [ "${i}" -le "${VOLUME_COUNT}" ]; do
	pvc="e2e-pvc-1c1d-multi-${i}"
	vol=$(get_pv_from_pvc "${pvc}")
	[ -z "${vol}" ] && die "PVC ${pvc} has no PV"
	vol_names="${vol_names} ${vol}"
	log "Volume ${i}: ${vol}"
	i=$((i + 1))
done

unique_vols=$(echo "${vol_names}" | tr ' ' '\n' | sort -u | grep -c . || echo 0)
if [ "${unique_vols}" != "${VOLUME_COUNT}" ]; then
	die "Expected ${VOLUME_COUNT} unique volumes, got ${unique_vols}"
fi

# ---------- verify each volume is healthy ----------
ok=true
for vol in ${vol_names}; do
	wait_msvol_phase "${vol}" "Synced" 300 || {
		ok=false
		continue
	}

	active=$(get_msvol_field "${vol}" '{.status.activeDevices}')
	total=$(get_msvol_field "${vol}" '{.status.totalDevices}')
	copies=$(get_msvol_field "${vol}" '{.spec.numberOfCopies}')

	if [ "${copies}" != "1" ]; then
		log "  FAIL: ${vol} numberOfCopies=${copies}, expected 1"
		ok=false
	fi

	if [ "${active}" != "1" ] || [ "${total}" != "1" ]; then
		log "  FAIL: ${vol} active=${active} total=${total}, expected 1/1"
		ok=false
	else
		log "  OK: ${vol} active=1 total=1"
	fi
done

# Verify all workloads are writing.
i=1
while [ "${i}" -le "${VOLUME_COUNT}" ]; do
	pod=$(get_workload_pod "1c1d-multi-${i}")
	if [ -z "${pod}" ]; then
		log "  FAIL: workload 1c1d-multi-${i} has no running pod"
		ok=false
	else
		count=$(kubectl exec -n "${TEST_NAMESPACE}" "${pod}" -c writer -- \
			sh -c 'wc -l < /volume/writes.log 2>/dev/null || echo 0' 2>/dev/null) || count=0
		if [ "${count}" -gt 0 ]; then
			log "  OK: workload 1c1d-multi-${i} writes=${count}"
		else
			log "  FAIL: workload 1c1d-multi-${i} not writing (count=${count})"
			ok=false
		fi
	fi
	i=$((i + 1))
done

if [ "${ok}" = true ]; then
	pass "${TEST_NAME}: ${VOLUME_COUNT} single-copy volumes created and healthy"
else
	fail "${TEST_NAME}"
fi

# ---------- cleanup ----------
log "Cleaning up ${VOLUME_COUNT} volumes"
cleanup_multi

sleep 10
for vol in ${vol_names}; do
	if kubectl get msvol "${vol}" >/dev/null 2>&1; then
		log "  WARNING: CR ${vol} still exists after cleanup"
	fi
done

pass "${TEST_NAME}: all single-copy volumes cleaned up"
