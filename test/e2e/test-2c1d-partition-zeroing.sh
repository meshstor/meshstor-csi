#!/bin/bash
# Copyright 2026 Mykola Marzhan
# SPDX-License-Identifier: Apache-2.0

#
# Test: every new partition reads as zero before a volume uses it.
#
# WHY THIS TEST EXISTS:
# Arrays are created with --assume-clean, so nothing rewrites a member
# before the filesystem goes on top. A partition that is not zeroed first
# keeps whatever its drive held at that range, and two failures follow:
# the mirror copies of a fresh volume differ wherever the drives held
# different stale data (a read of a never-written block returns either
# copy), and a new volume's raw members still carry the data of the volume
# deleted before it on the same drive. The driver zeroes a free range
# before it writes the range's GPT entry, and it selects only drives that
# zero by unmap, so the zeroing fits in the call that creates the
# partition. This test pins that from the outside, in two phases:
#
# 1. Mirrors match: an MD check on a fresh volume reports mismatch_cnt = 0.
#    The phase also checks that the driver did the zeroing, so the match is
#    not the luck of blank drives: the node logs report a zeroed range per
#    member, and every selected drive reports the Unmap zeroing method.
# 2. No residue: a marker volume A wrote is absent from the raw members of
#    volume B, created on A's node after A is deleted. A's own members are
#    scanned first as the positive control, and B must reuse part of A's
#    LBA range, or the probe proves nothing and the phase fails.
#
# The test runs on any drive the driver selects, at the run's sector size
# (SECTOR_SIZE, as every other test). The StorageClass pins bitmap=internal,
# because a check under the lockless bitmap skips never-written regions,
# exactly where stale data would differ.
#
# DATA SAFETY: raw devices are only ever read (dd if=...); the marker is
# written through the workload's filesystem, never to a device.

. "$(dirname "$0")/lib.sh"
init_test

TEST_NAME="2c1d-partition-zeroing"
SC_NAME="mesh-tcp-2c1d-zeroing-e2e"
MARKER_BYTES=$((256 * 1024 * 1024))
wl_a="zero-a"
wl_b="zero-b"
pvc_a="e2e-pvc-${wl_a}"
pvc_b="e2e-pvc-${wl_b}"

require_sector_capacity "${STRIPE_WIDTH}" "${REPLICA_COUNT}"

# ---------- cleanup on exit ----------
cleanup_zeroing() {
	local wl
	for wl in "${wl_a}" "${wl_b}"; do
		delete_workload "${wl}" 2>/dev/null || true
		delete_pvc "e2e-pvc-${wl}" 2>/dev/null || true
	done
	delete_storageclass "${SC_NAME}" 2>/dev/null || true
}
_TEST_CLEANUP_FN=cleanup_zeroing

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

# ---------- helpers ----------

