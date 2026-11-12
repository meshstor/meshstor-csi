#!/bin/bash
# Copyright 2026 Mykola Marzhan
# SPDX-License-Identifier: Apache-2.0

#
# Test: PVC resize while one copy is marked for replacement (replicaCount=2,
#       stripeWidth=1).
#
# WHY THIS TEST EXISTS:
# A copy in state WantReplacement is on its way out: the volume owner stops
# counting it, asks a node that holds no copy for a fresh one and --replace's
# the marked member with it. A resize finishes only when the array holds
# exactly the volume's members, all at the new size, and a provider node does
# not grow a marked copy. So a mark and a resize that meet depend on each
# other: the fresh copy has to be carved at the new size, the replacement has
# to start while the volume is Expanding, and it has to take the marked
# member, not the healthy one. A miss in any of the three leaves the resize,
# the marked copy or both waiting forever. Unit tests hold each step; this
# test runs the chain on a live array under I/O.
#
# At stripeWidth=1 the driver writes the mark only for an owner's local
# partition it can no longer identify, which a test cannot stage without
# breaking a drive. The mark is written here the way the driver writes it
# (mark_partition_want_replacement in lib.sh), on a healthy copy.
#
# Scenario local: the owner's own copy is marked, the case the driver
# produces. The fresh copy replaces it and the owner serves the volume from
# two remote copies. The owner's resize step does not read the mark. With
# room behind the copy it may grow it in place before the fresh copy arrives,
# which lets the resize finish first and changes nothing else. With no room
# it would replace the copy with a spare on the same node and the mark would
# decide nothing, so the scenario measures that room first and is skipped,
# with the numbers, when it is missing.
# Scenario remote: the other node's copy is marked. The fresh copy replaces it
# and the owner keeps a copy of its own.
#
# Each must end with the PVC at the new size, the marked partition gone from
# the CR and from its drive, two node-aligned copies of which one is on the
# node whose copy was not marked, a --replace of the marked member in the
# owner's log, the filesystem grown, the data intact and the pod's writes
# never interrupted.

. "$(dirname "$0")/lib.sh"

init_test
# The fresh copy goes to a node that holds no copy of the volume.
require_sector_capacity 1 3

TEST_NAME="2c1d-expand-want-replacement"
SC_NAME="mesh-tcp-expand-wantrepl-e2e"
SCENARIOS="local remote"
OLD_SIZE="1Gi"
NEW_SIZE="2Gi"
# How long a resize may take once issued: the fresh copy is carved, zeroed,
# joined and rebuilt inside this window.
EXPAND_TIMEOUT="${EXPAND_TIMEOUT:-900}"
# A grown filesystem must exceed this share of the new size; an ungrown one is
# half of it.
FS_MIN_PCT=90
vol_name=""

# ---------- cleanup on exit ----------
cleanup_expand_want_replacement() {
	local scenario
	for scenario in ${SCENARIOS}; do
		delete_workload "wantrepl-${scenario}" 2>/dev/null || true
	done
	delete_storageclass "${SC_NAME}" 2>/dev/null || true
}
_TEST_CLEANUP_FN=cleanup_expand_want_replacement

# partition_rows prints "<node> <uuid> <state> <size>;" for every partition
# entry of the volume: the context of a failure message.
partition_rows() {
	kubectl get msvol "${vol_name}" \
		-o jsonpath='{range .status.partitions[*]}{.nodeID} {.partitionUUID} {.state} {.size}; {end}' 2>/dev/null || true
}

