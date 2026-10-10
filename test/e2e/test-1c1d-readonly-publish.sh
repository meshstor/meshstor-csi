#!/bin/bash
# Copyright 2026 Mykola Marzhan
# SPDX-License-Identifier: Apache-2.0

#
# Test: NodePublishVolume honours a readonly publish.
#
# WHY THIS TEST EXISTS:
# NodePublishVolume bind-mounts staging_target_path to
# the per-pod target_path; when req.GetReadonly() is true, the bind-mount
# is then remounted with bind,remount,ro so the per-pod read-only
# constraint is applied without affecting the staged mount. Per CSI
# spec readonly is a per-publish concern; the staged FS mount is always rw.
#
# Kubelet sets req.readonly only from the pod volume's
# persistentVolumeClaim.readOnly; a volumeMount readOnly alone is applied
# by the container runtime and never reaches the driver. This test sets
# both and asserts:
#  1. The pod's target path carries exactly one mount, read-only: the
#     driver's own bind, not a rw bind with a ro one stacked on top.
#  2. Reads succeed (data is accessible).
#  3. Writes fail with 'Read-only file system' (EROFS).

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
      readOnly: true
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

# The driver's bind must be the only mount at the target and read-only per
# mount (mountinfo field 6), whatever the container runtime adds on top.
ro_node=$(kubectl -n "${TEST_NAMESPACE}" get pod "${wl_name}-ro" -o jsonpath='{.spec.nodeName}')
ro_uid=$(kubectl -n "${TEST_NAMESPACE}" get pod "${wl_name}-ro" -o jsonpath='{.metadata.uid}')
ro_target="/var/lib/kubelet/pods/${ro_uid}/volumes/kubernetes.io~csi/${pv_to_wait}/mount"
# shellcheck disable=SC2016 # $5/$6 belong to the awk program, not the shell
target_mount_opts=$(exec_on_csi_pod "${ro_node}" awk -v target="${ro_target}" '$5 == target {print $6}' /proc/self/mountinfo 2>/dev/null || true)
target_mount_count=$(printf '%s\n' "${target_mount_opts}" | grep -c . || true)
target_mount_list=$(printf '%s' "${target_mount_opts}" | tr '\n' ' ')
if [ "${target_mount_count}" = "1" ] && [ "${target_mount_opts%%,*}" = "ro" ]; then
	pass "${TEST_NAME}: target path carries one read-only mount (${target_mount_list})"
else
	fail "${TEST_NAME}: target path carries ${target_mount_count} mount(s) with options '${target_mount_list}', expected one read-only mount"
fi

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