# partition_extent <node> <partition_uuid> prints "<disk> <start> <size>" for
# the local GPT partition, start and size in 512-byte sectors as sysfs reports
# them. Prints nothing (rc 1) when the partition is not on <node>.
# shellcheck disable=SC2016 # the script expands in the csi-plugin container
partition_extent() {
	local node="$1" uuid="$2" out
	out=$(exec_on_csi_pod "${node}" sh -c '
		dev=$(readlink -f "/dev/disk/by-partuuid/$1" 2>/dev/null)
		[ -b "${dev}" ] || exit 1
		part=${dev##*/}
		disk=$(readlink -f "/sys/class/block/${part}/..")
		echo "${disk##*/} $(cat "/sys/class/block/${part}/start") $(cat "/sys/class/block/${part}/size")"
	' _ "${uuid}" 2>/dev/null) || true
	out=$(printf '%s\n' "${out}" | awk 'NF == 3 && $2 ~ /^[0-9]+$/ && $3 ~ /^[0-9]+$/')
	[ -n "${out}" ] || return 1
	echo "${out}"
}

# count_marker_on_member <node> <partition_uuid> <marker> prints how many
# marker records the raw local partition holds. The scan is READ-ONLY.
# iflag=direct reads the media, not page-cache pages a probe may have cached
# before the zeroing, and keeps gigabytes out of the node's cache. tr folds
# NUL runs into newlines, so a zeroed range never becomes one multi-GiB line
# in grep's buffer. Prints nothing (rc 1) when the device is missing or dd
# fails part way, so a short read never passes as zero.
# shellcheck disable=SC2016 # the script expands in the csi-plugin container
count_marker_on_member() {
	local node="$1" uuid="$2" marker="$3" out count dd_rc
	out=$(exec_on_csi_pod "${node}" sh -c '
		dev=$(readlink -f "/dev/disk/by-partuuid/$1" 2>/dev/null)
		[ -b "${dev}" ] || exit 3
		exec 3>&1
		rc=$( { { dd if="${dev}" bs=1M iflag=direct 2>/dev/null; echo "$?" >&4; } | tr -s "\000" "\n" | grep -a -c -F -e "$2" >&3; } 4>&1 )
		echo "dd=${rc}"
	' _ "${uuid}" "${marker}" 2>/dev/null) || true
	count=$(printf '%s\n' "${out}" | sed -n '1p')
	dd_rc=$(printf '%s\n' "${out}" | sed -n 's/^dd=//p')
	case "${count}" in
	'' | *[!0-9]*) return 1 ;;
	esac
	[ "${dd_rc}" = "0" ] || return 1
	echo "${count}"
}

# wait_partitions_gone <rows> <timeout> polls until no "<node> <uuid>" row of
# <rows> still has its GPT partition on its node. Returns 1 on timeout.
wait_partitions_gone() {
	local rows="$1" timeout="$2" elapsed=0 node uuid left
	while :; do
		left=""
		while read -r node uuid; do
			if [ -z "${node}" ] || [ -z "${uuid}" ]; then
				continue
			fi
			if partition_exists_on_node "${node}" "${uuid}"; then
				left="${left} ${uuid}@${node}"
			fi
		done <<<"${rows}"
		if [ -z "${left}" ]; then
			return 0
		fi
		if [ "${elapsed}" -ge "${timeout}" ]; then
			log "  partitions still present after ${timeout}s:${left}"
			return 1
		fi
		sleep 3
		elapsed=$((elapsed + 3))
	done
}

# wait_md_idle <node> <md_dir> <timeout> polls <md_dir>/sync_action until it
# reads idle, and prints every other action it read on the way. Returns 1 on
# timeout.
wait_md_idle() {
	local node="$1" md_dir="$2" timeout="$3" elapsed=0 action seen=""
	while :; do
		action=$(exec_on_csi_pod "${node}" cat "${md_dir}/sync_action" 2>/dev/null) || action=""
		if [ "${action}" = "idle" ]; then
			echo "${seen}"
			return 0
		fi
		case " ${seen} " in
		*" ${action:-unreadable} "*) ;;
		*) seen="${seen:+${seen} }${action:-unreadable}" ;;
		esac
		if [ "${elapsed}" -ge "${timeout}" ]; then
			echo "${seen}"
			return 1
		fi
		sleep 2
		elapsed=$((elapsed + 2))
	done
}

# wait_msnd_refresh <timeout> waits until every MeshStorNodeDevice has
# republished its status twice (status.updatedAt moved twice), so its
# counters come from a node scan that began after the caller's last change.
# Returns 1 on timeout.
wait_msnd_refresh() {
	local timeout="$1" elapsed=0 rounds=0 before now stale
	local stamps='{range .items[*]}{.metadata.name}{" "}{.status.updatedAt}{"\n"}{end}'
	before=$(kubectl get msnd -o jsonpath="${stamps}" 2>/dev/null) || before=""
	while [ "${rounds}" -lt 2 ]; do
		if [ "${elapsed}" -ge "${timeout}" ]; then
			log "  MeshStorNodeDevice status did not refresh twice within ${timeout}s"
			return 1
		fi
		sleep 2
		elapsed=$((elapsed + 2))
		now=$(kubectl get msnd -o jsonpath="${stamps}" 2>/dev/null) || now=""
		if [ -z "${now}" ]; then
			continue
		fi
		if [ -z "${before}" ]; then
			before="${now}"
			continue
		fi
		stale=$(printf '%s\n%s\n' "${before}" "${now}" | sort | uniq -d | grep -c . || true)
		if [ "${stale}" = "0" ]; then
			rounds=$((rounds + 1))
			before="${now}"
		fi
	done
	log "  MeshStorNodeDevice status refreshed twice (${elapsed}s)"
}

