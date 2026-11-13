#!/bin/bash
# Copyright 2026 Mykola Marzhan
# SPDX-License-Identifier: Apache-2.0

#
# Test: PVC resize racing a relocation (replicaCount=2, stripeWidth=1).
#
# WHY THIS TEST EXISTS:
# Moving a pod to the node that holds no copy makes NodeStage carve a local
# copy there, which a heal then --replace's onto a remote member. A resize
# that lands while that heal is set up or running crosses two paths the
# other expand tests only ever exercise apart:
#
# 1. Heal starters used to be frozen for the whole PhaseExpanding, while the
#    finish (AllMDMembersExpanded) waits for exactly the volume's members at
#    target, so a pending heal and the resize waited for each other forever.
# 2. NodeStage on the new node wrote Phase=Requested over Expanding, and
#    NodeExpandVolume took "not Expanding, nothing to do" as success: the PVC
#    reported the new size while md and XFS stayed at the old one.
#
# Scenario A (before): resize as soon as the new pod is scheduled, so the
# stage and the resize overlap. Scenario B (during): hold the new owner's
# rebuild at a crawl and resize mid --replace. Each must end with the PVC at
# the new size, the volume Synced on two node-aligned copies, the filesystem
# grown and the checksum data intact.

. "$(dirname "$0")/lib.sh"

init_test

TEST_NAME="2c1d-expand-during-relocation"
SC_NAME="mesh-tcp-expand-reloc-e2e"
wl_name="exprel"
pvc="e2e-pvc-${wl_name}"
deploy="e2e-workload-${wl_name}"
# How long a resize may take to finish once issued; a relocation rebuild runs
# inside this window.
EXPAND_TIMEOUT="${EXPAND_TIMEOUT:-900}"

# ---------- cleanup on exit ----------
cleanup_exprel() {
	restore_rebuild_limit 2>/dev/null || true
	delete_workload "${wl_name}" 2>/dev/null || true
	delete_pvc "${pvc}" 2>/dev/null || true
	delete_storageclass "${SC_NAME}" 2>/dev/null || true
}
_TEST_CLEANUP_FN=cleanup_exprel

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

# wait_resize_done polls until the PVC reports <size> and the volume is
# Synced, which NodeExpandVolume sets only after the md and XFS grow.
wait_resize_done() {
	local size="$1" timeout="$2" elapsed=0 cap="" phase=""
	while [ "${elapsed}" -lt "${timeout}" ]; do
		force_ngv "${vol_name}"
		cap=$(kubectl get pvc -n "${TEST_NAMESPACE}" "${pvc}" -o jsonpath='{.status.capacity.storage}' 2>/dev/null || true)
		phase=$(get_msvol_field "${vol_name}" '{.status.phase}' || true)
		if [ "${cap}" = "${size}" ] && [ "${phase}" = "Synced" ]; then
			log "Resize to ${size} finished after ${elapsed}s"
			return 0
		fi
		sleep 15
		elapsed=$((elapsed + 15))
	done
	log "Resize to ${size} not finished after ${timeout}s: pvc=${cap} phase=${phase}"
	return 1
}

# verify_resize asserts one scenario's outcome: the resize finished, the
# filesystem grew (a PVC that reports the size over an ungrown filesystem is
# the silent failure), the data written before the move is intact, and the
# volume is healthy on two node-aligned copies.
verify_resize() {
	local label="$1" size="$2" pod fs_size min_fs
	if ! wait_resize_done "${size}" "${EXPAND_TIMEOUT}"; then
		fail "${TEST_NAME}: ${label}: resize to ${size} did not finish (partitions: $(snapshot_msvol_partitions "${vol_name}" | tr '\n' ';'))"
		return
	fi
	fs_size=$(get_pod_fs_size "${wl_name}" "/volume")
	fs_size="${fs_size:-0}"
	min_fs=$(($(parse_human_size "${size}") * 70 / 100))
	if [ "${fs_size}" -lt "${min_fs}" ]; then
		fail "${TEST_NAME}: ${label}: PVC reports ${size} but the filesystem is ${fs_size} bytes (never grown)"
		return
	fi
	pod=$(get_workload_pod "${wl_name}")
	if ! verify_checksum_data "${pod}" "${label}"; then
		fail "${TEST_NAME}: ${label}: checksum data mismatched after the resize"
		return
	fi
	if ! wait_node_aligned_copies "${vol_name}" 2 300; then
		fail "${TEST_NAME}: ${label}: volume did not converge to two node-aligned copies (partitions: $(snapshot_msvol_partitions "${vol_name}" | tr '\n' ';'))"
		return
	fi
	assert_msvol_healthy "${TEST_NAME}: ${label}" "${vol_name}"
	pass "${TEST_NAME}: ${label}: resize to ${size} finished, filesystem ${fs_size} bytes, data intact"
}

