#!/bin/bash
# Copyright 2026 Mykola Marzhan
# SPDX-License-Identifier: Apache-2.0

#
# Test: data persists across two back-to-back migrations and the partition
#       set stays consistent (count == replicaCount, no duplicates) after
#       both legs.
#
# WHY THIS TEST EXISTS:
# When a 2c1d pod moves to a node with no prior state for this volume,
# NodeStageVolume on the new node imports both prior holders via NVMe-oF
# and creates a fresh local partition (csi_node.go calls
# CreateLocalPartitions whenever HasAllLocalPartitions is false -- this
# happens unconditionally for managed pods, the manage-check at L192-223
# only WARNs, it does not gate creation). The new local is added to the
# array as an idle spare; the next Probe sees an excess member and runs
# initiateReplaceMember (internal/volume/replacement.go) which issues
# mdadm --replace against the slowest remote, marking that candidate
# StateReplacing while the new local rebuilds into its slot as
# StateSyncing.
#
# Test design (two-phase):
#  1. Cross-node migration A -> C. Verify the canonical mid-rebuild
#     CR shape "Replacing Synced Syncing" appears, proving the
#     replacement state machine fired. Do NOT wait for sync to finish.
#  2. Round-trip migration C -> A. Wait for the array to fully heal.
#     The exact post-migration UUIDs depend on which remote was picked
#     by FindFaultyOrSlowestPartition (latency-based, non-deterministic),
#     so we assert only the count invariant: ${EXPECTED_DEVICES}
#     partitions on ${EXPECTED_DEVICES} distinct nodes.
#
# This test catches:
# - NodeUnstageVolume not properly stopping the MD array (blocks restage).
# - NVMe-oF imports from one or both prior holders failing on a node that
#   never held this volume before.
# - RAID assembly failure on a node that never held this volume before.
# - XFS mount failing due to unclean journal from the previous node.
# - Data corruption / loss across the cross-node hop or the round-trip.
# - initiateReplaceMember not firing for the excess-member-after-migration
#   case (no "Replacing Synced Syncing" transient observed).
# - Replacement leaking past replicaCount, contaminating downstream
#   leak detectors that rely on partition counts being correct.

. "$(dirname "$0")/lib.sh"
init_test

TEST_NAME="2c1d-data-persistence-across-nodes"
SC_NAME="mesh-tcp-2c1d-cross-node-e2e"
wl_name="cross-node"
pvc="e2e-pvc-${wl_name}"
MMT=60 # driver-enforced floor for memberMissingTimeout (internal/k8s/types.go)

# ---------- cleanup ----------
cleanup_cross_node() {
	# Uncordon all nodes in case we exit early.
	all_nodes=$(kubectl get nodes -o jsonpath='{.items[*].metadata.name}' 2>/dev/null)
	for n in ${all_nodes}; do
		kubectl uncordon "${n}" 2>/dev/null || true
	done
	delete_workload "${wl_name}" 2>/dev/null || true
	delete_pvc "${pvc}" 2>/dev/null || true
	delete_storageclass "${SC_NAME}" 2>/dev/null || true
}
_TEST_CLEANUP_FN=cleanup_cross_node

