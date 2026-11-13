#!/bin/bash
# Copyright 2026 Mykola Marzhan
# SPDX-License-Identifier: Apache-2.0

#
# Test: PVC resize racing a relocation (replicaCount=1, stripeWidth=1).
#
# WHY THIS TEST EXISTS:
# Moving the pod of a single-copy volume makes the new node import the old
# copy over NVMe-oF, carve a copy of its own and add it into the array's empty
# slot. Once md has rebuilt it, the old copy is failed, removed and deleted. A
# resize that lands inside that window meets a state no other expand test
# reaches:
#
# 1. Both slots of the array are taken, so a new copy the resize needs has no
#    slot to rebuild in until the relocation has retired the old copy.
# 2. The resize finishes only on an array of exactly one member at the new
#    size, so it has to wait for the relocation without holding it back.
# 3. The old node still holds the volume's only full copy and resizes it too,
#    while the new node rebuilds from it.
# 4. NodeStage on the new node runs with the resize already recorded and must
#    not let it be reported done over an array and filesystem at the old size.
#
# Scenario A (before): resize as soon as the new pod is scheduled, so the
# stage and the resize overlap. Scenario B (during): hold the new node's
# rebuild at a crawl, take the room behind its new copy so that the copy
# cannot grow in place (block_grow_in_place in lib.sh), and resize mid
# rebuild. When the drive layout does not let the room be taken, that is
# logged as a SKIP with the numbers and the resize runs whichever way the
# driver picks.
#
# Each scenario must end with the PVC and the filesystem at the new size, the
# checksum data intact and the volume on exactly one Synced copy on the new
# node: one member in a two-slot array, no partition of the volume left on the
# old node. Once the pod runs on the new node its writes must not stop.

. "$(dirname "$0")/lib.sh"

init_test

TEST_NAME="1c1d-expand-during-relocation"
SC_NAME="mesh-tcp-1c1d-expand-reloc-e2e"
wl_name="1c1d-exprel"
pvc="e2e-pvc-${wl_name}"
deploy="e2e-workload-${wl_name}"
# How long a resize may take once issued: the relocation rebuild runs inside
# this window, then a new copy is zeroed and rebuilt and kubelet's retry
# backoff is waited out in between.
EXPAND_TIMEOUT="${EXPAND_TIMEOUT:-900}"

# A grown filesystem must exceed this share of the new size. Every step here
# adds 1Gi, so the previous size is at most 67% of the new one and an ungrown
# filesystem cannot pass.
FS_MIN_PCT=90

# ---------- cleanup on exit ----------
cleanup_exprel() {
	restore_rebuild_limit 2>/dev/null || true
	delete_blockers 2>/dev/null || true
	delete_workload "${wl_name}" 2>/dev/null || true
	delete_pvc "${pvc}" 2>/dev/null || true
	delete_storageclass "${SC_NAME}" 2>/dev/null || true
}
_TEST_CLEANUP_FN=cleanup_exprel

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

# node_without_copy prints the first cluster node that holds no partition of
# the volume; rc 1 when every node holds one.
node_without_copy() {
	local copy_nodes n
	copy_nodes=$(get_msvol_partition_nodes "${vol_name}" | tr ' ' '\n' | sort -u | paste -sd' ' -)
	for n in $(get_cluster_nodes); do
		case " ${copy_nodes} " in
		*" ${n} "*) ;;
		*)
			echo "${n}"
			return 0
			;;
		esac
	done
	return 1
}

# move_pod_to pins the Deployment to <node> and returns once a pod is
# scheduled there (Recreate strategy: the old pod and its NodeUnstage go
# first, so the new pod stages on the target instead of waiting behind the
# RWO claim).
move_pod_to() {
	local node="$1" elapsed=0
	kubectl patch deployment "${deploy}" -n "${TEST_NAMESPACE}" --type merge \
		-p "{\"spec\":{\"template\":{\"spec\":{\"nodeSelector\":{\"kubernetes.io/hostname\":\"${node}\"}}}}}" >&2
	while [ "${elapsed}" -lt 120 ]; do
		if kubectl get pods -n "${TEST_NAMESPACE}" -l "app=${deploy}" \
			-o jsonpath='{.items[*].spec.nodeName}' 2>/dev/null | grep -qw "${node}"; then
			return 0
		fi
		sleep 1
		elapsed=$((elapsed + 1))
	done
	return 1
}

# wait_md_on_node prints the volume's md device once it is assembled on <node>.
wait_md_on_node() {
	local node="$1" timeout="$2" elapsed=0 md
	while [ "${elapsed}" -lt "${timeout}" ]; do
		md=$(find_volume_md_on_node "${node}" "${vol_name}" 2>/dev/null || true)
		if [ -n "${md}" ]; then
			echo "${md}"
			return 0
		fi
		sleep 2
		elapsed=$((elapsed + 2))
	done
	return 1
}

