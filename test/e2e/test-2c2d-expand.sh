#!/bin/bash
# Copyright 2026 Mykola Marzhan
# SPDX-License-Identifier: Apache-2.0

#
# Test: volume expansion (online resize) at replicaCount=2, stripeWidth=2.
#
# WHY THIS TEST EXISTS:
# test-2c1d-expand.sh proves expansion for the RAID1 (stripeWidth=1) layout,
# where a node holds a single member per copy. This test proves expansion for
# the RAID10 n2 layout (replicaCount=2, stripeWidth=2): two copies, each striped
# across two distinct local drives, for 4 real members and no placeholders.
#
# Expansion at stripeWidth>1 is PER-COLUMN: every YY slot (YY=1, YY=2) on every
# node must independently reach the new per-partition size (capacityBytes /
# stripeWidth), via grow-in-place or mdadm --replace; md grows the array only
# once the smallest of the four members has. This test validates, while a
# workload writes continuously:
#
# 1. RAID10 geometry at creation: level=raid10, raid_disks=4, near_copies=2,
#    4/4 active devices, 4 partitions on distinct drives.
# 2. In-place expansion (1Gi -> 2Gi): both columns grow with I/O continuity.
# 3. Blocker volumes: take the free space directly behind each partition.
# 4. Blocked expansion (2Gi -> 3Gi): each partition moves to a new, bigger one
#    of the same column on its own node through mdadm --replace.
# 5. Idempotency (3Gi -> 3Gi): re-patching to same size is a no-op.
# 6. Expansion with disruption (3Gi -> 4Gi + CSI restart).
#
# After every expansion all 4 MD members must have reached the per-partition
# size, each in the mirror column its partition UUID names, and each column on
# a drive of its own.
#
# Where a blocker volume lands is the driver's choice, so scenario 3 measures
# the space behind each partition (block_grow_in_place in lib.sh) and scenario
# 4 asserts the replacement for every partition it could block. A partition
# the drive layout does not let it block is logged as a SKIP with the numbers;
# the resize is still checked, without a claim about that partition's path.
#
# Capacity note: the per-partition size is capacityBytes / stripeWidth, so a
# 4Gi volume uses ~2Gi per member across 4 members. The owner and one remote
# node each contribute two members (one per drive). The capacity preflight
# (ControllerExpandVolume -> CheckCapacity) gates on the per-partition size, so
# this test's free-space gates use capacity/2, not the full capacity.

. "$(dirname "$0")/lib.sh"

# This test deliberately restarts the CSI node pod during scenario 6; opt out
# of the harness restart-detection assertion for node pods only (see
# assert_no_csi_restarts in lib.sh). An unexpected controller restart still
# fails the test.
export E2E_ALLOW_NODE_RESTARTS=true

init_test

# replicaCount=2, stripeWidth=2 needs two nodes that each expose two
# sector-matched drives. Skip when the cluster's drive mix cannot satisfy that
# at the active sector size, rather than failing in placement.
require_sector_capacity 2 2

TEST_NAME="2c2d-expand"
SC_NAME="mesh-tcp-2c2d-expand-e2e"
wl_name="expand2"
pvc="e2e-pvc-${wl_name}"
# One blocker volume takes 1Gi behind both of a node's partitions.
# shellcheck disable=SC2034 # block_grow_in_place reads it
BLOCKER_STRIPE_WIDTH=2
# shellcheck disable=SC2034 # block_grow_in_place reads it
BLOCKER_SIZE="2Gi"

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

