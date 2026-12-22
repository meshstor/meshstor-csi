#!/bin/bash
# Copyright 2026 Mykola Marzhan
# SPDX-License-Identifier: Apache-2.0

#
# Test: online resize of a replicaCount=1, stripeWidth=2 volume.
#
# WHY THIS TEST EXISTS:
# A single-copy striped volume is a RAID10 array of two columns with one
# member and one empty slot each. A column that cannot grow in place gets a
# bigger partition added into its empty slot, and two free slots make that add
# a choice: md puts a member added without a slot into the lowest free one of
# the whole array. When column 1 has grown in place and column 2 has not, that
# is column 1's slot, and the new partition is rebuilt from the wrong half of
# the data. No other test has a free slot in more than one column during a
# resize.
#
# Scenarios, all under continuous writes:
# 1. Both columns grow in place (1Gi -> 2Gi).
# 2. Column 2 moves to a new partition, column 1 grows in place (2Gi -> 3Gi):
#    the case above.
# 3. Both columns move to new partitions, with the CSI node pod restarted once
#    the first of them has joined the array (+1Gi). The new process must finish
#    both columns from the live array and the CR.
#
# Every scenario must end with the PVC and the filesystem at the new size, the
# pod untouched, no write gap, the checksum data intact, and one Synced
# partition per column on the owner: two members in a four-slot array, each in
# the column its partition UUID names and on a drive of its own.
#
# Scenarios 2 and 3 need the space directly behind a partition taken, which
# block_grow_in_place (lib.sh) arranges with blocker volumes on the same node.
# A node fills its first drive before it uses the next, so for scenario 2 a
# ballast volume, placed before the volume under test, leaves the first drive
# room for column 1 to grow and too little for the blocker, which then lands
# behind column 2. When the drive layout does not let a scenario get there, it
# is skipped with the numbers instead of passing through another path.

. "$(dirname "$0")/lib.sh"

# Scenario 3 restarts the CSI node pod on purpose; opt out of the harness
# restart-detection assertion for node pods only (see assert_no_csi_restarts
# in lib.sh). An unexpected controller restart still fails the test.
export E2E_ALLOW_NODE_RESTARTS=true

init_test
require_sector_capacity 2 1

TEST_NAME="1c2d-expand"
SC_NAME="mesh-tcp-1c2d-expand-e2e"
wl_name="1c2d-expand"
pvc="e2e-pvc-${wl_name}"
BALLAST_SC_NAME="mesh-tcp-ballast-e2e"
STRIPED_BLOCKER_SC_NAME="mesh-tcp-striped-blocker-e2e"
# How long a resize may take once issued: one through new partitions zeroes and
# rebuilds each column's in turn and waits out kubelet's retry backoff in
# between.
EXPAND_TIMEOUT="${EXPAND_TIMEOUT:-900}"
# What the ballast leaves free on the drive it lands on: column 1's partition
# (up to 2Gi), one 1Gi blocker and a new 2Gi partition fit in it.
BALLAST_LEAVES="6Gi"
# The ballast is zeroed like any partition. Above this size that could take
# longer than the rest of the test, so scenario 2 is skipped instead.
BALLAST_MAX="64Gi"

# A grown filesystem must exceed this share of the new size. Every step here
# adds 1Gi, so the previous size is at most 75% of the new one and an
# ungrown filesystem cannot pass.
FS_MIN_PCT=90