# ---------- create workload and write marker ----------
# Use a larger-than-default volume so the new local partition created on
# the cross-node migration takes long enough to rebuild that the
# transient "Synced Synced Syncing" shape is observable from the CR
# status (the default 5Gi can finish rebuilding faster than the Probe
# loop propagates state through the CR on a fast NVMe-RDMA cluster).
#
# Capped at 12Gi (not 16Gi): at replicaCount=2/stripeWidth=1 the per-
# partition size equals the full capacity and must fit a single
# sector-matched drive's free space on each holder. When the harness
# selects the smaller-capacity sector size (e.g. a ~13.4Gi 512-LBS drive
# rather than the spacious 4096-LBS drive), 16Gi has nowhere to land and
# CreateVolume rejects it with FailedPrecondition; 12Gi still fits with
# ~10% headroom while staying slow enough to rebuild observably.
# The cross-node hop leaves a partition behind on the intermediate node: the
# replacement it started is cancelled two seconds later by the round-trip, so
# its target never joins the array and stays a CR-only orphan in StateCreated.
# isReclaimableOrphan (internal/volume/replacement.go) reclaims a StateCreated
# orphan only once memberMissingTimeout has elapsed, so the suite default of
# 900s would make the round-trip heal below a 15-minute wall-clock wait. A
# test-owned StorageClass at the 60s floor exercises exactly the same retire
# path on the same schedule, minus the wait.
create_storageclass "${SC_NAME}" "${REPLICA_COUNT}" "${STRIPE_WIDTH}" "" "" "" "${MMT}"
create_workload "${wl_name}" "${SC_NAME}" "12Gi"
wait_workload_ready "${wl_name}"

original_node=$(get_workload_node "${wl_name}")
[ -z "${original_node}" ] && die "Cannot determine workload node"
log "Workload running on node ${original_node}"

# Get the volume name and partition nodes.
vol_name=$(get_pv_from_pvc "${pvc}")
[ -z "${vol_name}" ] && die "Cannot determine PV name from PVC"
log "Volume: ${vol_name}"

wait_msvol_phase "${vol_name}" "Synced" 300 \
	|| die "Volume did not reach Synced phase"

partition_nodes=$(get_msvol_partition_nodes "${vol_name}")
log "Partition nodes: ${partition_nodes}"

# Snapshot the pre-migration partition set. Logged for forensic value
# only -- the post-migration UUIDs are non-deterministic (the remote
# replacement candidate is latency-selected), so we cannot assert
# pre==post. The round-trip phase asserts only the count invariant.
pre_snap=$(snapshot_msvol_partitions "${vol_name}")
log "Pre-migration partition snapshot: $(echo "${pre_snap}" | tr '\n' ';')"

pod=$(get_workload_pod "${wl_name}")
marker="CROSS_NODE_NO_PART_$(date +%s)"
log "Writing marker: ${marker}"
kubectl exec -n "${TEST_NAMESPACE}" "${pod}" -c writer -- \
	sh -c "echo '${marker}' > /volume/marker.txt"

# Record write count.
pre_writes=$(kubectl exec -n "${TEST_NAMESPACE}" "${pod}" -c writer -- \
	sh -c 'wc -l < /volume/writes.log 2>/dev/null || echo 0' 2>/dev/null) || pre_writes=0
log "Writes before reschedule: ${pre_writes}"
write_checksum_data "${pod}" "cross-node" 1

# ---------- force reschedule to a node WITHOUT any partitions ----------
# Cordon the original node + all partition nodes so the pod lands on a
# node that has no local partition for this volume.
nodes_to_cordon="${original_node}"
for pn in ${partition_nodes}; do
	# Avoid duplicates (original_node might already be a partition node).
	case " ${nodes_to_cordon} " in
	*" ${pn} "*) ;;
	*) nodes_to_cordon="${nodes_to_cordon} ${pn}" ;;
	esac
done

# Verify there is at least one schedulable node left.
all_nodes=$(kubectl get nodes -o jsonpath='{.items[*].metadata.name}')
remaining=""
for n in ${all_nodes}; do
	case " ${nodes_to_cordon} " in
	*" ${n} "*) ;;
	*) remaining="${remaining} ${n}" ;;
	esac
done
[ -z "${remaining}" ] && die "No schedulable nodes would remain after cordoning - need at least 1 node without partitions"

log "Cordoning nodes: ${nodes_to_cordon}"
for n in ${nodes_to_cordon}; do
	cordon_node "${n}"
done

log "Deleting pod to trigger reschedule"
kubectl delete pod -n "${TEST_NAMESPACE}" "${pod}" --grace-period=0

