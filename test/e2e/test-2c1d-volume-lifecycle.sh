#!/bin/bash
# Copyright 2026 Mykola Marzhan
# SPDX-License-Identifier: Apache-2.0

#
# Test: full volume lifecycle - create, CR validation, delete, physical cleanup.
#
# WHY THIS TEST EXISTS:
# This is the comprehensive volume lifecycle test. It exercises every phase a
# volume goes through, validating state at each transition:
#
# 1. Create: PVC binding, CR materialization, spec correctness
# 2. Sync: RAID assembly, XFS formatting, CR status completeness
# 3. Delete: phase transitions through Deleting, CR and PV removal
# 4. Cleanup: physical partition removal on all nodes, no leaked resources
#
# A failure in any phase indicates a fundamental bug in the driver's core
# operations. Every other test depends on this lifecycle working correctly.

. "$(dirname "$0")/lib.sh"
init_test

TEST_NAME="2c1d-volume-lifecycle"
wl_name="lifecycle"
pvc="e2e-pvc-${wl_name}"

# ---------- cleanup on exit ----------
cleanup_lifecycle() {
	delete_workload "${wl_name}" 2>/dev/null || true
	delete_pvc "${pvc}" 2>/dev/null || true
}
if [ -z "${E2E_ENV_READY:-}" ]; then
	# shellcheck disable=SC2154
	trap '_e=$?; stop_log_collection "$_e"; cleanup_lifecycle; cleanup_all; exit "$_e"' EXIT
else
	trap '_e=$?; stop_log_collection "$_e"; cleanup_lifecycle; exit "$_e"' EXIT
fi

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

# ==========================================================================
#  Phase 1: Create volume
# ==========================================================================

snapshot_resources "before-lifecycle"

log "Creating PVC ${pvc}"
create_pvc "${pvc}"
wait_pvc_bound "${pvc}"

pv_name=$(get_pv_from_pvc "${pvc}")
[ -z "${pv_name}" ] && die "PVC is Bound but has no PV name"
log "PV: ${pv_name}"

vol_name="${pv_name}"
log "MeshStorVolume: ${vol_name}"

# Verify the CR exists.
kubectl get msvol "${vol_name}" >/dev/null 2>&1 \
	|| die "MeshStorVolume CR ${vol_name} does not exist"

# Verify CR spec matches what we requested.
capacity=$(get_msvol_field "${vol_name}" '{.spec.capacityBytes}')
copies=$(get_msvol_field "${vol_name}" '{.spec.numberOfCopies}')
drives=$(get_msvol_field "${vol_name}" '{.spec.drivesPerCopy}')

[ -z "${capacity}" ] || [ "${capacity}" = "0" ] && die "capacityBytes is missing or zero"
[ "${copies}" = "${NUMBER_OF_COPIES}" ] || die "numberOfCopies=${copies}, expected ${NUMBER_OF_COPIES}"
[ "${drives}" = "${DRIVES_PER_COPY}" ] || die "drivesPerCopy=${drives}, expected ${DRIVES_PER_COPY}"
log "CR spec OK: capacity=${capacity}, copies=${copies}, drives=${drives}"

# Deploy a workload so the volume gets staged (RAID assembled, XFS formatted).
create_workload "${wl_name}"
wait_workload_ready "${wl_name}"

# Wait for RAID sync to complete and phase to settle.
wait_msvol_sync "${vol_name}" "100" 300 \
	|| die "Sync did not reach 100%"
wait_msvol_phase "${vol_name}" "Synced" 300 \
	|| die "Volume did not reach Synced phase"

pass "${TEST_NAME}: volume created and synced"

# Write checksum data to prove the volume actually stores data.
wl_pod=$(get_workload_pod "${wl_name}")
write_checksum_data "${wl_pod}" "lifecycle-integrity" 1
verify_checksum_data "${wl_pod}" "lifecycle-integrity" \
	|| fail "${TEST_NAME}: data integrity after sync"

# Verify NVMe-oF connections match expectations.
staging_node=$(get_msvol_field "${vol_name}" '{.status.nodeName}')
assert_nvmeof_connections "${staging_node}" "${vol_name}" "$((NUMBER_OF_COPIES - 1))" \
	|| fail "${TEST_NAME}: NVMe-oF connection count"

# ==========================================================================
#  Phase 2: Exhaustive CR validation
# ==========================================================================

log "Validating CR fields..."

# -- spec --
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

# -- status --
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

# -- partitions --
partition_count=$(kubectl get msvol "${vol_name}" \
	-o jsonpath='{.status.partitions}' 2>/dev/null | python3 -c "import sys,json; print(len(json.load(sys.stdin)))" 2>/dev/null) \
	|| partition_count=$(kubectl get msvol "${vol_name}" \
		-o jsonpath='{range .status.partitions[*]}{.nodeID}{"\n"}{end}' 2>/dev/null | grep -c . || echo 0)

check "partitions count" "${partition_count}" '[ "${partition_count}" = "${NUMBER_OF_COPIES}" ]'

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
	pass "${TEST_NAME}: CR validation"
else
	fail "${TEST_NAME}: CR validation"
fi

# ==========================================================================
#  Phase 3: Record partition locations for post-delete verification
# ==========================================================================

partition_data=$(kubectl get msvol "${vol_name}" \
	-o jsonpath='{range .status.partitions[*]}{.nodeID} {.partitionUUID}{"\n"}{end}' 2>/dev/null)