# ---------- cleanup on exit ----------
cleanup_expand() {
	delete_blockers 2>/dev/null || true
	delete_storageclass "${BLOCKER_SC_NAME}" 2>/dev/null || true
	delete_workload "${wl_name}" 2>/dev/null || true
	delete_workload "ballast" 2>/dev/null || true
	delete_storageclass "${BALLAST_SC_NAME}" 2>/dev/null || true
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

# column_uuid prints the UUID of the volume's partition for column <yy>.
column_uuid() {
	partition_uuid_for_column "${vol_name}" "${owner}" "$1" \
		|| die "${TEST_NAME}: no partition for column $1 on ${owner} (partitions: $(snapshot_msvol_partitions "${vol_name}" | tr '\n' ';'))"
}

# stage_new_partition arranges for a resize to <size> to move column <yy> to a
# new partition: no room to grow its partition in place, and room on the owner
# for a full-size one. rc 1, with the reason logged as a SKIP, when this
# cluster's drive layout does not allow it.
stage_new_partition() {
	local size="$1" yy="$2" target
	target=$(parse_human_size "${size}")
	block_grow_in_place "${TEST_NAME}: resize to ${size} through a new partition for column ${yy}" \
		"${owner}" "${vol_name}" "$(column_uuid "${yy}")" \
		"$(((target - $(msvol_capacity_bytes "${vol_name}")) / 2))" "$((target / 2))"
}

# member_count prints how many members the volume's array has on the owner.
member_count() {
	local md
	md=$(find_volume_md_on_node "${owner}" "${vol_name}") || md=""
	[ -n "${md}" ] || {
		echo 0
		return
	}
	exec_on_csi_pod "${owner}" sh -c "ls /sys/block/${md}/slaves 2>/dev/null | wc -l" 2>/dev/null || echo 0
}

# wait_third_member waits until the array holds a third member: the first new
# partition, added into its column's empty slot. It stays there at least until
# the reconciler has seen it in sync and removed the old member on a later pass.
wait_third_member() {
	local timeout="$1" deadline
	deadline=$((SECONDS + timeout))
	while [ "${SECONDS}" -lt "${deadline}" ]; do
		if [ "$(member_count)" -ge 3 ]; then
			return 0
		fi
		sleep 1
	done
	return 1
}

# verify_path checks how column <yy> got to the new size: "in-place" (same
# partition), "new" (another partition of the column, the old one gone) or
# "any".
verify_path() {
	local yy="$1" old_uuid="$2" want_path="$3" new_uuid
	new_uuid=$(column_uuid "${yy}")
	case "${want_path}" in
	in-place)
		check "column ${yy} partition kept (grown in place)" "${new_uuid}" '[ "${new_uuid}" = "${old_uuid}" ]'
		;;
	new)
		check "column ${yy} moved to a new partition" "${new_uuid}" '[ "${new_uuid}" != "${old_uuid}" ]'
		if partition_exists_on_node "${owner}" "${old_uuid}"; then
			log "  FAIL: old partition ${old_uuid} still on ${owner}"
			ok=false
		else
			log "  OK: old partition ${old_uuid} removed from ${owner}"
		fi
		;;
	*)
		log "  column ${yy}: partition ${old_uuid} -> ${new_uuid} (path not asserted)"
		;;
	esac
}

