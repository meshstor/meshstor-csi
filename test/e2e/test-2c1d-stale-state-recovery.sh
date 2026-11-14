#!/bin/bash
# Copyright 2026 Mykola Marzhan
# SPDX-License-Identifier: Apache-2.0

#
# Test: driver recovery from CR/reality divergence.
#
# WHY THIS TEST EXISTS:
# In production, the physical state can diverge from what the CR reports:
# an operator manually stops an MD device, a process removes an NVMe-oF
# export, or a partition superblock gets wiped. The driver must detect
# and recover from these situations instead of crash-looping. This catches:
# - Driver crash-loop when MD device is unexpectedly stopped
# - Reconciler not re-exporting removed NVMe-oF targets
# - Driver panic on encountering a wiped partition superblock

. "$(dirname "$0")/lib.sh"
init_test

TEST_NAME="2c1d-stale-state-recovery"
wl_name="stale-recovery"
pvc="e2e-pvc-${wl_name}"

# ---------- cleanup ----------
cleanup_stale() {
	delete_workload "${wl_name}" 2>/dev/null || true
	delete_pvc "${pvc}" 2>/dev/null || true
}
_TEST_CLEANUP_FN=cleanup_stale

# ==========================================================================
#  Setup
# ==========================================================================

create_workload "${wl_name}"
wait_workload_ready "${wl_name}"

node=$(get_workload_node "${wl_name}")
[ -z "${node}" ] && die "Cannot determine workload node"

vol_name=$(get_pv_from_pvc "${pvc}")
[ -z "${vol_name}" ] && die "Cannot determine PV name"
wait_msvol_phase "${vol_name}" "Synced" 300 \
	|| die "Volume did not reach Synced phase"

pod=$(get_workload_pod "${wl_name}")
write_checksum_data "${pod}" "stale-recovery" 1

# ==========================================================================
#  Scenario 1: Remove NVMe-oF export on remote node
# ==========================================================================

log "=== Scenario 1: remove NVMe-oF export on remote node ==="

partition_nodes=$(get_msvol_partition_nodes "${vol_name}")
remote_node=""
for pn in ${partition_nodes}; do
	[ "${pn}" != "${node}" ] && remote_node="${pn}" && break
done

if [ -z "${remote_node}" ]; then
	log "SKIP: no remote partition node"
else
	before=$(capture_state "${wl_name}")
	pre_snap_s1=$(snapshot_msvol_partitions "${vol_name}")

	# Find and remove the remote node's meshstor NVMe-oF target subsystem
	# that serves the workload node. The target exports to each host
	# through its own subsystem, named <prefix>:<transport>:<target>:<host>,
	# so only the one ending in the workload node's name feeds its md array.
	target_subsys=$(exec_on_csi_pod "${remote_node}" \
		sh -c "ls /sys/kernel/config/nvmet/subsystems/ 2>/dev/null | grep meshstor | grep -- ':${node}\$' | head -1" \
		2>/dev/null) || target_subsys=""

	if [ -n "${target_subsys}" ]; then
		log "Removing NVMe-oF target on ${remote_node}: ${target_subsys}"

		# Disable the port link first, then remove the subsystem.
		exec_on_csi_pod "${remote_node}" \
			sh -c "for link in /sys/kernel/config/nvmet/ports/*/subsystems/${target_subsys}; do \
				[ -L \"\${link}\" ] && rm -f \"\${link}\"; \
			done 2>/dev/null" 2>/dev/null || true

		# Removing the port link drops the workload node's controller, so its
		# md array must lose this member. Without the drop nothing was cut
		# and the recovery below proves nothing.
		wait_msvol_active_devices_below "${vol_name}" "${EXPECTED_DEVICES}" 60 \
			|| die "${TEST_NAME}: md array kept all members within 60s after export removal"
		log "Active devices after export removal: $(get_msvol_field "${vol_name}" '{.status.activeDevices}')"

		# Wait for reconciler to re-export and rebuild. die (not log) so a
		# silent rebuild failure does not pass via local-only checksum match.
		wait_msvol_active_devices "${vol_name}" 300 \
			|| die "${TEST_NAME}: RAID did not fully rebuild within 300s after export removal"

		wait_writes_resume "${wl_name}" "$(write_count "${before}")"

		pod=$(get_workload_pod "${wl_name}")
		if verify_checksum_data "${pod}" "stale-recovery"; then
			pass "${TEST_NAME}: recovered from NVMe-oF export removal"
		else
			fail "${TEST_NAME}: data corrupted after export removal recovery"
		fi

		assert_msvol_partitions_unchanged "${TEST_NAME}-scenario1" "${vol_name}" "${pre_snap_s1}"
	else
		die "${TEST_NAME}: no meshstor NVMe-oF target for ${node} found on ${remote_node}"
	fi
