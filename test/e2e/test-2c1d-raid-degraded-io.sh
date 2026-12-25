#!/bin/bash
# Copyright 2026 Mykola Marzhan
# SPDX-License-Identifier: Apache-2.0

#
# Test: I/O continues without errors during degraded RAID state.
#
# WHY THIS TEST EXISTS:
# The whole point of RAID1 replication is fault tolerance - if one member
# fails, I/O should continue uninterrupted using the surviving members.
# This test focuses on the degraded window itself: the period between a
# member failing and the array being rebuilt. During this window, every
# write must succeed, every read must return correct data, and the
# application must see zero errors. This catches:
# - MD RAID not handling device removal gracefully (I/O errors bubble up)
# - XFS panic on degraded array (mount goes read-only)
# - Write errors during the degraded-to-rebuild transition
# - Data corruption: marker written before failure must read correctly after
# - Faulty device not being properly removed from the array

. "$(dirname "$0")/lib.sh"
init_test

TEST_NAME="2c1d-raid-degraded-io"
wl=$(ensure_workload "degraded-io")

node=$(get_workload_node "${wl}")
[ -z "${node}" ] && die "Cannot determine workload node"
log "Workload on node ${node}"

pvc="e2e-pvc-${wl}"
vol_name=$(get_pv_from_pvc "${pvc}")
[ -z "${vol_name}" ] && die "Cannot determine PV name from PVC"
log "Volume: ${vol_name}"

# Wait for initial sync.
wait_msvol_active_devices "${vol_name}" 180 \
	|| die "Volume did not reach ${EXPECTED_DEVICES} active devices"
wait_msvol_phase "${vol_name}" "Synced" 300 \
	|| die "Volume did not reach Synced phase"

# Resolve the remote partition node and register iptables cleanup BEFORE any
# disruption. The reconciler re-imports clean disconnects within TickInterval
# (10s) and the kubelet polls .status.activeDevices on a 60s cadence, so a
# plain `nvme disconnect` rarely leaves an observable degraded window. An
# iptables DROP blocks the reconciler's reconnect too, holding the array
# degraded long enough to actually exercise the degraded-mode I/O path. The
# cleanup function MUST be installed before simulate_network_partition: if the
# test aborts mid-run with rules in place, the next test in the suite loses
# NVMe-oF connectivity and the shared-volume heal guard fails on the wrong
# test.
partition_nodes=$(get_msvol_partition_nodes "${vol_name}")
remote_node=""
for pn in ${partition_nodes}; do
	if [ "${pn}" != "${node}" ]; then
		remote_node="${pn}"
		break
	fi
done
[ -z "${remote_node}" ] && die "No remote partition node found for ${vol_name}"
log "Remote partition node: ${remote_node}"

cleanup_degraded_io_test() {
	restore_network "${node}" "${remote_node}" 2>/dev/null || true
}
_TEST_CLEANUP_FN=cleanup_degraded_io_test

# Write a marker before disruption to verify data integrity.
pod=$(get_workload_pod "${wl}")
marker="DEGRADED_IO_MARKER_$(date +%s)"
kubectl exec -n "${TEST_NAMESPACE}" "${pod}" -c writer -- \
	sh -c "echo '${marker}' > /volume/degraded-marker.txt"
log "Marker written: ${marker}"
write_checksum_data "${pod}" "degraded-io" 1

pre_snap=$(snapshot_msvol_partitions "${vol_name}")
before=$(capture_state "${wl}")
log "Pre-disruption: ${before}"

# ---------- partition the remote member ----------
simulate_network_partition "${node}" "${remote_node}"

# Hard gate on degradation. ctrl-loss-tmo=3 + fast_io_fail_tmo=1 means MD
# fails the member within ~3s, but Status.activeDevices is only refreshed by
# NodeGetVolumeStats, driven by the kubelet volume-stats poll. That poll's
# observed cadence is ~90-100s (not the nominal 60s), so the CR can lag the
# real degradation by nearly a full poll interval. Gate at 150s to cover ~1.5
# poll intervals; die-on-timeout is the whole reason this test stopped being a
# no-op against a healthy array.
wait_msvol_active_devices_below "${vol_name}" "${EXPECTED_DEVICES}" 150 \
	|| die "Array did not enter degraded state within 150s after network partition"
log "Array is degraded; beginning degraded-window assertions"

# ---------- verify I/O during degraded window ----------
pod=$(get_workload_pod "${wl}")
[ -z "${pod}" ] && die "Workload pod disappeared during degraded state"

degraded_ok=true

# Baseline error count and write count AT the moment degradation is confirmed
# (not from `before`, which is pre-disconnect and includes the 0-90s gate).
degraded_errors=$(kubectl logs -n "${TEST_NAMESPACE}" "${pod}" -c writer 2>/dev/null \
	| grep -c "write failed" 2>/dev/null) || degraded_errors=0
