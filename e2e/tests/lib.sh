#!/bin/sh
# Copyright 2026 Mykola Marzhan
# SPDX-License-Identifier: Apache-2.0

#
# Common functions for MeshStor CSI e2e tests.
# Source this file from test scripts: . "$(dirname "$0")/lib.sh"

set -eu

# ---------- configuration ----------

CSI_NAMESPACE="${CSI_NAMESPACE:-meshstor}"
TEST_NAMESPACE="${TEST_NAMESPACE:-meshstor-e2e}"
STORAGE_CLASS="${STORAGE_CLASS:-mesh-tcp-replicated-e2e}"
WORKLOAD_IMAGE="${WORKLOAD_IMAGE:-ghcr.io/meshstor/meshstor-test:edge}"
PVC_SIZE="${PVC_SIZE:-100Gi}"
SETTLE_TIMEOUT="${SETTLE_TIMEOUT:-30}"
SETTLE_WRITES="${SETTLE_WRITES:-10}"
SKIP_CLEANUP="${SKIP_CLEANUP:-false}"
NUMBER_OF_COPIES="${NUMBER_OF_COPIES=:-2}"
DRIVES_PER_COPY="${DRIVES_PER_COPY=:-1}"
EXPECTED_DEVICES=$(($NUMBER_OF_COPIES * $DRIVES_PER_COPY))
PROVISIONER="io.meshstor.csi.mesh"
DS_NAME="meshstor-csi-node"
STS_NAME="meshstor-csi-controller"

E2E_PASS=0
E2E_FAIL=0
E2E_ERRORS=""

# ---------- logging ----------

log() { printf '[%s] %s\n' "$(date +%H:%M:%S)" "$*"; }
pass() {
	E2E_PASS=$((E2E_PASS + 1))
	log "PASS: $1"
}
fail() {
	E2E_FAIL=$((E2E_FAIL + 1))
	E2E_ERRORS="${E2E_ERRORS}  - $1\n"
	log "FAIL: $1"
}
die() {
	log "FATAL: $*"
	exit 1
}

# ---------- cluster setup / teardown ----------

setup_namespace() {
	log "Creating test namespace ${TEST_NAMESPACE}"
	kubectl create namespace "${TEST_NAMESPACE}" --dry-run=client -o yaml | kubectl apply -f -
}

setup_storageclass() {
	log "Creating StorageClass ${STORAGE_CLASS}"
	cat <<EOF | kubectl apply -f -
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
  name: ${STORAGE_CLASS}
  labels:
    app.kubernetes.io/managed-by: meshstor-e2e
provisioner: ${PROVISIONER}
reclaimPolicy: Delete
volumeBindingMode: Immediate
parameters:
  numberOfCopies: "${NUMBER_OF_COPIES}"
  drivesPerCopy: "${DRIVES_PER_COPY}"
EOF
}

setup_test_env() {
	setup_namespace
	setup_storageclass
	wait_csi_ready
}

cleanup_workloads() {
	if [ "${SKIP_CLEANUP}" = "true" ]; then
		log "Skipping cleanup (SKIP_CLEANUP=true)"
		return
	fi
	log "Cleaning up workload resources"
	kubectl delete deploy -n "${TEST_NAMESPACE}" -l meshstor-e2e=workload --ignore-not-found 2>/dev/null || true
	kubectl delete pvc -n "${TEST_NAMESPACE}" -l meshstor-e2e=workload --ignore-not-found 2>/dev/null || true
}

cleanup_all() {
	if [ "${SKIP_CLEANUP}" = "true" ]; then
		log "Skipping cleanup (SKIP_CLEANUP=true)"
		return
	fi
	log "Cleaning up all test resources"
	kubectl delete namespace "${TEST_NAMESPACE}" --ignore-not-found --timeout=120s 2>/dev/null || true
	kubectl delete storageclass "${STORAGE_CLASS}" --ignore-not-found 2>/dev/null || true
}

# init_test sets up the environment and trap for individual test scripts.
# When run from all.sh (E2E_ENV_READY=true), only workloads are cleaned up.
# When run standalone, the full environment is created and torn down.
init_test() {
	if [ "${E2E_ENV_READY:-}" = "true" ]; then
		trap : EXIT
	else
		trap cleanup_all EXIT
		setup_test_env
	fi
}

# ---------- CSI readiness ----------

