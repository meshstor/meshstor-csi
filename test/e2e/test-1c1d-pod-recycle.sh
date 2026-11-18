#!/bin/bash
# Copyright 2026 Mykola Marzhan
# SPDX-License-Identifier: Apache-2.0

#
# Test: rapid pod-recycle on a 1c1d RWO PVC stresses Stage/Unstage idempotency.
#
# WHY THIS TEST EXISTS:
# Stage idempotency and Unstage retry safety: an Unstage that clears
# Status.NodeName early lets a retried Unstage on the same volume fall into
# the destructive 'CR not found' branch, which removes local partitions of a
# still-live volume.
#
# The csi-sanity unit suite already covers single-binary retries. This
# e2e exercises real Unstage→Stage cycles by recycling the workload pod
# multiple times against the same PVC: every cycle scales the Deployment to
# 0 and back to 1 on the same node, one full NodeUnpublishVolume →
# NodeUnstageVolume → NodeStageVolume → NodePublishVolume round-trip. A pod
# delete is not enough: the Deployment starts the replacement on the same
# node before the old pod is gone, so kubelet keeps the volume staged and
# only unpublishes and publishes. If Unstage retry destruction was reachable
# in production under any race window, repeated recycle would break it (CR
# transitions, orphan partition removal, MD churn).
#
# Also exercises:
# - NodeStageVolume assembling the MD device again after each
#   NodeUnstageVolume stopped it.
# - Status.NodeName clear-and-set sequencing across retries: clear must
#   happen LAST, otherwise the next Stage's pre-checks see stale state.

. "$(dirname "$0")/lib.sh"
init_test

TEST_NAME="1c1d-pod-recycle"
SC_NAME="mesh-tcp-1c1d-recycle-e2e"
wl_name="1c1d-recycle"
pvc="e2e-pvc-${wl_name}"
RECYCLE_COUNT="${RECYCLE_COUNT:-3}"

cleanup_recycle() {
	delete_workload "${wl_name}" 2>/dev/null || true
	delete_pvc "${pvc}" 2>/dev/null || true
	delete_storageclass "${SC_NAME}" 2>/dev/null || true
}
_TEST_CLEANUP_FN=cleanup_recycle

snapshot_resources "before-${TEST_NAME}"

create_storageclass "${SC_NAME}" 1 1
create_workload "${wl_name}" "${SC_NAME}"
wait_pvc_bound "${pvc}"
wait_workload_ready "${wl_name}"

# Pin the pod to its node and start a replacement only once the old pod is
# gone, so every cycle below restages on the same node instead of relocating.
deploy="e2e-workload-${wl_name}"
node=$(get_workload_node "${wl_name}")
[ -z "${node}" ] && die "no node for the initial pod"
kubectl -n "${TEST_NAMESPACE}" patch deployment "${deploy}" --type merge \
	-p "{\"spec\":{\"strategy\":{\"type\":\"Recreate\",\"rollingUpdate\":null},\"template\":{\"spec\":{\"nodeSelector\":{\"kubernetes.io/hostname\":\"${node}\"}}}}}" >/dev/null \
	|| die "${TEST_NAME}: cannot pin the workload to ${node}"
wait_workload_ready "${wl_name}" 180 || die "${TEST_NAME}: workload not Ready after pinning it to ${node}"

initial_pod=$(get_workload_pod "${wl_name}")
[ -z "${initial_pod}" ] && die "no initial pod"
log "Initial pod ${initial_pod}"

# Seed data we will verify across every recycle.
write_checksum_data "${initial_pod}" "recycle-seed" 4
verify_checksum_data "${initial_pod}" "recycle-seed" \
	|| die "${TEST_NAME}: initial checksum failed"

vol_name=$(get_pv_from_pvc "${pvc}")
[ -z "${vol_name}" ] && die "PVC has no PV"
log "MeshStorVolume: ${vol_name}"