degraded_write_baseline=$(kubectl exec -n "${TEST_NAMESPACE}" "${pod}" -c writer -- \
	sh -c 'wc -l < /volume/writes.log 2>/dev/null || echo 0' 2>/dev/null) || degraded_write_baseline=0
log "Degraded-window baselines: errors=${degraded_errors} writes=${degraded_write_baseline}"

# Write checksum data INSIDE the degraded window. This is the only thing that
# exercises the write-intent bitmap + resync path: writes that land only on
# the surviving member while degraded must replicate to the recovered member
# after rebuild. Writing before the disconnect (as the original test did)
# proves nothing about this path.
write_checksum_data "${pod}" "degraded-io-during" 1

# Let writes accumulate so the progress check has a meaningful sample.
sleep 15

current_count=$(kubectl exec -n "${TEST_NAMESPACE}" "${pod}" -c writer -- \
	sh -c 'wc -l < /volume/writes.log 2>/dev/null || echo 0' 2>/dev/null) || current_count=0

# New errors since degradation was confirmed.
current_errors=$(kubectl logs -n "${TEST_NAMESPACE}" "${pod}" -c writer 2>/dev/null \
	| grep -c "write failed" 2>/dev/null) || current_errors=0
new_errors=$((current_errors - degraded_errors))
if [ "${new_errors}" -gt 0 ]; then
	log "  FAIL: ${new_errors} write failure(s) during degraded window"
	degraded_ok=false
fi

# Writes must be progressing through the degraded window.
if [ "${current_count}" -gt "${degraded_write_baseline}" ]; then
	log "Writes progressing during degraded state: ${degraded_write_baseline} -> ${current_count}"
else
	log "  FAIL: writes not progressing during degraded state"
	degraded_ok=false
fi

# Gap detection over the confirmed-degraded window. The lenient
# DEGRADED_GAP_THRESHOLD is intentional: a partition + ctrl-loss timeout can
# stall the writer for up to a few seconds on the first I/O after failover.
if gap_output=$(detect_write_gaps "${pod}" "${degraded_write_baseline}" "${current_count}"); then
	log "  OK: no write gaps > ${GAP_THRESHOLD}s during degraded state"
else
	degraded_gaps=$(echo "${gap_output}" | awk -F'=' '{split($2,a,"s"); if(a[1]>'"${DEGRADED_GAP_THRESHOLD}"') print}')
	if [ -n "${degraded_gaps}" ]; then
		log "  FAIL: write gaps > ${DEGRADED_GAP_THRESHOLD}s during degraded state:"
		echo "${degraded_gaps}" | while IFS= read -r line; do log "    ${line}"; done
		degraded_ok=false
	else
		log "  OK: write gaps within degraded threshold (${DEGRADED_GAP_THRESHOLD}s)"
	fi
fi

# Verify marker data is intact (sanity probe; reads almost certainly hit page
# cache so this only catches catastrophic failures like XFS going read-only).
read_marker=$(kubectl exec -n "${TEST_NAMESPACE}" "${pod}" -c writer -- \
	sh -c 'cat /volume/degraded-marker.txt 2>/dev/null || echo MISSING') || read_marker="ERROR"
if [ "${read_marker}" != "${marker}" ]; then
	log "  FAIL: marker corrupted during degraded state - wrote '${marker}', read '${read_marker}'"
	degraded_ok=false
fi

if [ "${degraded_ok}" = true ]; then
	pass "${TEST_NAME}: I/O uninterrupted during degraded state"
else
	fail "${TEST_NAME}: I/O errors during degraded state"
fi

# ---------- restore network and wait for rebuild ----------
restore_network "${node}" "${remote_node}"

wait_msvol_active_devices "${vol_name}" 300 \
	|| die "RAID did not rebuild to ${EXPECTED_DEVICES} active devices"

wait_writes_resume "${wl}" "$(write_count "${before}")"

after=$(capture_state "${wl}")
log "Post-rebuild: ${after}"

# Verify both checksum blobs: the pre-disconnect blob proves data survived
# the event, the degraded-window blob that writes made meanwhile did. One
# member serves those reads. Comparing the mirrors proves the resync path
# brought the writes to the recovered member.
pod=$(get_workload_pod "${wl}")
verify_checksum_data "${pod}" "degraded-io" \
	|| fail "${TEST_NAME}: pre-disruption data corrupted after degraded + rebuild"
verify_checksum_data "${pod}" "degraded-io-during" \
	|| fail "${TEST_NAME}: degraded-window data corrupted after rebuild"
assert_mirrors_match "${TEST_NAME}" "${vol_name}" "${node}" || true

assert_msvol_partitions_unchanged "${TEST_NAME}" "${vol_name}" "${pre_snap}"
assert_no_interruption "${TEST_NAME}" "${before}" "${after}" "${vol_name}"