# count_zeroed_ranges prints how many ranges the captured node logs report
# as zeroed for a new partition since the test started.
count_zeroed_ranges() {
	cat "${_TEST_LOG_DIR}"/node-*.log 2>/dev/null \
		| { grep -c -F '"zeroed the range of a new partition"' || true; }
}

# check_zeroing_ran checks that the driver zeroed the members of the fresh
# volume, so their match is not the luck of blank drives, and that it selects
# only drives that zero by unmap. The count is a lower bound, because other
# volumes may get partitions meanwhile. The log tailers lag a little, hence
# the wait.
# shellcheck disable=SC2016 # check() conditions are eval'd
check_zeroing_ran() {
	local zeroed methods drives other_methods deadline=$((SECONDS + 30))
	while :; do
		zeroed=$(count_zeroed_ranges)
		[ "${zeroed}" -ge "${EXPECTED_DEVICES}" ] && break
		[ "${SECONDS}" -ge "${deadline}" ] && break
		sleep 2
	done
	cat "${_TEST_LOG_DIR}"/node-*.log 2>/dev/null \
		| { grep -F '"zeroed the range of a new partition"' || true; } \
		| sed -n 's/.*\(device="[^"]*"\).*\(sizeBytes=[0-9]*\).*\(elapsed="[^"]*"\).*/\1 \2 \3/p' \
		| while IFS= read -r line; do log "  zeroed: ${line}"; done
	methods=$(kubectl get msnd -o jsonpath='{range .items[*]}{.metadata.name}{"="}{.spec.zeroingMethod}{"\n"}{end}' 2>/dev/null) || methods=""
	log "  zeroing methods: $(printf '%s\n' "${methods}" | paste -sd' ' -)"
	drives=$(printf '%s\n' "${methods}" | { grep -c '=' || true; })
	other_methods=$(printf '%s\n' "${methods}" | { grep '=' || true; } | { grep -c -v '=Unmap$' || true; })
	check "ranges zeroed since the test started" "${zeroed}" '[ "${zeroed}" -ge "${EXPECTED_DEVICES}" ]'
	check "selected drives" "${drives}" '[ "${drives}" -gt 0 ]'
	check "selected drives that do not zero by unmap" "${other_methods}" '[ "${other_methods}" = "0" ]'
}

# ==========================================================================
#  Phase 1: mirror copies match on a fresh volume
# ==========================================================================

