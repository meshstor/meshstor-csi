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

# This test drains worker nodes, which evicts the controller StatefulSet pod
# scheduled there (the PDB allows one disruption at a time). The StatefulSet
# recreates the pod with the same name but a new UID. Opt out of controller
# restart-detection. The node DaemonSet is skipped by --ignore-daemonsets, so
# node restart-detection stays on.
export E2E_ALLOW_CONTROLLER_RESTARTS=true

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
		untaint_node "${n}" 2>/dev/null || true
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
#  Scenario 1: Drain staging node — pod relocates to a no-partition node
# ==========================================================================
#
# Expected driver behavior: a fresh local partition is created on the new
# staging node, and the partition that lived on the drained node is retired,
# so the partition set converges to EXPECTED_DEVICES partitions on
# EXPECTED_DEVICES distinct nodes excluding the drained node.

log "=== Scenario 1: drain staging node, pod must relocate to a no-partition node ==="

# Force the rescheduled pod onto a node that does not yet host a partition for
# this volume. Taint every other partition holder so the scheduler has only
# no-partition nodes available. Taint (not cordon) keeps Spec.Unschedulable
# false on these nodes, so the driver does not mark them PreferredDrainSource.
extra_partition_holders=""
for pn in $(get_msvol_partition_nodes "${vol_name}"); do
	if [ "${pn}" != "${original_node}" ]; then
		taint_node "${pn}"
		extra_partition_holders="${extra_partition_holders} ${pn}"
	fi
done

drain_node "${original_node}"

wait_pod_on_different_node "${wl_name}" "${original_node}" 300
wait_workload_ready "${wl_name}" 300

new_node=$(get_workload_node "${wl_name}")
log "Workload rescheduled to ${new_node}"

# Pod must have landed on a node that did NOT previously host a partition.
case " $(echo "${pre_snap_s1}" | awk '{print $1}' | tr '\n' ' ')" in
*" ${new_node} "*)
	fail "${TEST_NAME}-scenario1: pod relocated to existing partition holder ${new_node}; cannot exercise replace path"
	;;
esac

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

# Wait for full convergence: phase=Synced, EXPECTED_DEVICES kernel members,
# AND EXPECTED_DEVICES CR partitions. wait_msvol_active_devices alone is not
# enough — kernel members hit the target before the orphan CR entry on the
# drained node is retired.
#
# Keep the drained node cordoned across the heal: the driver's
# PreferredDrainSource signal is Spec.Unschedulable, so uncordoning before
# the replacement Probe fires drops the priority-3 hit and falls through to
# latency-based selection, which picks the cross-rack peer instead of the
# drained node. Undrain only after the replacement has converged.
wait_msvol_heal "${vol_name}" 300 \
	|| die "${TEST_NAME}-scenario1: volume did not heal after staging node drain"

# Undrain and restore scheduling on the tainted partition holders now that
# the steady-state partition set has converged.
undrain_node "${original_node}"
for n in ${extra_partition_holders}; do
	untaint_node "${n}"
done

assert_msvol_partition_nodes_excludes "${TEST_NAME}-scenario1" "${vol_name}" "${original_node}"
assert_msvol_partition_nodes_includes "${TEST_NAME}-scenario1" "${vol_name}" "${new_node}"
assert_msvol_partition_set_consistent "${TEST_NAME}-scenario1" "${vol_name}"

# ==========================================================================
#  Scenario 2: Drain new staging node — pod relocates to existing holder
# ==========================================================================
#
# Expected driver behavior: pod lands on a node that already hosts a partition
# for this volume, no new partition is created, and the briefly-drained
# partition is preserved (undrain happens well within MemberMissingTimeout),
# so the partition set is unchanged.

log "=== Scenario 2: drain new staging node, pod must relocate to existing partition holder ==="

scenario1_staging="${new_node}"
partition_nodes_pre_s2=$(get_msvol_partition_nodes "${vol_name}")
pre_snap_s2=$(snapshot_msvol_partitions "${vol_name}")
log "Pre-drain partition snapshot:"
echo "${pre_snap_s2}" | while IFS= read -r line; do log "  ${line}"; done

# Force the rescheduled pod onto a node that already hosts a partition.
# Taint every node that is neither the staging node (about to be drained)
# nor a partition holder, so only existing holders remain schedulable.
# Taint (not cordon) keeps Spec.Unschedulable false on these nodes, so
# the driver does not mark them PreferredDrainSource.
no_partition_nodes=""
all_nodes=$(kubectl get nodes -o jsonpath='{.items[*].metadata.name}')
for n in ${all_nodes}; do
	if [ "${n}" = "${scenario1_staging}" ]; then
		continue
	fi
	case " ${partition_nodes_pre_s2} " in
	*" ${n} "*) ;;
	*)
		taint_node "${n}"
		no_partition_nodes="${no_partition_nodes} ${n}"
		;;
	esac
done

drain_node "${scenario1_staging}"

wait_pod_on_different_node "${wl_name}" "${scenario1_staging}" 300
wait_workload_ready "${wl_name}" 300

post_node=$(get_workload_node "${wl_name}")
log "Workload rescheduled to ${post_node}"

# Pod must have landed on an existing partition holder.
assert_msvol_partition_nodes_includes "${TEST_NAME}-scenario2" "${vol_name}" "${post_node}"

post_pod=$(get_workload_pod "${wl_name}")
[ -z "${post_pod}" ] && die "No running pod after second drain"

verify_checksum_data "${post_pod}" "pre-drain" \
	|| fail "${TEST_NAME}-scenario2: data corrupted after second drain"

# Undrain quickly (well within MemberMissingTimeout) so the drained partition
# is preserved instead of being retired.
undrain_node "${scenario1_staging}"
for n in ${no_partition_nodes}; do
	untaint_node "${n}"
done

wait_msvol_heal "${vol_name}" 300 \
	|| die "${TEST_NAME}-scenario2: volume did not heal after second drain"

assert_msvol_partitions_unchanged "${TEST_NAME}-scenario2" "${vol_name}" "${pre_snap_s2}"

# The drains evict the shared workload's pod too. Leave it writing again: the
# next test may look up its node at once, and a resource snapshot taken while
# its volume is down counts that volume's md array as a leak afterwards.
if [ -n "${E2E_WORKLOAD:-}" ]; then
	wait_workload_ready "${E2E_WORKLOAD}"
fi

# ---------- cleanup ----------
cleanup_drain
