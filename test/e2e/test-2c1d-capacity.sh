#!/bin/bash
# Copyright 2026 Mykola Marzhan
# SPDX-License-Identifier: Apache-2.0

#
# Test: MeshStorNodeDevice CRs report accurate free space, updated after
# volume creation.
#
# WHY THIS TEST EXISTS:
# CreateVolume's capacity check and remote-copy placement read free space
# from MeshStorNodeDevice CRs. If free space reporting is wrong, the driver
# may:
# - Admit volumes that no node has room for (NodeStage fails)
# - Skip nodes that actually have plenty of space (unbalanced placement)
# - Refuse volumes when space exists (all PVCs stay Pending)
#
# The reconciler periodically updates MeshStorNodeDevice CRs with current
# disk usage. This test verifies that after creating a volume, the reported
# free space actually decreases - proving the feedback loop between volume
# creation and capacity reporting works. Without this test, capacity
# reporting could silently drift from reality, causing hard-to-debug
# placement failures in production.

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
_TEST_CLEANUP_FN=cleanup_capacity

# ---------- record baseline ----------
log "Recording baseline device capacity"

baseline_free=$(get_msnd_free_space)
[ -z "${baseline_free}" ] && die "No MeshStorNodeDevice CRs found"

log "Baseline free space:"
echo "${baseline_free}" | while read -r name free; do
	[ -z "${name}" ] && continue
	log "  ${name}: ${free}"
done

baseline_partition_count=$(get_total_partition_count)
log "Baseline partition count: ${baseline_partition_count}"

# ---------- create volume ----------
create_workload "${wl_name}"
wait_workload_ready "${wl_name}"

vol_name=$(get_pv_from_pvc "${pvc}")
[ -z "${vol_name}" ] && die "Cannot determine PV name from PVC"
wait_msvol_phase "${vol_name}" "Synced" 300 \
	|| die "Volume did not reach Synced phase"

# ---------- wait for reconciler ----------
# A REPLICA_COUNT x STRIPE_WIDTH volume places one partition on each
# participating drive. get_total_partition_count sums localPartitions +
# remotePartitions cluster-wide, so the expected delta is EXPECTED_DEVICES.
expected_increase="${EXPECTED_DEVICES}"
expected_total=$((baseline_partition_count + expected_increase))
capacity_timeout=120
log "Waiting up to ${capacity_timeout}s for partition count to reach ${expected_total}..."

elapsed=0
while [ "${elapsed}" -lt "${capacity_timeout}" ]; do
	post_partition_count=$(get_total_partition_count)
	[ "${post_partition_count}" -ge "${expected_total}" ] && break
	sleep 5
	elapsed=$((elapsed + 5))
done

# ---------- verify partition count ----------
post_partition_count=$(get_total_partition_count)
actual_increase=$((post_partition_count - baseline_partition_count))
log "Partition count: ${post_partition_count} (was ${baseline_partition_count}, increase=${actual_increase})"

if [ "${actual_increase}" -eq "${expected_increase}" ]; then
	pass "${TEST_NAME}: partition count incremented correctly"
else
	fail "${TEST_NAME}: partition count increased by ${actual_increase}, expected exactly ${expected_increase}"
fi

# ---------- verify free space decreased by volume size ----------
if [ "${actual_increase}" -eq "${expected_increase}" ]; then
	log "Checking biggestUsableFreeSpace decreased by ~${PVC_SIZE}"

	post_free=$(get_msnd_free_space)
	vol_size_bytes=$(parse_human_size "${PVC_SIZE}")
	min_expected=$((vol_size_bytes * 80 / 100))
	max_expected=$((vol_size_bytes * 120 / 100))

	free_check_ok=true
	nodes_decreased=0
	while read -r name base_free_str; do
		[ -z "${name}" ] && continue
		post_free_str=$(echo "${post_free}" | awk -v n="${name}" '$1==n {print $2}')
		[ -z "${post_free_str}" ] && continue

		base_bytes=$(parse_human_size "${base_free_str}") || continue
		post_bytes=$(parse_human_size "${post_free_str}") || continue
		[ "${post_bytes}" -ge "${base_bytes}" ] && continue

		decrease=$((base_bytes - post_bytes))
		if [ "${decrease}" -ge "${min_expected}" ] && [ "${decrease}" -le "${max_expected}" ]; then
			log "  OK: ${name} decreased by $((decrease / 1073741824))Gi (~${PVC_SIZE})"
			nodes_decreased=$((nodes_decreased + 1))
		else
			log "  FAIL: ${name} decreased by ${decrease}B, expected ~${vol_size_bytes}B (${PVC_SIZE})"
			free_check_ok=false
		fi
	done <<BASELINE
${baseline_free}
BASELINE

	# A 2c1d volume must show a decrease on exactly EXPECTED_DEVICES drives
	# (one local on the owner node, one remote on the replica node). Fewer
	# means a reconciler stalled and the test would otherwise pass vacuously.
	if [ "${nodes_decreased}" -ne "${expected_increase}" ]; then
		log "  FAIL: ${nodes_decreased} node(s) decreased, expected exactly ${expected_increase}"
		free_check_ok=false
	fi

	if [ "${free_check_ok}" = true ]; then
		pass "${TEST_NAME}: biggestUsableFreeSpace decreased on exactly ${expected_increase} node(s)"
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
	reclaimed_partition_count=$(get_total_partition_count)
	[ "${reclaimed_partition_count}" -le "${baseline_partition_count}" ] && break
	sleep 5
	elapsed=$((elapsed + 5))
done

reclaimed_partition_count=$(get_total_partition_count)
log "Post-deletion partition count: ${reclaimed_partition_count} (baseline was ${baseline_partition_count})"

if [ "${reclaimed_partition_count}" -le "${baseline_partition_count}" ]; then
	pass "${TEST_NAME}: capacity reclaimed after deletion"
else
	delta=$((reclaimed_partition_count - baseline_partition_count))
	fail "${TEST_NAME}: ${delta} partition(s) still counted after deletion"
fi