# shellcheck disable=SC2016 # sh -c scripts expand in the csi-plugin container; check() conditions are eval'd
phase_mirrors_match() {
	log "=== Phase 1: mirror copies match on a fresh volume ==="
	ok=true

	create_pvc "${pvc_a}" "${PVC_SIZE}" "${SC_NAME}"
	wait_pvc_bound "${pvc_a}"
	vol_a=$(get_pv_from_pvc "${pvc_a}")
	[ -n "${vol_a}" ] || die "PVC ${pvc_a} is Bound but has no PV name"
	log "Volume A: ${vol_a}"

	create_workload "${wl_a}" "${SC_NAME}" "${PVC_SIZE}"
	wait_workload_ready "${wl_a}" 600
	wait_msvol_phase "${vol_a}" "Synced" 300 \
		|| die "Volume ${vol_a} did not reach Synced"
	assert_msvol_healthy "${TEST_NAME}" "${vol_a}" \
		|| die "Volume ${vol_a} is not healthy; a mirror check would mean nothing"

	owner_a=$(get_workload_node "${wl_a}")
	[ -n "${owner_a}" ] || die "Workload ${wl_a} has no Running pod"
	local md_name md_dir seen last_action mismatch check_ran=false
	md_name=$(find_volume_md_on_node "${owner_a}" "${vol_a}") || md_name=""
	if [ -z "${md_name}" ]; then
		log "  arrays on ${owner_a}: $(list_md_devices "${owner_a}" | tr '\n' ' ')"
		die "Array of ${vol_a} is not assembled on its owner ${owner_a}"
	fi
	md_dir="/sys/block/${md_name}/$(md_sysfs_subdir "${md_name}")"
	log "Array of ${vol_a} on ${owner_a}: ${md_dir}"

	wait_md_idle "${owner_a}" "${md_dir}" 300 >/dev/null \
		|| die "Array ${md_name} on ${owner_a} is not idle; cannot start a check"

	# A check only reads and compares the copies; it never repairs.
	log "Starting an MD check on ${md_name}"
	exec_on_csi_pod "${owner_a}" sh -c 'echo check > "$1"' _ "${md_dir}/sync_action" \
		|| die "Could not start an MD check on ${md_name}"
	if ! seen=$(wait_md_idle "${owner_a}" "${md_dir}" 900); then
		log "  FAIL: check on ${md_name} still running after 900s (saw: ${seen}); interrupting it"
		exec_on_csi_pod "${owner_a}" sh -c 'echo idle > "$1"' _ "${md_dir}/sync_action" 2>/dev/null || true
		ok=false
	fi

	last_action=$(exec_on_csi_pod "${owner_a}" cat "${md_dir}/last_sync_action" 2>/dev/null) || last_action=""
	mismatch=$(exec_on_csi_pod "${owner_a}" cat "${md_dir}/mismatch_cnt" 2>/dev/null) || mismatch=""
	if [ "${last_action}" = "check" ]; then
		check_ran=true
	fi
	case " ${seen} " in
	*" check "*) check_ran=true ;;
	esac
	log "  sync_action read [${seen}] before idle; last_sync_action=${last_action:-unreadable}"

	check "MD check ran on ${md_name}" "${check_ran}" '[ "${check_ran}" = true ]'
	check "mismatch_cnt of ${md_name}" "${mismatch}" '[ "${mismatch}" = "0" ]'

	if [ "${ok}" = true ]; then
		pass "${TEST_NAME}: mirror copies match on a fresh volume (mismatch_cnt=0)"
	else
		fail "${TEST_NAME}: mirror copies match on a fresh volume (mismatch_cnt=${mismatch:-unreadable})"
	fi

	ok=true
	check_zeroing_ran
	if [ "${ok}" = true ]; then
		pass "${TEST_NAME}: the driver zeroed the members, on drives that zero by unmap"
	else
		fail "${TEST_NAME}: the driver zeroed the members, on drives that zero by unmap"
	fi
}

# ==========================================================================
#  Phase 2: no residue of a deleted volume on the next volume's members
# ==========================================================================

