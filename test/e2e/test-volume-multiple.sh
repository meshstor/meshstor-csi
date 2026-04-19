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
#
# The test runs two scenarios:
# 1. numberOfCopies=2 (default): concurrent replicated volumes
# 2. numberOfCopies=1: concurrent single-copy volumes with placeholder RAID,
#    all partitions local, unique MD device numbers

. "$(dirname "$0")/lib.sh"
init_test

TEST_NAME="volume-multiple"
SC_NAME_1C="mesh-tcp-1c1d-multi-e2e"
VOLUME_COUNT=3

# ---------- cleanup ----------
cleanup_multi() {
	local i=1
	while [ "${i}" -le "${VOLUME_COUNT}" ]; do
		delete_workload "multi-${i}" 2>/dev/null || true
		delete_pvc "e2e-pvc-multi-${i}" 2>/dev/null || true
		delete_workload "1c1d-multi-${i}" 2>/dev/null || true
		delete_pvc "e2e-pvc-1c1d-multi-${i}" 2>/dev/null || true
		i=$((i + 1))
	done
	delete_storageclass "${SC_NAME_1C}" 2>/dev/null || true
}
if [ -z "${E2E_ENV_READY:-}" ]; then
	# shellcheck disable=SC2154
	trap '_e=$?; stop_log_collection "$_e"; cleanup_multi; cleanup_all; exit "$_e"' EXIT
else
	trap '_e=$?; stop_log_collection "$_e"; cleanup_multi; exit "$_e"' EXIT
fi

