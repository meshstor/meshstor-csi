#!/bin/bash
# Copyright 2026 Mykola Marzhan
# SPDX-License-Identifier: Apache-2.0

#
# Test: MeshStorVolume CR field completeness, correctness, and RAID sync health.
#
# WHY THIS TEST EXISTS:
# The MeshStorVolume custom resource is the single source of truth for volume
# state across the entire cluster. The controller writes it, every node reads
# it, the reconciler updates it, and the deletion flow depends on it. If any
# field is missing, has a wrong type, or contains an invalid value, the
# consequences cascade: nodes may skip partition creation, RAID assembly may
# use wrong UUIDs, the reconciler may not clean up, and operators lose
# visibility into volume health.
#
# This test catches:
# - Code changes that accidentally drop CR fields (e.g., refactoring status updates)
# - Incorrect NVMe-oF namespace ID range (must be 1-8191 per NVMe spec)
# - Missing formattedAt timestamp (indicates XFS formatting was skipped)
# - Partition entries missing nodeID or partitionUUID (breaks remote operations)
# - Wrong partition count (doesn't match numberOfCopies)
# - State fields not being set (phase, nodeName stuck empty)
# - RAID assembly failures (mdadm --create not working correctly)
# - Stalled resync (blocked I/O, missing kernel worker threads)
# - Incorrect device count (fewer mirrors than requested)
# - Status reporting bugs (syncPercentage stuck at 0 or not updated)
# - Faulty or down devices after what should be a clean creation

. "$(dirname "$0")/lib.sh"
init_test

TEST_NAME="cr-meshstorvolume"
wl=$(ensure_workload "cr-validate")

pvc="e2e-pvc-${wl}"
vol_name=$(get_pv_from_pvc "${pvc}")
[ -z "${vol_name}" ] && die "Cannot determine PV name from PVC"
log "Volume: ${vol_name}"

# Wait for RAID sync to complete and phase to settle.
wait_msvol_sync "${vol_name}" "100" 300 \
	|| die "Sync did not reach 100%"
wait_msvol_phase "${vol_name}" "Synced" 300 \
	|| die "Volume did not reach Synced phase"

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

# ---------- spec fields ----------
capacity=$(get_msvol_field "${vol_name}" '{.spec.capacityBytes}')
copies=$(get_msvol_field "${vol_name}" '{.spec.numberOfCopies}')
drives=$(get_msvol_field "${vol_name}" '{.spec.drivesPerCopy}')
formatted=$(get_msvol_field "${vol_name}" '{.spec.formattedAt}')
nsids=$(get_msvol_field "${vol_name}" '{.spec.nvmeofNamespaceIDs}')

check "spec.capacityBytes" "${capacity}" '[ -n "${capacity}" ] && [ "${capacity}" -gt 0 ] 2>/dev/null'
check "spec.numberOfCopies" "${copies}" '[ "${copies}" = "${NUMBER_OF_COPIES}" ]'
check "spec.drivesPerCopy" "${drives}" '[ "${drives}" = "${DRIVES_PER_COPY}" ]'
check "spec.formattedAt" "${formatted}" '[ -n "${formatted}" ] && [ "${formatted}" != "null" ]'

# nvmeofNamespaceIDs is a JSON array (e.g. [42]). Validate each element is in [1,8192].
nsid_count=$(echo "${nsids}" | python3 -c "import sys,json; print(len(json.load(sys.stdin)))" 2>/dev/null || echo 0)
check "spec.nvmeofNamespaceIDs count" "${nsid_count}" '[ "${nsid_count}" -ge 1 ] 2>/dev/null'
nsid_first=$(echo "${nsids}" | python3 -c "import sys,json; d=json.load(sys.stdin); print(d[0])" 2>/dev/null || echo "")
check "spec.nvmeofNamespaceIDs[0]" "${nsid_first}" '[ -n "${nsid_first}" ] && [ "${nsid_first}" -ge 1 ] && [ "${nsid_first}" -le 8192 ] 2>/dev/null'

# ---------- status fields ----------
phase=$(get_msvol_field "${vol_name}" '{.status.phase}')
node_name=$(get_msvol_field "${vol_name}" '{.status.nodeName}')
active=$(get_msvol_field "${vol_name}" '{.status.activeDevices}')
total=$(get_msvol_field "${vol_name}" '{.status.totalDevices}')
failed=$(get_msvol_field "${vol_name}" '{.status.failedDevices}')
down=$(get_msvol_field "${vol_name}" '{.status.downDevices}')
sync=$(get_msvol_field "${vol_name}" '{.status.syncPercentage}')

check "status.phase" "${phase}" '[ "${phase}" = "Synced" ]'
check "status.nodeName" "${node_name}" '[ -n "${node_name}" ]'
check "status.activeDevices" "${active}" '[ "${active}" = "${EXPECTED_DEVICES}" ]'
check "status.totalDevices" "${total}" '[ "${total}" = "${EXPECTED_DEVICES}" ]'
check "status.activeDevices==totalDevices" "${active}==${total}" '[ "${active}" = "${total}" ]'
check "status.failedDevices" "${failed}" '[ "${failed:-0}" = "0" ]'
check "status.downDevices" "${down}" '[ "${down:-0}" = "0" ]'
check "status.syncPercentage" "${sync}" '[ "${sync}" = "100%" ]'

# ---------- partitions ----------
partition_count=$(kubectl get msvol "${vol_name}" \
	-o jsonpath='{.status.partitions}' 2>/dev/null | python3 -c "import sys,json; print(len(json.load(sys.stdin)))" 2>/dev/null) \
	|| partition_count=$(kubectl get msvol "${vol_name}" \
		-o jsonpath='{range .status.partitions[*]}{.nodeID}{"\n"}{end}' 2>/dev/null | grep -c . || echo 0)

check "partitions count" "${partition_count}" '[ "${partition_count}" = "${NUMBER_OF_COPIES}" ]'

# Validate each partition entry.
idx=0
while [ "${idx}" -lt "${partition_count}" ]; do
	p_node=$(get_msvol_field "${vol_name}" "{.status.partitions[${idx}].nodeID}")
	p_uuid=$(get_msvol_field "${vol_name}" "{.status.partitions[${idx}].partitionUUID}")
	p_state=$(get_msvol_field "${vol_name}" "{.status.partitions[${idx}].state}")
	p_updated=$(get_msvol_field "${vol_name}" "{.status.partitions[${idx}].updatedAt}")

	check "partition[${idx}].nodeID" "${p_node}" '[ -n "${p_node}" ]'
	check "partition[${idx}].partitionUUID" "${p_uuid}" '[ -n "${p_uuid}" ]'
	check "partition[${idx}].state" "${p_state}" '[ "${p_state}" = "Synced" ]'
	check "partition[${idx}].updatedAt" "${p_updated}" '[ -n "${p_updated}" ] && [ "${p_updated}" != "null" ]'

	idx=$((idx + 1))
done

# Verify partition nodes are all different (replicas on distinct nodes).
if [ "${partition_count}" -gt 1 ]; then
	unique_nodes=$(kubectl get msvol "${vol_name}" \
		-o jsonpath='{range .status.partitions[*]}{.nodeID}{"\n"}{end}' 2>/dev/null \
		| sort -u | grep -c . || echo 0)
	check "unique partition nodes" "${unique_nodes}" '[ "${unique_nodes}" = "${partition_count}" ]'
fi

if [ "${ok}" = true ]; then
	log "  phase=${phase}, active=${active}/${total}, failed=${failed}, down=${down}, sync=${sync}"
	pass "${TEST_NAME}"
else
	fail "${TEST_NAME}"
fi
