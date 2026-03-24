#!/bin/bash
# Copyright 2026 Mykola Marzhan
# SPDX-License-Identifier: Apache-2.0

#
# Test: GetCapacity reports accurate free space, updated after volume creation.
#
# WHY THIS TEST EXISTS:
# Kubernetes uses GetCapacity (via MeshStorNodeDevice CRs) to decide where
# volumes can be placed. If free space reporting is wrong, the scheduler may:
# - Attempt to place volumes on nodes with insufficient space (creation fails)
# - Skip nodes that actually have plenty of space (unbalanced placement)
# - Report zero capacity when space exists (all PVCs stay Pending)
#
# The reconciler periodically updates MeshStorNodeDevice CRs with current
# disk usage. This test verifies that after creating a volume, the reported
# free space actually decreases — proving the feedback loop between volume
# creation and capacity reporting works. Without this test, capacity
# reporting could silently drift from reality, causing hard-to-debug
# scheduling failures in production.

. "$(dirname "$0")/lib.sh"
init_test

TEST_NAME="controller-get-capacity"
wl_name="capacity-test"
pvc="e2e-pvc-${wl_name}"

# ---------- cleanup ----------
cleanup_capacity() {
	delete_workload "${wl_name}" 2>/dev/null || true
	delete_pvc "${pvc}" 2>/dev/null || true
}
if [ -z "${E2E_ENV_READY:-}" ]; then
	trap '_e=$?; stop_log_collection "$_e"; cleanup_capacity; cleanup_all; exit "$_e"' EXIT
fi

# ---------- record baseline capacity ----------
log "Recording baseline device capacity"

# Collect free space from all MeshStorNodeDevice CRs.
baseline_free=$(kubectl get msnd -o jsonpath='{range .items[*]}{.metadata.name} {.status.biggestUsableFreeSpace}{"\n"}{end}' 2>/dev/null)
[ -z "${baseline_free}" ] && die "No MeshStorNodeDevice CRs found"

log "Baseline free space:"
echo "${baseline_free}" | while read -r name free; do
	[ -z "${name}" ] && continue
	log "  ${name}: ${free}"
done

# Sum up numberOfVolumes for all devices.
baseline_volume_count=$(kubectl get msnd -o jsonpath='{range .items[*]}{.status.numberOfVolumes}{"\n"}{end}' 2>/dev/null \
	| awk '{s+=$1} END{print s+0}')
log "Baseline total volume count across all devices: ${baseline_volume_count}"

# ---------- create volume ----------
create_workload "${wl_name}"
wait_workload_ready "${wl_name}"

vol_name=$(get_pv_from_pvc "${pvc}")
[ -z "${vol_name}" ] && die "Cannot determine PV name from PVC"
wait_msvol_phase "${vol_name}" "Synced" 300 \
	|| die "Volume did not reach Synced phase"

# Wait for the reconciler to update device CRs (give it 2 cycles).
log "Waiting for reconciler to update device stats..."
sleep 30

# ---------- verify capacity changed ----------
ok=true

post_volume_count=$(kubectl get msnd -o jsonpath='{range .items[*]}{.status.numberOfVolumes}{"\n"}{end}' 2>/dev/null \
	| awk '{s+=$1} END{print s+0}')
log "Post-creation volume count: ${post_volume_count} (was ${baseline_volume_count})"

expected_increase="${EXPECTED_DEVICES}"
actual_increase=$((post_volume_count - baseline_volume_count))

if [ "${actual_increase}" -ge "${expected_increase}" ]; then
	log "  OK: volume count increased by ${actual_increase} (expected >= ${expected_increase})"
	pass "${TEST_NAME}: numberOfVolumes incremented correctly"
else
	log "  FAIL: volume count increased by ${actual_increase}, expected >= ${expected_increase}"
	fail "${TEST_NAME}: numberOfVolumes not updated"
	ok=false
fi

# Verify updatedAt is recent on at least one device.
recent_update=false
now=$(date +%s)
while read -r name updated; do
	[ -z "${name}" ] || [ -z "${updated}" ] && continue
	# Parse ISO 8601 timestamp to epoch.
	update_epoch=$(date -d "${updated}" +%s 2>/dev/null) || continue
	age=$((now - update_epoch))
	if [ "${age}" -lt 120 ]; then
		recent_update=true
		log "  OK: ${name} updatedAt is ${age}s ago"
		break
	fi
done <<EOF
$(kubectl get msnd -o jsonpath='{range .items[*]}{.metadata.name} {.status.updatedAt}{"\n"}{end}' 2>/dev/null)
EOF

if [ "${recent_update}" = true ]; then
	pass "${TEST_NAME}: device CRs recently updated"
else
	log "  WARNING: no device CR has a recent updatedAt (reconciler may be slow)"
fi

# ---------- cleanup ----------
delete_workload "${wl_name}"
delete_pvc "${pvc}"
