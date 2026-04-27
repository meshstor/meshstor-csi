#!/bin/bash
# Copyright 2026 Mykola Marzhan
# SPDX-License-Identifier: Apache-2.0

#
# Test: I/O continues without errors during degraded RAID state.
#
# WHY THIS TEST EXISTS:
# The whole point of RAID1 replication is fault tolerance - if one member
# fails, I/O should continue uninterrupted using the surviving members.
# The existing test-2c1d-member-reconnection.sh test focuses on reconnection
# and rebuild. This test focuses on the degraded window itself: the period
# between a member failing and the array being rebuilt. During this window,
# every write must succeed, every read must return correct data, and the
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

# ---------- disconnect a remote member ----------
nqn=$(find_remote_member_nqn "${node}" "${vol_name}") \
	|| die "Could not find a remote NVMe-oF subsystem"
log "Disconnecting: ${nqn}"
disconnect_nvmeof_subsystem "${node}" "${nqn}"

# Wait for RAID to detect degraded state.
log "Waiting for degraded state..."
elapsed=0
while [ "${elapsed}" -lt 60 ]; do
	active=$(get_msvol_field "${vol_name}" '{.status.activeDevices}')
	active="${active:-0}"
	if [ "${active}" -lt "${EXPECTED_DEVICES}" ]; then
		log "RAID degraded: ${active}/${EXPECTED_DEVICES} active"
		break
	fi
	sleep 5
	elapsed=$((elapsed + 5))
done

# ---------- verify I/O during degraded window ----------
# The key assertion: writes continue without errors while degraded.
pod=$(get_workload_pod "${wl}")
[ -z "${pod}" ] && die "Workload pod disappeared during degraded state"

degraded_ok=true

error_count=$(kubectl logs -n "${TEST_NAMESPACE}" "${pod}" -c writer 2>/dev/null \
	| grep -c "write failed" 2>/dev/null) || error_count=0
prev_errors=$(kubectl logs -n "${TEST_NAMESPACE}" "${pod}" -c writer --previous 2>/dev/null \
	| grep -c "write failed" 2>/dev/null) || prev_errors=0
error_count=$((error_count + prev_errors))
if [ "${error_count}" -gt 0 ]; then
	log "  FAIL: ${error_count} persistent write failure(s) detected during degraded state"
	degraded_ok=false
fi

# Verify writes are still progressing.
pre_count=$(write_count "${before}")
sleep 5
current_count=$(kubectl exec -n "${TEST_NAMESPACE}" "${pod}" -c writer -- \
	sh -c 'wc -l < /volume/writes.log 2>/dev/null || echo 0' 2>/dev/null) || current_count=0
if [ "${current_count}" -gt "${pre_count}" ]; then
	log "Writes progressing during degraded state: ${pre_count} -> ${current_count}"
else
	log "  FAIL: writes not progressing during degraded state"
	degraded_ok=false
fi

# Verify write gaps during degraded state stay within acceptable bounds.
if gap_output=$(detect_write_gaps "${pod}" "${pre_count}" "${current_count}"); then
	log "  OK: no write gaps > ${GAP_THRESHOLD}s during degraded state"
else
	# Use DEGRADED_GAP_THRESHOLD for degraded state (more lenient).
	degraded_gaps=$(echo "${gap_output}" | awk -F'=' '{split($2,a,"s"); if(a[1]>'"${DEGRADED_GAP_THRESHOLD}"') print}')
	if [ -n "${degraded_gaps}" ]; then
		log "  FAIL: write gaps > ${DEGRADED_GAP_THRESHOLD}s during degraded state:"
		echo "${degraded_gaps}" | while IFS= read -r line; do log "    ${line}"; done
		degraded_ok=false
	else
		log "  OK: write gaps within degraded threshold (${DEGRADED_GAP_THRESHOLD}s)"
	fi
fi

# Verify marker data is intact.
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

# ---------- wait for rebuild ----------
wait_msvol_active_devices "${vol_name}" 300 \
	|| die "RAID did not rebuild to ${EXPECTED_DEVICES} active devices"

wait_writes_resume "${wl}" "$(write_count "${before}")"

after=$(capture_state "${wl}")
log "Post-rebuild: ${after}"

# Verify checksum data survived degraded period + rebuild.
pod=$(get_workload_pod "${wl}")
verify_checksum_data "${pod}" "degraded-io" \
	|| fail "${TEST_NAME}: checksum data corrupted after degraded + rebuild"

assert_msvol_partitions_unchanged "${TEST_NAME}" "${vol_name}" "${pre_snap}"
assert_no_interruption "${TEST_NAME}" "${before}" "${after}" "${vol_name}"
