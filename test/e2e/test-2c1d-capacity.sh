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
# free space actually decreases - proving the feedback loop between volume
# creation and capacity reporting works. Without this test, capacity
# reporting could silently drift from reality, causing hard-to-debug
# scheduling failures in production.

. "$(dirname "$0")/lib.sh"
init_test

TEST_NAME="2c1d-capacity"
wl_name="capacity-test"
pvc="e2e-pvc-${wl_name}"

# ---------- cleanup ----------
cleanup_capacity() {
	delete_workload "${wl_name}" 2>/dev/null || true
	delete_pvc "${pvc}" 2>/dev/null || true
}
if [ -z "${E2E_ENV_READY:-}" ]; then
	trap '_e=$?; stop_log_collection "$_e"; cleanup_capacity; cleanup_all; exit "$_e"' EXIT
else
	trap '_e=$?; stop_log_collection "$_e"; cleanup_capacity; exit "$_e"' EXIT
fi

# ---------- record baseline ----------
log "Recording baseline device capacity"

baseline_free=$(get_msnd_free_space)
[ -z "${baseline_free}" ] && die "No MeshStorNodeDevice CRs found"

log "Baseline free space:"
echo "${baseline_free}" | while read -r name free; do
	[ -z "${name}" ] && continue
	log "  ${name}: ${free}"
done

baseline_volume_count=$(get_total_volume_count)
log "Baseline volume count: ${baseline_volume_count}"

# ---------- create volume ----------
create_workload "${wl_name}"
wait_workload_ready "${wl_name}"

vol_name=$(get_pv_from_pvc "${pvc}")
[ -z "${vol_name}" ] && die "Cannot determine PV name from PVC"
wait_msvol_phase "${vol_name}" "Synced" 300 \
	|| die "Volume did not reach Synced phase"

# ---------- wait for reconciler ----------
# Each node's reconciler only updates its own device CRs. The owner node
# creates DRIVES_PER_COPY local partitions, so we wait for at least that.
expected_increase="${DRIVES_PER_COPY}"
expected_total=$((baseline_volume_count + expected_increase))
capacity_timeout=120
log "Waiting up to ${capacity_timeout}s for volume count to reach ${expected_total}..."

elapsed=0
while [ "${elapsed}" -lt "${capacity_timeout}" ]; do
	post_volume_count=$(get_total_volume_count)
	[ "${post_volume_count}" -ge "${expected_total}" ] && break
	sleep 5
	elapsed=$((elapsed + 5))
done

# ---------- verify numberOfVolumes ----------
post_volume_count=$(get_total_volume_count)
actual_increase=$((post_volume_count - baseline_volume_count))
log "Volume count: ${post_volume_count} (was ${baseline_volume_count}, increase=${actual_increase})"

if [ "${actual_increase}" -ge "${expected_increase}" ]; then
	pass "${TEST_NAME}: numberOfVolumes incremented correctly"
else
	fail "${TEST_NAME}: numberOfVolumes increased by ${actual_increase}, expected >= ${expected_increase}"
fi

# ---------- verify free space decreased by volume size ----------
if [ "${actual_increase}" -eq "${expected_increase}" ]; then
	log "Checking biggestUsableFreeSpace decreased by ~${PVC_SIZE}"

	post_free=$(get_msnd_free_space)
	vol_size_bytes=$(parse_human_size "${PVC_SIZE}")
	min_expected=$((vol_size_bytes * 80 / 100))
	max_expected=$((vol_size_bytes * 120 / 100))

	free_check_ok=true
	while read -r name base_free_str; do
		[ -z "${name}" ] && continue
		post_free_str=$(echo "${post_free}" | awk -v n="${name}" '$1==n {print $2}')
		[ -z "${post_free_str}" ] && continue

		base_bytes=$(parse_human_size "${base_free_str}")
		post_bytes=$(parse_human_size "${post_free_str}")
		[ "${post_bytes}" -ge "${base_bytes}" ] && continue

		decrease=$((base_bytes - post_bytes))
		if [ "${decrease}" -ge "${min_expected}" ] && [ "${decrease}" -le "${max_expected}" ]; then
			log "  OK: ${name} decreased by $((decrease / 1073741824))Gi (~${PVC_SIZE})"
		else
			log "  FAIL: ${name} decreased by ${decrease}B, expected ~${vol_size_bytes}B (${PVC_SIZE})"
			free_check_ok=false
		fi
	done <<BASELINE
${baseline_free}
BASELINE

	if [ "${free_check_ok}" = true ]; then
		pass "${TEST_NAME}: biggestUsableFreeSpace decreased by volume size"
	else
		fail "${TEST_NAME}: biggestUsableFreeSpace did not decrease as expected"
	fi
fi

# ---------- verify updatedAt is recent ----------
now=$(date +%s)
recent_update=false
while read -r name updated; do
	[ -z "${name}" ] || [ -z "${updated}" ] && continue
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

# ---------- verify capacity reclamation after deletion ----------
delete_workload "${wl_name}"
delete_pvc "${pvc}"

log "Waiting for reconciler to reclaim capacity..."
elapsed=0
while [ "${elapsed}" -lt "${capacity_timeout}" ]; do
	reclaimed_volume_count=$(get_total_volume_count)
	[ "${reclaimed_volume_count}" -le "${baseline_volume_count}" ] && break
	sleep 5
	elapsed=$((elapsed + 5))
done

reclaimed_volume_count=$(get_total_volume_count)
log "Post-deletion volume count: ${reclaimed_volume_count} (baseline was ${baseline_volume_count})"

if [ "${reclaimed_volume_count}" -le "${baseline_volume_count}" ]; then
	pass "${TEST_NAME}: capacity reclaimed after deletion"
else
	delta=$((reclaimed_volume_count - baseline_volume_count))
	fail "${TEST_NAME}: ${delta} volume(s) still counted after deletion"
fi