# Recycle the pod RECYCLE_COUNT times. Each cycle is:
#   scale to 0 → kubelet calls NodeUnpublishVolume → NodeUnstageVolume
#   → scale to 1 → NodeStageVolume → NodePublishVolume.
prev_pod="${initial_pod}"
for i in $(seq 1 "${RECYCLE_COUNT}"); do
	log "Recycle ${i}/${RECYCLE_COUNT}: scaling ${deploy} to 0 (pod ${prev_pod})"
	kubectl -n "${TEST_NAMESPACE}" scale deployment "${deploy}" --replicas=0 >/dev/null \
		|| die "${TEST_NAME}: scale to 0 failed on cycle ${i}"
	kubectl -n "${TEST_NAMESPACE}" wait --for=delete pod "${prev_pod}" --timeout=120s >/dev/null 2>&1 \
		|| die "${TEST_NAME}: pod ${prev_pod} not gone 120s after the scale to 0 (cycle ${i})"
	# NodeUnstageVolume stops the MD device: one still on the node means this
	# cycle never unstaged.
	waited=0
	while [ -n "$(find_volume_md_on_node "${node}" "${vol_name}" 2>/dev/null)" ]; do
		[ "${waited}" -lt 120 ] || die "${TEST_NAME}: MD device still on ${node} 120s after the pod left (cycle ${i}): not unstaged"
		sleep 2
		waited=$((waited + 2))
	done
	log "Recycle ${i}: unstaged on ${node}; scaling ${deploy} to 1"
	kubectl -n "${TEST_NAMESPACE}" scale deployment "${deploy}" --replicas=1 >/dev/null \
		|| die "${TEST_NAME}: scale to 1 failed on cycle ${i}"

	# Wait for the deployment to start a fresh pod and become Ready.
	log "Recycle ${i}: waiting for replacement pod"
	wait_workload_ready "${wl_name}" 180 \
		|| die "${TEST_NAME}: workload did not become Ready on cycle ${i}"

	new_pod=$(get_workload_pod "${wl_name}")
	[ -z "${new_pod}" ] && die "${TEST_NAME}: no replacement pod after cycle ${i}"
	if [ "${new_pod}" = "${prev_pod}" ]; then
		die "${TEST_NAME}: replacement pod has same name as old (cycle ${i})"
	fi
	log "Recycle ${i}: new pod ${new_pod}"

	# Volume CR must remain healthy (no orphan-partition deletion).
	wait_msvol_phase "${vol_name}" "Synced" 180 \
		|| die "${TEST_NAME}: volume not Synced after cycle ${i}"

	# Data integrity must survive.
	verify_checksum_data "${new_pod}" "recycle-seed" \
		|| die "${TEST_NAME}: data integrity broken on cycle ${i}"

	# Append cycle-specific data so successive cycles don't share the
	# write set (catches bugs where a stale partition is mounted).
	write_checksum_data "${new_pod}" "recycle-cycle-${i}" 1
	verify_checksum_data "${new_pod}" "recycle-cycle-${i}" \
		|| die "${TEST_NAME}: cycle-${i} write/verify failed"

	prev_pod="${new_pod}"
done

pass "${TEST_NAME}: ${RECYCLE_COUNT} pod recycles preserved data and volume health"

# Cumulative integrity: every cycle's data is still readable from the final pod.
final_pod=$(get_workload_pod "${wl_name}")
[ -z "${final_pod}" ] && die "no final pod for cumulative verify"
verify_checksum_data "${final_pod}" "recycle-seed" \
	|| fail "${TEST_NAME}: cumulative seed checksum"
for i in $(seq 1 "${RECYCLE_COUNT}"); do
	verify_checksum_data "${final_pod}" "recycle-cycle-${i}" \
		|| fail "${TEST_NAME}: cumulative cycle-${i} checksum"
done
pass "${TEST_NAME}: cumulative integrity across all cycles"

# Capture PV name BEFORE cleanup so we can wait for it to be fully deleted —
# PVC deletion triggers async controller-side DeleteVolume + reconciler
# partition removal, which takes longer than 'kubectl delete pvc' returns.
# Without the wait, the after-snapshot samples mid-cleanup state and the
# partition count still includes our partition.
pv_to_wait="${vol_name}"

cleanup_recycle

if [ -n "${pv_to_wait}" ]; then
	wait_pv_deleted "${pv_to_wait}" 120 \
		|| die "${TEST_NAME}: PV ${pv_to_wait} not deleted within 120s"
fi

snapshot_resources "after-${TEST_NAME}"
if assert_no_resource_leaks "before-${TEST_NAME}" "after-${TEST_NAME}"; then
	pass "${TEST_NAME}: no resource leaks"
else
	fail "${TEST_NAME}: resource leaks detected"
fi
