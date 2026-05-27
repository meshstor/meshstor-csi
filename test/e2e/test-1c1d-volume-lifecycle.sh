#!/bin/bash
# Copyright 2026 Mykola Marzhan
# SPDX-License-Identifier: Apache-2.0

#
# Test: full volume lifecycle for replicaCount=1 - create, CR validation,
#       RAID placeholder inspection, delete, physical cleanup.
#
# WHY THIS TEST EXISTS:
# The general test-2c1d-volume-lifecycle.sh validates the full lifecycle with the
# default replicaCount=2. But replicaCount=1 is a fundamentally different
# code path at every phase:
#
# 1. Create: RAID1 is created with effectiveReplicaCount=2 (1 real + 1 "missing"
#    placeholder slot for future volume relocation). All partitions are local
#    - no NVMe-oF cross-node replication is needed.
# 2. CR validation: corrected device counts must hide the placeholder
#    (activeDevices=1, downDevices=0 despite raw RAID having 2 member slots).
#    Exactly 1 partition on the staging node, not spread across nodes.
# 3. RAID geometry: the physical MD device must be raid1 with raid_disks=2,
#    degraded=1 (the expected placeholder). If this breaks, volume relocation
#    becomes impossible.
# 4. Delete: the placeholder-aware RAID must be cleanly stopped and the
#    single local partition removed.
#
# Without this test, regressions in any single-copy path go unnoticed until
# an operator deploys a non-replicated StorageClass in production.

. "$(dirname "$0")/lib.sh"
init_test

TEST_NAME="1c1d-volume-lifecycle"
SC_NAME="mesh-tcp-1c1d-lifecycle-e2e"
wl_name="1c1d-lifecycle"
pvc="e2e-pvc-${wl_name}"

# ---------- cleanup on exit ----------
cleanup_lifecycle() {
	delete_workload "${wl_name}" 2>/dev/null || true
	delete_pvc "${pvc}" 2>/dev/null || true
	delete_storageclass "${SC_NAME}" 2>/dev/null || true
}
_TEST_CLEANUP_FN=cleanup_lifecycle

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
#  Phase 1: Create single-copy volume
# ==========================================================================

snapshot_resources "before-1c1d-lifecycle"

create_storageclass "${SC_NAME}" 1 1

create_workload "${wl_name}" "${SC_NAME}"

wait_pvc_bound "${pvc}"
wait_workload_ready "${wl_name}"

pv_name=$(get_pv_from_pvc "${pvc}")
[ -z "${pv_name}" ] && die "PVC is Bound but has no PV name"
log "PV: ${pv_name}"

vol_name="${pv_name}"
log "MeshStorVolume: ${vol_name}"

kubectl get msvol "${vol_name}" >/dev/null 2>&1 \
	|| die "MeshStorVolume CR ${vol_name} does not exist"

# Verify CR spec.
capacity=$(get_msvol_field "${vol_name}" '{.spec.capacityBytes}')
replica_count=$(get_msvol_field "${vol_name}" '{.spec.replicaCount}')
drives=$(get_msvol_field "${vol_name}" '{.spec.stripeWidth}')

[ -z "${capacity}" ] || [ "${capacity}" = "0" ] && die "capacityBytes is missing or zero"
[ "${replica_count}" = "1" ] || die "replicaCount=${replica_count}, expected 1"
[ "${drives}" = "1" ] || die "stripeWidth=${drives}, expected 1"
log "CR spec OK: capacity=${capacity}, replica_count=${replica_count}, drives=${drives}"

wait_msvol_sync "${vol_name}" "100" 300 \
	|| die "Sync did not reach 100%"
wait_msvol_phase "${vol_name}" "Synced" 300 \
	|| die "Volume did not reach Synced phase"

pass "${TEST_NAME}: volume created and synced"

# Write checksum data to prove the volume stores data.
wl_pod=$(get_workload_pod "${wl_name}")
write_checksum_data "${wl_pod}" "1c1d-lifecycle-integrity" 1
verify_checksum_data "${wl_pod}" "1c1d-lifecycle-integrity" \
	|| die "${TEST_NAME}: data integrity after sync"

# ==========================================================================
#  Phase 2: Exhaustive CR validation (single-copy specific)
# ==========================================================================

log "Validating CR fields..."

# -- spec --
formatted=$(get_msvol_field "${vol_name}" '{.spec.formattedAt}')
nsids=$(get_msvol_field "${vol_name}" '{.spec.nvmeofNamespaceIDs}')

check "spec.capacityBytes" "${capacity}" '[ -n "${capacity}" ] && [ "${capacity}" -gt 0 ] 2>/dev/null'
check "spec.replicaCount" "${replica_count}" '[ "${replica_count}" = "1" ]'
check "spec.stripeWidth" "${drives}" '[ "${drives}" = "1" ]'
check "spec.formattedAt" "${formatted}" '[ -n "${formatted}" ] && [ "${formatted}" != "null" ]'

