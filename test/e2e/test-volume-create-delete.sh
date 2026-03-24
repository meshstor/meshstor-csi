#!/bin/bash
# Copyright 2026 Mykola Marzhan
# SPDX-License-Identifier: Apache-2.0

#
# Test: basic volume create and delete lifecycle.
#
# WHY THIS TEST EXISTS:
# The most fundamental operation of any CSI driver is creating and deleting
# volumes. Without verifying this end-to-end — from PVC creation through CR
# materialization to complete cleanup — we have no confidence that the basic
# contract between Kubernetes and our driver works. This test catches:
# - Provisioner failures (PVC stays Pending forever)
# - CR creation bugs (missing fields, wrong values)
# - Phase transition failures (volume stuck in New/Requested)
# - Deletion bugs (orphaned PVs, leaked CRs, dangling partitions)
#
# A failure here blocks all other tests since every feature depends on
# volumes being correctly created and destroyed.

. "$(dirname "$0")/lib.sh"
init_test

TEST_NAME="volume-create-delete"
pvc="e2e-pvc-lifecycle"

# ---------- cleanup on exit (standalone mode) ----------
cleanup_lifecycle() {
	delete_workload "lifecycle" 2>/dev/null || true
	delete_pvc "${pvc}" 2>/dev/null || true
}
if [ -z "${E2E_ENV_READY:-}" ]; then
	# shellcheck disable=SC2154
	trap '_e=$?; stop_log_collection "$_e"; cleanup_lifecycle; cleanup_all; exit "$_e"' EXIT
fi

# ---------- create ----------
log "Creating PVC ${pvc}"
create_pvc "${pvc}"
wait_pvc_bound "${pvc}"

pv_name=$(get_pv_from_pvc "${pvc}")
[ -z "${pv_name}" ] && die "PVC is Bound but has no PV name"
log "PV: ${pv_name}"

vol_name="${pv_name}"
log "MeshStorVolume: ${vol_name}"

# Verify the CR exists.
kubectl get msvol "${vol_name}" >/dev/null 2>&1 \
	|| die "MeshStorVolume CR ${vol_name} does not exist"

# Verify CR spec matches what we requested.
capacity=$(get_msvol_field "${vol_name}" '{.spec.capacityBytes}')
copies=$(get_msvol_field "${vol_name}" '{.spec.numberOfCopies}')
drives=$(get_msvol_field "${vol_name}" '{.spec.drivesPerCopy}')

[ -z "${capacity}" ] || [ "${capacity}" = "0" ] && die "capacityBytes is missing or zero"
[ "${copies}" = "${NUMBER_OF_COPIES}" ] || die "numberOfCopies=${copies}, expected ${NUMBER_OF_COPIES}"
[ "${drives}" = "${DRIVES_PER_COPY}" ] || die "drivesPerCopy=${drives}, expected ${DRIVES_PER_COPY}"
log "CR spec OK: capacity=${capacity}, copies=${copies}, drives=${drives}"

# Deploy a workload so the volume gets staged (RAID assembled, XFS formatted).
create_workload "lifecycle"
wait_workload_ready "lifecycle"

# Verify CR reaches Synced phase.
wait_msvol_phase "${vol_name}" "Synced" 300 \
	|| die "Volume did not reach Synced phase"

active=$(get_msvol_field "${vol_name}" '{.status.activeDevices}')
[ "${active}" = "${EXPECTED_DEVICES}" ] \
	|| die "activeDevices=${active}, expected ${EXPECTED_DEVICES}"
log "Volume is Synced with ${active} active devices"

pass "${TEST_NAME}: volume created and synced"

# ---------- delete ----------
log "Deleting workload and PVC"
delete_workload "lifecycle"
delete_pvc "${pvc}"

wait_pv_deleted "${pv_name}" 120 \
	|| die "PV ${pv_name} not deleted"

wait_msvol_deleted "${vol_name}" 120 \
	|| die "MeshStorVolume CR ${vol_name} not deleted"

# Verify no orphaned partitions remain by checking the CR is truly gone.
if kubectl get msvol "${vol_name}" >/dev/null 2>&1; then
	die "MeshStorVolume CR ${vol_name} still exists after deletion"
fi

pass "${TEST_NAME}: volume deleted cleanly"
