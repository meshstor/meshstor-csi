#!/bin/bash
# Copyright 2026 Mykola Marzhan
# SPDX-License-Identifier: Apache-2.0

#
# Test: volume expansion (online resize) with continuous I/O verification.
#
# WHY THIS TEST EXISTS:
# Volume expansion involves a complex multi-phase flow: ControllerExpandVolume
# updates the CR capacity, NodeExpandVolume grows local partitions (in-place or
# via mdadm --replace), the reconciler handles remote partition expansion, then
# MD RAID and XFS are grown. All of this must happen while the workload
# continues writing without interruption. This test validates:
#
# 1. In-place expansion (1Gi -> 2Gi): partition growth with I/O continuity
# 2. Blocker volumes: take the free space directly behind each copy
# 3. Blocked expansion (2Gi -> 3Gi): each copy moves to a new, full-size
#    partition on its own node through mdadm --replace
# 4. Idempotency (3Gi -> 3Gi): re-patching to same size is a no-op
# 5. Expansion with disruption (3Gi -> 4Gi + CSI restart)
#
# Where a blocker volume lands is the driver's choice, so scenario 2 measures
# the space behind each copy (block_grow_in_place in lib.sh) and scenario 3
# asserts the replacement for every copy it could block. A copy the drive
# layout does not let it block is logged as a SKIP with the numbers; the
# resize is still checked, without a claim about that copy's path.

. "$(dirname "$0")/lib.sh"

# This test deliberately restarts the CSI node pod during scenario 5; opt out
# of the harness restart-detection assertion for node pods only (see
# assert_no_csi_restarts in lib.sh). An unexpected controller restart still
# fails the test.
export E2E_ALLOW_NODE_RESTARTS=true

init_test

TEST_NAME="2c1d-expand"
SC_NAME="mesh-tcp-expand-e2e"
wl_name="expand"
pvc="e2e-pvc-${wl_name}"

# A grown filesystem must exceed this share of the new size. Every step here
# adds 1Gi, so the previous size is at most 75% of the new one and an
# ungrown filesystem cannot pass.
FS_MIN_PCT=90

# ---------- cleanup on exit ----------
cleanup_expand() {
	delete_blockers 2>/dev/null || true
	delete_workload "${wl_name}" 2>/dev/null || true
	delete_pvc "${pvc}" 2>/dev/null || true
	delete_storageclass "${SC_NAME}" 2>/dev/null || true
}
_TEST_CLEANUP_FN=cleanup_expand

ok=true
check() {
	local desc="$1" value="$2" condition="$3"
	if eval "${condition}"; then
		log "  OK: ${desc} = ${value}"
	else
		log "  FAIL: ${desc} = '${value}' (condition: ${condition})"
		ok=false
	fi
}

# verify_expand validates that an expansion completed correctly.
# Arguments: $1 = label, $2 = expected PVC size, $3 = pre-expand UID,
#            $4 = pre-expand restart count, $5 = pre-expand write count
verify_expand() {
	local label="$1" expected_size="$2" pre_uid="$3" pre_restarts="$4" pre_writes="$5"

	log "--- Verifying expand: ${label} ---"
	ok=true

	# Wait for PVC capacity to update.
	wait_pvc_capacity "${pvc}" "${expected_size}" 600 \
		|| die "PVC capacity did not reach ${expected_size}"

	# Verify CR capacity updated.
	local expected_bytes
	expected_bytes=$(parse_human_size "${expected_size}")
	local capacity
	capacity=$(msvol_capacity_bytes "${vol_name}")
	capacity=${capacity:-0} # absent field -> 0 so this check fails locally (verify_expand aggregates)
	check "spec.capacity >= ${expected_bytes}" "${capacity}" \
		'[ "${capacity}" -ge "${expected_bytes}" ]'

	# Verify filesystem grew inside pod.
	local fs_size
	fs_size=$(get_pod_fs_size "${wl_name}" "/volume")
	check "filesystem size >= ${FS_MIN_PCT}% of ${expected_size}" "${fs_size}" \
		'[ "${fs_size}" -ge "$((expected_bytes * FS_MIN_PCT / 100))" ]'

	# Verify pod was not restarted.
	local pod post_uid post_restarts post_writes
	pod=$(get_workload_pod "${wl_name}")
	post_uid=$(kubectl get pod "${pod}" -n "${TEST_NAMESPACE}" -o jsonpath='{.metadata.uid}')
	post_restarts=$(kubectl get pod "${pod}" -n "${TEST_NAMESPACE}" \
		-o jsonpath='{.status.containerStatuses[?(@.name=="writer")].restartCount}')
	post_restarts="${post_restarts:-0}"
	post_writes=$(get_write_count "${wl_name}")

	check "pod UID unchanged" "${post_uid}" '[ "${post_uid}" = "${pre_uid}" ]'
	check "restarts unchanged" "${post_restarts}" '[ "${post_restarts}" = "${pre_restarts}" ]'
	check "writes progressed" "${post_writes}" '[ "${post_writes}" -gt "${pre_writes}" ]'

	# Verify checksum data survived expansion.
	verify_checksum_data "${pod}" "pre-expand" \
		|| {
			log "  FAIL: checksum data corrupted after expansion"
			ok=false
		}

	if [ "${ok}" = true ]; then
		pass "${TEST_NAME}: ${label}"
	else
		fail "${TEST_NAME}: ${label}"
	fi
}