# Wait for pod to appear on a different node.
wait_pod_on_different_node "${wl_name}" "${original_node}" 300
wait_workload_ready "${wl_name}" 300

new_node=$(get_workload_node "${wl_name}")
log "Workload rescheduled to node ${new_node}"

# Verify the new node has no partition for this volume.
has_partition=false
for pn in ${partition_nodes}; do
	if [ "${pn}" = "${new_node}" ]; then
		has_partition=true
		break
	fi
done
if [ "${has_partition}" = "true" ]; then
	fail "${TEST_NAME}: pod landed on partition node ${new_node} - expected a non-partition node"
fi

# ---------- verify data ----------
new_pod=$(get_workload_pod "${wl_name}")
[ -z "${new_pod}" ] && die "No running pod on new node"

read_marker=$(kubectl exec -n "${TEST_NAMESPACE}" "${new_pod}" -c writer -- \
	sh -c 'cat /volume/marker.txt 2>/dev/null || echo MISSING') || read_marker="ERROR"

if [ "${read_marker}" = "${marker}" ]; then
	pass "${TEST_NAME}: marker intact after reschedule to non-partition node"
else
	fail "${TEST_NAME}: marker mismatch - wrote '${marker}', read '${read_marker}'"
fi

# Verify all RAID members are remote imports on the non-partition node.
assert_nvmeof_connections "${new_node}" "${vol_name}" "${REPLICA_COUNT}" \
	|| fail "${TEST_NAME}: expected ${REPLICA_COUNT} remote NVMe-oF connections"

# Verify a node that exported its partition to the old owner removed that export
# before it exported the partition to the new owner: while both exist, an old
# owner that still runs and the new one can write the same partition.
while read -r exporter partition_uuid; do
	[ "${exporter}" = "${original_node}" ] && continue
	order=$(partition_export_order "${exporter}" "${partition_uuid}")
	if [ "${order}" = "removed-first" ]; then
		pass "${TEST_NAME}: ${exporter} removed the old export of ${partition_uuid} before adding the new one"
	else
		fail "${TEST_NAME}: ${exporter} did not log a removal before each new export of ${partition_uuid} (${order})"
	fi
done <<<"${pre_snap}"

# Verify checksum data integrity.
verify_checksum_data "${new_pod}" "cross-node" \
	|| fail "${TEST_NAME}: checksum data corrupted after cross-node reschedule"

# Verify old writes survived.
post_writes=$(kubectl exec -n "${TEST_NAMESPACE}" "${new_pod}" -c writer -- \
	sh -c 'wc -l < /volume/writes.log 2>/dev/null || echo 0' 2>/dev/null) || post_writes=0
if [ "${post_writes}" -ge "${pre_writes}" ]; then
	pass "${TEST_NAME}: writes.log preserved across nodes (${pre_writes} -> ${post_writes})"
else
	fail "${TEST_NAME}: writes.log lost - ${pre_writes} before, ${post_writes} after"
fi

# Verify the replacement state machine fired before we trigger the round-
# trip. After the new local on ${new_node} is added to the MD array as an
# idle spare (raid_disks already at replicaCount=2), the next Probe detects
# the excess member and runs initiateReplaceMember in
# internal/volume/replacement.go: it issues `mdadm --replace` against the
# slowest remote and logs "partition replacement initiated".
#
# We assert on that durable log line, NOT on the transient CR shape
# "Replacing Synced Syncing". The new local's kernel "Syncing" state only
# reaches the CR via NodeGetVolumeStats sampling, but on a fast NVMe-RDMA
# cluster the member rebuilds Spare->Synced in ~2s -- between two NGV polls --
# so "Syncing" is never observable even when the replacement provably ran.
# The Probe loop writes the log line the instant `mdadm --replace` succeeds
# and it persists, so it is a deterministic signal that the excess-member
# replacement engaged. We deliberately do NOT wait_msvol_heal here -- leaving
# the rebuild in flight is the point: the round-trip phase below runs against
# the mid-replacement state.
log "Verifying cross-node replacement fired (log: 'partition replacement initiated' on ${new_node})..."
if wait_replacement_initiated "${vol_name}" "${new_node}" 120; then
	pass "${TEST_NAME}-cross-node: initiateReplaceMember fired for the new local on ${new_node}"
