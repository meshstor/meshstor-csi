#!/bin/bash
# Copyright 2026 Mykola Marzhan
# SPDX-License-Identifier: Apache-2.0

#
# Test: volume survives kubectl drain (standard Kubernetes maintenance).
#
# WHY THIS TEST EXISTS:
# Operators drain nodes weekly for OS updates, kernel patches, and hardware
# maintenance. kubectl drain evicts pods, triggering NodeUnstageVolume and
# reschedule to another node. This is the standard Kubernetes maintenance
# path and exercises CSI interaction with the kubelet's volume manager.
# Existing cordon-based tests skip the drain protocol. This test catches:
# - NodeUnstageVolume failing under drain pressure (concurrent evictions)
# - Volume not re-staging on the new node after drain
# - Data loss through the drain -> reschedule -> restage cycle
# - RAID degradation when a partition holder is drained

. "$(dirname "$0")/lib.sh"
init_test

TEST_NAME="2c1d-node-drain"
wl_name="drain-test"
pvc="e2e-pvc-${wl_name}"

# ---------- cleanup ----------
cleanup_drain() {
	local all_nodes
	all_nodes=$(kubectl get nodes -o jsonpath='{.items[*].metadata.name}' 2>/dev/null)
	for n in ${all_nodes}; do
		kubectl uncordon "${n}" 2>/dev/null || true
	done
	delete_workload "${wl_name}" 2>/dev/null || true
	delete_pvc "${pvc}" 2>/dev/null || true
}
_TEST_CLEANUP_FN=cleanup_drain

# ==========================================================================
#  Setup
# ==========================================================================

create_workload "${wl_name}"
wait_workload_ready "${wl_name}"

original_node=$(get_workload_node "${wl_name}")
[ -z "${original_node}" ] && die "Cannot determine workload node"
log "Workload on node ${original_node}"

vol_name=$(get_pv_from_pvc "${pvc}")
[ -z "${vol_name}" ] && die "Cannot determine PV name"
wait_msvol_phase "${vol_name}" "Synced" 300 \
	|| die "Volume did not reach Synced phase"

pod=$(get_workload_pod "${wl_name}")
write_checksum_data "${pod}" "pre-drain" 1

pre_snap_s1=$(snapshot_msvol_partitions "${vol_name}")
log "Pre-drain partition snapshot:"
echo "${pre_snap_s1}" | while IFS= read -r line; do log "  ${line}"; done

pre_writes=$(kubectl exec -n "${TEST_NAMESPACE}" "${pod}" -c writer -- \
	sh -c 'wc -l < /volume/writes.log 2>/dev/null || echo 0' 2>/dev/null) || pre_writes=0
log "Writes before drain: ${pre_writes}"

# ==========================================================================
#  Scenario 1: Drain the staging node
# ==========================================================================

log "=== Scenario 1: drain staging node ==="
drain_node "${original_node}"

wait_pod_on_different_node "${wl_name}" "${original_node}" 300
wait_workload_ready "${wl_name}" 300

new_node=$(get_workload_node "${wl_name}")
log "Workload rescheduled to ${new_node}"

new_pod=$(get_workload_pod "${wl_name}")
[ -z "${new_pod}" ] && die "No running pod after drain"

# Verify data integrity.
if verify_checksum_data "${new_pod}" "pre-drain"; then
	pass "${TEST_NAME}: data intact after staging node drain"
else
	fail "${TEST_NAME}: data corrupted after staging node drain"
fi

# Verify writes resumed.
post_writes=$(kubectl exec -n "${TEST_NAMESPACE}" "${new_pod}" -c writer -- \
	sh -c 'wc -l < /volume/writes.log 2>/dev/null || echo 0' 2>/dev/null) || post_writes=0
if [ "${post_writes}" -ge "${pre_writes}" ]; then
	pass "${TEST_NAME}: writes resumed after drain (${pre_writes} -> ${post_writes})"
else
	fail "${TEST_NAME}: writes lost after drain"
fi

# Verify CR is clean.
phase=$(get_msvol_field "${vol_name}" '{.status.phase}')
if [ "${phase}" = "Synced" ]; then
	log "  OK: volume phase=Synced after drain"
else
	log "  INFO: volume phase=${phase} after drain (may still be rebuilding)"
fi

# Undrain for next scenario.
undrain_node "${original_node}"

wait_msvol_active_devices "${vol_name}" 300 \
	|| die "${TEST_NAME}: RAID did not reach full active after undrain"

# Default invariant: driver preserved the partition across drain+undrain.
# If observed driver behavior is "replace instead of preserve", swap this
# block for:
#   assert_msvol_partition_nodes_excludes "${TEST_NAME}-scenario1" "${vol_name}" "${original_node}"
#   assert_msvol_partition_set_consistent "${TEST_NAME}-scenario1" "${vol_name}"
assert_msvol_partitions_unchanged "${TEST_NAME}-scenario1" "${vol_name}" "${pre_snap_s1}"

# ==========================================================================
#  Scenario 2: Drain a remote partition holder
# ==========================================================================

log "=== Scenario 2: drain partition holder ==="

# Wait for full sync after undrain.
wait_msvol_active_devices "${vol_name}" 300 || true

partition_nodes=$(get_msvol_partition_nodes "${vol_name}")
staging_node=$(get_workload_node "${wl_name}")
remote_part_node=""
for pn in ${partition_nodes}; do
	if [ "${pn}" != "${staging_node}" ]; then
		remote_part_node="${pn}"
		break
	fi
done

if [ -z "${remote_part_node}" ]; then
	log "SKIP: no remote partition node to drain"
else
	pre_snap_s2=$(snapshot_msvol_partitions "${vol_name}")
	before=$(capture_state "${wl_name}")
	log "Pre-drain: ${before}"

	drain_node "${remote_part_node}"

	# Volume should remain operational — RAID degrades but I/O continues.
	sleep 10
	active=$(get_msvol_field "${vol_name}" '{.status.activeDevices}')
	log "Active devices after partition holder drain: ${active}"

	wait_writes_resume "${wl_name}" "$(write_count "${before}")"

	undrain_node "${remote_part_node}"

	# Wait for RAID rebuild.
	wait_msvol_active_devices "${vol_name}" 300 || true

	after=$(capture_state "${wl_name}")
	log "Post-drain: ${after}"

	# Verify data.
	drain_pod=$(get_workload_pod "${wl_name}")
	verify_checksum_data "${drain_pod}" "pre-drain" \
		|| fail "${TEST_NAME}: data corrupted after partition holder drain"

	assert_no_interruption "${TEST_NAME}-partition-drain" "${before}" "${after}" "${vol_name}"
	assert_msvol_partitions_unchanged "${TEST_NAME}-scenario2" "${vol_name}" "${pre_snap_s2}"
fi

# ---------- cleanup ----------
cleanup_drain