# ==========================================================================
#  Phase 1: Create volume at 1Gi
# ==========================================================================

create_storageclass "${SC_NAME}" "${REPLICA_COUNT}" "${STRIPE_WIDTH}"

create_workload "${wl_name}" "${SC_NAME}" "1Gi"
wait_workload_ready "${wl_name}"

vol_name=$(get_pv_from_pvc "${pvc}")
[ -z "${vol_name}" ] && die "PVC has no PV"
log "Volume: ${vol_name}"

wait_msvol_phase "${vol_name}" "Synced" 300 \
	|| die "Volume did not reach Synced phase"

# Record initial state.
initial_pod=$(get_workload_pod "${wl_name}")
initial_uid=$(kubectl get pod "${initial_pod}" -n "${TEST_NAMESPACE}" -o jsonpath='{.metadata.uid}')
initial_restarts=$(kubectl get pod "${initial_pod}" -n "${TEST_NAMESPACE}" \
	-o jsonpath='{.status.containerStatuses[?(@.name=="writer")].restartCount}')
initial_restarts="${initial_restarts:-0}"
initial_writes=$(get_write_count "${wl_name}")

# Write checksum data that must survive all expansions.
write_checksum_data "${initial_pod}" "pre-expand" 1

pass "${TEST_NAME}: volume created at 1Gi"

# ==========================================================================
#  Phase 2: In-place expansion 1Gi -> 2Gi
# ==========================================================================

log "Expanding 1Gi -> 2Gi (in-place)"
resize_pvc "${pvc}" "2Gi"

verify_expand "1Gi->2Gi" "2Gi" "${initial_uid}" "${initial_restarts}" "${initial_writes}"

# Refresh state for next phase.
initial_writes=$(get_write_count "${wl_name}")

# ==========================================================================
#  Phase 3: Take the free space behind each copy
# ==========================================================================

# One "<node>=<partition UUID>" word per copy that can no longer grow in place.
grow_bytes=$(parse_human_size "1Gi")
target_bytes=$(parse_human_size "3Gi")
blocked_copies=""
for copy in $(snapshot_msvol_partitions "${vol_name}" | tr ' ' '='); do
	if block_grow_in_place "${TEST_NAME}: 2Gi->3Gi through a new partition on ${copy%%=*}" \
		"${copy%%=*}" "${vol_name}" "${copy#*=}" "${grow_bytes}" "${target_bytes}"; then
		blocked_copies="${blocked_copies} ${copy}"
	fi
done
log "Copies that cannot grow in place:${blocked_copies:- none}"

# ==========================================================================
#  Phase 4: Blocked expansion 2Gi -> 3Gi (mdadm replacement path)
# ==========================================================================

# The 2Gi->3Gi ControllerExpandVolume preflight requires the owner node to expose
# a sectorSize-matched drive with >=3Gi free. With only two ~13.4Gi sectorSize=512
# drives per node, that headroom is fragile: a prior test's MeshStorVolume reports
# deleted (CR gone) before the reconciler reclaims its partition and refreshes
# MeshStorNodeDevice free space, so a not-yet-reclaimed leftover can still be
# starving the owner here. Gate on the owner actually having the room the preflight
# checks for, or that preflight fails with OutOfRange -- tried again by the external
# resizer only every 5 minutes and surfaced here as a misleading "did not reach 3Gi"
# timeout.
expand_owner=$(get_workload_node "${wl_name}")
wait_sector_free_space "${target_bytes}" 1 "${expand_owner}" 300 \
	|| die "owner node ${expand_owner} lacks a sectorSize-matched drive with >=3Gi free (prior-test partition not reclaimed?); the 2Gi->3Gi expand preflight would fail"

