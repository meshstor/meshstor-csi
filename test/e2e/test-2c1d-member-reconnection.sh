#!/bin/bash
# Copyright 2026 Mykola Marzhan
# SPDX-License-Identifier: Apache-2.0

#
# Test: disconnect an NVMe-oF remote member and verify automatic reconnection.
#
# Verifies that when a remote partition is disconnected, the CSI driver
# detects the faulty MD RAID member, removes it, reconnects the remote
# partition, re-adds it to the array, and writes continue without error.

. "$(dirname "$0")/lib.sh"
init_test

TEST_NAME="2c1d-member-reconnection"
wl=$(ensure_workload "member-reconnect")

node=$(get_workload_node "${wl}")
[ -z "${node}" ] && die "Cannot determine workload node"
log "Workload is on node ${node}"

pvc="e2e-pvc-${wl}"
vol_name=$(kubectl get pvc -n "${TEST_NAMESPACE}" "${pvc}" \
	-o jsonpath='{.spec.volumeName}' 2>/dev/null)
[ -z "${vol_name}" ] && die "Cannot determine PV name from PVC"
log "Volume: ${vol_name}"

# Wait for all RAID members to be active before disruption.
wait_msvol_active_devices "${vol_name}" 180 \
	|| die "Volume did not reach ${EXPECTED_DEVICES} active devices"

pre_snap=$(snapshot_msvol_partitions "${vol_name}")
before=$(capture_state "${wl}")
log "Pre-disruption: ${before}"

pod=$(get_workload_pod "${wl}")
write_checksum_data "${pod}" "member-reconnect" 1

# Find and disconnect a remote NVMe-oF member.
nqn=$(find_remote_member_nqn "${node}" "${vol_name}") \
	|| die "Could not find a remote NVMe-oF subsystem to disconnect"
log "Remote NQN to disconnect: ${nqn}"

disconnect_nvmeof_subsystem "${node}" "${nqn}"

# Wait for RAID to detect degraded state.
log "Waiting for RAID to detect degraded state..."
elapsed=0
while [ "${elapsed}" -lt 60 ]; do
	active=$(kubectl get msvol "${vol_name}" \
		-o jsonpath='{.status.activeDevices}' 2>/dev/null) || active=0
	active="${active:-0}"
	if [ "${active}" -lt "${EXPECTED_DEVICES}" ]; then
		log "RAID degraded: ${active}/${EXPECTED_DEVICES} active devices"
		break
	fi
	sleep 5
	elapsed=$((elapsed + 5))
done
[ "${elapsed}" -ge 60 ] && log "WARNING: RAID did not report degraded state within 60s"

# Wait for automatic reconnection and RAID rebuild.
wait_msvol_active_devices "${vol_name}" 300 \
	|| die "RAID did not rebuild to ${EXPECTED_DEVICES} active devices within 300s"

wait_csi_ready
wait_writes_resume "${wl}" "$(write_count "${before}")"

after=$(capture_state "${wl}")
log "Post-disruption: ${after}"

# Verify data integrity survived disconnect + rebuild.
pod=$(get_workload_pod "${wl}")
verify_checksum_data "${pod}" "member-reconnect" \
	|| fail "${TEST_NAME}: checksum data corrupted after rebuild"

assert_msvol_partitions_unchanged "${TEST_NAME}" "${vol_name}" "${pre_snap}"
assert_no_interruption "${TEST_NAME}" "${before}" "${after}" "${vol_name}"
