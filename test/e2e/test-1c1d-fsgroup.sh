#!/bin/bash
# Copyright 2026 Mykola Marzhan
# SPDX-License-Identifier: Apache-2.0

#
# Test: a non-root pod with securityContext.fsGroup can write to its volume.
#
# WHY THIS TEST EXISTS:
# mkfs.xfs leaves the filesystem root owned 0:0 with mode 0755, so a
# non-root container can write only after kubelet applies the pod's fsGroup
# (chgrp to fsGroup, g+rw, setgid on directories). Kubelet does that only
# when the CSIDriver's fsGroupPolicy allows it: under the API default
# ReadWriteOnceWithFSType it skips any PV whose spec.csi.fsType is empty,
# which is what MeshStor shipped. Every other e2e workload runs as root, so
# nothing noticed.
#
# This test provisions a volume and mounts it in a pod running as uid/gid
# 1000 with fsGroup 1000, and asserts:
#  1. The PV records fsType xfs (csi-provisioner --default-fstype).
#  2. The volume root carries gid 1000 with group write.
#  3. The non-root container can create a file on the volume.

. "$(dirname "$0")/lib.sh"
init_test

TEST_NAME="1c1d-fsgroup"
SC_NAME="mesh-tcp-1c1d-fsgroup-e2e"
wl_name="1c1d-fsgroup"
pvc="e2e-pvc-${wl_name}"
fs_group=1000

cleanup_fsgroup() {
	kubectl -n "${TEST_NAMESPACE}" delete pod "${wl_name}" --ignore-not-found --wait=true 2>/dev/null || true
	delete_pvc "${pvc}" 2>/dev/null || true
	delete_storageclass "${SC_NAME}" 2>/dev/null || true
}
_TEST_CLEANUP_FN=cleanup_fsgroup

snapshot_resources "before-${TEST_NAME}"

create_storageclass "${SC_NAME}" 1 1
create_pvc "${pvc}" 1Gi "${SC_NAME}"
wait_pvc_bound "${pvc}"

# Capture PV name for the fsType check and the post-cleanup wait.
pv_to_wait=$(get_pv_from_pvc "${pvc}")

pv_fs_type=$(kubectl get pv "${pv_to_wait}" -o jsonpath='{.spec.csi.fsType}' 2>/dev/null || true)
if [ "${pv_fs_type}" = "xfs" ]; then
	pass "${TEST_NAME}: PV ${pv_to_wait} records fsType xfs"
else
	fail "${TEST_NAME}: PV ${pv_to_wait} records fsType '${pv_fs_type}', expected 'xfs'"
fi

log "Creating non-root pod with fsGroup ${fs_group}"
cat <<EOF | kubectl apply -n "${TEST_NAMESPACE}" -f -
apiVersion: v1
kind: Pod
metadata:
  name: ${wl_name}
  labels:
    meshstor-e2e: workload
spec:
  restartPolicy: Never
  securityContext:
    runAsUser: ${fs_group}
    runAsGroup: ${fs_group}
    runAsNonRoot: true
    fsGroup: ${fs_group}
    seccompProfile:
      type: RuntimeDefault
  containers:
  - name: writer
    image: busybox:1
    command: ["sh", "-c", "sleep 120"]
    securityContext:
      allowPrivilegeEscalation: false
      capabilities:
        drop: [ALL]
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
	phase=$(kubectl -n "${TEST_NAMESPACE}" get pod "${wl_name}" -o jsonpath='{.status.phase}' 2>/dev/null)
	[ "${phase}" = "Running" ] && break
	sleep 3
	elapsed=$((elapsed + 3))
done
[ "${phase}" = "Running" ] || die "${TEST_NAME}: pod did not reach Running (phase=${phase})"

# The exact mode is kubelet's business (2775 with setgid today); assert only
# the group and its write bit.
root_stat=$(kubectl -n "${TEST_NAMESPACE}" exec "${wl_name}" -- stat -c '%u %g %a' /data 2>/dev/null | tr -d '\r' || true)
read -r root_uid root_gid root_mode <<<"${root_stat}"
if [ "${root_gid:-}" = "${fs_group}" ] && [ -n "${root_mode:-}" ] && [ $((8#${root_mode} & 8#020)) -ne 0 ]; then
	pass "${TEST_NAME}: volume root is uid ${root_uid} gid ${root_gid} mode ${root_mode}"
else
	fail "${TEST_NAME}: volume root is '${root_stat}' (uid gid mode), expected gid ${fs_group} with group write"
fi

write_output=$(kubectl -n "${TEST_NAMESPACE}" exec "${wl_name}" -- sh -c 'echo written > /data/probe.txt && cat /data/probe.txt' 2>&1 | tr -d '\r' || true)
if [ "${write_output}" = "written" ]; then
	pass "${TEST_NAME}: non-root write to the volume succeeded"
else
	fail "${TEST_NAME}: non-root write to the volume failed: ${write_output}"
fi

cleanup_fsgroup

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