nsid_count=$(echo "${nsids}" | python3 -c "import sys,json; print(len(json.load(sys.stdin)))" 2>/dev/null || echo 0)
# calculateNVMEoFNamespaceIDs allocates stripeWidth*2 IDs (helpers.go:417); 1c1d => 2.
check "spec.nvmeofNamespaceIDs count" "${nsid_count}" '[ "${nsid_count}" = "2" ]'
nsid_first=$(echo "${nsids}" | python3 -c "import sys,json; d=json.load(sys.stdin); print(d[0])" 2>/dev/null || echo "")
check "spec.nvmeofNamespaceIDs[0]" "${nsid_first}" '[ -n "${nsid_first}" ] && [ "${nsid_first}" -ge 1 ] && [ "${nsid_first}" -le 8192 ] 2>/dev/null'

# -- status (corrected for single-copy: 1/1 not 2/2) --
phase=$(get_msvol_field "${vol_name}" '{.status.phase}')
node_name=$(get_msvol_field "${vol_name}" '{.status.nodeName}')
active=$(get_msvol_field "${vol_name}" '{.status.activeDevices}')
total=$(get_msvol_field "${vol_name}" '{.status.totalDevices}')
failed=$(get_msvol_field "${vol_name}" '{.status.failedDevices}')
down=$(get_msvol_field "${vol_name}" '{.status.downDevices}')
sync=$(get_msvol_field "${vol_name}" '{.status.syncPercentage}')

check "status.phase" "${phase}" '[ "${phase}" = "Synced" ]'
check "status.nodeName" "${node_name}" '[ -n "${node_name}" ]'
check "status.activeDevices" "${active}" '[ "${active}" = "1" ]'
check "status.totalDevices" "${total}" '[ "${total}" = "1" ]'
check "status.activeDevices==totalDevices" "${active}==${total}" '[ "${active}" = "${total}" ]'
check "status.failedDevices" "${failed}" '[ "${failed:-0}" = "0" ]'
check "status.downDevices" "${down}" '[ "${down:-0}" = "0" ]'
check "status.syncPercentage" "${sync}" '[ "${sync}" = "100%" ]'

# -- partitions: exactly 1, on the staging node --
partition_count=$(kubectl get msvol "${vol_name}" \
	-o jsonpath='{.status.partitions}' 2>/dev/null \
	| python3 -c "import sys,json; print(len(json.load(sys.stdin)))" 2>/dev/null) \
	|| partition_count=$(kubectl get msvol "${vol_name}" \
		-o jsonpath='{range .status.partitions[*]}{.nodeID}{"\n"}{end}' 2>/dev/null \
		| grep -c . || echo 0)

check "partitions count" "${partition_count}" '[ "${partition_count}" = "1" ]'

p_node=$(get_msvol_field "${vol_name}" '{.status.partitions[0].nodeID}')
p_uuid=$(get_msvol_field "${vol_name}" '{.status.partitions[0].partitionUUID}')
p_state=$(get_msvol_field "${vol_name}" '{.status.partitions[0].state}')
p_updated=$(get_msvol_field "${vol_name}" '{.status.partitions[0].updatedAt}')

check "partition[0].nodeID" "${p_node}" '[ -n "${p_node}" ]'
check "partition[0].partitionUUID" "${p_uuid}" '[ -n "${p_uuid}" ]'
check "partition[0].state" "${p_state}" '[ "${p_state}" = "Synced" ]'
check "partition[0].updatedAt" "${p_updated}" '[ -n "${p_updated}" ] && [ "${p_updated}" != "null" ]'

staging_node=$(get_msvol_field "${vol_name}" '{.status.nodeName}')
check "partition on staging node" "${p_node}" '[ "${p_node}" = "${staging_node}" ]'

if [ "${ok}" = true ]; then
	log "  phase=${phase}, active=${active}/${total}, failed=${failed}, down=${down}, sync=${sync}"
	pass "${TEST_NAME}: CR validation"
else
	fail "${TEST_NAME}: CR validation"
fi

# ==========================================================================
#  Phase 3: RAID placeholder verification via sysfs
# ==========================================================================

node=$(get_workload_node "${wl_name}")
[ -z "${node}" ] && die "Cannot determine workload node"
log "Inspecting RAID on node ${node}..."

# Find the MD device for THIS volume by matching the derived MD UUID against
# each array's sysfs uuid. UUID-keyed lookup is deterministic and avoids the
# co-location ambiguity with the shared 2c1d volume (which also has
# raid_disks=2, so a raid_disks-based fallback would mis-identify it).
expected_md_uuid=$(derive_md_uuid "${vol_name}")
md_device_name=""
md_devices=$(list_md_devices "${node}") || true