fi

# ==========================================================================
#  Scenario 2: Wipe partition superblock on remote node
# ==========================================================================

log "=== Scenario 2: wipe partition superblock on remote ==="

# Wait for full sync from previous scenario.
wait_msvol_phase "${vol_name}" "Synced" 300 || true
pre_snap_s2=$(snapshot_msvol_partitions "${vol_name}")

if [ -n "${remote_node}" ]; then
	# Find the partition UUID on the remote node.
	remote_partition_uuid=""
	partition_count=$(kubectl get msvol "${vol_name}" \
		-o jsonpath='{range .status.partitions[*]}{.nodeID}{"\n"}{end}' 2>/dev/null \
		| grep -c . || echo 0)
	idx=0
	while [ "${idx}" -lt "${partition_count}" ]; do
		p_node=$(get_msvol_field "${vol_name}" "{.status.partitions[${idx}].nodeID}")
		if [ "${p_node}" = "${remote_node}" ]; then
			remote_partition_uuid=$(get_msvol_field "${vol_name}" "{.status.partitions[${idx}].partitionUUID}")
			break
		fi
		idx=$((idx + 1))
	done

	if [ -n "${remote_partition_uuid}" ]; then
		log "Wiping superblock of partition ${remote_partition_uuid} on ${remote_node}"
		exec_on_csi_pod "${remote_node}" \
			sh -c "wipefs -a /dev/disk/by-partuuid/${remote_partition_uuid} 2>/dev/null" \
			2>/dev/null || true

		# Give the driver time to detect the issue.
		sleep 30

		# The volume should continue on the local member.
		pod=$(get_workload_pod "${wl_name}")
		if [ -n "${pod}" ]; then
			count=$(kubectl exec -n "${TEST_NAMESPACE}" "${pod}" -c writer -- \
				sh -c 'wc -l < /volume/writes.log 2>/dev/null || echo 0' 2>/dev/null) || count=0
			if [ "${count}" -gt 0 ]; then
				log "Writes continuing on local member: ${count}"
			else
				log "  WARNING: writes may have stalled"
			fi
		fi

		# Verify local data intact.
		pod=$(get_workload_pod "${wl_name}")
		if [ -n "${pod}" ] && verify_checksum_data "${pod}" "stale-recovery"; then
			pass "${TEST_NAME}: local data intact after remote superblock wipe"
		else
			fail "${TEST_NAME}: data corrupted after remote superblock wipe"
		fi

		# Verify driver is not crash-looping.
		sleep 10
		csi_pod=$(kubectl get pods -n "${CSI_NAMESPACE}" -l "${CSI_NODE_SELECTOR}" \
			--field-selector="spec.nodeName=${node}" \
			-o jsonpath='{.items[0].metadata.name}' 2>/dev/null) || true
		if [ -n "${csi_pod}" ]; then
			restarts=$(kubectl get pod -n "${CSI_NAMESPACE}" "${csi_pod}" \
				-o jsonpath='{.status.containerStatuses[?(@.name=="csi-plugin")].restartCount}' \
				2>/dev/null) || restarts=0
			if [ "${restarts:-0}" -gt 2 ]; then
				fail "${TEST_NAME}: CSI pod crash-looping (${restarts} restarts)"
			else
				pass "${TEST_NAME}: CSI pod stable after superblock wipe"
			fi
		fi

		# After a wipe, the partition set must still be consistent (count and
		# distinctness preserved). The driver may either replace the wiped
		# partition or re-sync RAID metadata in place; both are valid recoveries,
		# so do not require the snapshot to change.
		assert_msvol_partition_set_consistent "${TEST_NAME}-scenario2" "${vol_name}"
	else
		log "SKIP: no remote partition UUID found"
	fi
else
	log "SKIP: no remote node available"
fi

# ---------- cleanup ----------
cleanup_stale
