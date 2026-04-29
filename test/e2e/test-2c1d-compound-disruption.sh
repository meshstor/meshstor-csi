#!/bin/bash
# Copyright 2026 Mykola Marzhan
# SPDX-License-Identifier: Apache-2.0

#
# Test: compound disruptions — multiple failures overlapping.
#
# WHY THIS TEST EXISTS:
# Single disruptions are handled by RAID redundancy. Compound failures —
# a second disruption during recovery from the first — are where data loss
# occurs. This test exercises the most dangerous real-world scenarios:
# 1. CSI restart during RAID rebuild
# 2. Controller restart during CreateVolume
# 3. Network partition + CSI restart simultaneously

. "$(dirname "$0")/lib.sh"

# This test deliberately restarts both the CSI controller and node pods; opt
# out of the harness restart-detection assertion for both roles (see
# assert_no_csi_restarts in lib.sh).
export E2E_ALLOW_CONTROLLER_RESTARTS=true
export E2E_ALLOW_NODE_RESTARTS=true

init_test

TEST_NAME="2c1d-compound-disruption"

# ==========================================================================
#  Scenario 1: CSI restart during RAID rebuild
# ==========================================================================

log "=== Scenario 1: CSI restart during rebuild ==="
wl1=$(ensure_workload "compound-1")

node=$(get_workload_node "${wl1}")
[ -z "${node}" ] && die "Cannot determine workload node"

pvc1="e2e-pvc-${wl1}"
vol1=$(get_pv_from_pvc "${pvc1}")
[ -z "${vol1}" ] && die "Cannot determine PV name"

wait_msvol_active_devices "${vol1}" 180 \
	|| die "Volume did not reach full active"

pod=$(get_workload_pod "${wl1}")
write_checksum_data "${pod}" "compound-1" 1
pre_snap_s1=$(snapshot_msvol_partitions "${vol1}")
before=$(capture_state "${wl1}")

# Disconnect a remote member.
nqn=$(find_remote_member_nqn "${node}" "${vol1}") \
	|| die "Could not find remote NQN"
disconnect_nvmeof_subsystem "${node}" "${nqn}"

# Wait for degraded state.
elapsed=0
while [ "${elapsed}" -lt 60 ]; do
	active=$(get_msvol_field "${vol1}" '{.status.activeDevices}')
	[ "${active:-0}" -lt "${EXPECTED_DEVICES}" ] && break
	sleep 5
	elapsed=$((elapsed + 5))
done

# Wait for reconnection to start (rebuilding).
sleep 10

# Restart CSI node while rebuilding.
log "Restarting CSI node during rebuild"
restart_csi_node_on "${node}"

wait_csi_ready
wait_msvol_active_devices "${vol1}" 300 \
	|| die "RAID did not rebuild after compound disruption"
wait_writes_resume "${wl1}" "$(write_count "${before}")"

pod=$(get_workload_pod "${wl1}")
verify_checksum_data "${pod}" "compound-1" \
	|| fail "${TEST_NAME}: scenario 1 data corrupted"

after=$(capture_state "${wl1}")
assert_msvol_partitions_unchanged "${TEST_NAME}-scenario1" "${vol1}" "${pre_snap_s1}"
assert_no_interruption "${TEST_NAME}-rebuild-restart" "${before}" "${after}" "${vol1}"

# ==========================================================================
#  Scenario 2: Controller restart during CreateVolume
# ==========================================================================

log "=== Scenario 2: controller restart during create ==="
sc2_name="mesh-tcp-compound2-e2e"
wl2_name="compound-2"
pvc2="e2e-pvc-${wl2_name}"

cleanup_compound2() {
	delete_workload "${wl2_name}" 2>/dev/null || true
	delete_pvc "${pvc2}" 2>/dev/null || true
	delete_storageclass "${sc2_name}" 2>/dev/null || true
}

create_storageclass "${sc2_name}" "${REPLICA_COUNT}" "${STRIPE_WIDTH}"

# Start creating a workload.
create_workload "${wl2_name}" "${sc2_name}"

# Immediately restart the controller.
sleep 2
log "Restarting controller during CreateVolume"
restart_csi_controller

wait_csi_ready

# Wait for volume to eventually succeed.
wait_workload_ready "${wl2_name}" 600

vol2=$(get_pv_from_pvc "${pvc2}")
if [ -n "${vol2}" ]; then
	wait_msvol_phase "${vol2}" "Synced" 300 || true

	pod2=$(get_workload_pod "${wl2_name}")
	write_checksum_data "${pod2}" "compound-2" 1
	verify_checksum_data "${pod2}" "compound-2" \
		|| fail "${TEST_NAME}: scenario 2 data integrity failed"
	pass "${TEST_NAME}: CreateVolume survived controller restart"
else
	fail "${TEST_NAME}: volume not created after controller restart"
fi

cleanup_compound2

# ==========================================================================
#  Scenario 3: Network partition + CSI restart
# ==========================================================================

log "=== Scenario 3: network partition + CSI restart ==="
wl3=$(ensure_workload "compound-3")

node3=$(get_workload_node "${wl3}")
[ -z "${node3}" ] && die "Cannot determine workload node"

pvc3="e2e-pvc-${wl3}"
vol3=$(get_pv_from_pvc "${pvc3}")
[ -z "${vol3}" ] && die "Cannot determine PV name"

wait_msvol_active_devices "${vol3}" 180 || true

# Find remote node.
partition_nodes=$(get_msvol_partition_nodes "${vol3}")
remote3=""
for pn in ${partition_nodes}; do
	[ "${pn}" != "${node3}" ] && remote3="${pn}" && break
done
[ -z "${remote3}" ] && die "No remote partition node"

# Cleanup function for network restoration.
_compound3_node="${node3}"
_compound3_remote="${remote3}"
cleanup_compound3() {
	restore_network "${_compound3_node}" "${_compound3_remote}" 2>/dev/null || true
}
_TEST_CLEANUP_FN=cleanup_compound3

pod3=$(get_workload_pod "${wl3}")
write_checksum_data "${pod3}" "compound-3" 1
pre_snap_s3=$(snapshot_msvol_partitions "${vol3}")
before3=$(capture_state "${wl3}")

# Simultaneous disruptions.
simulate_network_partition "${node3}" "${remote3}"
restart_csi_node_on "${node3}"

wait_csi_ready

# Restore network after CSI recovers.
restore_network "${node3}" "${remote3}"

wait_msvol_active_devices "${vol3}" 300 || true
wait_writes_resume "${wl3}" "$(write_count "${before3}")"

pod3=$(get_workload_pod "${wl3}")
verify_checksum_data "${pod3}" "compound-3" \
	|| fail "${TEST_NAME}: scenario 3 data corrupted"

after3=$(capture_state "${wl3}")
assert_msvol_partitions_unchanged "${TEST_NAME}-scenario3" "${vol3}" "${pre_snap_s3}"
assert_no_interruption "${TEST_NAME}-net-part-restart" "${before3}" "${after3}" "${vol3}"