# shellcheck disable=SC2120
wait_csi_ready() {
	local timeout="${1:-300}"
	log "Waiting up to ${timeout}s for CSI pods to be ready..."

	local elapsed=0
	while [ "${elapsed}" -lt "${timeout}" ]; do
		local ds_desired ds_ready sts_ready
		ds_desired=$(kubectl get ds "${DS_NAME}" -n "${CSI_NAMESPACE}" -o jsonpath='{.status.desiredNumberScheduled}' 2>/dev/null) || true
		ds_ready=$(kubectl get ds "${DS_NAME}" -n "${CSI_NAMESPACE}" -o jsonpath='{.status.numberReady}' 2>/dev/null) || true
		sts_ready=$(kubectl get sts "${STS_NAME}" -n "${CSI_NAMESPACE}" -o jsonpath='{.status.readyReplicas}' 2>/dev/null) || true
		ds_desired="${ds_desired:-0}"
		ds_ready="${ds_ready:-0}"
		sts_ready="${sts_ready:-0}"

		if [ "${ds_desired}" -gt 0 ] && [ "${ds_ready}" -eq "${ds_desired}" ] && [ "${sts_ready}" -gt 0 ]; then
			log "CSI ready: daemonset ${ds_ready}/${ds_desired}, controller ${sts_ready}"
			return 0
		fi
		sleep 5
		elapsed=$((elapsed + 5))
	done
	die "CSI pods not ready after ${timeout}s"
}

# ---------- workload lifecycle ----------

create_workload() {
	local name="$1"
	local pvc="e2e-pvc-${name}"
	local deploy="e2e-workload-${name}"

	log "Creating workload: ${name}"
	cat <<EOF | kubectl apply -n "${TEST_NAMESPACE}" -f -
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: ${pvc}
  labels:
    meshstor-e2e: workload
spec:
  accessModes: [ReadWriteOnce]
  storageClassName: ${STORAGE_CLASS}
  resources:
    requests:
      storage: ${PVC_SIZE}
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: ${deploy}
  labels:
    app: ${deploy}
    meshstor-e2e: workload
spec:
  replicas: 1
  selector:
    matchLabels:
      app: ${deploy}
  template:
    metadata:
      labels:
        app: ${deploy}
        meshstor-e2e: workload
    spec:
      containers:
      - name: writer
        image: ${WORKLOAD_IMAGE}
        command: ["/bin/sh", "-c"]
        args:
        - |
          i=0
          while true; do
            i=\$((i+1))
            if ! printf '%d %s\n' "\$i" "\$(date +%s%N)" >> /volume/writes.log; then
              printf 'WRITE_ERROR %d %s\n' "\$i" "\$(date +%s%N)" >> /volume/errors.log
            fi
            sleep 0.1
          done
        volumeMounts:
        - name: data
          mountPath: /volume
      volumes:
      - name: data
        persistentVolumeClaim:
          claimName: ${pvc}
EOF
}

delete_workload() {
	local name="$1"
	log "Deleting workload: ${name}"
	kubectl delete deploy "e2e-workload-${name}" -n "${TEST_NAMESPACE}" --ignore-not-found 2>/dev/null || true
	kubectl delete pvc "e2e-pvc-${name}" -n "${TEST_NAMESPACE}" --ignore-not-found 2>/dev/null || true
}

get_workload_pod() {
	local deploy="e2e-workload-$1"
	kubectl get pods -n "${TEST_NAMESPACE}" -l "app=${deploy}" \
		--field-selector=status.phase=Running \
		-o jsonpath='{.items[0].metadata.name}' 2>/dev/null || true
}

get_workload_node() {
	local deploy="e2e-workload-$1"
	kubectl get pods -n "${TEST_NAMESPACE}" -l "app=${deploy}" \
		--field-selector=status.phase=Running \
		-o jsonpath='{.items[0].spec.nodeName}' 2>/dev/null || true
}

wait_workload_ready() {
	local name="$1"
	local timeout="${2:-300}"
	log "Waiting up to ${timeout}s for workload ${name} to be ready..."

	local elapsed=0
	while [ "${elapsed}" -lt "${timeout}" ]; do
		local pod
		pod=$(get_workload_pod "${name}")
		if [ -n "${pod}" ]; then
			local count
			count=$(kubectl exec -n "${TEST_NAMESPACE}" "${pod}" -c writer -- \
				sh -c 'wc -l < /volume/writes.log 2>/dev/null || echo 0' 2>/dev/null) || count=0
			if [ "${count}" -gt 5 ]; then
				log "Workload ${name} ready: pod=${pod}, writes=${count}"
				return 0
			fi
		fi
		sleep 5
		elapsed=$((elapsed + 5))
	done
	die "Workload ${name} not ready after ${timeout}s"
}

# ---------- write progress ----------

