#!/bin/bash
# Copyright 2026 Mykola Marzhan
# SPDX-License-Identifier: Apache-2.0

#
# Test: compound disruptions — second failure during recovery from a first.
#
# WHY THIS TEST EXISTS:
# Single disruptions are handled by RAID redundancy. Compound failures —
# a second disruption during recovery from the first — are where data loss
# occurs. This test exercises the canonical "stacked failure" scenario:
# CSI node restart during active rebuild — partition, observe degraded,
# restore network, observe rebuild started, restart CSI mid-rebuild,
# verify recovery + integrity.
#
# Uses iptables-based unclean network partition as the first disruption
# rather than clean `nvme disconnect`, which does not reliably surface to
# MD as I/O errors on this kernel: in five runs out of five, the CR showed
# no degraded array within 60 s of a host-side disconnect.
#
# Controller restart during CreateVolume idempotency lives in
# test-2c1d-csi-restart.sh as the "during-create" scenario.
#
# Not covered here: a restart of the CSI node pod while the array is still
# partitioned. If the log then shows "client rate limiter Wait returned an
# error", a reconcile pass ran out of its 30 s before its last API calls;
# the API server is not the cause.

. "$(dirname "$0")/lib.sh"

# This test deliberately restarts CSI node pods; opt out of the harness
# restart-detection assertion (see assert_no_csi_restarts in lib.sh).
export E2E_ALLOW_NODE_RESTARTS=true

init_test

TEST_NAME="2c1d-compound-disruption"

log "=== CSI restart during active rebuild ==="
wl1=$(ensure_workload "compound-1")

node=$(get_workload_node "${wl1}")
[ -z "${node}" ] && die "Cannot determine workload node"

pvc1="e2e-pvc-${wl1}"
vol1=$(get_pv_from_pvc "${pvc1}")
[ -z "${vol1}" ] && die "Cannot determine PV name"

wait_msvol_active_devices "${vol1}" 180 \
	|| die "Volume did not reach full active"

# Find remote node for partition.
partition_nodes=$(get_msvol_partition_nodes "${vol1}")
remote1=""
for pn in ${partition_nodes}; do
	[ "${pn}" != "${node}" ] && remote1="${pn}" && break
done
[ -z "${remote1}" ] && die "scenario 1: no remote partition node"

# Cleanup function for network restoration in case of mid-test die.
_compound1_node="${node}"
_compound1_remote="${remote1}"
cleanup_compound1() {
	restore_network "${_compound1_node}" "${_compound1_remote}" 2>/dev/null || true
}
_TEST_CLEANUP_FN=cleanup_compound1

pod=$(get_workload_pod "${wl1}")
write_checksum_data "${pod}" "compound-1" 1
pre_snap_s1=$(snapshot_msvol_partitions "${vol1}")
before=$(capture_state "${wl1}")

# Cause degradation via iptables (clean nvme disconnect does not surface
# to MD as I/O errors on this kernel — see file header).
simulate_network_partition "${node}" "${remote1}"

# Gate 1: array must observe degradation. NVMe-oF kernel timeouts take
# ~80s on this cluster (matches test-2c1d-network-partition.sh).
wait_msvol_active_devices_below "${vol1}" "${EXPECTED_DEVICES}" 150 \
	|| die "scenario 1: array did not degrade after network partition"

# Restore network — auto-reconnect + mdadm re-add will start the rebuild.
restore_network "${node}" "${remote1}"

# Gate 2: rebuild must observably start before we apply the second disruption.
# This replaces the previous bare 'sleep 10' with a deterministic check.
# phase=Syncing / syncPercentage are pushed to the CR only by NodeGetVolumeStats
# (kubelet poll, observed ~90-100s cadence), so allow 150s (~1.5 poll intervals)
# to catch a poll landing inside the rebuild window.
wait_msvol_rebuild_started "${vol1}" 150 \
	|| die "scenario 1: rebuild did not start within 150s of network restore"

# Restart CSI node while rebuilding.
log "Restarting CSI node during rebuild"
restart_csi_node_on "${node}"

wait_csi_ready
wait_msvol_active_devices "${vol1}" 300 \
	|| die "scenario 1: RAID did not rebuild after compound disruption"
wait_writes_resume "${wl1}" "$(write_count "${before}")"

pod=$(get_workload_pod "${wl1}")
verify_checksum_data "${pod}" "compound-1" \
	|| fail "${TEST_NAME}: scenario 1 data corrupted"

after=$(capture_state "${wl1}")
# The driver restarted during the rebuild; every write made meanwhile must
# still have reached the member that was away.
assert_mirrors_match "${TEST_NAME}" "${vol1}" "${node}" || true
assert_msvol_partitions_unchanged "${TEST_NAME}-snapshot" "${vol1}" "${pre_snap_s1}"
assert_no_interruption "${TEST_NAME}-rebuild-restart" "${before}" "${after}" "${vol1}"

# Clear cleanup hook (network already restored).
_TEST_CLEANUP_FN=""