# run_scenario <local|remote> creates a volume of OLD_SIZE on two copies, marks
# the owner's copy (local) or the other node's (remote) WantReplacement,
# resizes to NEW_SIZE at once and asserts the outcome. It leaves the volume in
# place for the caller to delete.
run_scenario() {
	local label="$1"
	local wl_name="wantrepl-${label}"
	local pvc="e2e-pvc-${wl_name}"
	local snap owner owner_uuid provider provider_uuid marked_node marked_uuid staying_node
	local new_bytes grow_bytes free behind pod before after fs_size elapsed owner_pod replacements

	log "--- Scenario ${label}: mark the ${label} copy WantReplacement, resize ${OLD_SIZE} -> ${NEW_SIZE} ---"
	create_workload "${wl_name}" "${SC_NAME}" "${OLD_SIZE}"
	wait_workload_ready "${wl_name}"
	vol_name=$(get_pv_from_pvc "${pvc}")
	[ -z "${vol_name}" ] && die "PVC ${pvc} has no PV"
	log "Volume: ${vol_name}"
	wait_msvol_phase "${vol_name}" "Synced" 300 || die "Volume did not reach Synced phase"
	wait_node_aligned_copies "${vol_name}" 2 300 || die "Volume did not converge to two node-aligned copies"
	elapsed=0
	while [ "$(msvol_partition_states "${vol_name}")" != "Synced Synced" ]; do
		[ "${elapsed}" -lt 120 ] || die "${TEST_NAME}: ${label}: the two copies are not both Synced after 120s (partitions: $(partition_rows))"
		force_ngv "${vol_name}"
		sleep 2
		elapsed=$((elapsed + 2))
	done

	# The owner is the pod's node; the scenario needs one copy there and one on
	# another node, which is where the driver puts them when the owner has room.
	owner=$(get_workload_node "${wl_name}")
	snap=$(snapshot_msvol_partitions "${vol_name}")
	owner_uuid=$(echo "${snap}" | awk -v node="${owner}" '$1 == node { print $2 }')
	provider=$(echo "${snap}" | awk -v node="${owner}" '$1 != node { print $1; exit }')
	provider_uuid=$(echo "${snap}" | awk -v node="${provider}" '$1 == node { print $2 }')
	if [ -z "${owner_uuid}" ] || [ -z "${provider_uuid}" ]; then
		log "  SKIP: ${TEST_NAME}: ${label}: needs one copy on the pod's node ${owner} and one on another node (partitions: $(partition_rows))"
		return 0
	fi
	if [ "${label}" = "local" ]; then
		marked_node="${owner}" marked_uuid="${owner_uuid}" staying_node="${provider}"
	else
		marked_node="${provider}" marked_uuid="${provider_uuid}" staying_node="${owner}"
	fi
	log "owner ${owner} holds ${owner_uuid}, ${provider} holds ${provider_uuid}; marking ${marked_uuid}@${marked_node}"

	new_bytes=$(parse_human_size "${NEW_SIZE}")
	grow_bytes=$((new_bytes - $(parse_human_size "${OLD_SIZE}")))
	if [ "${label}" = "local" ]; then
		free=$(partition_free_space "${owner}" "${vol_name}" "${owner_uuid}") || free=""
		[ -n "${free}" ] || die "${TEST_NAME}: ${label}: cannot read the free space around ${owner_uuid} on ${owner}"
		behind="${free%% *}"
		if [ "${behind}" -lt $((grow_bytes + FREE_SPACE_SLACK_BYTES)) ]; then
			log "  SKIP: ${TEST_NAME}: ${label}: ${behind} bytes free behind ${owner_uuid} on ${owner}, growing it in place needs ${grow_bytes}: the owner would replace it with a spare of its own, whatever the mark"
			return 0
		fi
		log "${behind} bytes free behind ${owner_uuid} on ${owner}, growing it in place needs ${grow_bytes}"
	fi
	# The fresh copy needs a third node with room for a partition of the new
	# size, and the copy that stays grows on its own node. A mark with nowhere
	# to send the copy is never undone, so the resize would wait forever.
	if ! wait_sector_free_space "${new_bytes}" 3 "${owner}" 180 || ! wait_sector_free_space "${new_bytes}" 3 "${provider}" 60; then
		log "  SKIP: ${TEST_NAME}: ${label}: fewer than three nodes, ${owner} and ${provider} among them, have ${new_bytes} bytes free for a partition of ${NEW_SIZE}"
		return 0
	fi

	pod=$(get_workload_pod "${wl_name}")
	write_checksum_data "${pod}" "${label}" 1
	before=$(capture_state "${wl_name}")

	if ! mark_partition_want_replacement "${vol_name}" "${marked_uuid}"; then
		fail "${TEST_NAME}: ${label}: could not mark ${marked_uuid}@${marked_node} WantReplacement"
		return 0
	fi
	resize_pvc "${pvc}" "${NEW_SIZE}"

	if ! wait_pvc_capacity "${pvc}" "${NEW_SIZE}" "${EXPAND_TIMEOUT}"; then
		fail "${TEST_NAME}: ${label}: resize to ${NEW_SIZE} did not finish in ${EXPAND_TIMEOUT}s (partitions: $(partition_rows))"
		return 0
	fi
	# The resize can finish while the marked copy is still in the array (an
	# owner that grew its marked copy in place), so wait for the end state
	# itself: two node-aligned copies, none on the marked node and one on the
	# node whose copy stayed. The other one is then the fresh copy, on a node
	# that held none.
	if ! wait_relocated "${vol_name}" "${EXPAND_TIMEOUT}" "${marked_node}" "${staying_node}" 2; then
		fail "${TEST_NAME}: ${label}: the marked copy did not leave ${marked_node} for a fresh node (partitions: $(partition_rows))"
		return 0
	fi
	pass "${TEST_NAME}: ${label}: two node-aligned copies, one on ${staying_node}, none on ${marked_node}"

	elapsed=0
	while partition_exists_on_node "${marked_node}" "${marked_uuid}" && [ "${elapsed}" -lt 120 ]; do
		sleep 5
		elapsed=$((elapsed + 5))
	done
	if partition_exists_on_node "${marked_node}" "${marked_uuid}"; then
		fail "${TEST_NAME}: ${label}: marked partition ${marked_uuid} is still on a drive of ${marked_node}"
	else
		pass "${TEST_NAME}: ${label}: marked partition ${marked_uuid} deleted from ${marked_node}"
	fi

	# The durable line of the --replace that took the marked member: a copy that
	# left the array any other way did not go through the replacement.
	owner_pod=$(kubectl get pods -n "${CSI_NAMESPACE}" -l "${CSI_NODE_SELECTOR}" \
		--field-selector="spec.nodeName=${owner}" \
		-o jsonpath='{.items[0].metadata.name}' 2>/dev/null) || owner_pod=""
	replacements=$(kubectl logs -n "${CSI_NAMESPACE}" "${owner_pod}" -c csi-plugin 2>/dev/null \
		| grep -F "partition replacement initiated" \
		| grep -cF "oldPartition=\"${marked_uuid}@" || true)
	if [ "${replacements:-0}" -ge 1 ]; then
		pass "${TEST_NAME}: ${label}: owner ${owner} replaced the marked member (${replacements} --replace of ${marked_uuid})"
	else
		fail "${TEST_NAME}: ${label}: no 'partition replacement initiated' with ${marked_uuid} as the old partition in the log of ${owner}"
	fi

	fs_size=$(get_pod_fs_size "${wl_name}" "/volume")
	fs_size="${fs_size:-0}"
	if [ "${fs_size}" -ge $((new_bytes * FS_MIN_PCT / 100)) ]; then
		pass "${TEST_NAME}: ${label}: filesystem grew to ${fs_size} bytes"
	else
		fail "${TEST_NAME}: ${label}: PVC reports ${NEW_SIZE} but the filesystem is ${fs_size} bytes (below ${FS_MIN_PCT}% of the new size)"
	fi
	verify_checksum_data "${pod}" "${label}" \
		|| fail "${TEST_NAME}: ${label}: checksum data mismatched after the resize"

	# NodeGetVolumeStats on the owner is what moves the CR's phase and device
	# counters, and md resyncs the grown region for a few seconds after the
	# resize. The shared waits ask the nodes that hold a partition entry, which
	# in scenario local no longer include the owner, so the owner is asked by
	# name until the phase settles; assert_msvol_healthy gives the verdict.
	elapsed=0
	while [ "${elapsed}" -lt 300 ]; do
		trigger_ngv "${vol_name}" "${owner}"
		[ "$(get_msvol_field "${vol_name}" '{.status.phase}')" = "Synced" ] && break
		sleep 2
		elapsed=$((elapsed + 2))
	done
	after=$(capture_state "${wl_name}")
	assert_no_interruption "${TEST_NAME}: ${label}: writes uninterrupted" "${before}" "${after}" "${vol_name}" || true
	assert_msvol_healthy "${TEST_NAME}: ${label}" "${vol_name}" || true
	assert_no_orphan_partitions "${TEST_NAME}: ${label}" || true
}

# ==========================================================================
#  One volume per scenario, so a skipped or failed one does not hide the other
# ==========================================================================

create_storageclass "${SC_NAME}" 2 1

for scenario in ${SCENARIOS}; do
	vol_name=""
	run_scenario "${scenario}"
	delete_workload "wantrepl-${scenario}"
	if [ -n "${vol_name}" ] && ! wait_msvol_deleted "${vol_name}" 300; then
		fail "${TEST_NAME}: ${scenario}: volume ${vol_name} was not deleted"
	fi
done

log "All expand-want-replacement scenarios completed"

# ---------- cleanup ----------
cleanup_expand_want_replacement