# wait_writes_resume polls until the write count exceeds prev_count + SETTLE_WRITES,
# proving that I/O resumed after disruption. Returns 1 on timeout (let assertions
# report the actual failure).
wait_writes_resume() {
	local name="$1"
	local prev_count="$2"
	local target=$((prev_count + SETTLE_WRITES))
	log "Waiting for writes to resume (target > ${target})..."

	local elapsed=0
	while [ "${elapsed}" -lt "${SETTLE_TIMEOUT}" ]; do
		local pod count
		pod=$(get_workload_pod "${name}")
		if [ -n "${pod}" ]; then
			count=$(kubectl exec -n "${TEST_NAMESPACE}" "${pod}" -c writer -- \
				sh -c 'wc -l < /volume/writes.log 2>/dev/null || echo 0' 2>/dev/null) || count=0
			if [ "${count}" -ge "${target}" ]; then
				log "Writes resumed: ${count} (${elapsed}s)"
				return 0
			fi
		fi
		sleep 1
		elapsed=$((elapsed + 1))
	done
	log "WARNING: writes did not resume after ${SETTLE_TIMEOUT}s"
	return 0
}

# ---------- state capture & assertion ----------

capture_state() {
	local name="$1"
	local pod
	pod=$(get_workload_pod "${name}")
	[ -z "${pod}" ] && die "No running pod found for ${name}"

	local uid restart_count write_count errors
	uid=$(kubectl get pod "${pod}" -n "${TEST_NAMESPACE}" -o jsonpath='{.metadata.uid}')
	restart_count=$(kubectl get pod "${pod}" -n "${TEST_NAMESPACE}" \
		-o jsonpath='{.status.containerStatuses[?(@.name=="writer")].restartCount}')
	restart_count="${restart_count:-0}"

	write_count=$(kubectl exec -n "${TEST_NAMESPACE}" "${pod}" -c writer -- \
		sh -c 'wc -l < /volume/writes.log 2>/dev/null || echo 0' 2>/dev/null) || write_count=0

	errors=$(kubectl exec -n "${TEST_NAMESPACE}" "${pod}" -c writer -- \
		sh -c 'cat /volume/errors.log 2>/dev/null || true' 2>/dev/null) || errors=""

	echo "${pod} ${uid} ${restart_count} ${write_count} ${errors:+HAS_ERRORS}"
}

assert_no_interruption() {
	local test_name="$1" before="$2" after="$3"
	local ok=true

	local b_pod b_uid b_restarts b_writes b_errors
	local a_pod a_uid a_restarts a_writes a_errors

	# shellcheck disable=SC2086
	set -- ${before}
	b_pod=$1
	b_uid=$2
	b_restarts=$3
	b_writes=$4
	# shellcheck disable=SC2034
	b_errors=${5:-}

	# shellcheck disable=SC2086
	set -- ${after}
	a_pod=$1
	a_uid=$2
	a_restarts=$3
	a_writes=$4
	a_errors=${5:-}

	if [ "${b_pod}" != "${a_pod}" ]; then
		log "  FAIL: pod rescheduled: ${b_pod} -> ${a_pod}"
		ok=false
	fi
	if [ "${b_uid}" != "${a_uid}" ]; then
		log "  FAIL: pod UID changed (recreated): ${b_uid} -> ${a_uid}"
		ok=false
	fi
	if [ "${a_restarts}" != "${b_restarts}" ]; then
		log "  FAIL: container restarted: ${b_restarts} -> ${a_restarts}"
		ok=false
	fi
	if [ "${a_writes}" -le "${b_writes}" ]; then
		log "  FAIL: writes did not progress: ${b_writes} -> ${a_writes}"
		ok=false
	fi
	if [ -n "${a_errors}" ]; then
		log "  FAIL: write errors detected"
		ok=false
	fi

	if [ "${ok}" = true ]; then
		log "  writes progressed ${b_writes} -> ${a_writes}, restarts unchanged at ${a_restarts}"
		pass "${test_name}"
		return 0
	else
		fail "${test_name}"
		return 1
	fi
}

# ---------- disruption helpers ----------

restart_csi_node_on() {
	local node="$1"
	log "Deleting CSI node pod on node ${node}"
	local pod
	pod=$(
		kubectl get pods -n "${CSI_NAMESPACE}" -l "app=${DS_NAME}" \
			--field-selector="spec.nodeName=${node}" \
			-o jsonpath='{.items[0].metadata.name}' 2>/dev/null
	)
	[ -z "${pod}" ] && die "No CSI node pod found on node ${node}"
	kubectl delete pod -n "${CSI_NAMESPACE}" "${pod}"
	log "Deleted CSI node pod ${pod}"
}

