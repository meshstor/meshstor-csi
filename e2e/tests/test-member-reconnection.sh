#!/bin/sh
# Copyright 2026 Mykola Marzhan
# SPDX-License-Identifier: Apache-2.0

#
# Test: disconnect an NVMe-oF remote member and verify automatic reconnection.
# Uses numberOfCopies=2, drivesPerCopy=1 (RAID1 across two nodes).
#
# Verifies that when a remote partition is disconnected, the CSI driver
# detects the faulty MD RAID member, removes it, reconnects the remote
# partition, re-adds it to the array, and writes continue without error.

. "$(dirname "$0")/lib.sh"
init_test

name="${E2E_WORKLOAD:-member-reconnect}"

if [ -z "${E2E_WORKLOAD:-}" ]; then
	create_workload "${name}"
	wait_workload_ready "${name}"
fi

node=$(get_workload_node "${name}")
[ -z "${node}" ] && die "Cannot determine workload node"
log "Workload is on node ${node}"

pvc="e2e-pvc-${name}"
vol_name=$(kubectl get pvc -n "${TEST_NAMESPACE}" "${pvc}" \
	-o jsonpath='{.spec.volumeName}' 2>/dev/null)
[ -z "${vol_name}" ] && die "Cannot determine PV name from PVC"
log "Volume: ${vol_name}"

# Wait for all RAID members to be active before disruption.
wait_msvol_active_devices "${vol_name}" 180 \
	|| die "Volume did not reach ${EXPECTED_DEVICES} active devices"

before=$(capture_state "${name}")
log "Pre-disruption: ${before}"

# Find and disconnect a remote NVMe-oF member.
nqn=$(find_remote_member_nqn "${node}" "${vol_name}") \
	|| die "Could not find a remote NVMe-oF subsystem to disconnect"
log "Remote NQN to disconnect: ${nqn}"

disconnect_nvmeof_subsystem "${node}" "${nqn}"

# Wait for RAID to degrade (optional — may reconnect quickly).
log "Waiting for RAID to detect degraded state..."
local_elapsed=0
while [ "${local_elapsed}" -lt 60 ]; do
	active=$(kubectl get msvol "${vol_name}" -o jsonpath='{.status.activeDevices}' 2>/dev/null) || active=0
	if [ "${active}" -lt "${EXPECTED_DEVICES}" ]; then
		log "RAID degraded: ${active}/${EXPECTED_DEVICES} active devices"
		break
	fi
	sleep 5
	local_elapsed=$((local_elapsed + 5))
done
if [ "${local_elapsed}" -ge 60 ]; then
	log "WARNING: RAID did not report degraded state within 60s (may have reconnected already)"
fi

# Wait for automatic reconnection and RAID rebuild.
wait_msvol_active_devices "${vol_name}" 300 \
	|| die "RAID did not rebuild to ${EXPECTED_DEVICES} active devices within 300s"

wait_csi_ready
wait_writes_resume "${name}" "${b_writes}"

after=$(capture_state "${name}")
log "Post-disruption: ${after}"

# Verify no write interruption, no pod rescheduling.
assert_no_interruption "${name}" "${before}" "${after}"

# Verify volume CR has no remaining failures.
failed=$(kubectl get msvol "${vol_name}" -o jsonpath='{.status.failedDevices}' 2>/dev/null)
if [ "${failed:-0}" != "0" ]; then
	fail "${name}: volume still has ${failed} failed devices after rebuild"
fi

if [ -z "${E2E_WORKLOAD:-}" ]; then
	delete_workload "${name}"
fi