# ==========================================================================
#  Setup: 1Gi volume on two node-aligned copies
# ==========================================================================

create_storageclass "${SC_NAME}" 2 1
create_workload "${wl_name}" "${SC_NAME}" "1Gi"
wait_workload_ready "${wl_name}"

vol_name=$(get_pv_from_pvc "${pvc}")
[ -z "${vol_name}" ] && die "PVC has no PV"
log "Volume: ${vol_name}"

wait_msvol_phase "${vol_name}" "Synced" 300 || die "Volume did not reach Synced phase"
wait_node_aligned_copies "${vol_name}" 2 300 || die "Volume did not converge to two node-aligned copies"

kubectl patch deployment "${deploy}" -n "${TEST_NAMESPACE}" --type merge \
	-p '{"spec":{"strategy":{"type":"Recreate","rollingUpdate":null}}}' >&2

# ==========================================================================
#  Scenario A: resize as soon as the new pod is scheduled (1Gi -> 2Gi)
# ==========================================================================

log "--- Scenario A: resize right after the pod move ---"
pod=$(get_workload_pod "${wl_name}")
write_checksum_data "${pod}" "before" 1
target=$(node_without_copy) || die "no node without a copy of ${vol_name}"
log "Moving the pod from $(get_workload_node "${wl_name}") to ${target}"
move_pod_to "${target}" || die "no pod scheduled on ${target}"
resize_pvc "${pvc}" "2Gi"
wait_pod_on_node "${wl_name}" "${target}" 600 || die "workload never ran on ${target}"
verify_resize "before" "2Gi"

# ==========================================================================
#  Scenario B: resize mid --replace (2Gi -> 3Gi)
# ==========================================================================

log "--- Scenario B: resize during the relocation rebuild ---"
pod=$(get_workload_pod "${wl_name}")
write_checksum_data "${pod}" "during" 1
target=$(node_without_copy) || die "no node without a copy of ${vol_name}"
# Before the pod moves, so the node driver's ticks keep the crawl the direct
# write below starts.
hold_rebuild_limit "${target}" || die "cannot hold the rebuild speed limit of ${target}"
log "Moving the pod from $(get_workload_node "${wl_name}") to ${target}"
move_pod_to "${target}" || die "no pod scheduled on ${target}"
md=$(wait_md_on_node "${target}" 300) || die "array never appeared on ${target}"
sub=$(md_sysfs_subdir "${md}")
# A fixed crawl, not a speed derived from the drives: it only has to keep the
# rebuild running until the resize is issued, then it is released.
exec_on_csi_pod "${target}" sh -c "echo 1000 > /sys/block/${md}/${sub}/sync_speed_max" || die "throttle failed"
log "Holding the ${md} rebuild on ${target} at 1000 KiB/s"
wait_replacement_initiated "${vol_name}" "${target}" 300 || die "relocation --replace never initiated"
sleep 20
# md reports recover while it rebuilds a member, and can show another state
# for a moment around a manage operation, so one other reading is not taken
# as the answer. Anything else for ten seconds means the resize below would
# not land mid --replace.
action=""
elapsed=0
while [ "${elapsed}" -lt 10 ]; do
	action=$(exec_on_csi_pod "${target}" cat "/sys/block/${md}/${sub}/sync_action" 2>/dev/null) || action=""
	[ "${action}" = "recover" ] && break
	sleep 2
	elapsed=$((elapsed + 2))
done
[ "${action}" = "recover" ] \
	|| die "the hold did not keep the ${md} rebuild running on ${target} (sync_action=${action:-unreadable}), so the resize would not land mid-rebuild"
resize_pvc "${pvc}" "3Gi"
sleep 90
restore_rebuild_limit || die "cannot put the rebuild speed limit label back on ${target}"
exec_on_csi_pod "${target}" sh -c "echo system > /sys/block/${md}/${sub}/sync_speed_max" || true
log "Released the rebuild throttle on ${target}"
verify_resize "during" "3Gi"

log "All expand-during-relocation scenarios completed"

# ---------- cleanup ----------
cleanup_exprel
