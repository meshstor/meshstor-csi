#!/bin/bash
# Copyright 2026 Mykola Marzhan
# SPDX-License-Identifier: Apache-2.0

#
# Test: all remote NVMe-oF members disconnected, local partition survives.
#
# WHY THIS TEST EXISTS:
# In a RAID1 array with replicaCount=2, one partition is local and one is
# remote (imported via NVMe-oF). If the remote member is lost - due to
# network partition, remote node crash, or NVMe-oF transport failure - the
# array must continue serving I/O from the single local partition alone.
# This is the worst-case degradation for a 2-copy volume: running on bare
# minimum with zero redundancy. The driver must:
# - Keep the MD array running with just the local device
# - Continue serving reads and writes without errors
# - Automatically reconnect when the remote comes back
# - Rebuild the array to restore redundancy
#
# test-2c1d-raid-degraded-io disconnects one member. This test disconnects ALL
# remote members, which is a harsher scenario that tests the local-only
# survival path. This catches:
# - MD RAID failing when all remote devices are removed simultaneously
# - NVMe-oF reconnection logic not handling multiple disconnects
# - Array stuck in failed state (won't recover even when remotes return)

. "$(dirname "$0")/lib.sh"
init_test

TEST_NAME="2c1d-nvmeof-all-remotes-disconnect"
wl=$(ensure_workload "all-remote-dc")

node=$(get_workload_node "${wl}")
[ -z "${node}" ] && die "Cannot determine workload node"
log "Workload on node ${node}"

pvc="e2e-pvc-${wl}"
vol_name=$(get_pv_from_pvc "${pvc}")
[ -z "${vol_name}" ] && die "Cannot determine PV name from PVC"
log "Volume: ${vol_name}"

# Wait for full sync.
wait_msvol_active_devices "${vol_name}" 180 \
	|| die "Volume did not reach ${EXPECTED_DEVICES} active devices"

# Precondition: this test covers the "local partition survives" path. It
# requires the workload node to hold one of the partitions. If the scheduler
# placed the pod on a non-partition node, the disconnect loop below would
# remove ALL members and we would drift into the zero-member-survival path
# covered by test-2c1d-nvmeof-all-remotes-disconnect-remote-only.sh. Fail
# loud rather than silently exercising the wrong scenario.
partition_nodes=$(kubectl get msvol "${vol_name}" \
	-o jsonpath='{.status.partitions[*].nodeID}' 2>/dev/null)
case " ${partition_nodes} " in
*" ${node} "*)
	log "Workload on partition node ${node} (partitions: ${partition_nodes})"
	;;
*)
	die "${TEST_NAME}: workload on ${node} but partitions on [${partition_nodes}]; this test needs a local partition on the workload node"
	;;
esac

pre_snap=$(snapshot_msvol_partitions "${vol_name}")
before=$(capture_state "${wl}")
log "Pre-disruption: ${before}"

pod_pre=$(get_workload_pod "${wl}")
write_checksum_data "${pod_pre}" "all-remotes-dc" 1

# ---------- disconnect ALL remote members ----------
disconnect_count=0
for remote_node in ${partition_nodes}; do
	[ "${remote_node}" = "${node}" ] && continue

	nqns=$(exec_on_csi_pod "${node}" \
		sh -c "cat /sys/class/nvme/*/subsysnqn 2>/dev/null" \
		| grep "meshstor.*:${remote_node}:" || true)

	for nqn in ${nqns}; do
		log "Disconnecting remote from ${remote_node}: ${nqn}"
		disconnect_nvmeof_subsystem "${node}" "${nqn}" || true
		disconnect_count=$((disconnect_count + 1))
	done
done

expected_disconnect=$((EXPECTED_DEVICES - 1))
[ "${disconnect_count}" -eq "${expected_disconnect}" ] \
	|| die "${TEST_NAME}: expected to disconnect ${expected_disconnect} remote(s) (EXPECTED_DEVICES=${EXPECTED_DEVICES} minus 1 local), got ${disconnect_count}"
log "Disconnected ${disconnect_count} remote NVMe-oF subsystem(s)"

# Wait for RAID to observe the degraded (not zero-member) state: exactly
# EXPECTED_DEVICES-1 active. Without this precise check, a buggy driver that
# drops the local member alongside the remotes would still satisfy active<=1.
log "Waiting for RAID to report degraded state (${expected_disconnect} active)..."
elapsed=0
while [ "${elapsed}" -lt 60 ]; do
	active=$(get_msvol_field "${vol_name}" '{.status.activeDevices}')
	active="${active:-0}"
	if [ "${active}" = "${expected_disconnect}" ]; then
		log "RAID running on local partition only: ${active} active device(s)"
		break
	fi
	sleep 5
	elapsed=$((elapsed + 5))
done

# ---------- verify I/O on local partition alone ----------
sleep 5
pod=$(get_workload_pod "${wl}")
[ -z "${pod}" ] && die "Workload pod disappeared"

local_ok=true

error_count=$(kubectl logs -n "${TEST_NAMESPACE}" "${pod}" -c writer 2>/dev/null \
	| grep -c "write failed" 2>/dev/null) || error_count=0
prev_errors=$(kubectl logs -n "${TEST_NAMESPACE}" "${pod}" -c writer --previous 2>/dev/null \
	| grep -c "write failed" 2>/dev/null) || prev_errors=0
error_count=$((error_count + prev_errors))
if [ "${error_count}" -gt 0 ]; then
	log "  FAIL: ${error_count} persistent write failure(s) on local-only array"
	local_ok=false
fi

pre_count=$(write_count "${before}")
current_count=$(kubectl exec -n "${TEST_NAMESPACE}" "${pod}" -c writer -- \
	sh -c 'wc -l < /volume/writes.log 2>/dev/null || echo 0' 2>/dev/null) || current_count=0

if [ "${current_count}" -gt "${pre_count}" ]; then
	log "Writes progressing on local partition: ${pre_count} -> ${current_count}"
else
	log "  FAIL: writes stalled on local-only array"
	local_ok=false
fi

if [ "${local_ok}" = true ]; then
	pass "${TEST_NAME}: I/O continues on local partition alone"
else
	fail "${TEST_NAME}: I/O errors on local-only array"
fi

# ---------- wait for auto-reconnect and rebuild ----------
wait_msvol_active_devices "${vol_name}" 300 \
	|| die "RAID did not rebuild to ${EXPECTED_DEVICES} active devices"

wait_writes_resume "${wl}" "$(write_count "${before}")"

after=$(capture_state "${wl}")
log "Post-rebuild: ${after}"

pod_post=$(get_workload_pod "${wl}")
verify_checksum_data "${pod_post}" "all-remotes-dc" \
	|| fail "${TEST_NAME}: checksum data corrupted after all-remote disconnect + rebuild"

assert_msvol_partitions_unchanged "${TEST_NAME}" "${vol_name}" "${pre_snap}"
assert_no_interruption "${TEST_NAME}" "${before}" "${after}" "${vol_name}"