# find_md_on_node locates the MD array backing the volume on a node by matching
# the derived MD UUID against each array's sysfs uuid. Picking by name
# (list_md_devices | head -1) is unsafe because stale arrays from prior runs
# accumulate under /sys/block/. Echoes the array name, or empty if not found.
find_md_on_node() {
	local node="$1" volume="$2"
	local expected_md_uuid
	expected_md_uuid=$(derive_md_uuid "${volume}")
	exec_on_csi_pod "${node}" \
		sh -c "for md in /sys/block/m[ds][0-9]*; do
				   name=\$(basename \"\$md\")
				   case \"\$name\" in ms*) sub=ms ;; *) sub=md ;; esac
				   uuid=\$(cat \"\$md/\$sub/uuid\" 2>/dev/null || true)
				   if [ \"\$uuid\" = \"${expected_md_uuid}\" ]; then
					   echo \"\$name\"
					   exit 0
				   fi
			   done" 2>/dev/null || true
}

# verify_md_members_at_target proves per-column expansion: it counts how many of
# the array's members reached min_bytes on disk. stripeWidth=2 with
# replicaCount=2 means 4 members (2 columns x 2 copies), and EACH must
# independently reach the per-partition target after expansion. sysfs `size` is
# always in 512-byte sectors regardless of the device's logical block size.
# Arguments: $1 = label, $2 = node, $3 = md array name, $4 = min bytes/member,
#            $5 = expected member count.
verify_md_members_at_target() {
	local label="$1" node="$2" md_name="$3" min_bytes="$4" expected="$5"
	log "--- Verifying per-column member sizes: ${label} ---"
	ok=true

	local sizes
	sizes=$(exec_on_csi_pod "${node}" \
		sh -c "for s in /sys/block/${md_name}/slaves/*/size; do [ -e \"\$s\" ] && cat \"\$s\"; done" 2>/dev/null) || sizes=""

	local total=0 at_target=0 sectors bytes
	for sectors in ${sizes}; do
		total=$((total + 1))
		bytes=$((sectors * 512))
		if [ "${bytes}" -ge "${min_bytes}" ]; then
			at_target=$((at_target + 1))
		else
			log "  member ${total}: ${bytes} bytes < ${min_bytes} (below target)"
		fi
	done

	check "members found" "${total}" '[ "${total}" -ge "${expected}" ]'
	check "members at >= ${min_bytes} bytes" "${at_target}" \
		'[ "${at_target}" -ge "${expected}" ]'

	if [ "${ok}" = true ]; then
		pass "${TEST_NAME}: ${label}"
	else
		fail "${TEST_NAME}: ${label}"
	fi
}

# verify_expand validates that an expansion completed correctly.
# Arguments: $1 = label, $2 = expected PVC size, $3 = pre-expand UID,
#            $4 = pre-expand restart count, $5 = pre-expand write count
verify_expand() {
	local label="$1" expected_size="$2" pre_uid="$3" pre_restarts="$4" pre_writes="$5"
	local owner md node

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

	# Verify filesystem grew inside pod. RAID10 n2 usable capacity is the full
	# volume capacity (sum of members / 2), so the share holds as for RAID1.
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

	# The PVC reports the new size once md and XFS have grown; the replaced
	# partitions leave the CR after that.
	wait_node_aligned_copies "${vol_name}" 2 300 \
		|| die "${TEST_NAME}: ${label}: volume did not settle on two copies (partitions: $(snapshot_msvol_partitions "${vol_name}" | tr '\n' ';'))"
	owner=$(get_workload_node "${wl_name}")
	md=$(find_md_on_node "${owner}" "${vol_name}")
	[ -n "${md}" ] || die "${TEST_NAME}: ${label}: no MD array with derived uuid on ${owner}"
	verify_md_members_at_target "${label}: all 4 members at the per-partition size" \
		"${owner}" "${md}" "$((expected_bytes / 2))" 4
	for node in $(get_msvol_partition_nodes "${vol_name}" | tr ' ' '\n' | sort -u); do
		assert_msvol_columns_match_uuid "${TEST_NAME}: ${label}" "${vol_name}" "${node}" || true
	done
	assert_one_column_per_drive "${TEST_NAME}: ${label}" "${vol_name}" || true
}

# ==========================================================================
#  Phase 1: Create volume at 1Gi (replicaCount=2, stripeWidth=2)
# ==========================================================================

create_storageclass "${SC_NAME}" 2 2

create_workload "${wl_name}" "${SC_NAME}" "1Gi"
# stripeWidth=2 needs two distinct local drives per copy; allow extra time.
wait_workload_ready "${wl_name}" 360

vol_name=$(get_pv_from_pvc "${pvc}")
[ -z "${vol_name}" ] && die "PVC has no PV"
log "Volume: ${vol_name}"

wait_msvol_phase "${vol_name}" "Synced" 300 \
	|| die "Volume did not reach Synced phase"

# ---------- validate stripeWidth=2 / RAID10 geometry ----------
ok=true

replica_count=$(get_msvol_field "${vol_name}" '{.spec.replicaCount}')
stripe_width=$(get_msvol_field "${vol_name}" '{.spec.stripeWidth}')
check "spec.replicaCount" "${replica_count}" '[ "${replica_count}" = "2" ]'
check "spec.stripeWidth" "${stripe_width}" '[ "${stripe_width}" = "2" ]'

# replicaCount=2, stripeWidth=2: 4 real devices, no placeholders.
active=$(get_msvol_field "${vol_name}" '{.status.activeDevices}')
total=$(get_msvol_field "${vol_name}" '{.status.totalDevices}')
failed=$(get_msvol_field "${vol_name}" '{.status.failedDevices}')
down=$(get_msvol_field "${vol_name}" '{.status.downDevices}')
check "status.activeDevices" "${active}" '[ "${active}" = "4" ]'
check "status.totalDevices" "${total}" '[ "${total}" = "4" ]'
check "status.failedDevices" "${failed:-0}" '[ "${failed:-0}" = "0" ]'
check "status.downDevices" "${down:-0}" '[ "${down:-0}" = "0" ]'

# 4 partitions total (2 columns x 2 copies).
partition_count=$(kubectl get msvol "${vol_name}" \
	-o jsonpath='{range .status.partitions[*]}{.nodeID}{"\n"}{end}' 2>/dev/null \
	| grep -c . || echo 0)
check "partition count" "${partition_count}" '[ "${partition_count}" = "4" ]'

# ---------- inspect on-disk RAID10 geometry on the owner ----------
node=$(get_workload_node "${wl_name}")
[ -z "${node}" ] && die "Cannot determine workload node"

md_name=$(find_md_on_node "${node}" "${vol_name}")
if [ -z "${md_name}" ]; then
	log "  FAIL: no MD array with derived uuid on ${node}"
	ok=false
else
	log "  OK: found MD array ${md_name} (uuid=$(derive_md_uuid "${vol_name}"))"
	md_sub=$(md_sysfs_subdir "${md_name}")
	md_level=$(exec_on_csi_pod "${node}" cat "/sys/block/${md_name}/${md_sub}/level" 2>/dev/null) || md_level=""
	md_raid_disks=$(exec_on_csi_pod "${node}" cat "/sys/block/${md_name}/${md_sub}/raid_disks" 2>/dev/null) || md_raid_disks=""
	md_layout=$(exec_on_csi_pod "${node}" cat "/sys/block/${md_name}/${md_sub}/layout" 2>/dev/null) || md_layout=""

	check "MD level" "${md_level}" '[ "${md_level}" = "raid10" ]'
	# replicaCount=2, stripeWidth=2 -> 4 real members, no missing placeholders.
	check "MD raid_disks" "${md_raid_disks}" '[ "${md_raid_disks}" = "4" ]'
	# Lower 8 bits of layout = near_copies (kernel raid10.c). n2 -> 2.
	check "RAID10 near_copies=2" "${md_layout}" \
		'[ -n "${md_layout}" ] && [ "$((md_layout & 255))" = "2" ]'
fi

if [ "${ok}" = true ]; then
	pass "${TEST_NAME}: volume created at 1Gi with RAID10 geometry"
else
	fail "${TEST_NAME}: volume created at 1Gi with RAID10 geometry"
fi

# Record initial state.
initial_pod=$(get_workload_pod "${wl_name}")
initial_uid=$(kubectl get pod "${initial_pod}" -n "${TEST_NAMESPACE}" -o jsonpath='{.metadata.uid}')
initial_restarts=$(kubectl get pod "${initial_pod}" -n "${TEST_NAMESPACE}" \
	-o jsonpath='{.status.containerStatuses[?(@.name=="writer")].restartCount}')
initial_restarts="${initial_restarts:-0}"
initial_writes=$(get_write_count "${wl_name}")

# Write checksum data that must survive all expansions.
write_checksum_data "${initial_pod}" "pre-expand" 1

# ==========================================================================
#  Phase 2: In-place expansion 1Gi -> 2Gi
# ==========================================================================

log "Expanding 1Gi -> 2Gi (in-place, both columns)"
resize_pvc "${pvc}" "2Gi"

verify_expand "1Gi->2Gi" "2Gi" "${initial_uid}" "${initial_restarts}" "${initial_writes}"

# Refresh state for next phase.
initial_writes=$(get_write_count "${wl_name}")

# ==========================================================================
#  Phase 3: Take the free space behind each partition
# ==========================================================================

# One "<node>=<partition UUID>" word per partition that can no longer grow in
# place. The 1Gi step grows each partition by half of it.
grow_bytes=$(($(parse_human_size "1Gi") / 2))
target_bytes=$(($(parse_human_size "3Gi") / 2))
blocked_partitions=""
for partition in $(snapshot_msvol_partitions "${vol_name}" | tr ' ' '='); do
	if block_grow_in_place "${TEST_NAME}: 2Gi->3Gi through a new partition for ${partition}" \
		"${partition%%=*}" "${vol_name}" "${partition#*=}" "${grow_bytes}" "${target_bytes}"; then
		blocked_partitions="${blocked_partitions} ${partition}"
	fi
done
log "Partitions that cannot grow in place:${blocked_partitions:- none}"

# ==========================================================================
#  Phase 4: Blocked expansion 2Gi -> 3Gi (mdadm replacement path)
# ==========================================================================

# The 2Gi->3Gi ControllerExpandVolume preflight (CheckCapacity) requires the
# owner node to expose stripeWidth (=2) sector-matched drives each with
# >= the per-partition size (3Gi/2 = 1.5Gi) free. A prior test's MeshStorVolume
# can report deleted (CR gone) before the reconciler reclaims its partition and
# refreshes MeshStorNodeDevice free space, so a not-yet-reclaimed leftover can
# still be starving the owner. Gate on the owner actually having per-partition
# headroom; otherwise the preflight fails with OutOfRange -- tried again by the
# external resizer only every 5 minutes and surfaced here as a misleading
# "did not reach 3Gi" timeout. (The node-level gate verifies the owner qualifies;
# at half-size per-partition the 13.4Gi drives leave ample headroom.)
expand_owner=$(get_workload_node "${wl_name}")
per_part_3gi=$(($(parse_human_size "3Gi") / 2))
wait_sector_free_space "${per_part_3gi}" 1 "${expand_owner}" 300 \
	|| die "owner node ${expand_owner} lacks a sectorSize-matched drive with >=${per_part_3gi}B free (prior-test partition not reclaimed?); the 2Gi->3Gi expand preflight would fail"

log "Expanding 2Gi -> 3Gi (per-partition target 1.5Gi)"
resize_pvc "${pvc}" "3Gi"

verify_expand "2Gi->3Gi" "3Gi" "${initial_uid}" "${initial_restarts}" "${initial_writes}"

# A blocked partition had no room to grow, so the resize can only have finished
# with that node holding another partition of the same column and the old one
# deleted.
if [ -n "${blocked_partitions}" ]; then
	log "--- Verifying the blocked partitions were replaced ---"
	ok=true
	for partition in ${blocked_partitions}; do
		partition_node="${partition%%=*}"
		old_uuid="${partition#*=}"
		column=$(partition_uuid_seq "${old_uuid}")
		new_uuid=$(partition_uuid_for_column "${vol_name}" "${partition_node}" "${column}") || new_uuid=""
		check "column ${column} on ${partition_node} moved to a new partition" "${new_uuid}" \
			'[ -n "${new_uuid}" ] && [ "${new_uuid}" != "${old_uuid}" ]'
		if partition_exists_on_node "${partition_node}" "${old_uuid}"; then
			log "  FAIL: old partition ${old_uuid} still on ${partition_node}"
			ok=false
		else
			log "  OK: old partition ${old_uuid} removed from ${partition_node}"
		fi
	done
	if [ "${ok}" = true ]; then
		pass "${TEST_NAME}: 2Gi->3Gi: blocked partitions replaced through new ones"
	else
		fail "${TEST_NAME}: 2Gi->3Gi: blocked partitions replaced through new ones"
	fi
fi

# Clean up the blockers. Their MeshStorVolume CRs must be fully gone before
# proceeding: DeleteVolume + reconciler teardown of a blocker's local partition
# (and the MSND free-space refresh that follows) is asynchronous and can take
# ~2min. Phase 6's 3Gi->4Gi expand needs sector-matched drives on the owner
# node with per-partition free space, and the owner node also hosts blocker
# partitions; racing ahead before that space is reclaimed makes the
# ControllerExpandVolume capacity preflight fail with OutOfRange, which
# surfaces only as a misleading "PVC capacity did not reach 4Gi" timeout.
delete_blockers \
	|| die "a blocker volume did not delete; its partition would strand owner-node free space and block the 3Gi->4Gi expand"

# wait_msvol_deleted only confirms the CR is gone; the partition teardown and the
# owner node's MeshStorNodeDevice free-space refresh lag behind it. Gate Phase 6
# on the owner actually exposing a sectorSize-matched drive with the per-partition
# (4Gi/2 = 2Gi) headroom, so we don't race the reclaim into a refused preflight,
# which the external resizer tries again only every 5 minutes.
expand_owner=$(get_workload_node "${wl_name}")
per_part_4gi=$(($(parse_human_size "4Gi") / 2))
wait_sector_free_space "${per_part_4gi}" 1 "${expand_owner}" 300 \
	|| die "owner node ${expand_owner} did not reclaim >=${per_part_4gi}B free after blocker deletion; the 3Gi->4Gi expand preflight would fail"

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