# shellcheck disable=SC2016 # sh -c scripts expand in the pod they run in; check() conditions are eval'd
phase_no_residue() {
	log "=== Phase 2: no residue of a deleted volume on the next volume's members ==="
	ok=true

	# A 15-byte marker unique to this run; yes adds the newline, so the file
	# is 16-byte records and each record is one line for grep.
	local stamp marker pod_a written records
	stamp=$(date +%s)
	marker="MSZRES${stamp: -9}"
	records=$((MARKER_BYTES / 16))
	pod_a=$(get_workload_pod "${wl_a}")
	[ -n "${pod_a}" ] || die "Workload ${wl_a} has no Running pod"
	written=$(kubectl exec -n "${TEST_NAMESPACE}" "${pod_a}" -c writer -- \
		sh -c 'yes "$1" | head -c "$2" > /volume/residue.bin && sync && stat -c %s /volume/residue.bin' \
		_ "${marker}" "${MARKER_BYTES}" 2>/dev/null) || written=""
	[ "${written}" = "${MARKER_BYTES}" ] \
		|| die "Marker file in ${pod_a} is ${written:-unreadable} bytes, want ${MARKER_BYTES}"
	log "Wrote ${records} '${marker}' records (${MARKER_BYTES} bytes) into ${vol_a}"

	# Positive control: the same scan must find the marker on A's own members,
	# or a zero on B's would only mean the probe is blind.
	local a_rows a_extents="" node uuid extent count
	a_rows=$(snapshot_msvol_partitions "${vol_a}" | awk 'NF == 2')
	[ -n "${a_rows}" ] || die "Volume ${vol_a} lists no partitions"
	while read -r node uuid; do
		extent=$(partition_extent "${node}" "${uuid}") || extent=""
		[ -n "${extent}" ] || die "Cannot locate A's member ${uuid} on ${node}"
		a_extents="${a_extents}${node} ${extent}"$'\n'
		count=$(count_marker_on_member "${node}" "${uuid}" "${marker}") || count=""
		log "  A member ${uuid}@${node} [${extent}]: ${count:-scan failed} marker record(s), wrote ${records}"
		check "marker records on A's member ${uuid}@${node}" "${count}" '[ -n "${count}" ] && [ "${count}" -gt 0 ]'
	done <<<"${a_rows}"

	log "Deleting volume A"
	delete_workload "${wl_a}"
	delete_pvc "${pvc_a}"
	wait_msvol_deleted "${vol_a}" 120 || die "msvol ${vol_a} not deleted"
	wait_partitions_gone "${a_rows}" 120 || die "Partitions of ${vol_a} not removed"
	# Let every node republish its free space, so B's drive choice sees the
	# range A released.
	wait_msnd_refresh 60 || log "  WARNING: B may be placed on stale free-space data"

	# Pin B to A's owner: the owner's member is local to it, so at least that
	# member can land on A's drive.
	create_pvc "${pvc_b}" "${PVC_SIZE}" "${SC_NAME}"
	wait_pvc_bound "${pvc_b}"
	local vol_b
	vol_b=$(get_pv_from_pvc "${pvc_b}")
	[ -n "${vol_b}" ] || die "PVC ${pvc_b} is Bound but has no PV name"
	log "Volume B: ${vol_b} (workload pinned to ${owner_a})"
	create_workload "${wl_b}" "${SC_NAME}" "${PVC_SIZE}" "${owner_a}"
	wait_workload_ready "${wl_b}" 600
	# Synced: every member has been zeroed and joined, so no scan below can
	# read a range that is still being zeroed.
	wait_msvol_phase "${vol_b}" "Synced" 300 \
		|| die "Volume ${vol_b} did not reach Synced"

	local b_rows b_members disk start size overlap overlapping=0 a_node a_disk a_start a_size low high
	b_rows=$(snapshot_msvol_partitions "${vol_b}" | awk 'NF == 2')
	b_members=$(printf '%s\n' "${b_rows}" | grep -c . || true)
	check "members of ${vol_b} with a partition" "${b_members}" '[ "${b_members}" = "${EXPECTED_DEVICES}" ]'
	while read -r node uuid; do
		if [ -z "${uuid}" ]; then
			continue
		fi
		extent=$(partition_extent "${node}" "${uuid}") || extent=""
		if [ -z "${extent}" ]; then
			log "  FAIL: cannot locate B's member ${uuid} on ${node}"
			ok=false
			continue
		fi
		read -r disk start size <<<"${extent}"
		overlap=0
		while read -r a_node a_disk a_start a_size; do
			if [ "${a_node}" != "${node}" ] || [ "${a_disk}" != "${disk}" ]; then
				continue
			fi
			low=$((start > a_start ? start : a_start))
			high=$((start + size < a_start + a_size ? start + size : a_start + a_size))
			if [ "${high}" -gt "${low}" ]; then
				overlap=$((overlap + high - low))
			fi
		done <<<"${a_extents}"
		if [ "${overlap}" -gt 0 ]; then
			overlapping=$((overlapping + 1))
		fi
		count=$(count_marker_on_member "${node}" "${uuid}" "${marker}") || count=""
		log "  B member ${uuid}@${node} [${extent}]: reuses $((overlap / 2048)) MiB of A's range, ${count:-scan failed} marker record(s)"
		check "marker records on B's member ${uuid}@${node}" "${count}" '[ "${count}" = "0" ]'
	done <<<"${b_rows}"
	check "B members on A's former range" "${overlapping}" '[ "${overlapping}" -gt 0 ]'

	log "Deleting volume B"
	delete_workload "${wl_b}"
	delete_pvc "${pvc_b}"
	if ! wait_msvol_deleted "${vol_b}" 120; then
		log "  FAIL: msvol ${vol_b} not deleted"
		ok=false
	fi
	if ! wait_partitions_gone "${b_rows}" 120; then
		log "  FAIL: partitions of ${vol_b} not removed"
		ok=false
	fi

	if [ "${ok}" = true ]; then
		pass "${TEST_NAME}: no residue of a deleted volume on the next volume's members"
	else
		fail "${TEST_NAME}: no residue of a deleted volume on the next volume's members"
	fi
}

create_storageclass "${SC_NAME}" "${REPLICA_COUNT}" "${STRIPE_WIDTH}" "" "internal"
phase_mirrors_match
phase_no_residue
