#!/bin/bash
# Copyright 2026 Mykola Marzhan
# SPDX-License-Identifier: Apache-2.0
#
# Test: shared-workload pod migration to a non-partition node retires the
#       resulting excess remote member.
#
# WHY THIS TEST EXISTS:
# When a 2c1d shared-workload pod migrates to a node that holds NO partition
# for this volume, the driver must (a) create a new local partition on the
# new owner (required so unmanaged-pod eviction works after a network loss)
# and (b) retire one of the now-excess remote members so status.partitions
# returns to replicaCount=2. This is the only path in the e2e suite that
# exercises initiateReplaceMember in internal/volume/replacement.go -- the
# replicaCount>=2 "mdadm --replace" flow triggered by an excess member.
# Other 2c1d tests either avoid creating a new local (data-persistence-
# across-nodes asserts partitions unchanged), trigger replacement via wipefs
# (stale-state-recovery), or use replicaCount=1 and run the fail+remove
# path (1c1d/1c2d relocation).
#
# WHICH excess remote gets retired is chosen by FindFaultyOrSlowestPartition
# in internal/volume/raid_lifecycle.go: PreferredDrainSource (cordoned/
# unhealthy) wins, then the slowest network path. Once the cordons are lifted
# both surviving holders are equally eligible, so the dropped node is non-
# deterministic; the relocation tests cover the cordoned-source preference.
# This test therefore asserts only the count invariant and that a new local
# materialised on the new owner -- not which prior holder was dropped.
#
# Regressions here (count > replicaCount) contaminate the baseline of the
# next test's leak detector (FATAL preconditions fail).

. "$(dirname "$0")/lib.sh"
init_test

TEST_NAME="2c1d-shared-workload-migration"
wl_name="${E2E_WORKLOAD:-shared}"
pvc="e2e-pvc-${wl_name}"

# ---------- cleanup ----------
cleanup_shared_migration() {
	all_nodes=$(kubectl get nodes -o jsonpath='{.items[*].metadata.name}' 2>/dev/null)
	for n in ${all_nodes}; do
		kubectl uncordon "${n}" 2>/dev/null || true
	done
}
_TEST_CLEANUP_FN=cleanup_shared_migration

# ---------- ensure shared workload exists and is ready ----------
if ! kubectl get pvc -n "${TEST_NAMESPACE}" "${pvc}" >/dev/null 2>&1; then
	die "${TEST_NAME}: shared PVC ${pvc} missing; run under orchestrated mode (all.sh)"
fi
wait_workload_ready "${wl_name}" 300

original_node=$(get_workload_node "${wl_name}")
[ -z "${original_node}" ] && die "${TEST_NAME}: cannot determine workload node"
log "Shared workload running on node ${original_node}"

vol_name=$(get_pv_from_pvc "${pvc}")
[ -z "${vol_name}" ] && die "${TEST_NAME}: cannot determine PV name from PVC"
log "Volume: ${vol_name}"

wait_msvol_phase "${vol_name}" "Synced" 300 \
	|| die "${TEST_NAME}: volume did not reach Synced phase before migration"

pre_snap=$(snapshot_msvol_partitions "${vol_name}")
pre_count=$(echo "${pre_snap}" | grep -c . || true)
if [ "${pre_count}" != "${EXPECTED_DEVICES}" ]; then
	die "${TEST_NAME}: precondition failed: partitions=${pre_count}, expected=${EXPECTED_DEVICES}"
fi
log "Pre-migration partition snapshot:"
echo "${pre_snap}" | while IFS= read -r line; do log "  ${line}"; done

# ---------- force migration to a node WITHOUT any partitions ----------
# To actually exercise the stale-partition-leak path, the pod must land on
# a node that has no existing partition for this volume. Otherwise the
# migration is benign: the driver just re-mounts on an existing partition
# node and never creates a new local partition.
partition_nodes=$(get_msvol_partition_nodes "${vol_name}")
log "Partition nodes: ${partition_nodes}"

nodes_to_cordon="${original_node}"
for pn in ${partition_nodes}; do
	case " ${nodes_to_cordon} " in
	*" ${pn} "*) ;;
	*) nodes_to_cordon="${nodes_to_cordon} ${pn}" ;;
	esac
done

all_nodes=$(kubectl get nodes -o jsonpath='{.items[*].metadata.name}')
remaining=""
for n in ${all_nodes}; do
	case " ${nodes_to_cordon} " in
	*" ${n} "*) ;;
	*) remaining="${remaining} ${n}" ;;
	esac
done
if [ -z "${remaining}" ]; then
	die "${TEST_NAME}: no non-partition nodes available to migrate onto (need >=${EXPECTED_DEVICES}+1 nodes)"
fi

log "Cordoning workload + partition nodes: ${nodes_to_cordon}"
for n in ${nodes_to_cordon}; do
	cordon_node "${n}"
done

pod=$(get_workload_pod "${wl_name}")
log "Deleting pod ${pod} to trigger reschedule"
kubectl delete pod -n "${TEST_NAMESPACE}" "${pod}" --grace-period=0

wait_pod_on_different_node "${wl_name}" "${original_node}" 300
wait_workload_ready "${wl_name}" 300

new_node=$(get_workload_node "${wl_name}")
log "Shared workload rescheduled to node ${new_node}"
for pn in ${partition_nodes}; do
	if [ "${pn}" = "${new_node}" ]; then
		fail "${TEST_NAME}: pod landed on a pre-existing partition node (${new_node}); cordoning logic failed to force non-partition landing"
	fi
done

# ---------- uncordon so auto-heal can tear down the stale partition ----------
for n in ${nodes_to_cordon}; do
	uncordon_node "${n}"
done

# ---------- assert heal: phase Synced, activeDevices full, AND partition set is correct ----------
wait_msvol_heal "${vol_name}" 300 \
	|| {
		fail "${TEST_NAME}: did not heal within 300s"
		exit 1
	}

assert_msvol_partition_set_consistent "${TEST_NAME}" "${vol_name}" \
	|| exit 1
# new_node had no partition before migration; its presence in the set proves
# a fresh local was created (the precondition for initiateReplaceMember to
# fire). Whether original_node retained its partition or was dropped is
# latency-driven and intentionally not asserted -- see header comment.
assert_msvol_partition_nodes_includes "${TEST_NAME}" "${vol_name}" "${new_node}" \
	|| exit 1

post_snap=$(snapshot_msvol_partitions "${vol_name}")
if [ "${pre_snap}" = "${post_snap}" ]; then
	fail "${TEST_NAME}: expected partition relocation, snapshot unchanged"
	exit 1
fi
pass "${TEST_NAME}: excess remote retired after migration to non-partition node"