for md in ${md_devices}; do
	md_sub=$(md_sysfs_subdir "${md}")
	md_uuid=$(exec_on_csi_pod "${node}" \
		cat "/sys/block/${md}/${md_sub}/uuid" 2>/dev/null) || md_uuid=""
	if [ "${md_uuid}" = "${expected_md_uuid}" ]; then
		md_device_name="${md}"
		log "Found MD device by UUID: ${md} (uuid=${md_uuid})"
		break
	fi
done

if [ -z "${md_device_name}" ]; then
	log "  FAIL: no MD device with uuid=${expected_md_uuid} on ${node} (volume=${vol_name})"
	ok=false
	fail "${TEST_NAME}: RAID placeholder geometry (MD device not found)"
else
	md_sub=$(md_sysfs_subdir "${md_device_name}")
	raid_level=$(exec_on_csi_pod "${node}" \
		cat "/sys/block/${md_device_name}/${md_sub}/level" 2>/dev/null) || raid_level=""
	raid_disks=$(exec_on_csi_pod "${node}" \
		cat "/sys/block/${md_device_name}/${md_sub}/raid_disks" 2>/dev/null) || raid_disks=""
	degraded=$(exec_on_csi_pod "${node}" \
		cat "/sys/block/${md_device_name}/${md_sub}/degraded" 2>/dev/null) || degraded=""
	array_state=$(exec_on_csi_pod "${node}" \
		cat "/sys/block/${md_device_name}/${md_sub}/array_state" 2>/dev/null) || array_state=""

	log "  ${md_device_name}: level=${raid_level} raid_disks=${raid_disks} degraded=${degraded} state=${array_state}"

	check "RAID level" "${raid_level}" '[ "${raid_level}" = "raid1" ]'
	check "raid_disks (1 real + 1 placeholder)" "${raid_disks}" '[ "${raid_disks}" = "2" ]'
	check "degraded (expected placeholder)" "${degraded}" '[ "${degraded}" = "1" ]'

	if [ "${ok}" = true ]; then
		pass "${TEST_NAME}: RAID placeholder geometry"
	else
		fail "${TEST_NAME}: RAID placeholder geometry"
	fi
fi

# ==========================================================================
#  Phase 4: Record partition locations, delete, observe reconciler
# ==========================================================================

partition_data=$(kubectl get msvol "${vol_name}" \
	-o jsonpath='{range .status.partitions[*]}{.nodeID} {.partitionUUID}{"\n"}{end}' 2>/dev/null)
nodes_and_uuids="${partition_data}"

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

if kubectl get msvol "${vol_name}" >/dev/null 2>&1; then
	fail "${TEST_NAME}: CR ${vol_name} stuck in Deleting after 120s"
else
	pass "${TEST_NAME}: CR deleted"
fi

wait_pv_deleted "${pv_name}" 120 \
	|| die "PV ${pv_name} not deleted"
pass "${TEST_NAME}: PV deleted"

if [ "${saw_deleting}" = true ]; then
	log "  OK: observed Deleting phase transition"
else
	log "  INFO: CR deleted too quickly to observe Deleting phase"
fi

# ==========================================================================
#  Phase 5: Verify physical partition cleanup
# ==========================================================================

log "Verifying partitions removed..."
# Partition removal runs asynchronously in the reconciler after DeleteVolume.
# wait_pv_deleted only proves the K8s PV is gone — poll for the physical
# device entry under /dev/disk/by-partuuid/ rather than guessing a fixed wait.
while read -r pnode puuid; do
	[ -z "${pnode}" ] || [ -z "${puuid}" ] && continue

	elapsed=0
	while [ "${elapsed}" -lt 60 ]; do
		partition_exists_on_node "${pnode}" "${puuid}" || break
		sleep 5
		elapsed=$((elapsed + 5))
	done
	if partition_exists_on_node "${pnode}" "${puuid}"; then
		log "  FAIL: partition ${puuid} still exists on node ${pnode} after 60s"
		ok=false
	else
		log "  OK: partition ${puuid} gone from node ${pnode} (${elapsed}s)"
	fi
done <<<"${nodes_and_uuids}"

# Verify no resources leaked.
snapshot_resources "after-1c1d-lifecycle"
assert_no_resource_leaks "before-1c1d-lifecycle" "after-1c1d-lifecycle" \
	|| {
		log "  FAIL: resource leaks detected"
		ok=false
	}

if [ "${ok}" = true ]; then
	pass "${TEST_NAME}: partition cleanup"
else
	fail "${TEST_NAME}: partition cleanup"
fi

# ---------- cleanup ----------
cleanup_lifecycle
