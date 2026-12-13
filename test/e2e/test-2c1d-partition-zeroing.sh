#!/bin/bash
# Copyright 2026 Mykola Marzhan
# SPDX-License-Identifier: Apache-2.0

#
# Test: every new partition is zeroed before a volume uses it.
#
# WHY THIS TEST EXISTS:
# Arrays are created with --assume-clean, so nothing rewrites a member
# before the filesystem goes on top. A partition that is not zeroed first
# keeps whatever its drive held at that range, and two failures follow:
# the mirror copies of a fresh volume differ wherever the drives held
# different stale data (a read of a never-written block returns either
# copy), and a new volume's raw members still carry the data of the volume
# deleted before it on the same drive. The driver now creates every
# partition as CREATING, zeroes it, and only then lets it be exported or
# assembled. This test pins that from the outside, in three phases:
#
# 1. Mirrors match: an MD check on a fresh volume reports mismatch_cnt = 0.
#    The phase also checks that the zeroing shows: a Zeroing and a Zeroed
#    event per member on the PVC, and a zeroingMethod on every drive.
# 2. No residue: a marker volume A wrote is absent from the raw members of
#    volume B, created on A's node after A is deleted. A's own members are
#    scanned first as the positive control, and B must reuse part of A's
#    LBA range, or the probe proves nothing and the phase fails.
# 3. Delete mid-zero: a volume deleted while its members are zeroing stops
#    the zeroing (the worker logs the stop), is gone, its partitions
#    included, within 60 s, and leaves no unknown partition.
#
# The test runs on any drive, at the run's sector size (SECTOR_SIZE, as
# every other test). How long zeroing takes depends on the drive: one with
# Write Zeroes and deallocation zeroes gigabytes in a second, one without
# writes every zero. So phase 3 sizes its volume from the throughput the
# driver logged for the members of phases 1-2, aiming at
# MID_ZERO_TARGET_SECONDS of zeroing within the free space the drives have,
# and skips, with the numbers, when even the largest volume that fits would
# zero in under MID_ZERO_MIN_SECONDS. The logged throughput covers the whole
# run, the GPT flip and the cache flush included, so a fast drive can zero
# several times faster than it predicts: the delete must land mid-zero only
# when a phase 1-2 member took MID_ZERO_STRICT_SAMPLE_SECONDS or more, and on
# faster drives a missed mid-zero is reported as a SKIP while the cleanup
# checks still hold. The StorageClass pins bitmap=internal,
# because a check under the lockless bitmap skips never-written regions,
# exactly where stale data would differ.
#
# DATA SAFETY: raw devices are only ever read (dd if=...); the marker is
# written through the workload's filesystem, never to a device.

. "$(dirname "$0")/lib.sh"
init_test

TEST_NAME="2c1d-partition-zeroing"
SC_NAME="mesh-tcp-2c1d-zeroing-e2e"
MID_ZERO_TARGET_SECONDS=120
MID_ZERO_MIN_SECONDS=45
MID_ZERO_STRICT_SAMPLE_SECONDS=20
MARKER_BYTES=$((256 * 1024 * 1024))
# "<node> <uuid>" rows of the partitions phases 1-2 zeroed; phase 3 reads
# their logged throughput.
zeroed_rows=""
wl_a="zero-a"
wl_b="zero-b"
wl_c="zero-c"
pvc_a="e2e-pvc-${wl_a}"
pvc_b="e2e-pvc-${wl_b}"
pvc_c="e2e-pvc-${wl_c}"

require_sector_capacity "${STRIPE_WIDTH}" "${REPLICA_COUNT}"

