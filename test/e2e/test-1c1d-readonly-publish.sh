#!/bin/bash
# Copyright 2026 Mykola Marzhan
# SPDX-License-Identifier: Apache-2.0

#
# Test: NodePublishVolume honours readonly volumeMount.
#
# WHY THIS TEST EXISTS:
# NodePublishVolume bind-mounts staging_target_path to
# the per-pod target_path; when req.GetReadonly() is true, the bind-mount
# is then remounted with bind,remount,ro so the per-pod read-only
# constraint is applied without affecting the staged mount. Per CSI
# spec readonly is a per-publish concern; the staged FS mount is always rw.
#
# This test creates a pod with readOnly: true on the volumeMount and
# asserts:
#  1. Reads succeed (data is accessible).
#  2. Writes fail with 'Read-only file system' (EROFS).

. "$(dirname "$0")/lib.sh"
init_test

TEST_NAME="1c1d-readonly-publish"
SC_NAME="mesh-tcp-1c1d-readonly-e2e"
wl_name="1c1d-readonly"
pvc="e2e-pvc-${wl_name}"

cleanup_readonly() {
	kubectl -n "${TEST_NAMESPACE}" delete pod "${wl_name}-rw" --ignore-not-found --wait=true 2>/dev/null || true
	kubectl -n "${TEST_NAMESPACE}" delete pod "${wl_name}-ro" --ignore-not-found --wait=true 2>/dev/null || true
	delete_pvc "${pvc}" 2>/dev/null || true
	delete_storageclass "${SC_NAME}" 2>/dev/null || true
}
_TEST_CLEANUP_FN=cleanup_readonly

snapshot_resources "before-${TEST_NAME}"

create_storageclass "${SC_NAME}" 1 1
create_pvc "${pvc}" 1Gi "${SC_NAME}"
wait_pvc_bound "${pvc}"

# Capture PV name for the post-cleanup wait.
pv_to_wait=$(get_pv_from_pvc "${pvc}")

# Pod 1: rw, seeds the volume with a known file.
log "Creating rw pod to seed the volume"
cat <<EOF | kubectl apply -n "${TEST_NAMESPACE}" -f -
apiVersion: v1
kind: Pod
metadata:
  name: ${wl_name}-rw
  labels:
    meshstor-e2e: workload
spec:
  restartPolicy: Never
  containers:
  - name: writer
    image: busybox:1
    command: ["sh", "-c", "echo seeded > /data/seed.txt && sync && sleep 30"]
    volumeMounts:
    - name: data
      mountPath: /data
  volumes:
  - name: data
    persistentVolumeClaim:
      claimName: ${pvc}
EOF

elapsed=0
phase=""
while [ "${elapsed}" -lt 180 ]; do
	phase=$(kubectl -n "${TEST_NAMESPACE}" get pod "${wl_name}-rw" -o jsonpath='{.status.phase}' 2>/dev/null)
	[ "${phase}" = "Running" ] && break
	sleep 3
	elapsed=$((elapsed + 3))
done
[ "${phase}" = "Running" ] || die "${TEST_NAME}: rw pod did not reach Running (phase=${phase})"

# Wait for the seed file to appear.
elapsed=0
while [ "${elapsed}" -lt 30 ]; do
	if kubectl -n "${TEST_NAMESPACE}" exec "${wl_name}-rw" -- test -f /data/seed.txt 2>/dev/null; then
		log "Seed file present"
		break
	fi
	sleep 2
	elapsed=$((elapsed + 2))
done
kubectl -n "${TEST_NAMESPACE}" exec "${wl_name}-rw" -- test -f /data/seed.txt \
	|| die "${TEST_NAME}: seed file did not appear in 30s"

# Tear down rw pod so the RWO volume is released.
kubectl -n "${TEST_NAMESPACE}" delete pod "${wl_name}-rw" --wait=true --timeout=60s

# Pod 2: ro, attempts to write — read must succeed, write must fail.
log "Creating ro pod with readOnly volumeMount"
cat <<EOF | kubectl apply -n "${TEST_NAMESPACE}" -f -
apiVersion: v1
kind: Pod
metadata:
  name: ${wl_name}-ro
  labels:
    meshstor-e2e: workload
spec:
  restartPolicy: Never
  containers:
  - name: reader
    image: busybox:1
    command: ["sh", "-c", "sleep 120"]
    volumeMounts:
    - name: data
      mountPath: /data
      readOnly: true
  volumes:
  - name: data
    persistentVolumeClaim:
      claimName: ${pvc}
EOF

elapsed=0
phase=""
while [ "${elapsed}" -lt 180 ]; do
	phase=$(kubectl -n "${TEST_NAMESPACE}" get pod "${wl_name}-ro" -o jsonpath='{.status.phase}' 2>/dev/null)
	[ "${phase}" = "Running" ] && break
	sleep 3
	elapsed=$((elapsed + 3))
done
[ "${phase}" = "Running" ] || die "${TEST_NAME}: ro pod did not reach Running (phase=${phase})"

# Read must succeed.
seed=$(kubectl -n "${TEST_NAMESPACE}" exec "${wl_name}-ro" -- cat /data/seed.txt 2>/dev/null | tr -d '\r\n')
if [ "${seed}" != "seeded" ]; then
	fail "${TEST_NAME}: read failed; got '${seed}', expected 'seeded'"
fi
log "Read from readonly volumeMount returned 'seeded' as expected"

# Write must fail with EROFS. Capture both stdout and stderr; busybox sh
# prints 'Read-only file system' to stderr.
write_output=$(kubectl -n "${TEST_NAMESPACE}" exec "${wl_name}-ro" -- sh -c 'echo blocked > /data/blocked.txt' 2>&1 || true)
case "${write_output}" in
*"Read-only file system"* | *"read-only file system"*)
	pass "${TEST_NAME}: write to readonly volumeMount blocked: ${write_output}"
	;;
*)
	# Also check the file did not actually appear (defence in depth — some
	# combinations of busybox + sh swallow the EROFS message).
	if kubectl -n "${TEST_NAMESPACE}" exec "${wl_name}-ro" -- test -f /data/blocked.txt 2>/dev/null; then
		fail "${TEST_NAME}: write to readonly volumeMount succeeded; output: ${write_output}"
	else
		pass "${TEST_NAME}: write to readonly volumeMount produced no file (output: ${write_output})"
	fi
	;;
esac

cleanup_readonly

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
