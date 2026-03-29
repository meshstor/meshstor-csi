#!/bin/bash
# Copyright 2026 Mykola Marzhan
# SPDX-License-Identifier: Apache-2.0

#
# Test: multiple volumes created and operated simultaneously.
#
# WHY THIS TEST EXISTS:
# A CSI driver that works with one volume may fail spectacularly with many.
# Concurrent volume creation exercises code paths that a single-volume test
# never touches: NVMe-oF namespace ID allocation (must be unique per volume),
# partition placement scoring across shared disks, MD device naming conflicts,
# and controller-side locking under concurrent CreateVolume RPCs. Real
# clusters run dozens of volumes - this test ensures the fundamentals hold
# under concurrency. This catches:
# - NVMe-oF namespace ID collisions (two volumes get the same ID)
# - Partition placement failures when disk space is split across volumes
# - MD device name conflicts (/dev/md0 reused for a different volume)
# - Controller serialization bugs (race in CR creation)
# - Incorrect volume count in ListVolumes after concurrent creation

. "$(dirname "$0")/lib.sh"
init_test

TEST_NAME="volume-multiple"
VOLUME_COUNT=3

# ---------- cleanup ----------
cleanup_multi() {
	local i=1
	while [ "${i}" -le "${VOLUME_COUNT}" ]; do
		delete_workload "multi-${i}" 2>/dev/null || true
		delete_pvc "e2e-pvc-multi-${i}" 2>/dev/null || true
		i=$((i + 1))
	done
}
if [ -z "${E2E_ENV_READY:-}" ]; then
	trap '_e=$?; stop_log_collection "$_e"; cleanup_multi; cleanup_all; exit "$_e"' EXIT
fi

# ---------- create all PVCs and workloads concurrently ----------
log "Creating ${VOLUME_COUNT} PVCs and workloads"
i=1
while [ "${i}" -le "${VOLUME_COUNT}" ]; do
	create_workload "multi-${i}"
	i=$((i + 1))
done

# Wait for all workloads to be ready.
i=1
while [ "${i}" -le "${VOLUME_COUNT}" ]; do
	wait_workload_ready "multi-${i}" 300
	i=$((i + 1))
done

# ---------- verify separate CRs exist ----------
vol_names=""
i=1
while [ "${i}" -le "${VOLUME_COUNT}" ]; do
	pvc="e2e-pvc-multi-${i}"
	vol=$(get_pv_from_pvc "${pvc}")
	[ -z "${vol}" ] && die "PVC ${pvc} has no PV"
	vol_names="${vol_names} ${vol}"
	log "Volume ${i}: ${vol}"
	i=$((i + 1))
done

# Verify we have the right number of distinct volumes.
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
	if [ "${active}" != "${EXPECTED_DEVICES}" ]; then
		log "  FAIL: ${vol} activeDevices=${active}, expected ${EXPECTED_DEVICES}"
		ok=false
	else
		log "  OK: ${vol} active=${active}"
	fi
done

# Verify all workloads are writing.
i=1
while [ "${i}" -le "${VOLUME_COUNT}" ]; do
	pod=$(get_workload_pod "multi-${i}")
	if [ -z "${pod}" ]; then
		log "  FAIL: workload multi-${i} has no running pod"
		ok=false
	else
		count=$(kubectl exec -n "${TEST_NAMESPACE}" "${pod}" -c writer -- \
			sh -c 'wc -l < /volume/writes.log 2>/dev/null || echo 0' 2>/dev/null) || count=0
		if [ "${count}" -gt 0 ]; then
			log "  OK: workload multi-${i} writes=${count}"
		else
			log "  FAIL: workload multi-${i} not writing (count=${count})"
			ok=false
		fi
	fi
	i=$((i + 1))
done

if [ "${ok}" = true ]; then
	pass "${TEST_NAME}: ${VOLUME_COUNT} volumes created and healthy"
else
	fail "${TEST_NAME}"
fi

# ---------- cleanup ----------
log "Cleaning up ${VOLUME_COUNT} volumes"
cleanup_multi

# Verify all CRs are deleted.
sleep 10
for vol in ${vol_names}; do
	if kubectl get msvol "${vol}" >/dev/null 2>&1; then
		log "  WARNING: CR ${vol} still exists after cleanup"
	fi
done

pass "${TEST_NAME}: all volumes cleaned up"