# ---------- cleanup on exit ----------
cleanup_zeroing() {
	local wl
	for wl in "${wl_a}" "${wl_b}" "${wl_c}"; do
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

# zeroing_fastest_sample <rows> prints "<MiB/s> <seconds>", the throughput
# and elapsed time of the fastest zeroing the captured node logs report for
# the partitions of the "<node> <uuid>" rows. Prints nothing (rc 1) when
# none is logged.
zeroing_fastest_sample() {
	local rows="$1" uuids best
	uuids=$(printf '%s\n' "${rows}" | awk 'NF == 2 { print $2 }' | paste -sd' ' -)
	[ -n "${uuids}" ] || return 1
	best=$(cat "${_TEST_LOG_DIR}"/node-*.log 2>/dev/null \
		| { grep -F '"zeroed partition and marked it ready"' || true; } \
		| awk -v uuids="${uuids}" '
			BEGIN { n = split(uuids, list, " "); for (i = 1; i <= n; i++) wanted[list[i]] = 1 }
			match($0, /partition="[^"@]*@/) {
				uuid = substr($0, RSTART + 11, RLENGTH - 12)
				if (!(uuid in wanted) || !match($0, /throughput="[0-9.]+ MiB\/s"/)) next
				rate = substr($0, RSTART + 12, RLENGTH - 19) + 0
				if (rate <= best || !match($0, /elapsed="[0-9.]+s"/)) next
				best = rate
				seconds = substr($0, RSTART + 9, RLENGTH - 11)
			}
			END { if (best > 0) printf "%.1f %s\n", best, seconds }')
	[ -n "${best}" ] || return 1
	echo "${best}"
}

# largest_fitting_partition_bytes prints the largest partition size, in
# bytes, that CreateVolume admits at the run's sector size for a claim with
# no selected node, as the suite's Immediate StorageClasses provision
# (CheckCapacity with the owner unknown): REPLICA_COUNT nodes that each
# place it on STRIPE_WIDTH drives while every such drive keeps its
# relocation reserve. A drive's reserve is the node's
# meshstor.io/relocation-reserve-percent annotation, else the controller's
# --default-relocation-reserve-percent (10 when the flag is absent), as a
# percent of the drive's raw size. Prints 0 when no node qualifies.
largest_fitting_partition_bytes() {
	local sector="${SECTOR_SIZE:-${DRIVER_DEFAULT_SECTOR_SIZE}}" default_percent annotations drive_sector node free size
	local percent free_bytes size_bytes bytes rows=""
	default_percent=$(kubectl get statefulset -n "${CSI_NAMESPACE}" "${STS_NAME}" -o jsonpath='{.spec.template.spec.containers[*].args}' 2>/dev/null \
		| grep -o -e '--default-relocation-reserve-percent=[0-9]*' | head -n 1 | cut -d= -f2 || true)
	default_percent="${default_percent:-10}"
	[ "$((10#${default_percent}))" -le 100 ] || default_percent=100
	annotations=$(kubectl get nodes -o jsonpath='{range .items[*]}{.metadata.name}{" "}{.metadata.annotations.meshstor\.io/relocation-reserve-percent}{"\n"}{end}' 2>/dev/null || true)
	while read -r drive_sector node free size; do
		if [ "${drive_sector}" != "${sector}" ] || [ -z "${free}" ]; then
			continue
		fi
		free_bytes=$(parse_human_size "${free}") || continue
		size_bytes=$(parse_human_size "${size:-0}") || size_bytes=0
		percent=$(printf '%s\n' "${annotations}" | awk -v node="${node}" '$1 == node { print $2 }')
		case "${percent}" in
		'' | *[!0-9]*) percent="${default_percent}" ;;
		esac
		[ "$((10#${percent}))" -le 100 ] || percent="${default_percent}"
		bytes=$((free_bytes - 10#${percent} * size_bytes / 100))
		# The driver refuses a remote copy on a drive whose raw size it cannot
		# read while a reserve applies.
		if [ "${size_bytes}" -le 0 ] && [ "$((10#${percent}))" -gt 0 ]; then
			bytes=0
		fi
		rows="${rows}${node} ${bytes}"$'\n'
	done < <(kubectl get msnd -o jsonpath='{range .items[*]}{.spec.sectorSize}{" "}{.spec.node}{" "}{.status.biggestUsableFreeSpace}{" "}{.spec.size}{"\n"}{end}' 2>/dev/null)
	# A node fits a partition its STRIPE_WIDTH-th roomiest drive holds, and
	# the volume one its REPLICA_COUNT-th roomiest node fits.
	printf '%s' "${rows}" | sort -k1,1 -k2,2nr \
		| awk -v width="${STRIPE_WIDTH}" '$1 != node { node = $1; rank = 0 } { rank++ } rank == width { print $2 }' \
		| sort -nr \
		| awk -v count="${REPLICA_COUNT}" 'NR == count { found = $1 } END { print (found == "" || found < 0 ? 0 : found) }'
}

# count_zeroing_stops <rows> prints how many captured node-log lines report
# the zeroing worker of a "<node> <uuid>" row's partition stopping before
# the end: while zeroing, or while queued behind another partition on its
# drive.
count_zeroing_stops() {
	local rows="$1" uuids
	uuids=$(printf '%s\n' "${rows}" | awk 'NF == 2 { print $2 }' | paste -sd' ' -)
	cat "${_TEST_LOG_DIR}"/node-*.log 2>/dev/null \
		| { grep -F -e '"stopped zeroing partition' -e '"stopped waiting to zero partition' || true; } \
		| awk -v uuids="${uuids}" '
			BEGIN { n = split(uuids, list, " "); for (i = 1; i <= n; i++) wanted[list[i]] = 1 }
			match($0, /partition="[^"@]*@/) && (substr($0, RSTART + 11, RLENGTH - 12) in wanted) { count++ }
			END { print count + 0 }'
}

# count_claim_events <pvc> <reason> prints how many events with <reason> are
# posted on the PVC.
count_claim_events() {
	local pvc="$1" reason="$2"
	kubectl get events -n "${TEST_NAMESPACE}" -o name \
		--field-selector "involvedObject.kind=PersistentVolumeClaim,involvedObject.name=${pvc},reason=${reason}" 2>/dev/null \
		| { grep -c . || true; }
}

# check_zeroing_shown <pvc> checks that the zeroing of the PVC's volume shows
# where a user and an admin look: a Zeroing and a Zeroed event per member on
# the PVC, and a zeroingMethod on every MeshStorNodeDevice. The Zeroed post
# follows the slot promotion, so it may land just after the volume is ready.
# shellcheck disable=SC2016 # check() conditions are eval'd
check_zeroing_shown() {
	local pvc="$1" zeroing zeroed methods unset_methods deadline=$((SECONDS + 30))
	while :; do
		zeroed=$(count_claim_events "${pvc}" Zeroed)
		[ "${zeroed}" -ge "${EXPECTED_DEVICES}" ] && break
		[ "${SECONDS}" -ge "${deadline}" ] && break
		sleep 2
	done
	zeroing=$(count_claim_events "${pvc}" Zeroing)
	kubectl get events -n "${TEST_NAMESPACE}" -o jsonpath='{range .items[*]}{.reason}{": "}{.message}{"\n"}{end}' \
		--field-selector "involvedObject.kind=PersistentVolumeClaim,involvedObject.name=${pvc}" 2>/dev/null \
		| { grep -E '^Zero(ing|ed): ' || true; } | while IFS= read -r line; do log "  event: ${line}"; done
	methods=$(kubectl get msnd -o jsonpath='{range .items[*]}{.metadata.name}{"="}{.spec.zeroingMethod}{"\n"}{end}' 2>/dev/null) || methods=""
	log "  zeroing methods: $(printf '%s\n' "${methods}" | paste -sd' ' -)"
	unset_methods=$(printf '%s\n' "${methods}" | { grep -c '=$' || true; })
	check "Zeroing events on ${pvc}" "${zeroing}" '[ "${zeroing}" -ge "${EXPECTED_DEVICES}" ]'
	check "Zeroed events on ${pvc}" "${zeroed}" '[ "${zeroed}" -ge "${EXPECTED_DEVICES}" ]'
	check "drives without a zeroingMethod" "${unset_methods}" '[ "${unset_methods}" = "0" ]'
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
	check_zeroing_shown "${pvc_a}"
	if [ "${ok}" = true ]; then
		pass "${TEST_NAME}: the zeroing shows on the PVC and on every drive"
	else
		fail "${TEST_NAME}: the zeroing shows on the PVC and on every drive"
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
	zeroed_rows="${zeroed_rows}${a_rows}"$'\n'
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
	zeroed_rows="${zeroed_rows}${b_rows}"$'\n'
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

# ==========================================================================
#  Phase 3: delete a volume while its partitions are being zeroed
# ==========================================================================

# shellcheck disable=SC2016 # check() conditions are eval'd
phase_delete_mid_zero() {
	log "=== Phase 3: delete a volume while its partitions are being zeroed ==="
	ok=true

	# Phases 1-2 must not have leaked, since the baseline below absorbs
	# anything already counted.
	wait_msnd_refresh 60 || log "  WARNING: the leak check below may read stale counts"
	if ! assert_no_new_unknown_partitions; then
		fail "${TEST_NAME}: phases 1-2 left unknown partitions"
	fi
	snapshot_unknown_partitions_baseline

	# Size C so its members zero for about MID_ZERO_TARGET_SECONDS at the
	# fastest throughput phases 1-2 saw, within the room the drives have
	# (less 1 GiB, so a free-space change before CreateVolume still fits).
	local sample throughput sample_seconds fit_bytes fit_gib want_gib part_gib expected_seconds mid_zero_size strict=false
	local sector="${SECTOR_SIZE:-${DRIVER_DEFAULT_SECTOR_SIZE}}"
	sample=$(zeroing_fastest_sample "${zeroed_rows}") || sample=""
	if [ -z "${sample}" ]; then
		log "  SKIP: ${TEST_NAME}: delete while zeroing: the captured node logs hold no zeroing throughput for the members of phases 1-2, so a mid-zero delete can be neither sized nor verified"
		return
	fi
	read -r throughput sample_seconds <<<"${sample}"
	if awk -v seconds="${sample_seconds}" -v min="${MID_ZERO_STRICT_SAMPLE_SECONDS}" 'BEGIN { exit !(seconds >= min) }'; then
		strict=true
	fi
	fit_bytes=$(largest_fitting_partition_bytes) || fit_bytes=0
	fit_gib=$((fit_bytes / (1024 * 1024 * 1024) - 1))
	want_gib=$(awk -v rate="${throughput}" -v seconds="${MID_ZERO_TARGET_SECONDS}" 'BEGIN { gib = rate * seconds / 1024; n = int(gib); if (n < gib) n++; print (n < 1 ? 1 : n) }')
	part_gib=$((want_gib < fit_gib ? want_gib : fit_gib))
	if [ "${part_gib}" -lt 1 ]; then
		log "  SKIP: ${TEST_NAME}: delete while zeroing: fewer than ${REPLICA_COUNT} node(s) have ${STRIPE_WIDTH} sectorSize=${sector} drive(s) with 2 GiB free beyond the relocation reserve"
		return
	fi
	expected_seconds=$(awk -v gib="${part_gib}" -v rate="${throughput}" 'BEGIN { printf "%d\n", gib * 1024 / rate }')
	log "Zeroing ran at up to ${throughput} MiB/s in phases 1-2 (that member took ${sample_seconds}s; mid-zero required: ${strict}); ${part_gib} GiB per partition (room for ${fit_gib}) zeroes in about ${expected_seconds}s"
	if [ "${expected_seconds}" -lt "${MID_ZERO_MIN_SECONDS}" ]; then
		log "  SKIP: ${TEST_NAME}: delete while zeroing: the largest volume that fits zeroes in about ${expected_seconds}s on these drives, under the ${MID_ZERO_MIN_SECONDS}s a delete needs to land mid-zero"
		return
	fi
	mid_zero_size="$((part_gib * STRIPE_WIDTH))Gi"

	create_pvc "${pvc_c}" "${mid_zero_size}" "${SC_NAME}"
	wait_pvc_bound "${pvc_c}"
	local vol_c
	vol_c=$(get_pv_from_pvc "${pvc_c}")
	[ -n "${vol_c}" ] || die "PVC ${pvc_c} is Bound but has no PV name"
	log "Volume C: ${vol_c} (${mid_zero_size})"
	create_workload "${wl_c}" "${SC_NAME}" "${mid_zero_size}"

	# Record every partition the CR names while waiting, so the cleanup check
	# covers each one, the remote copy too once it is recorded.
	local saw_creating=false c_rows="" states="" elapsed=0
	while [ "${elapsed}" -lt 120 ]; do
		c_rows=$(printf '%s\n%s\n' "${c_rows}" "$(snapshot_msvol_partitions "${vol_c}")" | awk 'NF == 2' | sort -u)
		states=$(msvol_partition_states "${vol_c}")
		case " ${states} " in
		*" Creating "*)
			saw_creating=true
			break
			;;
		esac
		sleep 2
		elapsed=$((elapsed + 2))
	done
	if [ "${saw_creating}" = true ] || [ "${strict}" = true ]; then
		check "a slot of ${vol_c} reads Creating within 120s" "[${states}] after ${elapsed}s" '[ "${saw_creating}" = true ]'
	fi
	if [ "${saw_creating}" != true ]; then
		log "  no slot of ${vol_c} read Creating within 120s ([${states}]); the delete below is not mid-zero, only its cleanup is still checked"
	fi

	c_rows=$(printf '%s\n%s\n' "${c_rows}" "$(snapshot_msvol_partitions "${vol_c}")" | awk 'NF == 2' | sort -u)
	log "  partitions of ${vol_c} at delete: $(printf '%s' "${c_rows}" | tr '\n' ';')"

	local delete_begin cleanup_begin remaining cleaned=false
	delete_begin=${SECONDS}
	delete_workload "${wl_c}"
	delete_pvc "${pvc_c}"
	cleanup_begin=${SECONDS}
	log "  workload and PVC deleted in $((cleanup_begin - delete_begin))s"
	if wait_msvol_deleted "${vol_c}" 60; then
		remaining=$((60 - (SECONDS - cleanup_begin)))
		if [ "${remaining}" -lt 0 ]; then
			remaining=0
		fi
		if wait_partitions_gone "${c_rows}" "${remaining}"; then
			cleaned=true
		fi
	fi
	check "msvol and partitions of ${vol_c} gone within 60s" "${cleaned} after $((SECONDS - cleanup_begin))s" '[ "${cleaned}" = true ]'

	# The worker logs a stop for a member it was zeroing, or queued to zero,
	# when the delete reached it. Without one the delete did not land
	# mid-zero, so the cleanup above proves nothing about it. The log
	# tailers lag a little, hence the wait.
	local stops waited=0 claim="delete while zeroing stops the zeroing and cleans up within 60s"
	while :; do
		stops=$(count_zeroing_stops "${c_rows}")
		if [ "${stops}" -gt 0 ] || [ "${waited}" -ge 30 ]; then
			break
		fi
		sleep 3
		waited=$((waited + 3))
	done
	if [ "${stops}" -gt 0 ] || [ "${strict}" = true ]; then
		check "zeroing stops logged for the members of ${vol_c}" "${stops}" '[ "${stops}" -gt 0 ]'
	else
		log "  SKIP: ${TEST_NAME}: delete while zeroing: no zeroing stop was logged for ${vol_c}; the fastest phase 1-2 member zeroed in ${sample_seconds}s, so these drives can finish before the delete reaches them"
		claim="delete of a volume still being created cleans up within 60s"
	fi

	wait_msnd_refresh 60 || log "  WARNING: the leak check below may read stale counts"
	if ! assert_no_new_unknown_partitions; then
		ok=false
	fi

	if [ "${ok}" = true ]; then
		pass "${TEST_NAME}: ${claim}"
	else
		fail "${TEST_NAME}: ${claim}"
	fi
}

create_storageclass "${SC_NAME}" "${REPLICA_COUNT}" "${STRIPE_WIDTH}" "" "internal"
phase_mirrors_match
phase_no_residue
phase_delete_mid_zero
