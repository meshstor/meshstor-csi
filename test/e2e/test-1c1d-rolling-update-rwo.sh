#!/bin/bash
# Copyright 2026 Mykola Marzhan
# SPDX-License-Identifier: Apache-2.0

#
# Test: rolling-update overlap on a single-replica RWO Deployment.
#
# WHY THIS TEST EXISTS:
# A NodePublishVolume that mounts the MD device itself rejects the new
# pod's mount during a rolling update with NotFound, because the same MD
# device is already mounted at the old pod's target_path. The
# Stage/Publish split makes this case Just Work — Stage's FS mount lives
# at staging_target_path; Publish bind-mounts to per-pod target_path, so
# two pods on the same node can both publish.
#
# This test pins a 1-replica Deployment to a single node, mutates the pod
# template to force a new ReplicaSet, and asserts the new pod reaches
# Running while the old pod is still Terminating. With the default
# RollingUpdate strategy on a 1-replica deployment, kubelet creates the
# new pod first (maxSurge=1, maxUnavailable=0 after rounding) — exactly
# the multi-pod-same-node case this test guards.

. "$(dirname "$0")/lib.sh"
init_test

TEST_NAME="1c1d-rolling-update-rwo"
SC_NAME="mesh-tcp-1c1d-rolling-e2e"
wl_name="1c1d-rolling"
pvc="e2e-pvc-${wl_name}"
deploy="e2e-workload-${wl_name}"

cleanup_rolling() {
	delete_workload "${wl_name}" 2>/dev/null || true
	delete_pvc "${pvc}" 2>/dev/null || true
	delete_storageclass "${SC_NAME}" 2>/dev/null || true
}
_TEST_CLEANUP_FN=cleanup_rolling

# Pick the first schedulable worker node so we can pin the deployment and
# force the rolling update to land the new pod on the same node as the old.
target_node=$(kubectl get nodes \
	-l '!node-role.kubernetes.io/control-plane' \
	-o jsonpath='{.items[0].metadata.name}' 2>/dev/null)
if [ -z "${target_node}" ]; then
	target_node=$(kubectl get nodes -o jsonpath='{.items[0].metadata.name}')
fi
[ -z "${target_node}" ] && die "could not pick a target node"
log "Pinning workload to ${target_node}"

snapshot_resources "before-${TEST_NAME}"

create_storageclass "${SC_NAME}" 1 1
create_workload "${wl_name}" "${SC_NAME}" "" "${target_node}"
wait_pvc_bound "${pvc}"
wait_workload_ready "${wl_name}"

# Capture PV name early so we can wait for full cleanup before the
# after-snapshot. PVC delete returns immediately but controller-side
# DeleteVolume + partition reconciliation is async (~10-30s).
pv_to_wait=$(get_pv_from_pvc "${pvc}")

old_pod=$(get_workload_pod "${wl_name}")
[ -z "${old_pod}" ] && die "no initial pod"
log "Initial pod ${old_pod} on ${target_node}"

# Trigger a rolling update by patching the pod template. RollingUpdate strategy
# (default) with replicas=1 → maxSurge=1, maxUnavailable=0 → kubelet creates
# the new pod first while the old one is still serving — the overlap shape we
# need to verify.
log "Triggering rolling update via env-var patch"
kubectl -n "${TEST_NAMESPACE}" patch deploy "${deploy}" --type=json -p='[
  {"op":"add","path":"/spec/template/spec/containers/0/env","value":[{"name":"FORCE_ROLLOUT","value":"v2"}]}
]' >/dev/null || die "failed to patch deployment"

# Watch for a new pod (different name from old_pod) to reach Running on the
# same node. Without the Stage/Publish split, this hangs in ContainerCreating
# because the new pod's NodePublishVolume sees the MD device mounted at the
# old pod's target_path and rejects with NotFound.
log "Waiting for new pod to reach Running (max 180s)"
new_pod=""
elapsed=0
while [ "${elapsed}" -lt 180 ]; do
	candidates=$(kubectl -n "${TEST_NAMESPACE}" get pod \
		-l "app=${deploy}" \
		-o jsonpath='{range .items[*]}{.metadata.name} {.status.phase}{"\n"}{end}' 2>/dev/null)
	while read -r pod_name pod_phase; do
		[ -z "${pod_name}" ] && continue
		if [ "${pod_name}" != "${old_pod}" ] && [ "${pod_phase}" = "Running" ]; then
			new_pod="${pod_name}"
			break 2
		fi
	done <<<"${candidates}"
	sleep 3
	elapsed=$((elapsed + 3))
done

if [ -z "${new_pod}" ]; then
	log "DIAGNOSTIC: pod listing"
	kubectl -n "${TEST_NAMESPACE}" get pod -l "app=${deploy}" -o wide >&2 || true
	log "DIAGNOSTIC: pod events"
	kubectl -n "${TEST_NAMESPACE}" describe pod -l "app=${deploy}" 2>&1 | tail -60 >&2 || true
	fail "${TEST_NAME}: new pod did not reach Running within 180s"
fi

new_node=$(kubectl -n "${TEST_NAMESPACE}" get pod "${new_pod}" -o jsonpath='{.spec.nodeName}')
if [ "${new_node}" != "${target_node}" ]; then
	fail "${TEST_NAME}: new pod ${new_pod} on ${new_node}, expected ${target_node} (same-node overlap is the test invariant)"
fi
log "New pod ${new_pod} Running on ${new_node}"

pass "${TEST_NAME}: new pod reached Running during rolling update on same node"

# Wait for the old pod to fully terminate so cleanup is clean.
log "Waiting for old pod ${old_pod} to terminate"
elapsed=0
while [ "${elapsed}" -lt 120 ]; do
	if ! kubectl -n "${TEST_NAMESPACE}" get pod "${old_pod}" >/dev/null 2>&1; then
		log "Old pod terminated"
		break
	fi
	sleep 3
	elapsed=$((elapsed + 3))
done

cleanup_rolling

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
