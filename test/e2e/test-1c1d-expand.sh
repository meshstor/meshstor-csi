#!/bin/bash
# Copyright 2026 Mykola Marzhan
# SPDX-License-Identifier: Apache-2.0

#
# Test: online resize of a replicaCount=1, stripeWidth=1 volume.
#
# WHY THIS TEST EXISTS:
# A single-copy volume is a RAID1 array with one member and one empty slot,
# and its resize takes paths the replicated expand tests never reach:
#
# 1. Grow in place (1Gi -> 2Gi): the only member's partition is extended,
#    then md and XFS grow on an array that is degraded by design.
# 2. No room behind the partition (2Gi -> 3Gi): NodeExpandVolume carves a
#    full-size copy on the same node and adds it into the empty slot, since
#    there is no second copy to --replace from. md rebuilds it from the old
#    member, and only then does the reconciler fail+remove the old member
#    and delete its partition. Until that rebuild ends the old member is the
#    volume's only copy, so the pod must keep writing through the whole swap.
# 3. The same with the CSI node pod restarted as soon as the new copy has
#    joined the array (3Gi -> 4Gi), at least one reconcile pass before the
#    old member can leave it. The new process must finish the swap from the
#    live array and the CR: its reconciler retires the old member once the
#    new copy is in sync, and the retried NodeExpandVolume leaves the new
#    copy alone and grows md and XFS.
#
# Every scenario runs under continuous writes and must end with the PVC and
# the filesystem at the new size, the pod untouched, no write gap, the
# checksum data intact, and the volume back on exactly one Synced copy on
# its own node: one member in a two-slot array, no leftover partition.
#
# Scenarios 2 and 3 need the space directly behind the volume's partition
# taken. Where a new partition lands is the driver's choice, so the test
# measures that space and adds small single-copy volumes pinned to the same
# node until growing in place is impossible. When the drive layout does not
# let it get there, or leaves no room for the new copy, the scenario is
# skipped with the numbers instead of passing through the in-place path.

. "$(dirname "$0")/lib.sh"

# Scenario 3 restarts the CSI node pod on purpose; opt out of the harness
# restart-detection assertion for node pods only (see assert_no_csi_restarts
# in lib.sh). An unexpected controller restart still fails the test.
export E2E_ALLOW_NODE_RESTARTS=true

init_test

TEST_NAME="1c1d-expand"
SC_NAME="mesh-tcp-1c1d-expand-e2e"
wl_name="1c1d-expand"
pvc="e2e-pvc-${wl_name}"
# How long a resize may take once issued: a resize through a new copy zeroes
# it, rebuilds it and waits out kubelet's retry backoff in between.
EXPAND_TIMEOUT="${EXPAND_TIMEOUT:-900}"

# Blocker volumes take the space behind the volume's partition. Each one may
# land in another free region first, so several can be needed.
BLOCKER_SC_NAME="mesh-tcp-1c1d-expand-blocker-e2e"
BLOCKER_SIZE="${BLOCKER_SIZE:-1Gi}"
MAX_BLOCKERS="${MAX_BLOCKERS:-8}"
blocker_count=0
blocker_vols=""

# A grown filesystem must exceed this share of the new size. Every step here
# adds 1Gi, so the previous size is at most 75% of the new one and an
# ungrown filesystem cannot pass.
FS_MIN_PCT=90

# Free space read from sysfs runs to the raw end of a drive and ignores the
# 1 MiB partition alignment, so it can read up to this much too high.
SLACK_BYTES=$((1024 * 1024))

# ---------- cleanup on exit ----------
cleanup_expand() {
	local i
	for i in $(seq 1 "${blocker_count}"); do
		delete_workload "${wl_name}-blocker-${i}" 2>/dev/null || true
	done
	delete_storageclass "${BLOCKER_SC_NAME}" 2>/dev/null || true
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

# copy_uuid prints the partition UUID of the volume's copy. rc 1 unless the
# volume has exactly one partition and it sits on the owner.
copy_uuid() {
	local rows
	rows=$(snapshot_msvol_partitions "${vol_name}")
	case "${rows}" in
	"${owner} "?*)
		case "${rows}" in
		*"
"*) return 1 ;;
		esac
		echo "${rows#"${owner} "}"
		;;
	*) return 1 ;;
	esac
}

