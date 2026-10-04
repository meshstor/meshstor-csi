#!/bin/bash
# Copyright 2026 Mykola Marzhan
# SPDX-License-Identifier: Apache-2.0
#
# Test: two pods on two nodes stage one never-formatted RWO volume at once.
#
# WHY THIS TEST EXISTS:
# With attachRequired: false Kubernetes does not enforce ReadWriteOnce across
# nodes, so a Deployment with replicas: 2 and an RWO claim (a common
# misconfiguration) has two kubelets call NodeStage for one fresh volume at
# the same moment. When both read the volume unowned before either claimed
# it, the unconditional claim let both go on: each created a local
# partition, the CR ended with three members for a two-member column, the
# owner refused to create the array ("column over-populated"), and neither
# pod started. The claim now refuses a volume another live node holds:
# exactly one node owns the first stage and the other defers behind it,
# naming the owner, the way the attach-detach controller holds a
# Multi-Attach.
#
# The race needs both NodeStage reads within a few milliseconds, so one run
# hits it only sometimes (1 in 3 attempts on the e2e cluster before the
# fix); the invariants below must hold on every run either way.

. "$(dirname "$0")/lib.sh"
init_test
require_sector_capacity 1 2

TEST_NAME="2c1d-rwo-two-node-stage"
SC_NAME="mesh-tcp-2c1d-two-node-e2e"
wl_name="two-node"
pvc="e2e-pvc-${wl_name}"
deploy="e2e-workload-${wl_name}"

cleanup_two_node() {
	delete_workload "${wl_name}" 2>/dev/null || true
	delete_storageclass "${SC_NAME}" 2>/dev/null || true
}
_TEST_CLEANUP_FN=cleanup_two_node

# ---------- a fresh 2c1d volume, bound before any pod exists ----------
create_storageclass "${SC_NAME}" 2 1
cat <<EOF | kubectl apply -n "${TEST_NAMESPACE}" -f - >&2
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: ${pvc}
  labels:
    meshstor-e2e: workload
spec:
  accessModes: [ReadWriteOnce]
  storageClassName: ${SC_NAME}
  resources:
    requests:
      storage: 2Gi
EOF
for _ in $(seq 1 60); do
	[ "$(kubectl get pvc "${pvc}" -n "${TEST_NAMESPACE}" -o jsonpath='{.status.phase}' 2>/dev/null)" = "Bound" ] && break
	sleep 2
done
vol_name=$(get_pv_from_pvc "${pvc}")
[ -z "${vol_name}" ] && die "Cannot determine PV name from PVC"
log "Volume: ${vol_name}"

# ---------- both replicas at once, one per node ----------
cat <<EOF | kubectl apply -n "${TEST_NAMESPACE}" -f - >&2
apiVersion: apps/v1
kind: Deployment
metadata:
  name: ${deploy}
  labels:
    app: ${deploy}
    meshstor-e2e: workload
spec:
  replicas: 2
  selector:
    matchLabels:
      app: ${deploy}
  template:
    metadata:
      labels:
        app: ${deploy}
        meshstor-e2e: workload
    spec:
      affinity:
        podAntiAffinity:
          requiredDuringSchedulingIgnoredDuringExecution:
          - labelSelector:
              matchLabels:
                app: ${deploy}
            topologyKey: kubernetes.io/hostname
      containers:
      - name: writer
        image: ${WORKLOAD_IMAGE}
        imagePullPolicy: IfNotPresent
        command: ["/usr/local/bin/timestamp-writer"]
        args: ["/volume/writes.log"]
        volumeMounts:
        - name: data
          mountPath: /volume
      volumes:
      - name: data
        persistentVolumeClaim:
          claimName: ${pvc}
EOF

# ---------- exactly one node owns the first stage ----------
wait_workload_ready "${wl_name}" 300
writer=$(get_workload_pod "${wl_name}")
writer_node=$(kubectl get pod -n "${TEST_NAMESPACE}" "${writer}" -o jsonpath='{.spec.nodeName}')
log "Writer: ${writer} on ${writer_node}"
write_checksum_data "${writer}" "two-node" 1

owner=$(kubectl get msvol "${vol_name}" -o jsonpath='{.status.nodeName}')
if [ "${owner}" = "${writer_node}" ]; then
	pass "${TEST_NAME}: the volume is owned by the writer's node"
else
	fail "${TEST_NAME}: owner is '${owner}', want the writer's node ${writer_node}"
fi

# The second pod must stay out: sample for a minute, never two running.
waiter=$(kubectl get pods -n "${TEST_NAMESPACE}" -l "app=${deploy}" -o jsonpath='{range .items[*]}{.metadata.name}{"\n"}{end}' | grep -vx "${writer}" | head -1)
max_running=0
for _ in $(seq 1 12); do
	running=$(kubectl get pods -n "${TEST_NAMESPACE}" -l "app=${deploy}" --field-selector=status.phase=Running -o name 2>/dev/null | wc -l)
	[ "${running}" -gt "${max_running}" ] && max_running=${running}
	sleep 5
done
if [ "${max_running}" -eq 1 ]; then
	pass "${TEST_NAME}: only one pod ever ran on the RWO volume"
else
	fail "${TEST_NAME}: ${max_running} pods ran on one RWO volume at once"
fi

# Its stage defers naming the owner: the wait's deferral or a lost claim.
if kubectl get events -n "${TEST_NAMESPACE}" --field-selector "involvedObject.name=${waiter}" -o jsonpath='{range .items[*]}{.message}{"\n"}{end}' 2>/dev/null \
	| grep -E 'still owned by|not owned by this node' | grep -qF "${writer_node}"; then
	pass "${TEST_NAME}: the second pod's stage defers behind ${writer_node}"
else
	fail "${TEST_NAME}: no deferral naming ${writer_node} in ${waiter}'s events"
fi

# ---------- the volume is a normal 2-copy volume ----------
wait_msvol_phase "${vol_name}" "Synced" 300 || fail "${TEST_NAME}: volume did not reach Synced"
partitions=$(kubectl get msvol "${vol_name}" -o jsonpath='{range .status.partitions[*]}{.nodeID}{"\n"}{end}' | grep -c .)
distinct=$(kubectl get msvol "${vol_name}" -o jsonpath='{range .status.partitions[*]}{.nodeID}{"\n"}{end}' | sort -u | grep -c .)
if [ "${partitions}" -eq 2 ] && [ "${distinct}" -eq 2 ]; then
	pass "${TEST_NAME}: 2 partitions on 2 nodes"
else
	fail "${TEST_NAME}: ${partitions} partitions on ${distinct} nodes, want 2 on 2"
fi
verify_checksum_data "${writer}" "two-node" \
	|| fail "${TEST_NAME}: checksum data corrupted"
assert_no_orphan_partitions "${TEST_NAME}"

pass "${TEST_NAME}: one owner, one waiter, a healthy 2-copy volume"

# ---------- cleanup ----------
delete_workload "${wl_name}"
delete_storageclass "${SC_NAME}"