[ -z "${partition_data}" ] && die "No partition data in CR"
log "Partition map before deletion:"
while read -r node uuid; do
	log "  node=${node} uuid=${uuid}"
done <<<"${partition_data}"

nodes_and_uuids="${partition_data}"
log "Volume has ${partition_count} partitions before deletion"

# ==========================================================================
#  Phase 4: Delete and observe reconciler
# ==========================================================================

# Delete deployment first so the volume is unstaged before CR deletion.
log "Deleting workload (keeps PVC temporarily)"
kubectl delete deploy "e2e-workload-${wl_name}" -n "${TEST_NAMESPACE}" --ignore-not-found

log "Waiting for workload pod to terminate..."
elapsed=0
while [ "${elapsed}" -lt 60 ]; do
	pod=$(get_workload_pod "${wl_name}")
	if [ -z "${pod}" ]; then
		log "Workload pod terminated"
		break
	fi
	sleep 5
	elapsed=$((elapsed + 5))
done

log "Deleting PVC to trigger volume deletion"
delete_pvc "${pvc}"

# Watch for the CR to transition through Deleting phase.
log "Watching CR deletion process..."
saw_deleting=false
elapsed=0
while [ "${elapsed}" -lt 120 ]; do
	phase=$(get_msvol_field "${vol_name}" '{.status.phase}')
	if [ -z "${phase}" ]; then
		log "CR fully deleted (${elapsed}s)"
		break
	fi
	if [ "${phase}" = "Deleting" ]; then
		saw_deleting=true
		states=$(kubectl get msvol "${vol_name}" \
			-o jsonpath='{range .status.partitions[*]}{.state} {end}' 2>/dev/null) || states=""
		log "  phase=Deleting, partition states: ${states}"
	fi
	sleep 3
	elapsed=$((elapsed + 3))
done

# Verify CR is gone.
if kubectl get msvol "${vol_name}" >/dev/null 2>&1; then
	fail "${TEST_NAME}: CR ${vol_name} stuck in Deleting after 120s"
	ok=false
else
	pass "${TEST_NAME}: CR deleted"
fi

# Verify PV is also gone.
wait_pv_deleted "${pv_name}" 120 \
	|| die "PV ${pv_name} not deleted"
pass "${TEST_NAME}: PV deleted"

if [ "${saw_deleting}" = true ]; then
	log "  OK: observed Deleting phase transition"
else
	log "  INFO: CR deleted too quickly to observe Deleting phase (fast reconciler)"
fi

# ==========================================================================
#  Phase 5: Verify physical partition cleanup
# ==========================================================================

# Give the reconciler a few seconds to finish physical cleanup after CR deletion.
sleep 10

log "Verifying partitions removed from all nodes..."
while read -r node uuid; do
	[ -z "${node}" ] || [ -z "${uuid}" ] && continue

	if partition_exists_on_node "${node}" "${uuid}"; then
		log "  FAIL: partition ${uuid} still exists on node ${node}"
		ok=false
	else
		log "  OK: partition ${uuid} gone from node ${node}"
	fi
done <<<"${nodes_and_uuids}"

# Verify CSI pods are still healthy on all nodes.
all_nodes=$(kubectl get nodes -o jsonpath='{.items[*].metadata.name}' 2>/dev/null)
for node in ${all_nodes}; do
	csi_pod=$(kubectl get pods -n "${CSI_NAMESPACE}" -l "app=${DS_NAME}" \
		--field-selector="spec.nodeName=${node}" \
		-o jsonpath='{.items[0].metadata.name}' 2>/dev/null) || true
	if [ -n "${csi_pod}" ]; then
		pod_ready=$(kubectl get pod -n "${CSI_NAMESPACE}" "${csi_pod}" \
			-o jsonpath='{.status.conditions[?(@.type=="Ready")].status}' 2>/dev/null) || true
		if [ "${pod_ready}" != "True" ]; then
			log "  WARNING: CSI pod on ${node} not ready after cleanup"
		fi
	fi
done

# Verify no MD device with this specific volume's UUID remains on any
# node. Using the test's derived UUID — not the 77777771 prefix —
# avoids flagging unrelated active meshstor volumes (e.g. a shared
# workload held by the orchestrator) as leaks.
expected_md_uuid=$(derive_md_uuid "${vol_name}")
for node in ${all_nodes}; do
	md_devices=$(exec_on_csi_pod "${node}" \
		sh -c 'for md in /sys/block/md*/md/uuid; do echo "$(basename $(dirname $(dirname $md))) $(cat $md 2>/dev/null)"; done 2>/dev/null' \
		2>/dev/null) || true
	if echo "${md_devices}" | grep -qF "${expected_md_uuid}"; then
		leaked_md=$(echo "${md_devices}" | grep -F "${expected_md_uuid}")
		log "  FAIL: leaked MD device on ${node}: ${leaked_md}"
		ok=false
	fi
done

# Verify no resources leaked across the full lifecycle.
snapshot_resources "after-lifecycle"
assert_no_resource_leaks "before-lifecycle" "after-lifecycle" \
	|| {
		log "  FAIL: resource leaks detected"
		ok=false
	}

if [ "${ok}" = true ]; then
	pass "${TEST_NAME}: partition cleanup"
else
	fail "${TEST_NAME}: partition cleanup"
fi