# verify_resize asserts one scenario's outcome.
# Arguments: $1 = label, $2 = new size, $3 = capture_state before the resize,
#            $4, $5 = partition UUIDs of columns 1 and 2 before the resize,
#            $6, $7 = the paths columns 1 and 2 must have taken (verify_path).
# shellcheck disable=SC2016 # the script expands in the csi-plugin container; check() conditions are eval'd
verify_resize() {
	local label="$1" size="$2" before="$3" old_uuid1="$4" old_uuid2="$5" want_path1="$6" want_path2="$7"
	local size_bytes capacity fs_size md geometry
	local active total failed level raid_disks degraded members smallest

	log "--- Verifying resize: ${label} ---"
	ok=true
	size_bytes=$(parse_human_size "${size}")

	wait_pvc_capacity "${pvc}" "${size}" "${EXPAND_TIMEOUT}" \
		|| die "${TEST_NAME}: ${label}: PVC capacity did not reach ${size} (partitions: $(snapshot_msvol_partitions "${vol_name}" | tr '\n' ';'))"
	# The PVC reports the new size as soon as the old members have left the
	# array; their partitions and CR entries are removed after that.
	wait_node_aligned_copies "${vol_name}" 1 300 \
		|| die "${TEST_NAME}: ${label}: volume did not settle on one partition per column (partitions: $(snapshot_msvol_partitions "${vol_name}" | tr '\n' ';'))"

	capacity=$(msvol_capacity_bytes "${vol_name}")
	capacity="${capacity:-0}"
	check "spec.capacity >= ${size_bytes}" "${capacity}" '[ "${capacity}" -ge "${size_bytes}" ]'

	# A PVC that reports the size over an ungrown filesystem is the silent failure.
	fs_size=$(get_pod_fs_size "${wl_name}" "/volume")
	fs_size="${fs_size:-0}"
	check "filesystem size >= ${FS_MIN_PCT}% of ${size}" "${fs_size}" '[ "${fs_size}" -ge "$((size_bytes * FS_MIN_PCT / 100))" ]'

	active=$(get_msvol_field "${vol_name}" '{.status.activeDevices}')
	total=$(get_msvol_field "${vol_name}" '{.status.totalDevices}')
	failed=$(get_msvol_field "${vol_name}" '{.status.failedDevices}')
	check "status.activeDevices" "${active}" '[ "${active}" = "2" ]'
	check "status.totalDevices" "${total}" '[ "${total}" = "2" ]'
	check "status.failedDevices" "${failed:-0}" '[ "${failed:-0}" = "0" ]'

	# The array is back to its single-copy shape: one member at the new size per
	# column, beside the empty slot the next resize or relocation needs.
	md=$(find_volume_md_on_node "${owner}" "${vol_name}") || md=""
	check "md array on ${owner}" "${md}" '[ -n "${md}" ]'
	geometry=$(exec_on_csi_pod "${owner}" sh -c '
		md="$1"
		case "${md}" in ms*) sub=ms ;; *) sub=md ;; esac
		members=0; smallest=0
		for member in "/sys/block/${md}/slaves"/*; do
			[ -e "${member}" ] || continue
			members=$((members + 1))
			bytes=$(($(cat "${member}/size") * 512))
			if [ "${smallest}" -eq 0 ] || [ "${bytes}" -lt "${smallest}" ]; then smallest="${bytes}"; fi
		done
		echo "$(cat "/sys/block/${md}/${sub}/level") $(cat "/sys/block/${md}/${sub}/raid_disks") $(cat "/sys/block/${md}/${sub}/degraded") ${members} ${smallest}"
	' _ "${md}" 2>/dev/null) || geometry=""
	read -r level raid_disks degraded members smallest <<GEOMETRY || true
${geometry}
GEOMETRY
	check "md level" "${level:-}" '[ "${level:-}" = "raid10" ]'
	check "md raid_disks (2 members + 2 empty slots)" "${raid_disks:-}" '[ "${raid_disks:-}" = "4" ]'
	check "md degraded (empty slots kept)" "${degraded:-}" '[ "${degraded:-}" = "2" ]'
	check "md members" "${members:-}" '[ "${members:-}" = "2" ]'
	check "smallest md member >= $((size_bytes / 2))" "${smallest:-0}" '[ "${smallest:-0}" -ge "$((size_bytes / 2))" ]'

	verify_path 1 "${old_uuid1}" "${want_path1}"
	verify_path 2 "${old_uuid2}" "${want_path2}"

	verify_checksum_data "$(get_workload_pod "${wl_name}")" "pre-expand" \
		|| {
			log "  FAIL: checksum data corrupted by the resize"
			ok=false
		}

	if [ "${ok}" = true ]; then
		pass "${TEST_NAME}: ${label}: resized to ${size}"
	else
		fail "${TEST_NAME}: ${label}: resized to ${size}"
	fi
	assert_msvol_columns_match_uuid "${TEST_NAME}: ${label}" "${vol_name}" "${owner}" || true
	assert_one_column_per_drive "${TEST_NAME}: ${label}" "${vol_name}" || true

	# Same pod, no container restart, no write error and no write gap: the
	# only copy served I/O for the whole resize.
	assert_no_interruption "${TEST_NAME}: ${label}: writes uninterrupted" \
		"${before}" "$(capture_state "${wl_name}")" "${vol_name}" || true
}

# in_place_or_any prints "in-place" when column <yy>'s partition has <bytes>
# free right behind it, else "any" with the numbers logged as a SKIP.
in_place_or_any() {
	local yy="$1" bytes="$2" uuid free
	uuid=$(column_uuid "${yy}")
	free=$(partition_free_space "${owner}" "${vol_name}" "${uuid}") || free=""
	[ -n "${free}" ] || die "${TEST_NAME}: cannot read the free space around ${uuid} on ${owner}"
	if [ "${free%% *}" -ge $((bytes + FREE_SPACE_SLACK_BYTES)) ]; then
		echo "in-place"
	else
		# The resize is still checked; it just cannot be pinned to the in-place path.
		log "  SKIP: ${TEST_NAME}: in-place path of column ${yy}: ${free%% *} bytes free behind ${uuid}, growing in place needs ${bytes}"
		echo "any"
	fi
}

# ==========================================================================
#  Setup: single-copy striped volume at 1Gi
# ==========================================================================

snapshot_resources "before-${TEST_NAME}"
partitions_before=$(get_total_partition_count)

# pick_node prints "<node> <bytes>": the node with two or more drives of the
# run's sector size whose fullest such drive has the most room, and the biggest
# free region of that drive.
pick_node() {
	kubectl get msnd -o jsonpath='{range .items[*]}{.spec.node}{" "}{.spec.sectorSize}{" "}{.status.biggestUsableFreeSpace}{"\n"}{end}' 2>/dev/null \
		| while read -r node sector free; do
			[ "${sector}" = "${SECTOR_SIZE:-${DRIVER_DEFAULT_SECTOR_SIZE}}" ] && echo "${node} $(parse_human_size "${free}")"
		done \
		| awk '{ count[$1]++; if (count[$1] == 1 || $2 < free[$1]) free[$1] = $2 }
			END { for (node in count) if (count[node] >= 2) print node, free[node] }' \
		| sort -k2,2nr | head -1
}

picked=$(pick_node)
node="${picked%% *}"
[ -n "${node}" ] || die "${TEST_NAME}: no node with two drives of the run's sector size"
ballast_bytes=$((${picked##* } - $(parse_human_size "${BALLAST_LEAVES}")))
ballast_bytes=$((ballast_bytes / 1048576 * 1048576))
ballast_placed=false
if [ "${ballast_bytes}" -le 0 ] || [ "${ballast_bytes}" -gt "$(parse_human_size "${BALLAST_MAX}")" ]; then
	log "  SKIP: ${TEST_NAME}: one column in place, one moved: a drive with ${picked##* } bytes free needs a ballast volume of ${ballast_bytes} bytes, between 1 and ${BALLAST_MAX} is allowed"
else
	log "Ballast of ${ballast_bytes} bytes on ${node}, which leaves ${BALLAST_LEAVES} on its drive"
	create_storageclass "${BALLAST_SC_NAME}" 1 1
	create_workload "ballast" "${BALLAST_SC_NAME}" "${ballast_bytes}" "${node}"
	wait_workload_ready "ballast" 900
	ballast_placed=true
fi

create_storageclass "${SC_NAME}" 1 2

create_workload "${wl_name}" "${SC_NAME}" "1Gi" "${node}"
# stripeWidth=2 needs two distinct local drives; allow extra time.
wait_workload_ready "${wl_name}" 360

vol_name=$(get_pv_from_pvc "${pvc}")
[ -z "${vol_name}" ] && die "PVC has no PV"
log "Volume: ${vol_name}"

owner=$(get_workload_node "${wl_name}")
[ -z "${owner}" ] && die "Cannot determine workload node"
wait_node_aligned_copies "${vol_name}" 1 300 \
	|| die "${TEST_NAME}: volume did not reach one Synced partition per column on ${owner}"
log "Owner: ${owner}, partitions: $(snapshot_msvol_partitions "${vol_name}" | tr '\n' ';')"

write_checksum_data "$(get_workload_pod "${wl_name}")" "pre-expand" 1

pass "${TEST_NAME}: volume created at 1Gi"

# Each 1Gi step grows a partition by half of it.
grow_bytes=$(($(parse_human_size "1Gi") / 2))

# ==========================================================================
#  Scenario 1: both columns grow in place (1Gi -> 2Gi)
# ==========================================================================

log "--- Scenario 1: both columns grow in place (1Gi -> 2Gi) ---"
uuid1=$(column_uuid 1)
uuid2=$(column_uuid 2)
path1=$(in_place_or_any 1 "${grow_bytes}")
path2=$(in_place_or_any 2 "${grow_bytes}")
state_before=$(capture_state "${wl_name}")
resize_pvc "${pvc}" "2Gi"
verify_resize "in place" "2Gi" "${state_before}" "${uuid1}" "${uuid2}" "${path1}" "${path2}"

# ==========================================================================
#  Scenario 2: column 2 moves, column 1 grows in place (2Gi -> 3Gi)
# ==========================================================================

log "--- Scenario 2: column 2 moves to a new partition, column 1 grows in place (2Gi -> 3Gi) ---"
if [ "${ballast_placed}" = true ]; then
	# As big as what the ballast left, so it does not fit beside column 1.
	# shellcheck disable=SC2034 # block_grow_in_place reads it
	BLOCKER_SIZE="${BALLAST_LEAVES}"
	# shellcheck disable=SC2034 # block_grow_in_place reads it
	MAX_BLOCKERS=1
	if stage_new_partition "3Gi" 2; then
		path1=$(in_place_or_any 1 "${grow_bytes}")
		if [ "${path1}" = "in-place" ]; then
			uuid1=$(column_uuid 1)
			uuid2=$(column_uuid 2)
			state_before=$(capture_state "${wl_name}")
			resize_pvc "${pvc}" "3Gi"
			verify_resize "one column moved" "3Gi" "${state_before}" "${uuid1}" "${uuid2}" "in-place" "new"
		else
			log "  SKIP: ${TEST_NAME}: one column in place, one moved: both columns are blocked"
		fi
	fi
fi

# ==========================================================================
#  Scenario 3: both columns move, CSI node restart in between (+1Gi)
# ==========================================================================

# The volume is at 3Gi, or still at 2Gi when scenario 2 was skipped.
size="$(($(msvol_capacity_bytes "${vol_name}") / 1073741824 + 1))Gi"
log "--- Scenario 3: both columns move to new partitions, CSI node restart (to ${size}) ---"
# One blocker takes 1Gi behind each column.
delete_storageclass "${BLOCKER_SC_NAME}"
BLOCKER_SC_NAME="${STRIPED_BLOCKER_SC_NAME}"
# shellcheck disable=SC2034 # block_grow_in_place reads it
BLOCKER_STRIPE_WIDTH=2
# shellcheck disable=SC2034 # block_grow_in_place reads it
BLOCKER_SIZE="2Gi"
# shellcheck disable=SC2034 # block_grow_in_place reads it
MAX_BLOCKERS=4
# Column 1 again at the end: the blockers for column 2 may have taken its room.
if stage_new_partition "${size}" 1 && stage_new_partition "${size}" 2 && stage_new_partition "${size}" 1; then
	uuid1=$(column_uuid 1)
	uuid2=$(column_uuid 2)
	state_before=$(capture_state "${wl_name}")
	resize_pvc "${pvc}" "${size}"
	wait_third_member "${EXPAND_TIMEOUT}" \
		|| die "${TEST_NAME}: no new partition joined the array on ${owner} (partitions: $(snapshot_msvol_partitions "${vol_name}" | tr '\n' ';'))"
	log "The first new partition joined the array; restarting the CSI node pod on ${owner}"
	restart_csi_node_on "${owner}"
	wait_csi_ready
	verify_resize "both columns moved + CSI node restart" "${size}" "${state_before}" "${uuid1}" "${uuid2}" "new" "new"
fi

log "All expand scenarios completed"

# ==========================================================================
#  Cleanup and leak check
# ==========================================================================

assert_no_orphan_partitions "${TEST_NAME}" || true

delete_blockers || fail "${TEST_NAME}: a blocker volume was not deleted"
ballast_vol=$(get_pv_from_pvc "e2e-pvc-ballast" 2>/dev/null) || ballast_vol=""
cleanup_expand
[ -z "${ballast_vol}" ] || wait_msvol_deleted "${ballast_vol}" 300 \
	|| fail "${TEST_NAME}: ballast volume ${ballast_vol} was not deleted"
wait_msvol_deleted "${vol_name}" 300 \
	|| fail "${TEST_NAME}: volume ${vol_name} was not deleted"

# A volume's CR goes before the per-drive partition counts are refreshed.
elapsed=0
while [ "$(get_total_partition_count)" -gt "${partitions_before}" ] && [ "${elapsed}" -lt 60 ]; do
	sleep 5
	elapsed=$((elapsed + 5))
done

snapshot_resources "after-${TEST_NAME}"
if assert_no_resource_leaks "before-${TEST_NAME}" "after-${TEST_NAME}"; then
	pass "${TEST_NAME}: no resource leaks"
else
	fail "${TEST_NAME}: resource leaks detected"
fi