restart_all_csi_nodes() {
	log "Deleting all CSI node pods"
	kubectl delete pods -n "${CSI_NAMESPACE}" -l "app=${DS_NAME}"
}

restart_csi_controller() {
	log "Deleting CSI controller pod"
	kubectl delete pods -n "${CSI_NAMESPACE}" -l "app=${STS_NAME}"
}

# exec_on_csi_pod runs a command inside the csi-plugin container on a given node.
exec_on_csi_pod() {
	local node="$1"
	shift
	local pod
	pod=$(
		kubectl get pods -n "${CSI_NAMESPACE}" -l "app=${DS_NAME}" \
			--field-selector="spec.nodeName=${node}" \
			-o jsonpath='{.items[0].metadata.name}' 2>/dev/null
	)
	[ -z "${pod}" ] && die "No CSI node pod found on node ${node}"
	kubectl exec -n "${CSI_NAMESPACE}" "${pod}" -c csi-plugin -- "$@"
}

# find_remote_member_nqn finds a remote NVMe-oF subsystem NQN for the volume.
# Reads /sys/class/nvme/*/subsysnqn inside the CSI pod to find subsystems
# connected from a remote node.
find_remote_member_nqn() {
	local local_node="$1" vol_name="$2"
	local partition_nodes
	partition_nodes=$(kubectl get msvol "${vol_name}" \
		-o jsonpath='{.status.partitions[*].nodeID}' 2>/dev/null)

	for remote_node in ${partition_nodes}; do
		[ "${remote_node}" = "${local_node}" ] && continue
		# NQN pattern: nqn.2025-12.io.meshstor:<transport>:<remote_node>:<local_node>
		local nqns
		nqns=$(exec_on_csi_pod "${local_node}" \
			sh -c "cat /sys/class/nvme/*/subsysnqn 2>/dev/null" \
			| grep "meshstor.*:${remote_node}:" || true)
		if [ -n "${nqns}" ]; then
			echo "${nqns}" | head -1
			return 0
		fi
	done
	return 1
}

# disconnect_nvmeof_subsystem disconnects an NVMe-oF subsystem on a node.
disconnect_nvmeof_subsystem() {
	local node="$1" nqn="$2"
	log "Disconnecting NVMe-oF subsystem on node=${node}: ${nqn}"
	exec_on_csi_pod "${node}" nvme disconnect -n "${nqn}"
}

# wait_msvol_active_devices polls until the volume has the expected active device count.
wait_msvol_active_devices() {
	local vol_name="$1" timeout="${2:-300}"
	log "Waiting up to ${timeout}s for ${vol_name} to have ${EXPECTED_DEVICES} active devices..."

	local elapsed=0
	while [ "${elapsed}" -lt "${timeout}" ]; do
		local active
		active=$(kubectl get msvol "${vol_name}" -o jsonpath='{.status.activeDevices}' 2>/dev/null) || active=0
		if [ "${active}" = "${EXPECTED_DEVICES}" ]; then
			log "Volume ${vol_name} has ${active}/${EXPECTED_DEVICES} active devices"
			return 0
		fi
		sleep 10
		elapsed=$((elapsed + 10))
	done
	local active
	active=$(kubectl get msvol "${vol_name}" -o jsonpath='{.status.activeDevices}' 2>/dev/null) || active=0
	log "Timed out: volume ${vol_name} has ${active}/${EXPECTED_DEVICES} active devices after ${timeout}s"
	return 1
}

# ---------- disruption pattern ----------

# Generic disruption: create workload, capture, disrupt, settle, capture, assert.
# If E2E_WORKLOAD is set, reuses the shared workload instead of creating/deleting.
run_disruption_test() {
	local test_name="$1"
	local disrupt_fn="$2"
	shift 2
	local wl="${E2E_WORKLOAD:-${test_name}}"

	if [ -z "${E2E_WORKLOAD:-}" ]; then
		create_workload "${wl}"
		wait_workload_ready "${wl}"
	fi

	local before
	before=$(capture_state "${wl}")
	log "Pre-disruption: ${before}"

	# shellcheck disable=SC2086
	local b_writes
	set -- ${before}
	b_writes=$4

	"${disrupt_fn}" "$@"

	wait_csi_ready
	wait_writes_resume "${wl}" "${b_writes}"

	local after
	after=$(capture_state "${wl}")
	log "Post-disruption: ${after}"

	assert_no_interruption "${test_name}" "${before}" "${after}" || true

	if [ -z "${E2E_WORKLOAD:-}" ]; then
		delete_workload "${wl}"
	fi
}
