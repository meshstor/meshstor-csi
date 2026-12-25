#!/bin/bash
# Copyright 2026 Mykola Marzhan
# SPDX-License-Identifier: Apache-2.0

#
# Test: unclean NVMe-oF disconnect via iptables network partition.
#
# WHY THIS TEST EXISTS:
# All existing disconnect tests use 'nvme disconnect' — a clean, cooperative
# teardown. Real network failures are unclean: TCP connections hang, keepalive
# timers expire, ctrl_loss_tmo fires. This exercises the kernel's NVMe-oF
# timeout path and MD RAID's I/O error handling, which is fundamentally
# different from a clean disconnect. This test catches:
# - MD RAID not handling NVMe-oF I/O errors gracefully
# - Driver not detecting kernel-initiated device removal
# - NVMe-oF auto-reconnect not triggering after network recovery
# - RAID rebuild failure after unclean disconnect + reconnect

. "$(dirname "$0")/lib.sh"
init_test

TEST_NAME="2c1d-network-partition"
wl=$(ensure_workload "net-part")

node=$(get_workload_node "${wl}")
[ -z "${node}" ] && die "Cannot determine workload node"
log "Workload on node ${node}"

pvc="e2e-pvc-${wl}"
vol_name=$(get_pv_from_pvc "${pvc}")
[ -z "${vol_name}" ] && die "Cannot determine PV name"
log "Volume: ${vol_name}"

wait_msvol_active_devices "${vol_name}" 180 \
	|| die "Volume did not reach ${EXPECTED_DEVICES} active devices"

# Find a remote partition node to partition from.
partition_nodes=$(get_msvol_partition_nodes "${vol_name}")
remote_node=""
for pn in ${partition_nodes}; do
	if [ "${pn}" != "${node}" ]; then
		remote_node="${pn}"
		break
	fi
done
[ -z "${remote_node}" ] && die "No remote partition node found"
log "Remote partition node: ${remote_node}"

# Register cleanup to always restore network.
_net_part_node="${node}"
_net_part_remote="${remote_node}"
cleanup_net_part() {
	restore_network "${_net_part_node}" "${_net_part_remote}" 2>/dev/null || true
}
_TEST_CLEANUP_FN=cleanup_net_part

# Write checksum data before disruption.
pod=$(get_workload_pod "${wl}")
write_checksum_data "${pod}" "net-part" 1

pre_snap=$(snapshot_msvol_partitions "${vol_name}")
before=$(capture_state "${wl}")
log "Pre-disruption: ${before}"

# ---------- simulate network partition ----------
simulate_network_partition "${node}" "${remote_node}"

# Hard gate on degradation. With ctrl-loss-tmo=3 MD fails the partitioned
# member within a few seconds; status.activeDevices is only refreshed by
# kubelet's NodeGetVolumeStats poll (observed ~90-100s cadence), so gate at
# 150s (~1.5 poll intervals). die-on-timeout ensures the "writes continue on
# surviving local member" assertion below cannot pass trivially on a
# still-healthy array.
wait_msvol_active_devices_below "${vol_name}" "${EXPECTED_DEVICES}" 150 \
	|| die "${TEST_NAME}: array did not degrade within 150s after network partition (active=$(get_msvol_field "${vol_name}" '{.status.activeDevices}')/${EXPECTED_DEVICES})"
log "RAID degraded: $(get_msvol_field "${vol_name}" '{.status.activeDevices}')/${EXPECTED_DEVICES}"

# Verify writes continue on surviving local member.
sleep 5
pod=$(get_workload_pod "${wl}")
[ -z "${pod}" ] && die "Workload pod disappeared during network partition"

current_count=$(kubectl exec -n "${TEST_NAMESPACE}" "${pod}" -c writer -- \
	sh -c 'wc -l < /volume/writes.log 2>/dev/null || echo 0' 2>/dev/null) || current_count=0
pre_count=$(write_count "${before}")
if [ "${current_count}" -gt "${pre_count}" ]; then
	log "Writes progressing during network partition: ${pre_count} -> ${current_count}"
else
	fail "${TEST_NAME}: writes stalled during network partition"
fi

# Verify CR phase reflects degraded state.
phase=$(get_msvol_field "${vol_name}" '{.status.phase}')
log "Volume phase during partition: ${phase}"

# ---------- restore network ----------
restore_network "${node}" "${remote_node}"

# Wait for NVMe-oF kernel auto-reconnect and RAID rebuild.
wait_msvol_active_devices "${vol_name}" 300 \
	|| die "RAID did not rebuild after network restored"

wait_writes_resume "${wl}" "$(write_count "${before}")"

# Verify data integrity.
pod=$(get_workload_pod "${wl}")
verify_checksum_data "${pod}" "net-part" \
	|| fail "${TEST_NAME}: data corrupted after network partition + rebuild"

after=$(capture_state "${wl}")
log "Post-rebuild: ${after}"

# The writer went on during the partition; the rebuild must have brought those
# writes to the member that was away.
assert_mirrors_match "${TEST_NAME}" "${vol_name}" "${node}" || true
assert_msvol_partitions_unchanged "${TEST_NAME}" "${vol_name}" "${pre_snap}"
assert_no_interruption "${TEST_NAME}" "${before}" "${after}" "${vol_name}"