# owner_drives prints the owner's drives that can hold a partition of this
# volume: those of the volume's sector size, or all of them when the volume
# has none set.
owner_drives() {
	local sector
	sector=$(get_msvol_field "${vol_name}" '{.spec.sectorSize}')
	kubectl get msnd -o jsonpath='{range .items[*]}{.spec.node}{" "}{.spec.sectorSize}{" "}{.spec.device}{"\n"}{end}' 2>/dev/null \
		| awk -v node="${owner}" -v want="${sector:-0}" '$1 == node && (want == 0 || $2 == want) { print $3 }'
}

# copy_free_space prints "<behind> <biggest>" in bytes for partition <uuid> on
# the owner. <behind> is the free space directly behind the partition, up to
# the next partition on its drive or the drive's end: growing in place by
# more than that is impossible. <biggest> is the biggest free region on any
# of the owner's drives the volume can use: a new partition up to that size
# still fits. Both are read from sysfs (start and size are in 512-byte units
# whatever the logical block size) and can read SLACK_BYTES too high.
# shellcheck disable=SC2016 # the script expands in the csi-plugin container
copy_free_space() {
	local uuid="$1" drives
	drives=$(owner_drives | paste -sd' ' -)
	# shellcheck disable=SC2086 # one argument per drive
	exec_on_csi_pod "${owner}" sh -c '
		uuid="$1"; shift
		dev=$(readlink -f "/dev/disk/by-partuuid/${uuid}") || exit 1
		sys=$(readlink -f "/sys/class/block/${dev##*/}") || exit 1
		[ -e "${sys}/partition" ] || exit 1
		end=$(($(cat "${sys}/start") + $(cat "${sys}/size")))
		behind=$(cat "${sys%/*}/size")
		for start in "${sys%/*}"/*/start; do
			[ -e "${start}" ] || continue
			s=$(cat "${start}")
			if [ "${s}" -ge "${end}" ] && [ "${s}" -lt "${behind}" ]; then behind="${s}"; fi
		done
		behind=$((behind - end))
		biggest=0
		for drive in "$@"; do
			cursor=2048
			for row in $(for start in "/sys/block/${drive}"/*/start; do
				[ -e "${start}" ] || continue
				echo "$(cat "${start}"):$(cat "${start%/start}/size")"
			done | sort -n -t: -k1,1); do
				s="${row%%:*}"
				if [ "${s}" -gt "${cursor}" ] && [ $((s - cursor)) -gt "${biggest}" ]; then biggest=$((s - cursor)); fi
				if [ $((s + ${row##*:})) -gt "${cursor}" ]; then cursor=$((s + ${row##*:})); fi
			done
			total=$(cat "/sys/block/${drive}/size")
			if [ "${total}" -gt "${cursor}" ] && [ $((total - cursor)) -gt "${biggest}" ]; then biggest=$((total - cursor)); fi
		done
		echo "$((behind * 512)) $((biggest * 512))"
	' _ "${uuid}" ${drives} 2>/dev/null
}

# stage_new_copy_resize arranges for a resize to <size> to go through a new
# copy: it adds blocker volumes on the owner until less free space lies
# behind the volume's partition than the resize adds, then checks that the
# owner still has room for the full-size new copy. rc 1, with the reason
# logged as a SKIP, when this cluster's drive layout does not allow it.
stage_new_copy_resize() {
	local size="$1" target delta blocker_bytes uuid free behind biggest name
	target=$(parse_human_size "${size}")
	delta=$((target - $(msvol_capacity_bytes "${vol_name}")))
	blocker_bytes=$(parse_human_size "${BLOCKER_SIZE}")
	while :; do
		uuid=$(copy_uuid) || die "${TEST_NAME}: volume is not on one copy on ${owner} (partitions: $(snapshot_msvol_partitions "${vol_name}" | tr '\n' ';'))"
		free=$(copy_free_space "${uuid}") || free=""
		behind="${free%% *}"
		biggest="${free##* }"
		[ -n "${free}" ] || die "${TEST_NAME}: cannot read the free space around ${uuid} on ${owner}"
		if [ "${behind}" -lt "${delta}" ]; then
			break
		fi
		if [ "${blocker_count}" -ge "${MAX_BLOCKERS}" ]; then
			log "  SKIP: ${TEST_NAME}: resize to ${size} through a new copy: ${behind} bytes still free behind the partition after ${blocker_count} blocker volume(s), growing in place needs only ${delta}"
			return 1
		fi
		if [ "${biggest}" -lt $((blocker_bytes + SLACK_BYTES)) ]; then
			log "  SKIP: ${TEST_NAME}: resize to ${size} through a new copy: biggest free region on ${owner} is ${biggest} bytes, too small for a ${BLOCKER_SIZE} blocker volume"
			return 1
		fi
		blocker_count=$((blocker_count + 1))
		name="${wl_name}-blocker-${blocker_count}"
		log "Blocker ${blocker_count}: ${behind} bytes free behind ${uuid}, the resize adds ${delta}"
		create_workload "${name}" "${BLOCKER_SC_NAME}" "${BLOCKER_SIZE}" "${owner}"
		wait_workload_ready "${name}"
		blocker_vols="${blocker_vols} $(get_pv_from_pvc "e2e-pvc-${name}")"
	done
	if [ "${biggest}" -lt $((target + SLACK_BYTES)) ]; then
		log "  SKIP: ${TEST_NAME}: resize to ${size} through a new copy: biggest free region on ${owner} is ${biggest} bytes, the new copy needs ${target}"
		return 1
	fi
	log "Staged resize to ${size} through a new copy: ${behind} bytes free behind ${uuid} (it adds ${delta}), ${biggest} bytes free for the new copy"
	return 0
}

# wait_second_member waits until the volume's array holds a second member:
# the new copy, added into the empty slot. It stays there at least until the
# reconciler has seen it in sync and removed the old member on a later pass.
wait_second_member() {
	local timeout="$1" md members deadline
	md=$(find_volume_md_on_node "${owner}" "${vol_name}") || md=""
	[ -n "${md}" ] || return 1
	deadline=$((SECONDS + timeout))
	while [ "${SECONDS}" -lt "${deadline}" ]; do
		members=$(exec_on_csi_pod "${owner}" sh -c "ls /sys/block/${md}/slaves 2>/dev/null | wc -l" 2>/dev/null) || members=0
		if [ "${members:-0}" -ge 2 ]; then
			return 0
		fi
		sleep 1
	done
	return 1
}

# wait_one_copy waits until the volume is back on a single Synced partition
# on its owner. The PVC reports the new size as soon as the old member has
# left the array; its partition and CR entry are removed after that.
wait_one_copy() {
	local timeout="$1" elapsed=0 rows=""
	while [ "${elapsed}" -lt "${timeout}" ]; do
		force_ngv "${vol_name}"
		rows=$(kubectl get msvol "${vol_name}" \
			-o jsonpath='{range .status.partitions[*]}{.nodeID}{" "}{.state}{"\n"}{end}' 2>/dev/null) || rows=""
		if [ "${rows}" = "${owner} Synced" ]; then
			return 0
		fi
		sleep 5
		elapsed=$((elapsed + 5))
	done
	log "  volume not on one Synced copy on ${owner} after ${timeout}s: $(printf '%s' "${rows}" | tr '\n' ';')"
	return 1
}

# verify_resize asserts one scenario's outcome.
# Arguments: $1 = label, $2 = new size, $3 = capture_state before the resize,
#            $4 = partition UUID of the copy before the resize,
#            $5 = how the copy must have got there: "in-place" (same
#                 partition), "new-copy" (another partition of the same
#                 column, the old one gone) or "any".
# shellcheck disable=SC2016 # the script expands in the csi-plugin container; check() conditions are eval'd
verify_resize() {
	local label="$1" size="$2" before="$3" old_uuid="$4" want_path="$5"
	local size_bytes capacity fs_size new_uuid md geometry
	local phase active total failed level raid_disks degraded members member_bytes

	log "--- Verifying resize: ${label} ---"
	ok=true
	size_bytes=$(parse_human_size "${size}")

	wait_pvc_capacity "${pvc}" "${size}" "${EXPAND_TIMEOUT}" \
		|| die "${TEST_NAME}: ${label}: PVC capacity did not reach ${size} (partitions: $(snapshot_msvol_partitions "${vol_name}" | tr '\n' ';'))"
	wait_one_copy 300 \
		|| die "${TEST_NAME}: ${label}: volume did not settle on one Synced copy on ${owner}"

	capacity=$(msvol_capacity_bytes "${vol_name}")
	capacity="${capacity:-0}"
	check "spec.capacity >= ${size_bytes}" "${capacity}" '[ "${capacity}" -ge "${size_bytes}" ]'

	# A PVC that reports the size over an ungrown filesystem is the silent failure.
	fs_size=$(get_pod_fs_size "${wl_name}" "/volume")
	fs_size="${fs_size:-0}"
	check "filesystem size >= ${FS_MIN_PCT}% of ${size}" "${fs_size}" '[ "${fs_size}" -ge "$((size_bytes * FS_MIN_PCT / 100))" ]'

	phase=$(get_msvol_field "${vol_name}" '{.status.phase}')
	active=$(get_msvol_field "${vol_name}" '{.status.activeDevices}')
	total=$(get_msvol_field "${vol_name}" '{.status.totalDevices}')
	failed=$(get_msvol_field "${vol_name}" '{.status.failedDevices}')
	check "status.phase" "${phase}" '[ "${phase}" = "Synced" ]'
	check "status.activeDevices" "${active}" '[ "${active}" = "1" ]'
	check "status.totalDevices" "${total}" '[ "${total}" = "1" ]'
	check "status.failedDevices" "${failed:-0}" '[ "${failed:-0}" = "0" ]'

	# The array is back to its single-copy shape: one member at the new size
	# beside the empty slot the next resize or relocation needs.
	md=$(find_volume_md_on_node "${owner}" "${vol_name}") || md=""
	check "md array on ${owner}" "${md}" '[ -n "${md}" ]'
	geometry=$(exec_on_csi_pod "${owner}" sh -c '
		md="$1"
		case "${md}" in ms*) sub=ms ;; *) sub=md ;; esac
		members=0; bytes=0
		for member in "/sys/block/${md}/slaves"/*; do
			[ -e "${member}" ] || continue
			members=$((members + 1))
			bytes=$(($(cat "${member}/size") * 512))
		done
		echo "$(cat "/sys/block/${md}/${sub}/level") $(cat "/sys/block/${md}/${sub}/raid_disks") $(cat "/sys/block/${md}/${sub}/degraded") ${members} ${bytes}"
	' _ "${md}" 2>/dev/null) || geometry=""
	read -r level raid_disks degraded members member_bytes <<EOF || true
${geometry}
EOF
	check "md level" "${level:-}" '[ "${level:-}" = "raid1" ]'
	check "md raid_disks (1 member + 1 empty slot)" "${raid_disks:-}" '[ "${raid_disks:-}" = "2" ]'
	check "md degraded (empty slot kept)" "${degraded:-}" '[ "${degraded:-}" = "1" ]'
	check "md members" "${members:-}" '[ "${members:-}" = "1" ]'
	check "md member size >= ${size_bytes}" "${member_bytes:-0}" '[ "${member_bytes:-0}" -ge "${size_bytes}" ]'

	new_uuid=$(copy_uuid) || new_uuid=""
	case "${want_path}" in
	in-place)
		check "partition kept (grown in place)" "${new_uuid}" '[ "${new_uuid}" = "${old_uuid}" ]'
		;;
	new-copy)
		check "partition replaced by a new copy" "${new_uuid}" '[ -n "${new_uuid}" ] && [ "${new_uuid}" != "${old_uuid}" ]'
		check "new copy in the old one's column" "${new_uuid}" \
			'[ -n "${new_uuid}" ] && [ "$(partition_uuid_seq "${new_uuid}")" = "$(partition_uuid_seq "${old_uuid}")" ]'
		if partition_exists_on_node "${owner}" "${old_uuid}"; then
			log "  FAIL: old partition ${old_uuid} still on ${owner}"
			ok=false
		else
			log "  OK: old partition ${old_uuid} removed from ${owner}"
		fi
		;;
	*)
		log "  partition ${old_uuid} -> ${new_uuid} (path not asserted)"
		;;
	esac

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

	# Same pod, no container restart, no write error and no write gap: the
	# only copy served I/O for the whole resize.
	assert_no_interruption "${TEST_NAME}: ${label}: writes uninterrupted" \
		"${before}" "$(capture_state "${wl_name}")" "${vol_name}" || true
}

# ==========================================================================
#  Setup: single-copy volume at 1Gi
# ==========================================================================

snapshot_resources "before-${TEST_NAME}"
partitions_before=$(get_total_partition_count)

create_storageclass "${SC_NAME}" 1 1
create_storageclass "${BLOCKER_SC_NAME}" 1 1

create_workload "${wl_name}" "${SC_NAME}" "1Gi"
wait_workload_ready "${wl_name}"

vol_name=$(get_pv_from_pvc "${pvc}")
[ -z "${vol_name}" ] && die "PVC has no PV"
log "Volume: ${vol_name}"

wait_msvol_phase "${vol_name}" "Synced" 300 \
	|| die "Volume did not reach Synced phase"

owner=$(get_workload_node "${wl_name}")
[ -z "${owner}" ] && die "Cannot determine workload node"
wait_one_copy 120 || die "${TEST_NAME}: volume is not on one Synced copy on ${owner}"
log "Owner: ${owner}, copy: $(copy_uuid)"

write_checksum_data "$(get_workload_pod "${wl_name}")" "pre-expand" 1

pass "${TEST_NAME}: volume created at 1Gi"

# ==========================================================================
#  Scenario 1: grow in place (1Gi -> 2Gi)
# ==========================================================================

log "--- Scenario 1: grow in place (1Gi -> 2Gi) ---"
uuid_before=$(copy_uuid) || die "${TEST_NAME}: volume is not on one copy on ${owner}"
free=$(copy_free_space "${uuid_before}") || free=""
[ -n "${free}" ] || die "${TEST_NAME}: cannot read the free space around ${uuid_before} on ${owner}"
grow_bytes=$(parse_human_size "1Gi")
want_path="in-place"
if [ "${free%% *}" -lt $((grow_bytes + SLACK_BYTES)) ]; then
	# The resize is still checked; it just cannot be pinned to the in-place path.
	log "  SKIP: ${TEST_NAME}: in-place path: ${free%% *} bytes free behind ${uuid_before}, growing in place needs ${grow_bytes}"
	want_path="any"
fi
state_before=$(capture_state "${wl_name}")
resize_pvc "${pvc}" "2Gi"
verify_resize "in place" "2Gi" "${state_before}" "${uuid_before}" "${want_path}"

# ==========================================================================
#  Scenario 2: resize through a new copy (2Gi -> 3Gi)
# ==========================================================================

log "--- Scenario 2: resize through a new copy (2Gi -> 3Gi) ---"
staged=true
stage_new_copy_resize "3Gi" || staged=false
if [ "${staged}" = true ]; then
	uuid_before=$(copy_uuid) || die "${TEST_NAME}: volume is not on one copy on ${owner}"
	state_before=$(capture_state "${wl_name}")
	resize_pvc "${pvc}" "3Gi"
	verify_resize "new copy" "3Gi" "${state_before}" "${uuid_before}" "new-copy"
fi

# ==========================================================================
#  Scenario 3: CSI node restart during the swap to a new copy (3Gi -> 4Gi)
# ==========================================================================

log "--- Scenario 3: CSI node restart during the swap to a new copy (3Gi -> 4Gi) ---"
if [ "${staged}" = true ]; then
	stage_new_copy_resize "4Gi" || staged=false
fi
if [ "${staged}" = true ]; then
	uuid_before=$(copy_uuid) || die "${TEST_NAME}: volume is not on one copy on ${owner}"
	state_before=$(capture_state "${wl_name}")
	resize_pvc "${pvc}" "4Gi"
	wait_second_member "${EXPAND_TIMEOUT}" \
		|| die "${TEST_NAME}: new copy never joined the array on ${owner} (partitions: $(snapshot_msvol_partitions "${vol_name}" | tr '\n' ';'))"
	log "New copy joined the array; restarting the CSI node pod on ${owner}"
	restart_csi_node_on "${owner}"
	wait_csi_ready
	verify_resize "new copy + CSI node restart" "4Gi" "${state_before}" "${uuid_before}" "new-copy"
fi

log "All expand scenarios completed (${blocker_count} blocker volume(s) used)"

# ==========================================================================
#  Cleanup and leak check
# ==========================================================================

assert_no_orphan_partitions "${TEST_NAME}" || true

cleanup_expand
for volume in ${vol_name} ${blocker_vols}; do
	wait_msvol_deleted "${volume}" 300 \
		|| fail "${TEST_NAME}: volume ${volume} was not deleted"
done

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