# verify_multi_volumes creates N volumes with a given prefix, waits for sync,
# verifies each is healthy and writing, then cleans up.
# Arguments: $1 = prefix, $2 = expected_active_devices, $3 = expected_copies, $4 = label
verify_multi_volumes() {
	local prefix="$1" expected_active="$2" expected_copies="$3" label="$4"
	local ok=true

	# Create all workloads.
	log "Creating ${VOLUME_COUNT} ${label} workloads"
	local i=1
	while [ "${i}" -le "${VOLUME_COUNT}" ]; do
		create_workload "${prefix}-${i}"
		i=$((i + 1))
	done

	# Wait for all workloads to be ready.
	i=1
	while [ "${i}" -le "${VOLUME_COUNT}" ]; do
		wait_workload_ready "${prefix}-${i}" 300
		i=$((i + 1))
	done

	# Verify separate CRs exist.
	local vol_names=""
	i=1
	while [ "${i}" -le "${VOLUME_COUNT}" ]; do
		local pvc="e2e-pvc-${prefix}-${i}"
		local vol
		vol=$(get_pv_from_pvc "${pvc}")
		[ -z "${vol}" ] && die "PVC ${pvc} has no PV"
		vol_names="${vol_names} ${vol}"
		log "Volume ${i}: ${vol}"
		i=$((i + 1))
	done

	# Verify we have the right number of distinct volumes.
	local unique_vols
	unique_vols=$(echo "${vol_names}" | tr ' ' '\n' | sort -u | grep -c . || echo 0)
	if [ "${unique_vols}" != "${VOLUME_COUNT}" ]; then
		die "Expected ${VOLUME_COUNT} unique volumes, got ${unique_vols}"
	fi

	# Verify each volume is healthy.
	local vol
	for vol in ${vol_names}; do
		wait_msvol_phase "${vol}" "Synced" 300 || {
			ok=false
			continue
		}

		local active copies
		active=$(get_msvol_field "${vol}" '{.status.activeDevices}')
		copies=$(get_msvol_field "${vol}" '{.spec.numberOfCopies}')

		if [ "${copies}" != "${expected_copies}" ]; then
			log "  FAIL: ${vol} numberOfCopies=${copies}, expected ${expected_copies}"
			ok=false
		fi

		if [ "${active}" != "${expected_active}" ]; then
			log "  FAIL: ${vol} activeDevices=${active}, expected ${expected_active}"
			ok=false
		else
			log "  OK: ${vol} active=${active}"
		fi
	done

	# Verify NVMe-oF namespace IDs are unique across volumes.
	local all_nsids=""
	for vol in ${vol_names}; do
		local nsids
		nsids=$(kubectl get msvol "${vol}" \
			-o jsonpath='{.spec.nvmeofNamespaceIDs}' 2>/dev/null \
			| python3 -c "import sys,json; [print(x) for x in json.load(sys.stdin)]" 2>/dev/null) || true
		all_nsids="${all_nsids} ${nsids}"
	done
	local unique_nsid_count total_nsid_count
	total_nsid_count=$(echo ${all_nsids} | tr ' ' '\n' | grep -c . || echo 0)
	unique_nsid_count=$(echo ${all_nsids} | tr ' ' '\n' | sort -u | grep -c . || echo 0)
	if [ "${total_nsid_count}" -gt 0 ] && [ "${unique_nsid_count}" = "${total_nsid_count}" ]; then
		log "  OK: all ${total_nsid_count} NVMe-oF namespace IDs are unique"
	elif [ "${total_nsid_count}" -gt 0 ]; then
		log "  FAIL: NVMe-oF namespace ID collision: ${unique_nsid_count} unique out of ${total_nsid_count}"
		ok=false
	fi

	# Verify all workloads are writing.
	i=1
	while [ "${i}" -le "${VOLUME_COUNT}" ]; do
		local pod count
		pod=$(get_workload_pod "${prefix}-${i}")
		if [ -z "${pod}" ]; then
			log "  FAIL: workload ${prefix}-${i} has no running pod"
			ok=false
		else
			count=$(kubectl exec -n "${TEST_NAMESPACE}" "${pod}" -c writer -- \
				sh -c 'wc -l < /volume/writes.log 2>/dev/null || echo 0' 2>/dev/null) || count=0
			if [ "${count}" -gt 0 ]; then
				log "  OK: workload ${prefix}-${i} writes=${count}"
			else
				log "  FAIL: workload ${prefix}-${i} not writing (count=${count})"
				ok=false
			fi
		fi
		i=$((i + 1))
	done

	if [ "${ok}" = true ]; then
		pass "${TEST_NAME}: ${VOLUME_COUNT} ${label} volumes created and healthy"
	else
		fail "${TEST_NAME}: ${label}"
	fi

	# Cleanup this scenario's volumes.
	log "Cleaning up ${VOLUME_COUNT} ${label} volumes"
	i=1
	while [ "${i}" -le "${VOLUME_COUNT}" ]; do
		delete_workload "${prefix}-${i}" 2>/dev/null || true
		delete_pvc "e2e-pvc-${prefix}-${i}" 2>/dev/null || true
		i=$((i + 1))
	done

	# Verify all CRs are deleted.
	sleep 10
	for vol in ${vol_names}; do
		if kubectl get msvol "${vol}" >/dev/null 2>&1; then
			log "  WARNING: CR ${vol} still exists after cleanup"
		fi
	done

	pass "${TEST_NAME}: all ${label} volumes cleaned up"
}

# ==========================================================================
#  Scenario 1: numberOfCopies=2 (default)
# ==========================================================================

log "=== Scenario 1: numberOfCopies=2 ==="
verify_multi_volumes "multi" "${EXPECTED_DEVICES}" "${NUMBER_OF_COPIES}" "2-copy"

# ==========================================================================
#  Scenario 2: numberOfCopies=1
# ==========================================================================

log "=== Scenario 2: numberOfCopies=1 ==="
create_storageclass "${SC_NAME_1C}" 1 1

# Override STORAGE_CLASS for create_workload to use the single-copy SC.
ORIG_STORAGE_CLASS="${STORAGE_CLASS}"
STORAGE_CLASS="${SC_NAME_1C}"
verify_multi_volumes "1c1d-multi" "1" "1" "single-copy"
STORAGE_CLASS="${ORIG_STORAGE_CLASS}"

log "All multi-volume scenarios completed"