log "Expanding 2Gi -> 3Gi (replacement path expected)"
resize_pvc "${pvc}" "3Gi"

verify_expand "2Gi->3Gi" "3Gi" "${initial_uid}" "${initial_restarts}" "${initial_writes}"

# A blocked copy had no room to grow, so the resize can only have finished
# with that node holding another partition of the same column and the old one
# deleted. The PVC reports the new size once md and XFS have grown; the
# replaced partitions leave the CR after that.
if [ -n "${blocked_copies}" ]; then
	log "--- Verifying the blocked copies were replaced ---"
	ok=true
	wait_node_aligned_copies "${vol_name}" 2 300 \
		|| {
			log "  FAIL: volume did not settle on two copies (partitions: $(snapshot_msvol_partitions "${vol_name}" | tr '\n' ';'))"
			ok=false
		}
	for copy in ${blocked_copies}; do
		copy_node="${copy%%=*}"
		old_uuid="${copy#*=}"
		new_uuid=$(partition_uuid_for_column "${vol_name}" "${copy_node}" "$(partition_uuid_seq "${old_uuid}")") || new_uuid=""
		check "copy on ${copy_node} replaced by a new partition" "${new_uuid}" \
			'[ -n "${new_uuid}" ] && [ "${new_uuid}" != "${old_uuid}" ]'
		if partition_exists_on_node "${copy_node}" "${old_uuid}"; then
			log "  FAIL: old partition ${old_uuid} still on ${copy_node}"
			ok=false
		else
			log "  OK: old partition ${old_uuid} removed from ${copy_node}"
		fi
	done
	if [ "${ok}" = true ]; then
		pass "${TEST_NAME}: 2Gi->3Gi: blocked copies replaced through new partitions"
	else
		fail "${TEST_NAME}: 2Gi->3Gi: blocked copies replaced through new partitions"
	fi
fi

# Clean up the blockers and wait for their MeshStorVolume CRs to be fully
# gone before proceeding: DeleteVolume + reconciler teardown of a blocker's
# partition (and the MSND free-space refresh that follows) is asynchronous
# and can take ~2min. Phase 6's 3Gi->4Gi expand needs a sector-matched drive
# on the owner node with enough free space, and the owner node also hosts
# blocker partitions; racing ahead before that space is reclaimed makes the
# ControllerExpandVolume capacity preflight fail with OutOfRange
# ("0 drives with <size> free space"), which surfaces only as a misleading
# "PVC capacity did not reach 4Gi" timeout.
delete_blockers \
	|| die "a blocker volume did not delete; its partition would strand owner-node free space and block the 3Gi->4Gi expand"

# wait_msvol_deleted only confirms the CR is gone; the partition teardown and the
# owner node's MeshStorNodeDevice free-space refresh lag behind it. Gate Phase 6
# on the owner actually exposing a sectorSize-matched drive with >=4Gi free, so
# we don't race the reclaim into a refused preflight, which the external resizer
# tries again only every 5 minutes.
expand_owner=$(get_workload_node "${wl_name}")
wait_sector_free_space "$(parse_human_size "4Gi")" 1 "${expand_owner}" 300 \
	|| die "owner node ${expand_owner} did not reclaim >=4Gi free after blocker deletion; the 3Gi->4Gi expand preflight would fail"

# Refresh state.
initial_writes=$(get_write_count "${wl_name}")

# ==========================================================================
#  Phase 5: Idempotency (3Gi -> 3Gi)
# ==========================================================================

log "Re-patching to 3Gi (idempotency test)"
resize_pvc "${pvc}" "3Gi"

sleep 10

pod=$(get_workload_pod "${wl_name}")
post_writes=$(get_write_count "${wl_name}")
if [ "${post_writes}" -gt "${initial_writes}" ]; then
	pass "${TEST_NAME}: idempotent re-expand (writes continued)"
else
	fail "${TEST_NAME}: writes stalled during idempotent re-expand"
fi

# Refresh state.
initial_writes=$(get_write_count "${wl_name}")

# ==========================================================================
#  Phase 6: Expansion with disruption (3Gi -> 4Gi + CSI restart)
# ==========================================================================

log "Expanding 3Gi -> 4Gi with CSI node restart"
resize_pvc "${pvc}" "4Gi"

# Restart CSI node immediately after resize.
node=$(get_workload_node "${wl_name}")
restart_csi_node_on "${node}"
wait_csi_ready

verify_expand "3Gi->4Gi+restart" "4Gi" "${initial_uid}" "${initial_restarts}" "${initial_writes}"

log "All expand phases completed"

# ---------- cleanup ----------
cleanup_expand
