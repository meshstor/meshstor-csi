#!/bin/bash
# Copyright 2026 Mykola Marzhan
# SPDX-License-Identifier: Apache-2.0

#
# Test: full volume lifecycle for numberOfCopies=1 - create, CR validation,
#       RAID placeholder inspection, delete, physical cleanup.
#
# WHY THIS TEST EXISTS:
# The general test-volume-lifecycle.sh validates the full lifecycle with the
# default numberOfCopies=2. But numberOfCopies=1 is a fundamentally different
# code path at every phase:
#
# 1. Create: RAID1 is created with effectiveCopies=2 (1 real + 1 "missing"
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
#  Phase 1: Create single-copy volume
# ==========================================================================

create_storageclass "${SC_NAME}" 1 1

log "Creating PVC and workload with SC ${SC_NAME}"
cat <<EOF | kubectl apply -n "${TEST_NAMESPACE}" -f - >&2
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: ${pvc}
  labels:
    meshstor-e2e: workload
spec:
  accessModes: [ReadWriteOnce]
  storageClassName: ${SC_NAME}
  resources:
    requests:
      storage: ${PVC_SIZE}
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: e2e-workload-${wl_name}
  labels:
    app: e2e-workload-${wl_name}
    meshstor-e2e: workload
spec:
  replicas: 1
  selector:
    matchLabels:
      app: e2e-workload-${wl_name}
  template:
    metadata:
      labels:
        app: e2e-workload-${wl_name}
        meshstor-e2e: workload
    spec:
      containers:
      - name: writer
        image: ${WORKLOAD_IMAGE}
        command: ["/bin/sh", "-c"]
        args:
        - |
          i=0
          while true; do
            i=\$((i+1))
            if ! printf '%d %s\n' "\$i" "\$(date +%s%N)" >> /volume/writes.log; then
              printf 'WRITE_ERROR %d %s\n' "\$i" "\$(date +%s%N)" >> /volume/errors.log
            fi
            sleep 0.1
          done
        volumeMounts:
        - name: data
          mountPath: /volume
      volumes:
      - name: data
        persistentVolumeClaim:
          claimName: ${pvc}
EOF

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
copies=$(get_msvol_field "${vol_name}" '{.spec.numberOfCopies}')
drives=$(get_msvol_field "${vol_name}" '{.spec.drivesPerCopy}')

[ -z "${capacity}" ] || [ "${capacity}" = "0" ] && die "capacityBytes is missing or zero"
[ "${copies}" = "1" ] || die "numberOfCopies=${copies}, expected 1"
[ "${drives}" = "1" ] || die "drivesPerCopy=${drives}, expected 1"
log "CR spec OK: capacity=${capacity}, copies=${copies}, drives=${drives}"

wait_msvol_sync "${vol_name}" "100" 300 \
	|| die "Sync did not reach 100%"
wait_msvol_phase "${vol_name}" "Synced" 300 \
	|| die "Volume did not reach Synced phase"

pass "${TEST_NAME}: volume created and synced"

# ==========================================================================
#  Phase 2: Exhaustive CR validation (single-copy specific)
# ==========================================================================

log "Validating CR fields..."

# -- spec --
formatted=$(get_msvol_field "${vol_name}" '{.spec.formattedAt}')
nsids=$(get_msvol_field "${vol_name}" '{.spec.nvmeofNamespaceIDs}')

check "spec.capacityBytes" "${capacity}" '[ -n "${capacity}" ] && [ "${capacity}" -gt 0 ] 2>/dev/null'
check "spec.numberOfCopies" "${copies}" '[ "${copies}" = "1" ]'
check "spec.drivesPerCopy" "${drives}" '[ "${drives}" = "1" ]'
check "spec.formattedAt" "${formatted}" '[ -n "${formatted}" ] && [ "${formatted}" != "null" ]'

nsid_count=$(echo "${nsids}" | python3 -c "import sys,json; print(len(json.load(sys.stdin)))" 2>/dev/null || echo 0)
check "spec.nvmeofNamespaceIDs count" "${nsid_count}" '[ "${nsid_count}" -ge 1 ] 2>/dev/null'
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