else
	fail "${TEST_NAME}-cross-node: no 'partition replacement initiated' for ${vol_name} on ${new_node} within 120s"
fi

# ---------- round-trip: migrate back to original node ----------
log "Testing round-trip migration back to original node"
for n in ${nodes_to_cordon}; do
	uncordon_node "${n}"
done

# Cordon all nodes except the original.
for n in ${all_nodes}; do
	if [ "${n}" != "${original_node}" ]; then
		cordon_node "${n}"
	fi
done

kubectl delete pod -n "${TEST_NAMESPACE}" "${new_pod}" --grace-period=0
wait_pod_on_different_node "${wl_name}" "${new_node}" 300
wait_workload_ready "${wl_name}" 300

rt_node=$(get_workload_node "${wl_name}")
log "Round-trip: workload back on ${rt_node}"

rt_pod=$(get_workload_pod "${wl_name}")
verify_checksum_data "${rt_pod}" "cross-node" \
	|| fail "${TEST_NAME}: checksum data corrupted after round-trip"

# Workload is back on ${original_node}, whose local partition went stale
# while the volume lived on the cross-node host. The host-local revival path
# (reviveHostLocalOrphan) zeroes that stale partition, re-adds it as a spare,
# and the reconciler relocates a remote member onto it via mdadm --replace;
# the evicted remote reaches StateDeleting and the reconciler tears down its
# NVMe-oF target + on-disk partition. The final partition set therefore has
# count == EXPECTED_DEVICES on EXPECTED_DEVICES distinct nodes, one of which
# MUST be the workload node (a local replica is re-established). WHICH remote
# is retained (and the exact UUID set) depends on FindFaultyOrSlowestPartition's
# latency ranking and is not deterministic.
#
# This also waits out the partition cleanup on the intermediate node: the
# reconciler removes the on-disk partition BEFORE reaping its CR entry
# (RemoveLocalPartition, then CleanupLocalVolumeCR), so partitions ==
# EXPECTED_DEVICES is reached only once no stale partition is left on any
# disk. The gate is the ${MMT}s memberMissingTimeout plus a Probe tick, or a
# 12Gi rebuild when the round-trip cannot reuse the host's own member; 300s
# leaves both several times over.
wait_msvol_heal "${vol_name}" 300 \
	|| {
		fail "${TEST_NAME}-roundtrip: partition set did not stabilise within 300s"
		exit 1
	}
assert_msvol_partition_set_consistent "${TEST_NAME}-roundtrip" "${vol_name}"

# Locality regression guard: after the round-trip the workload node MUST hold a
# local replica again. Before the host-local revival fix, the stale local
# partition was left as an un-retired Missing orphan and both replicas stayed
# remote -- the volume wedged at partitions=EXPECTED_DEVICES+1 with no local
# copy. The fix revives the host orphan and relocates a remote onto it, so
# ${rt_node} must appear in the healed partition set.
if ! snapshot_msvol_partition_nodes "${vol_name}" | grep -qx "${rt_node}"; then
	healed_nodes=$(snapshot_msvol_partition_nodes "${vol_name}" | tr '\n' ' ')
	fail "${TEST_NAME}-roundtrip: no local replica on workload node ${rt_node} after heal (partition nodes: ${healed_nodes})"
	exit 1
fi
pass "${TEST_NAME}-roundtrip: host locality re-established on ${rt_node}"

pass "${TEST_NAME}: round-trip migration data intact"

# Uncordon for cleanup.
for n in ${all_nodes}; do
	kubectl uncordon "${n}" 2>/dev/null || true
done

# ---------- cleanup ----------
delete_workload "${wl_name}"
delete_pvc "${pvc}"