# wait_copy_in_array prints the UUID of the volume's partition on <node> once
# array <md> there holds two members: the old copy, imported, and that one.
wait_copy_in_array() {
	local node="$1" md="$2" timeout="$3" members uuid deadline
	deadline=$((SECONDS + timeout))
	while [ "${SECONDS}" -lt "${deadline}" ]; do
		members=$(exec_on_csi_pod "${node}" sh -c "ls /sys/block/${md}/slaves 2>/dev/null | wc -l" 2>/dev/null) || members=0
		uuid=$(partition_uuid_for_column "${vol_name}" "${node}" 1) || uuid=""
		if [ "${members:-0}" -ge 2 ] && [ -n "${uuid}" ]; then
			echo "${uuid}"
			return 0
		fi
		sleep 1
	done
	return 1
}

# wait_resize_in_array waits until the resize shows in array <md> on <node>
# and prints how: "new-copy" once a third partition has joined the two the
# relocation holds there, "in-place" once partition <uuid> is <bytes> big.
# shellcheck disable=SC2016 # the script expands in the csi-plugin container
wait_resize_in_array() {
	local node="$1" md="$2" uuid="$3" bytes="$4" timeout="$5" seen deadline
	deadline=$((SECONDS + timeout))
	while [ "${SECONDS}" -lt "${deadline}" ]; do
		seen=$(exec_on_csi_pod "${node}" sh -c '
			if [ "$(ls "/sys/block/$1/slaves" 2>/dev/null | wc -l)" -ge 3 ]; then
				echo new-copy
				exit 0
			fi
			dev=$(readlink -f "/dev/disk/by-partuuid/$2") || exit 0
			size=$(cat "/sys/class/block/${dev##*/}/size" 2>/dev/null) || exit 0
			if [ "$((size * 512))" -ge "$3" ]; then echo in-place; fi
		' _ "${md}" "${uuid}" "${bytes}" 2>/dev/null) || seen=""
		if [ -n "${seen}" ]; then
			echo "${seen}"
			return 0
		fi
		sleep 2
	done
	return 1
}

# volume_partitions_on prints the UUID of every partition of the volume on
# <node>'s drives, whatever the CR lists: a partition UUID ends in the last 22
# characters of the volume ID.
# shellcheck disable=SC2016 # the script expands in the csi-plugin container
volume_partitions_on() {
	exec_on_csi_pod "$1" sh -c 'ls /dev/disk/by-partuuid/ 2>/dev/null | grep -- "^777777[0-9][0-9]-....-$1\$" || true' \
		_ "${vol_name:18:22}" 2>/dev/null | sort | paste -sd' ' -
}

# wait_one_copy waits until the volume is on a single Synced partition on
# <node>. The PVC reports the new size as soon as the array holds one member
# at that size; a copy the old node staged for the resize is retired, and the
# CR entries of the removed partitions go, after that.
wait_one_copy() {
	local node="$1" timeout="$2" elapsed=0 rows=""
	while [ "${elapsed}" -lt "${timeout}" ]; do
		force_ngv "${vol_name}"
		rows=$(kubectl get msvol "${vol_name}" \
			-o jsonpath='{range .status.partitions[*]}{.nodeID}{" "}{.state}{"\n"}{end}' 2>/dev/null) || rows=""
		if [ "${rows}" = "${node} Synced" ]; then
			return 0
		fi
		sleep 5
		elapsed=$((elapsed + 5))
	done
	log "  volume not on one Synced copy on ${node} after ${timeout}s: $(printf '%s' "${rows}" | tr '\n' ';')"
	return 1
}

# verify_resize asserts one scenario's outcome.
# Arguments: $1 = label, $2 = new size, $3 = node the pod left, $4 = node it
#            moved to, $5 = capture_state of the pod on the new node,
#            $6 = checksum data sets written so far, $7 = partition UUID of
#            the copy the relocation carved on the new node, when known,
#            $8 = how that copy must have reached the new size: "new-copy"
#                 (another partition, that one gone) or "any".
# shellcheck disable=SC2016 # the script expands in the csi-plugin container; check() conditions are eval'd
verify_resize() {
	local label="$1" size="$2" old_node="$3" new_node="$4" before="$5" data_sets="$6" relocated_uuid="${7:-}" want_path="${8:-any}"
	local size_bytes capacity fs_size final_uuid md geometry data_set pod
	local phase owner active total failed level raid_disks degraded members member_bytes on_old on_new

	log "--- Verifying resize: ${label} ---"
	ok=true
	size_bytes=$(parse_human_size "${size}")

	wait_pvc_capacity "${pvc}" "${size}" "${EXPAND_TIMEOUT}" \
		|| die "${TEST_NAME}: ${label}: PVC capacity did not reach ${size} (partitions: $(snapshot_msvol_partitions "${vol_name}" | tr '\n' ';'))"
	wait_one_copy "${new_node}" 300 \
		|| die "${TEST_NAME}: ${label}: volume did not settle on one Synced copy on ${new_node}"
	wait_msvol_phase "${vol_name}" "Synced" 120 || true

	capacity=$(msvol_capacity_bytes "${vol_name}")
	capacity="${capacity:-0}"
	check "spec.capacity >= ${size_bytes}" "${capacity}" '[ "${capacity}" -ge "${size_bytes}" ]'

	# A PVC that reports the size over an ungrown filesystem is the silent failure.
	fs_size=$(get_pod_fs_size "${wl_name}" "/volume")
	fs_size="${fs_size:-0}"
	check "filesystem size >= ${FS_MIN_PCT}% of ${size}" "${fs_size}" '[ "${fs_size}" -ge "$((size_bytes * FS_MIN_PCT / 100))" ]'

	phase=$(get_msvol_field "${vol_name}" '{.status.phase}')
	owner=$(get_msvol_field "${vol_name}" '{.status.nodeName}')
	active=$(get_msvol_field "${vol_name}" '{.status.activeDevices}')
	total=$(get_msvol_field "${vol_name}" '{.status.totalDevices}')
	failed=$(get_msvol_field "${vol_name}" '{.status.failedDevices}')
	check "status.phase" "${phase}" '[ "${phase}" = "Synced" ]'
	check "status.nodeName" "${owner}" '[ "${owner}" = "${new_node}" ]'
	check "status.activeDevices" "${active}" '[ "${active}" = "1" ]'
	check "status.totalDevices" "${total}" '[ "${total}" = "1" ]'
	check "status.failedDevices" "${failed:-0}" '[ "${failed:-0}" = "0" ]'

	# The array is back to its single-copy shape: one member at the new size
	# beside the empty slot the next resize or relocation needs.
	md=$(find_volume_md_on_node "${new_node}" "${vol_name}") || md=""
	check "md array on ${new_node}" "${md}" '[ -n "${md}" ]'
	geometry=$(exec_on_csi_pod "${new_node}" sh -c '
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

	# On the drives, whatever the CR lists: the copy the pod left and any copy
	# its node staged for the resize are deleted, and the new node keeps one.
	final_uuid=$(partition_uuid_for_column "${vol_name}" "${new_node}" 1) || final_uuid=""
	on_old=$(volume_partitions_on "${old_node}")
	on_new=$(volume_partitions_on "${new_node}")
	check "partitions of the volume left on ${old_node}" "${on_old:-none}" '[ -z "${on_old}" ]'
	check "partitions of the volume on ${new_node}" "${on_new:-none}" '[ -n "${final_uuid}" ] && [ "${on_new}" = "${final_uuid}" ]'

	if [ "${want_path}" = "new-copy" ]; then
		check "relocated copy ${relocated_uuid} replaced by a new copy" "${final_uuid}" \
			'[ -n "${final_uuid}" ] && [ "${final_uuid}" != "${relocated_uuid}" ]'
	elif [ -n "${relocated_uuid}" ]; then
		log "  relocated copy ${relocated_uuid} -> ${final_uuid} (path not asserted)"
	fi

	pod=$(get_workload_pod "${wl_name}")
	for data_set in ${data_sets}; do
		verify_checksum_data "${pod}" "${data_set}" \
			|| {
				log "  FAIL: checksum data ${data_set} corrupted by the move or the resize"
				ok=false
			}
	done

	if [ "${ok}" = true ]; then
		pass "${TEST_NAME}: ${label}: resized to ${size} on ${new_node}"
	else
		fail "${TEST_NAME}: ${label}: resized to ${size} on ${new_node}"
	fi

	# Same pod, no container restart, no write error and no write gap since
	# the pod started on the new node: the relocation's tail and the resize
	# ran under it.
	assert_no_interruption "${TEST_NAME}: ${label}: writes uninterrupted on ${new_node}" \
		"${before}" "$(capture_state "${wl_name}")" "${vol_name}" || true
}

# ==========================================================================
#  Setup: single-copy volume at 1Gi
# ==========================================================================

snapshot_resources "before-${TEST_NAME}"
partitions_before=$(get_total_partition_count)

create_storageclass "${SC_NAME}" 1 1
create_workload "${wl_name}" "${SC_NAME}" "1Gi"
wait_workload_ready "${wl_name}"

vol_name=$(get_pv_from_pvc "${pvc}")
[ -z "${vol_name}" ] && die "PVC has no PV"
log "Volume: ${vol_name}"

wait_msvol_phase "${vol_name}" "Synced" 300 || die "Volume did not reach Synced phase"

kubectl patch deployment "${deploy}" -n "${TEST_NAMESPACE}" --type merge \
	-p '{"spec":{"strategy":{"type":"Recreate","rollingUpdate":null}}}' >&2

grow_bytes=$(parse_human_size "1Gi")

# ==========================================================================
#  Scenario A: resize as soon as the new pod is scheduled (1Gi -> 2Gi)
# ==========================================================================

log "--- Scenario A: resize right after the pod move (1Gi -> 2Gi) ---"
old_node=$(get_workload_node "${wl_name}")
[ -z "${old_node}" ] && die "Cannot determine workload node"
wait_one_copy "${old_node}" 120 || die "${TEST_NAME}: volume is not on one Synced copy on ${old_node}"
write_checksum_data "$(get_workload_pod "${wl_name}")" "before" 1
new_node=$(node_without_copy) || die "no node without a copy of ${vol_name}"
log "Moving the pod from ${old_node} to ${new_node}"
move_pod_to "${new_node}" || die "no pod scheduled on ${new_node}"
resize_pvc "${pvc}" "2Gi"
# kubelet resizes a volume it mounts with a resize pending before the pod
# starts, so the pod may not run until the resize has finished.
wait_pod_on_node "${wl_name}" "${new_node}" "${EXPAND_TIMEOUT}"
state_before=$(capture_state "${wl_name}")
verify_resize "before" "2Gi" "${old_node}" "${new_node}" "${state_before}" "before"

# ==========================================================================
#  Scenario B: resize during the relocation rebuild (2Gi -> 3Gi)
# ==========================================================================

log "--- Scenario B: resize during the relocation rebuild (2Gi -> 3Gi) ---"
old_node="${new_node}"
write_checksum_data "$(get_workload_pod "${wl_name}")" "during" 1
new_node=$(node_without_copy) || die "no node without a copy of ${vol_name}"
# Before the pod moves, so the node driver's ticks keep the crawl the direct
# write below starts.
hold_rebuild_limit "${new_node}" || die "cannot hold the rebuild speed limit of ${new_node}"
log "Moving the pod from ${old_node} to ${new_node}"
move_pod_to "${new_node}" || die "no pod scheduled on ${new_node}"
md=$(wait_md_on_node "${new_node}" 300) || die "array never appeared on ${new_node}"
sub=$(md_sysfs_subdir "${md}")
# A fixed crawl, not a speed derived from the drives: it only has to keep the
# rebuild running until the resize has reached the array, then it is released.
exec_on_csi_pod "${new_node}" sh -c "echo 1000 > /sys/block/${md}/${sub}/sync_speed_max" || die "throttle failed"
log "Holding the ${md} rebuild on ${new_node} at 1000 KiB/s"
relocated_uuid=$(wait_copy_in_array "${new_node}" "${md}" 300) \
	|| die "${TEST_NAME}: the new copy never joined the array on ${new_node} (partitions: $(snapshot_msvol_partitions "${vol_name}" | tr '\n' ';'))"
wait_pod_on_node "${wl_name}" "${new_node}" 600
wait_workload_ready "${wl_name}"

want_path="any"
if block_grow_in_place "${TEST_NAME}: during: resize through a new copy" \
	"${new_node}" "${vol_name}" "${relocated_uuid}" "${grow_bytes}" "$(parse_human_size "3Gi")"; then
	want_path="new-copy"
fi

sync_action=$(exec_on_csi_pod "${new_node}" cat "/sys/block/${md}/${sub}/sync_action" 2>/dev/null) || sync_action=""
if [ "${sync_action}" != "recover" ]; then
	# The resize is still checked; it just does not land inside the rebuild.
	log "  SKIP: ${TEST_NAME}: during: the relocation rebuild on ${new_node} is not running any more (sync_action=${sync_action:-unknown}), the hold at 1000 KiB/s came too late"
fi
state_before=$(capture_state "${wl_name}")
resize_pvc "${pvc}" "3Gi"
if seen=$(wait_resize_in_array "${new_node}" "${md}" "${relocated_uuid}" "$(parse_human_size "3Gi")" 240); then
	log "The resize reached the array on ${new_node}: ${seen}"
else
	log "No sign of the resize in the array on ${new_node} after 240s"
fi
restore_rebuild_limit || die "cannot put the rebuild speed limit label back on ${new_node}"
exec_on_csi_pod "${new_node}" sh -c "echo system > /sys/block/${md}/${sub}/sync_speed_max" || true
log "Released the rebuild throttle on ${new_node}"
verify_resize "during" "3Gi" "${old_node}" "${new_node}" "${state_before}" "before during" "${relocated_uuid}" "${want_path}"

log "All expand-during-relocation scenarios completed"

# ==========================================================================
#  Cleanup and leak check
# ==========================================================================

assert_no_orphan_partitions "${TEST_NAME}" || true

delete_blockers || fail "${TEST_NAME}: a blocker volume was not deleted"
cleanup_exprel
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