partition_uuid="${p_uuid}"

# Find the MD device containing our partition.
md_device_name=""
md_devices=$(exec_on_csi_pod "${node}" \
	sh -c 'ls -d /sys/block/md* 2>/dev/null | sed "s|/sys/block/||"' 2>/dev/null) || true

for md in ${md_devices}; do
	member_devs=$(exec_on_csi_pod "${node}" \
		sh -c "ls /sys/block/${md}/slaves/ 2>/dev/null" 2>/dev/null) || true

	for member in ${member_devs}; do
		member_partuuid=$(exec_on_csi_pod "${node}" \
			sh -c "cat /sys/block/${md}/slaves/${member}/../${member}/partuuid 2>/dev/null || \
				blkid -s PARTUUID -o value /dev/${member} 2>/dev/null" 2>/dev/null) || true

		if [ "${member_partuuid}" = "${partition_uuid}" ]; then
			md_device_name="${md}"
			log "Found MD device: ${md} (member ${member} matches partition UUID)"
			break 2
		fi
	done
done

if [ -z "${md_device_name}" ]; then
	# Fallback: find any md with raid_disks=2.
	for md in ${md_devices}; do
		raid_disks=$(exec_on_csi_pod "${node}" \
			cat "/sys/block/${md}/md/raid_disks" 2>/dev/null) || raid_disks=0
		if [ "${raid_disks}" = "2" ]; then
			md_device_name="${md}"
			log "  Using ${md} (raid_disks=2, fallback)"
			break
		fi
	done
fi

if [ -n "${md_device_name}" ]; then
	raid_level=$(exec_on_csi_pod "${node}" \
		cat "/sys/block/${md_device_name}/md/level" 2>/dev/null) || raid_level=""
	raid_disks=$(exec_on_csi_pod "${node}" \
		cat "/sys/block/${md_device_name}/md/raid_disks" 2>/dev/null) || raid_disks=""
	degraded=$(exec_on_csi_pod "${node}" \
		cat "/sys/block/${md_device_name}/md/degraded" 2>/dev/null) || degraded=""
	array_state=$(exec_on_csi_pod "${node}" \
		cat "/sys/block/${md_device_name}/md/array_state" 2>/dev/null) || array_state=""

	log "  ${md_device_name}: level=${raid_level} raid_disks=${raid_disks} degraded=${degraded} state=${array_state}"

	check "RAID level" "${raid_level}" '[ "${raid_level}" = "raid1" ]'
	check "raid_disks (1 real + 1 placeholder)" "${raid_disks}" '[ "${raid_disks}" = "2" ]'
	check "degraded (expected placeholder)" "${degraded}" '[ "${degraded}" = "1" ]'

	if [ "${ok}" = true ]; then
		pass "${TEST_NAME}: RAID placeholder geometry"
	else
		fail "${TEST_NAME}: RAID placeholder geometry"
	fi
else
	log "  WARNING: could not find MD device to inspect sysfs"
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

sleep 10

log "Verifying partitions removed..."
echo "${nodes_and_uuids}" | while read -r pnode puuid; do
	[ -z "${pnode}" ] || [ -z "${puuid}" ] && continue

	if partition_exists_on_node "${pnode}" "${puuid}"; then
		log "  FAIL: partition ${puuid} still exists on node ${pnode}"
		echo "FAIL" >/tmp/e2e-cleanup-fail 2>/dev/null || true
	else
		log "  OK: partition ${puuid} gone from node ${pnode}"
	fi
done

if [ -f /tmp/e2e-cleanup-fail ]; then
	rm -f /tmp/e2e-cleanup-fail
	ok=false
fi

if [ "${ok}" = true ]; then
	pass "${TEST_NAME}: partition cleanup"
else
	fail "${TEST_NAME}: partition cleanup"
fi

# ---------- cleanup ----------
cleanup_lifecycle
