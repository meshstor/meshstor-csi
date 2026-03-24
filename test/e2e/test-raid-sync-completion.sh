#!/bin/bash
# Copyright 2026 Mykola Marzhan
# SPDX-License-Identifier: Apache-2.0

#
# Test: RAID sync completes to 100% with all members healthy.
#
# WHY THIS TEST EXISTS:
# MeshStor assembles an MD RAID1 array from partitions spread across nodes
# via NVMe-oF. After initial creation, the array must resync — copying data
# from the primary member to all mirrors. If sync stalls or never completes,
# the volume is permanently degraded: a single member failure would cause
# data loss. This test catches:
# - RAID assembly failures (mdadm --create not working correctly)
# - Stalled resync (blocked I/O, missing kernel worker threads)
# - Incorrect device count (fewer mirrors than requested)
# - Status reporting bugs (syncPercentage stuck at 0 or not updated)
# - Faulty or down devices after what should be a clean creation
#
# The existing disruption tests (test-member-reconnection.sh) assume the
# array starts healthy. This test explicitly validates that assumption,
# ensuring the baseline is sound before we break things.

. "$(dirname "$0")/lib.sh"
init_test

TEST_NAME="raid-sync-completion"
wl=$(ensure_workload "raid-sync")

pvc="e2e-pvc-${wl}"
vol_name=$(get_pv_from_pvc "${pvc}")
[ -z "${vol_name}" ] && die "Cannot determine PV name from PVC"
log "Volume: ${vol_name}"

# ---------- wait for sync ----------
wait_msvol_sync "${vol_name}" "100" 300 \
	|| die "Sync did not reach 100%"

# ---------- validate CR status ----------
phase=$(get_msvol_field "${vol_name}" '{.status.phase}')
active=$(get_msvol_field "${vol_name}" '{.status.activeDevices}')
total=$(get_msvol_field "${vol_name}" '{.status.totalDevices}')
failed=$(get_msvol_field "${vol_name}" '{.status.failedDevices}')
down=$(get_msvol_field "${vol_name}" '{.status.downDevices}')
sync=$(get_msvol_field "${vol_name}" '{.status.syncPercentage}')

ok=true

if [ "${phase}" != "Synced" ]; then
	log "  FAIL: phase=${phase}, expected Synced"
	ok=false
fi

if [ "${active}" != "${EXPECTED_DEVICES}" ]; then
	log "  FAIL: activeDevices=${active}, expected ${EXPECTED_DEVICES}"
	ok=false
fi

if [ "${active}" != "${total}" ]; then
	log "  FAIL: activeDevices (${active}) != totalDevices (${total})"
	ok=false
fi

if [ "${failed:-0}" != "0" ]; then
	log "  FAIL: failedDevices=${failed}, expected 0"
	ok=false
fi

if [ "${down:-0}" != "0" ]; then
	log "  FAIL: downDevices=${down}, expected 0"
	ok=false
fi

if [ "${sync}" != "100" ]; then
	log "  FAIL: syncPercentage=${sync}, expected 100"
	ok=false
fi

if [ "${ok}" = true ]; then
	log "  phase=${phase}, active=${active}/${total}, failed=${failed}, down=${down}, sync=${sync}%"
	pass "${TEST_NAME}"
else
	fail "${TEST_NAME}"
fi
