#!/bin/bash
# Copyright 2026 Mykola Marzhan
# SPDX-License-Identifier: Apache-2.0

#
# Test: data persists across pod restarts.
#
# WHY THIS TEST EXISTS:
# A storage driver's core promise is durability - data written by one pod
# instance must survive that pod's termination and be readable by its
# replacement. This is the fundamental difference between a PersistentVolume
# and an emptyDir. If this test fails, the driver is not providing persistent
# storage at all; it is just providing scratch space. This test catches:
# - Volumes not actually backed by persistent media (e.g., tmpfs by mistake)
# - MD RAID not assembled correctly on re-stage after the pod stops
# - XFS filesystem corruption after unmount/remount cycle
# - NodeUnstageVolume accidentally wiping data
# - NodeStageVolume failing to re-mount an existing formatted volume
# - The StorageClass stableWrites option not reaching the MD array's
#   queue/stable_writes, after the stage or after the restage
#
# The test runs two scenarios:
# 1. replicaCount=2 (default): RAID1 with 2 real members, remote re-import;
#    the suite's StorageClass leaves stableWrites off
# 2. replicaCount=1: RAID1 with 1 real member + placeholder, different
#    re-assembly path where mdadm must not treat the placeholder as degraded;
#    its StorageClass turns stableWrites on

. "$(dirname "$0")/lib.sh"
init_test

TEST_NAME="data-persistence"
SC_NAME_1C="mesh-tcp-1c1d-persist-e2e"

# ---------- cleanup ----------
cleanup_persist() {
	delete_workload "data-persist" 2>/dev/null || true
	delete_pvc "e2e-pvc-data-persist" 2>/dev/null || true
	delete_workload "data-persist-1c" 2>/dev/null || true
	delete_pvc "e2e-pvc-data-persist-1c" 2>/dev/null || true
	delete_storageclass "${SC_NAME_1C}" 2>/dev/null || true
}
_TEST_CLEANUP_FN=cleanup_persist

# check_stable_writes compares the volume's MD array queue/stable_writes with
# the StorageClass's stableWrites option. NodeStageVolume writes 1 before the
# mount when the option is on; with it off the driver leaves the kernel's value,
# which is 0 unless a member device reports 1.
# Arguments: $1 = workload name, $2 = test label, $3 = expected value, $4 = when
check_stable_writes() {
	local wl="$1" label="$2" expected="$3" when="$4"
	local node vol_name flags md_flag member_flag
	node=$(get_workload_node "${wl}")
	vol_name=$(get_pv_from_pvc "e2e-pvc-${wl}")
	flags=$(md_stable_writes "${node}" "${vol_name}") || flags=""
	md_flag="${flags% *}"
	member_flag="${flags#* }"
	if [ -z "${flags}" ]; then
		fail "${TEST_NAME}: ${label} cannot read stable_writes of the MD array on ${node:-<no node>} ${when}"
	elif [ "${expected}" = 0 ] && [ "${member_flag}" = 1 ]; then
		log "${label}: a member device reports stable_writes 1, which md copies; no option-off check ${when}"
	elif [ "${md_flag}" = "${expected}" ]; then
		pass "${TEST_NAME}: ${label} stable_writes ${md_flag} ${when}"
	else
		fail "${TEST_NAME}: ${label} stable_writes ${md_flag}, expected ${expected} ${when}"
	fi
}

# verify_persistence runs the marker-survives-restart check for a given workload.
# Arguments: $1 = workload name, $2 = test label, $3 = expected stable_writes
verify_persistence() {
	local wl="$1" label="$2" stable_writes="$3"
	local pvc="e2e-pvc-${wl}"

	local pod
	pod=$(get_workload_pod "${wl}")
	[ -z "${pod}" ] && die "No running pod found for ${wl}"
	check_stable_writes "${wl}" "${label}" "${stable_writes}" "after the stage"

	# Write a deterministic marker that the continuous writer would never produce.
	local marker="MESHSTOR_PERSIST_${label}_$(date +%s)"
	log "Writing marker: ${marker}"
	kubectl exec -n "${TEST_NAMESPACE}" "${pod}" -c writer -- \
		sh -c "echo '${marker}' > /volume/marker.txt"

	# Record the current write count as a secondary check.
	local pre_writes
	pre_writes=$(kubectl exec -n "${TEST_NAMESPACE}" "${pod}" -c writer -- \
		sh -c 'wc -l < /volume/writes.log 2>/dev/null || echo 0' 2>/dev/null) || pre_writes=0
	log "Writes before the restage: ${pre_writes}"

	# Write checksum data for corruption detection.
	write_checksum_data "${pod}" "persist-${label}" 1

	# Stop the pod and start a new one on the same node: a real
	# NodeUnstageVolume → NodeStageVolume, not just an unpublish and publish.
	restage_workload "${wl}" 300

	local new_pod
	new_pod=$(get_workload_pod "${wl}")
	[ -z "${new_pod}" ] && die "No running pod found after restart"
	[ "${new_pod}" = "${pod}" ] && die "Same pod name - pod was not actually replaced"
	log "New pod: ${new_pod}"
	check_stable_writes "${wl}" "${label}" "${stable_writes}" "after the restage"

	# Verify marker survived.
	local read_marker
	read_marker=$(kubectl exec -n "${TEST_NAMESPACE}" "${new_pod}" -c writer -- \
		sh -c 'cat /volume/marker.txt 2>/dev/null || echo MISSING') || read_marker="ERROR"

	if [ "${read_marker}" = "${marker}" ]; then
		pass "${TEST_NAME}: ${label} marker file intact after pod restart"
	else
		fail "${TEST_NAME}: ${label} marker mismatch - wrote '${marker}', read '${read_marker}'"
	fi

	# Verify checksum data survived restart.
	if verify_checksum_data "${new_pod}" "persist-${label}"; then
		pass "${TEST_NAME}: ${label} checksum data intact"
	else
		fail "${TEST_NAME}: ${label} checksum data corrupted after restart"
	fi

	# Verify writes.log from the old pod still exists.
	local post_writes
	post_writes=$(kubectl exec -n "${TEST_NAMESPACE}" "${new_pod}" -c writer -- \
		sh -c 'wc -l < /volume/writes.log 2>/dev/null || echo 0' 2>/dev/null) || post_writes=0
	log "Writes after restart: ${post_writes} (before: ${pre_writes})"

	if [ "${post_writes}" -ge "${pre_writes}" ]; then
		pass "${TEST_NAME}: ${label} writes.log preserved and continuing"
	else
		fail "${TEST_NAME}: ${label} writes.log lost data - ${pre_writes} before, ${post_writes} after"
	fi
}

# ==========================================================================
#  Scenario 1: replicaCount=2 (default)
# ==========================================================================

log "=== Scenario 1: replicaCount=2 ==="

create_workload "data-persist"
wait_workload_ready "data-persist"

verify_persistence "data-persist" "2c1d" 0

delete_workload "data-persist"
delete_pvc "e2e-pvc-data-persist"

# ==========================================================================
#  Scenario 2: replicaCount=1
# ==========================================================================

log "=== Scenario 2: replicaCount=1 ==="

create_storageclass "${SC_NAME_1C}" 1 1 "" "" "" "" true
create_workload "data-persist-1c" "${SC_NAME_1C}"
wait_workload_ready "data-persist-1c"

verify_persistence "data-persist-1c" "1c1d" 1

# Cleanup handled by trap.
log "All persistence scenarios completed"
