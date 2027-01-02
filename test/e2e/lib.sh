#!/bin/bash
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
PVC_SIZE="${PVC_SIZE:-5Gi}"
SETTLE_TIMEOUT="${SETTLE_TIMEOUT:-30}"
SETTLE_WRITES="${SETTLE_WRITES:-5}"
GAP_THRESHOLD="${GAP_THRESHOLD:-5}"
DEGRADED_GAP_THRESHOLD="${DEGRADED_GAP_THRESHOLD:-15}"
NVMEOF_PORT="${NVMEOF_PORT:-4420}"
SKIP_CLEANUP="${SKIP_CLEANUP:-false}"
REPLICA_COUNT="${REPLICA_COUNT:-2}"
STRIPE_WIDTH="${STRIPE_WIDTH:-1}"
EXPECTED_DEVICES=$(($REPLICA_COUNT * $STRIPE_WIDTH))
# DRIVER_DEFAULT_SECTOR_SIZE mirrors internal/k8s/types.go SectorSizeDefaultValue:
# the logical_block_size the driver enforces when a StorageClass omits sectorSize.
DRIVER_DEFAULT_SECTOR_SIZE=512
# DRIVER_INTENT_FIELD_MANAGER mirrors internal/k8s/types.go FieldManagerIntent:
# the driver applies the intent for one partition entry under the field manager
# "<this>-<nodeID>-<nvmeofNamespaceID>" (intentManagerForPartition).
DRIVER_INTENT_FIELD_MANAGER="meshstor-csi-intent"
PROVISIONER="io.meshstor.csi.mesh"
DS_NAME="meshstor-csi-node"
STS_NAME="meshstor-csi-controller"
AUTH_SECRET_NAME="${AUTH_SECRET_NAME:-meshstor-csi-nvmeof-auth}"
# Pod label selectors emitted by the Helm chart (recommended Kubernetes
# labels). The DS_NAME / STS_NAME constants above are still used to query
# the DaemonSet / StatefulSet objects by name.
CSI_NODE_SELECTOR="app.kubernetes.io/name=meshstor-csi,app.kubernetes.io/component=node"
CSI_CONTROLLER_SELECTOR="app.kubernetes.io/name=meshstor-csi,app.kubernetes.io/component=controller"

E2E_PASS=0
E2E_FAIL=0
E2E_ERRORS=""
E2E_LOG_BASE="${E2E_LOG_BASE:-}"

# ---------- logging ----------

log() { printf '[%s] %s\n' "$(date +%H:%M:%S)" "$*" >&2; }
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

# skip logs a structured SKIP reason and exits 0 so all.sh does not record the
# test as failed. Use for preconditions the current cluster cannot satisfy
# (e.g. too few drives of the required sector size for the requested layout).
# The file tells all.sh that the test was skipped and did not pass.
skip() {
	log "SKIP: $1"
	if [ -n "${E2E_SKIP_FILE:-}" ]; then
		touch "${E2E_SKIP_FILE}"
	fi
	exit 0
}

# ---------- device helpers ----------

# require_sector_capacity <stripe_width> <replica_count> skips the current test
# when the cluster cannot place the requested layout at the volume's required
# sector size. The required size mirrors the driver: SECTOR_SIZE when set, else
# the driver default (DRIVER_DEFAULT_SECTOR_SIZE). A node qualifies only when it
# exposes at least <stripe_width> MeshStorNodeDevice drives whose logical block
# size equals that sector size; the test needs at least <replica_count> such
# nodes (the same node/drive constraint CheckCapacity enforces at CreateVolume).
require_sector_capacity() {
	local stripe_width="$1" replica_count="$2"
	local sector="${SECTOR_SIZE:-${DRIVER_DEFAULT_SECTOR_SIZE}}"
	local qualifying_nodes
	qualifying_nodes=$(kubectl get msnd -o jsonpath='{range .items[*]}{.spec.sectorSize}{" "}{.spec.node}{"\n"}{end}' 2>/dev/null \
		| awk -v want="${sector}" -v need="${stripe_width}" '$1 == want { drives[$2]++ } END { n = 0; for (node in drives) if (drives[node] >= need) n++; print n }')
	qualifying_nodes="${qualifying_nodes:-0}"
	if [ "${qualifying_nodes}" -lt "${replica_count}" ]; then
		skip "needs ${replica_count} node(s) with >=${stripe_width} drive(s) of sectorSize=${sector}; cluster has ${qualifying_nodes}"
	fi
	log "Sector-size precondition met: ${qualifying_nodes} node(s) with >=${stripe_width} drive(s) of sectorSize=${sector} (need ${replica_count})"
}

# get_total_partition_count sums localPartitions + remotePartitions across all
# MeshStorNodeDevice CRs. UnknownPartitions is excluded — it represents leaked
# or in-flight partitions, not capacity legitimately consumed by a volume.
get_total_partition_count() {
	kubectl get msnd -o jsonpath='{range .items[*]}{.status.localPartitions} {.status.remotePartitions}{"\n"}{end}' 2>/dev/null \
		| awk '{s+=$1+$2} END{print s+0}'
}

# get_msnd_free_space outputs "name freeSpace" lines for all MeshStorNodeDevice CRs.
get_msnd_free_space() {
	kubectl get msnd -o jsonpath='{range .items[*]}{.metadata.name} {.status.biggestUsableFreeSpace}{"\n"}{end}' 2>/dev/null
}

# wait_sector_free_space blocks until at least need_nodes nodes each expose a
# drive whose sectorSize matches the active SECTOR_SIZE and whose
# biggestUsableFreeSpace is >= min_bytes. When owner_node is non-empty that node
# must be among the qualifying nodes.
#
# This mirrors the controller expand preflight (ControllerExpandVolume ->
# CheckCapacity in internal/nodeinfo/scoring.go), which requires the owner node to
# have a sector-matched drive with >= the new per-partition size free. Deleting a
# MeshStorVolume only reports that the CR object is gone; the reconciler tears down
# the partition and refreshes MeshStorNodeDevice free space afterwards (a ~10-30s+
# lag). Gating a space-sensitive step on reclaimed free space here, rather than on
# CR deletion alone, avoids racing that async reclaim into a refused preflight
# (OutOfRange), which the external resizer tries again only every 5 minutes --
# it surfaces as a misleading "PVC capacity did not reach Ngi" timeout.
wait_sector_free_space() {
	local min_bytes="$1" need_nodes="$2" owner_node="${3:-}" timeout="${4:-180}"
	local sector="${SECTOR_SIZE:-${DRIVER_DEFAULT_SECTOR_SIZE}}"
	local target="${need_nodes} node(s) with a sectorSize=${sector} drive >= ${min_bytes} bytes free"
	[ -n "${owner_node}" ] && target="${target} (including ${owner_node})"
	log "Waiting up to ${timeout}s for ${target}..."

	local elapsed=0 qualifying count
	while :; do
		qualifying=$(kubectl get msnd \
			-o jsonpath='{range .items[*]}{.spec.sectorSize}{" "}{.spec.node}{" "}{.status.biggestUsableFreeSpace}{"\n"}{end}' 2>/dev/null \
			| awk -v want="${sector}" -v min="${min_bytes}" '
				function tobytes(s,   n, u, m) {
					if (!match(s, /[0-9.]+/)) return 0
					n = substr(s, RSTART, RLENGTH); u = substr(s, RSTART + RLENGTH)
					m = 1
					if (u == "Ki") m = 1024
					else if (u == "Mi") m = 1048576
					else if (u == "Gi") m = 1073741824
					else if (u == "Ti") m = 1099511627776
					else if (u == "Pi") m = 1125899906842624
					else if (u == "Ei") m = 1152921504606846976
					return n * m
				}
				$1 == want && tobytes($3) >= min { print $2 }' \
			| sort -u)
		count=$(printf '%s\n' "${qualifying}" | grep -c . || true)
		if [ "${count}" -ge "${need_nodes}" ] \
			&& { [ -z "${owner_node}" ] || printf '%s\n' "${qualifying}" | grep -qx "${owner_node}"; }; then
			log "Free space ready: ${count} qualifying node(s) (${elapsed}s)"
			return 0
		fi
		[ "${elapsed}" -ge "${timeout}" ] && break
		sleep 5
		elapsed=$((elapsed + 5))
	done
	log "Timed out after ${timeout}s: [$(printf '%s' "${qualifying}" | tr '\n' ' ')] have a sectorSize=${sector} drive >= ${min_bytes} bytes free (need ${need_nodes}${owner_node:+, including ${owner_node}})"
	return 1
}

# ---------- size parsing ----------

# parse_human_size converts a human-readable size (e.g. "5Gi", "1.5Ti") to bytes.
parse_human_size() {
	local input="$1"

	local units="Ei:1152921504606846976 Pi:1125899906842624 Ti:1099511627776 Gi:1073741824 Mi:1048576 Ki:1024 B:1"
	for entry in ${units}; do
		local suffix="${entry%%:*}" multiplier="${entry#*:}"
		case "${input}" in
		*"${suffix}")
			local number="${input%"${suffix}"}"
			awk "BEGIN { printf \"%.0f\", ${number} * ${multiplier} }"
			return 0
			;;
		esac
	done

	# No suffix: a resource.Quantity in canonical BinarySI form renders byte
	# values that are not cleanly divisible by 1024 as a bare integer
	# (e.g. "9033465344"), so a suffix-less plain number is a byte count.
	case "${input}" in
	'' | *[!0-9.]*)
		echo 0
		return 1
		;;
	esac
	awk "BEGIN { printf \"%.0f\", ${input} }"
}

# ---------- pod log collection ----------

_TEST_LOG_DIR=""
_LOG_PIDS=""
_LOG_START_EPOCH=""

# write_version_header writes the container's "Driver version info" startup
# line as the first line of the given log file, so each per-test log records
# which build produced it. The line is captured from the container's full log
# (not the tailed window), since it is emitted only at NewDriver startup.
# Falls back to a placeholder if the line cannot be retrieved.
write_version_header() {
	local pod="$1" log_file="$2" version_line
	version_line=$(kubectl logs -n "${CSI_NAMESPACE}" "${pod}" -c csi-plugin 2>/dev/null \
		| grep -m1 "Driver version info") || version_line=""
	if [ -n "${version_line}" ]; then
		printf '%s\n' "${version_line}" >"${log_file}"
	else
		printf 'Driver version info: unavailable for %s\n' "${pod}" >"${log_file}"
	fi
}

# start_log_collection creates a temporary directory and tails logs from
# the controller and all node pods into separate files. Call this at the
# beginning of each test.
#
# The tailers follow with --tail=0 rather than filtering on a start
# timestamp. --since-time is absolute and is evaluated against the cluster's
# own log timestamps, so any offset between this workstation's clock and the
# cluster's silently captures nothing at all; --tail=0 means "everything from
# now on" with no timestamp arithmetic, which is exactly what is wanted here.
start_log_collection() {
	local test_name="$1"

	if [ -z "${E2E_LOG_BASE}" ]; then
		E2E_LOG_BASE=$(mktemp -d /tmp/meshstor-e2e-logs-XXXXXX)
	fi

	_TEST_LOG_DIR="${E2E_LOG_BASE}/${test_name}"
	mkdir -p "${_TEST_LOG_DIR}"
	_LOG_PIDS=""
	_LOG_START_EPOCH=$(date +%s)

	local controller_pods node_pods log_file
	controller_pods=$(kubectl get pods -n "${CSI_NAMESPACE}" -l "${CSI_CONTROLLER_SELECTOR}" \
		-o jsonpath='{.items[*].metadata.name}' 2>/dev/null) || true
	node_pods=$(kubectl get pods -n "${CSI_NAMESPACE}" -l "${CSI_NODE_SELECTOR}" \
		-o jsonpath='{.items[*].metadata.name}' 2>/dev/null) || true

	for pod in ${controller_pods}; do
		log_file="${_TEST_LOG_DIR}/controller-${pod}.log"
		write_version_header "${pod}" "${log_file}"
		kubectl logs -f -n "${CSI_NAMESPACE}" "${pod}" -c csi-plugin \
			--tail=0 \
			>>"${log_file}" 2>&1 &
		_LOG_PIDS="${_LOG_PIDS} $!"
	done

	for pod in ${node_pods}; do
		log_file="${_TEST_LOG_DIR}/node-${pod}.log"
		write_version_header "${pod}" "${log_file}"
		kubectl logs -f -n "${CSI_NAMESPACE}" "${pod}" -c csi-plugin \
			--tail=0 \
			>>"${log_file}" 2>&1 &
		_LOG_PIDS="${_LOG_PIDS} $!"
	done

	local count
	count=$(echo ${_LOG_PIDS} | wc -w)
	log "Log collection started in ${_TEST_LOG_DIR} (${count} tailers)"
}

# warn_on_empty_log_capture reports preserved pod logs that hold nothing but
# the version header write_version_header put there. That is what a silently
# broken capture looks like from the outside: the files exist and are kept, so
# they read as evidence, while containing no driver output at all. A failed
# test that preserves empty logs is worse than useless.
warn_on_empty_log_capture() {
	local empty=0 f lines threshold
	for f in "${_TEST_LOG_DIR}"/controller-*.log "${_TEST_LOG_DIR}"/node-*.log; do
		[ -e "${f}" ] || continue

		# A tailer file carries the version header as line 1, so one line
		# means no driver output; the -final.log snapshots have no header,
		# so only a genuinely empty one counts.
		threshold=1
		case "${f}" in
		*-final.log) threshold=0 ;;
		esac

		lines=$(wc -l <"${f}" 2>/dev/null) || lines=0
		if [ "${lines}" -le "${threshold}" ]; then
			empty=$((empty + 1))
		fi
	done

	if [ "${empty}" -eq 0 ]; then
		return
	fi

	log "WARNING: ${empty} preserved pod log(s) captured no driver output"
	log "WARNING: these logs are not evidence - check that the csi-plugin"
	log "WARNING: containers were running, and check clock skew between this"
	log "WARNING: host and the cluster"
}

# stop_log_collection kills all background log tailers and captures a final
# snapshot for pods that may have restarted during the test. If exit_code is
# non-zero the logs are preserved; otherwise they are removed.
stop_log_collection() {
	local exit_code="${1:-0}"

	# Kill all log tailers.
	for pid in ${_LOG_PIDS}; do
		kill "${pid}" 2>/dev/null || true
		wait "${pid}" 2>/dev/null || true
	done
	_LOG_PIDS=""

	if [ -z "${_TEST_LOG_DIR}" ] || [ ! -d "${_TEST_LOG_DIR}" ]; then
		return
	fi

	# Capture a final snapshot to cover pods that restarted mid-test. This
	# one does need a start point, since it must cover the whole test rather
	# than follow from now, so it asks for a DURATION: kubectl resolves
	# --since against the cluster's clock, and the elapsed time is a
	# difference between two readings of this host's clock, so a constant
	# offset cancels out. A few seconds of margin keeps the window inclusive.
	if [ -n "${_LOG_START_EPOCH}" ]; then
		local controller_pods node_pods since_seconds
		since_seconds=$(($(date +%s) - _LOG_START_EPOCH + 10))
		if [ "${since_seconds}" -lt 1 ]; then
			since_seconds=1
		fi
		controller_pods=$(kubectl get pods -n "${CSI_NAMESPACE}" -l "${CSI_CONTROLLER_SELECTOR}" \
			-o jsonpath='{.items[*].metadata.name}' 2>/dev/null) || true
		node_pods=$(kubectl get pods -n "${CSI_NAMESPACE}" -l "${CSI_NODE_SELECTOR}" \
			-o jsonpath='{.items[*].metadata.name}' 2>/dev/null) || true

		for pod in ${controller_pods}; do
			kubectl logs -n "${CSI_NAMESPACE}" "${pod}" -c csi-plugin \
				--since="${since_seconds}s" \
				>"${_TEST_LOG_DIR}/controller-${pod}-final.log" 2>/dev/null || true
		done

		for pod in ${node_pods}; do
			kubectl logs -n "${CSI_NAMESPACE}" "${pod}" -c csi-plugin \
				--since="${since_seconds}s" \
				>"${_TEST_LOG_DIR}/node-${pod}-final.log" 2>/dev/null || true
		done
	fi

	# Restart assertion drives previous-log capture itself via
	# _capture_csi_restart_forensics, called only for containers that
	# actually restarted.
	local restart_status=0
	assert_no_csi_restarts || restart_status=1
	if [ "${restart_status}" -ne 0 ] && [ "${exit_code}" -eq 0 ]; then
		exit_code=1
	fi

	# Unknown-partition assertion: run after restart check so a test with
	# both problems gets reports for both. Status is OR'd into exit_code
	# the same way.
	local unknown_status=0
	assert_no_new_unknown_partitions || unknown_status=1
	if [ "${unknown_status}" -ne 0 ] && [ "${exit_code}" -eq 0 ]; then
		exit_code=1
	fi

	# Warn before the sweep below deletes the evidence. Ordering matters:
	# empty snapshots are the clearest symptom of a broken capture, and
	# deleting them first is what kept this invisible for so long.
	if [ "${exit_code}" -ne 0 ]; then
		warn_on_empty_log_capture
	fi

	# Remove empty log files to reduce noise.
	find "${_TEST_LOG_DIR}" -maxdepth 1 -type f -empty -delete 2>/dev/null || true

	if [ "${exit_code}" -ne 0 ]; then
		log "Test FAILED - logs preserved in ${_TEST_LOG_DIR}"
	else
		rm -rf "${_TEST_LOG_DIR}"
		# Remove base dir if now empty (standalone mode cleanup).
		rmdir "${E2E_LOG_BASE}" 2>/dev/null || true
		log "Test passed - logs cleaned up"
	fi
	_TEST_LOG_DIR=""
	return "${exit_code}"
}

# ---------- restart detection ----------

_RESTART_BASELINE_FILE=""

# snapshot_csi_restart_baseline writes one line per
# (pod_name, container_name, pod_uid, restart_count,
#  last_termination_started_at, last_termination_reason,
#  last_termination_exit_code) tuple covering every controller and node CSI
# pod into ${_TEST_LOG_DIR}/restart-baseline.txt. Trailing fields are "-"
# when the container has never restarted. Called by init_test after
# start_log_collection so assert_no_csi_restarts can later detect any restart
# that happened during the test window, including ones where the API
# restartCount has not yet propagated.
snapshot_csi_restart_baseline() {
	if [ -z "${_TEST_LOG_DIR}" ]; then
		log "WARNING: snapshot_csi_restart_baseline called before start_log_collection"
		return 0
	fi
	_RESTART_BASELINE_FILE="${_TEST_LOG_DIR}/restart-baseline.txt"
	_snapshot_csi_restarts_into "${_RESTART_BASELINE_FILE}"

	local count
	count=$(wc -l <"${_RESTART_BASELINE_FILE}" 2>/dev/null || echo 0)
	log "Restart baseline captured: ${count} container(s) tracked"
}

# _snapshot_csi_restarts_into writes the current restart snapshot to the given
# file. Shared by baseline capture and assert-time capture so both sides use
# identical parsing and field counts.
_snapshot_csi_restarts_into() {
	local out_file="$1"
	: >"${out_file}"

	local label
	for label in "${CSI_CONTROLLER_SELECTOR}" "${CSI_NODE_SELECTOR}"; do
		kubectl get pods -n "${CSI_NAMESPACE}" -l "${label}" \
			-o jsonpath='{range .items[*]}{.metadata.name}{" "}{.metadata.uid}{"\n"}{range .status.containerStatuses[*]}{"  "}{.name}{" "}{.restartCount}{" "}{.lastState.terminated.startedAt}{" "}{.lastState.terminated.reason}{" "}{.lastState.terminated.exitCode}{"\n"}{end}{end}' \
			2>/dev/null \
			| awk -v out="${out_file}" '
				/^[^ ]/ { pod = $1; uid = $2; next }
				/^  / {
					started   = ($3 == "" ? "-" : $3)
					reason    = ($4 == "" ? "-" : $4)
					exit_code = ($5 == "" ? "-" : $5)
					printf "%s %s %s %s %s %s %s\n", pod, $1, uid, $2, started, reason, exit_code >> out
				}
			' || true
	done
}

# assert_no_csi_restarts diffs the current CSI pod state against the baseline
# captured by snapshot_csi_restart_baseline. Returns 0 if no disallowed
# restart/recreate/vanish events were observed, 1 otherwise. Each baseline
# entry is classified as a controller pod (name matches STS_NAME) or a node
# pod (everything else); entries whose role is permitted via
# E2E_ALLOW_CONTROLLER_RESTARTS=true or E2E_ALLOW_NODE_RESTARTS=true are
# skipped. Logs a structured failure report per offending container so the
# test output points at the exact pod, exit code, and previous-log path.
assert_no_csi_restarts() {
	if [ -z "${_RESTART_BASELINE_FILE}" ] || [ ! -f "${_RESTART_BASELINE_FILE}" ]; then
		log "WARNING: no restart baseline; skipping restart check"
		return 0
	fi

	local current_file="${_TEST_LOG_DIR}/restart-current.txt"
	_snapshot_csi_restarts_into "${current_file}"

	local audit_file="${_TEST_LOG_DIR}/restart-audit.txt"
	: >"${audit_file}"

	local failed=0
	while IFS=' ' read -r pod container baseline_uid baseline_rc baseline_started baseline_reason baseline_exit; do
		[ -z "${pod}" ] && continue

		local role="node"
		case "${pod}" in
		*"${STS_NAME}"*) role="controller" ;;
		esac
		if [ "${role}" = "controller" ] && [ "${E2E_ALLOW_CONTROLLER_RESTARTS:-false}" = "true" ]; then
			continue
		fi
		if [ "${role}" = "node" ] && [ "${E2E_ALLOW_NODE_RESTARTS:-false}" = "true" ]; then
			continue
		fi

		local current_line
		current_line=$(awk -v p="${pod}" -v c="${container}" '$1 == p && $2 == c { print; exit }' "${current_file}")
		if [ -z "${current_line}" ]; then
			printf '%s %s baseline rc=%s started=%s reason=%s exit=%s -> VANISHED\n' \
				"${pod}" "${container}" "${baseline_rc}" "${baseline_started}" \
				"${baseline_reason}" "${baseline_exit}" >>"${audit_file}"
			_report_csi_restart "${pod}" "${container}" "${baseline_rc}" "vanished" "" "" "" "pod no longer present"
			_capture_csi_restart_forensics "${pod}" "${container}"
			failed=1
			continue
		fi
		local current_uid current_rc current_started current_reason current_exit
		current_uid=$(echo "${current_line}" | awk '{print $3}')
		current_rc=$(echo "${current_line}" | awk '{print $4}')
		current_started=$(echo "${current_line}" | awk '{print $5}')
		current_reason=$(echo "${current_line}" | awk '{print $6}')
		current_exit=$(echo "${current_line}" | awk '{print $7}')
		[ -z "${current_started}" ] && current_started="-"
		[ -z "${current_reason}" ] && current_reason="-"
		[ -z "${current_exit}" ] && current_exit="-"

		printf '%s %s rc=%s->%s started=%s->%s reason=%s->%s exit=%s->%s uid_changed=%s\n' \
			"${pod}" "${container}" \
			"${baseline_rc}" "${current_rc}" \
			"${baseline_started}" "${current_started}" \
			"${baseline_reason}" "${current_reason}" \
			"${baseline_exit}" "${current_exit}" \
			"$([ "${baseline_uid}" = "${current_uid}" ] && echo no || echo yes)" \
			>>"${audit_file}"

		if [ "${current_uid}" != "${baseline_uid}" ]; then
			_report_csi_restart "${pod}" "${container}" "${baseline_rc}" "${current_rc}" \
				"${baseline_uid}" "${current_uid}" "" "pod recreated (UID changed)"
			_capture_csi_restart_forensics "${pod}" "${container}"
			failed=1
			continue
		fi

		# Two independent signals catch a restart. restartCount is the
		# obvious one; lastState.terminated.startedAt covers cases where
		# the API restartCount has not yet propagated by check-time. A
		# change in startedAt — including "-" -> timestamp on first
		# restart — proves a new lastState.terminated record was written.
		local triggered=""
		if [ "${current_rc}" -gt "${baseline_rc}" ]; then
			triggered="restartCount increased ${baseline_rc} -> ${current_rc}"
		elif [ "${current_started}" != "${baseline_started}" ] && [ "${current_started}" != "-" ]; then
			triggered="lastState.terminated.startedAt changed ${baseline_started} -> ${current_started}"
		fi

		if [ -n "${triggered}" ]; then
			local terminated
			terminated=$(kubectl get pod -n "${CSI_NAMESPACE}" "${pod}" \
				-o jsonpath="{.status.containerStatuses[?(@.name=='${container}')].lastState.terminated}" \
				2>/dev/null) || terminated=""
			_report_csi_restart "${pod}" "${container}" "${baseline_rc}" "${current_rc}" \
				"${baseline_uid}" "${current_uid}" "${terminated}" "${triggered}"
			_capture_csi_restart_forensics "${pod}" "${container}"
			failed=1
		fi
	done <"${_RESTART_BASELINE_FILE}"

	if [ "${failed}" -ne 0 ]; then
		log "FAIL: unexpected CSI pod restart(s) detected during test"
		log "  audit log: ${audit_file}"
		return 1
	fi
	log "OK: no CSI pod restarts during test (audit: ${audit_file})"
	return 0
}

# _capture_csi_restart_forensics dumps three best-effort forensic files for
# the offending (pod, container) pair into ${_TEST_LOG_DIR}:
#
#   restart-describe-<pod>.txt — kubectl describe pod (full container
#       statuses and any events embedded in the describe output).
#   restart-events-<pod>.txt   — kubectl get events --field-selector
#       involvedObject.name=<pod>. Catches OOMKilling / Unhealthy / BackOff
#       events that often disappear from describe pod once the pod re-enters
#       Ready state.
#   <role>-<pod>-<container>-previous.log — kubectl logs --previous, with
#       explicit stderr capture. If the kubectl call fails or returns empty,
#       the file contains a single explanatory line so an empty or missing
#       file always means "we never ran the capture", never "the capture
#       silently failed."
#
# Helper is called by assert_no_csi_restarts immediately after
# _report_csi_restart, both in the UID-changed branch and in the
# restartCount / startedAt-triggered branch.
_capture_csi_restart_forensics() {
	local pod="$1" container="$2"
	if [ -z "${_TEST_LOG_DIR}" ] || [ ! -d "${_TEST_LOG_DIR}" ]; then
		return 0
	fi

	local describe_file="${_TEST_LOG_DIR}/restart-describe-${pod}.txt"
	kubectl describe pod -n "${CSI_NAMESPACE}" "${pod}" \
		>"${describe_file}" 2>&1 || true

	local events_file="${_TEST_LOG_DIR}/restart-events-${pod}.txt"
	kubectl get events -n "${CSI_NAMESPACE}" \
		--field-selector "involvedObject.name=${pod}" \
		>"${events_file}" 2>&1 || true

	local role="node"
	case "${pod}" in
	*"${STS_NAME}"*) role="controller" ;;
	esac
	local previous_file="${_TEST_LOG_DIR}/${role}-${pod}-${container}-previous.log"
	# Redirect ordering matters: `2>&1 1>file` first dupes fd2 to the
	# command-substitution capture pipe (where fd1 currently points), then
	# sends fd1 to file. Net effect: stdout -> file, stderr -> captured
	# into previous_err. The inverse `1>file 2>&1` sends both streams to
	# the file and would capture nothing useful.
	local previous_err previous_exit
	previous_err=$(kubectl logs -n "${CSI_NAMESPACE}" "${pod}" -c "${container}" --previous \
		2>&1 1>"${previous_file}")
	previous_exit=$?
	# If the file is empty after a successful call OR the call failed,
	# replace its contents with a structured note so the operator can
	# always tell capture-attempted from capture-skipped.
	if [ ! -s "${previous_file}" ]; then
		printf '<no previous log: kubectl exit=%s stderr=%q>\n' \
			"${previous_exit}" "${previous_err}" >"${previous_file}"
	fi
}

# _report_csi_restart prints a structured restart report via log().
# Args: pod container baseline_rc current_rc baseline_uid current_uid terminated_json reason_summary
_report_csi_restart() {
	local pod="$1" container="$2" baseline_rc="$3" current_rc="$4"
	local baseline_uid="$5" current_uid="$6" terminated="$7" reason_summary="$8"
	log "RESTART DETECTED: pod=${pod} container=${container}"
	log "  reason: ${reason_summary}"
	log "  restartCount: ${baseline_rc} -> ${current_rc}"
	if [ -n "${baseline_uid}" ] && [ -n "${current_uid}" ] && [ "${baseline_uid}" != "${current_uid}" ]; then
		log "  pod UID: ${baseline_uid} -> ${current_uid}"
	fi
	if [ -n "${terminated}" ]; then
		log "  lastState.terminated: ${terminated}"
	fi
	local prefix="node"
	case "${pod}" in
	*"${STS_NAME}"*) prefix="controller" ;;
	esac
	log "  previous logs: ${_TEST_LOG_DIR}/${prefix}-${pod}-previous.log"
}

# ---------- unknown-partition detection ----------

_UNKNOWN_PARTITIONS_BASELINE_FILE=""

# snapshot_unknown_partitions_baseline writes one line per MeshStorNodeDevice
# CR ("<msnd_name> <unknown_partition_count>") into
# ${_TEST_LOG_DIR}/unknown-partitions-baseline.txt. Missing
# status.unknownPartitions reads as 0. Called by init_test after
# start_log_collection so assert_no_new_unknown_partitions can later detect any
# MSND whose unknown-partition count grew during the test window.
snapshot_unknown_partitions_baseline() {
	if [ -z "${_TEST_LOG_DIR}" ]; then
		log "WARNING: snapshot_unknown_partitions_baseline called before start_log_collection"
		return 0
	fi
	_UNKNOWN_PARTITIONS_BASELINE_FILE="${_TEST_LOG_DIR}/unknown-partitions-baseline.txt"
	: >"${_UNKNOWN_PARTITIONS_BASELINE_FILE}"

	kubectl get msnd \
		-o jsonpath='{range .items[*]}{.metadata.name}{" "}{.status.unknownPartitions}{"\n"}{end}' \
		2>/dev/null \
		| awk -v out="${_UNKNOWN_PARTITIONS_BASELINE_FILE}" '
			NF == 0 { next }
			{ count = ($2 == "") ? 0 : $2; printf "%s %s\n", $1, count >> out }
		' || true

	local count
	count=$(wc -l <"${_UNKNOWN_PARTITIONS_BASELINE_FILE}" 2>/dev/null || echo 0)
	log "Unknown-partition baseline captured: ${count} MSND(s) tracked"
}

# assert_no_pre_existing_orphans refuses to start a test run if any
# MeshStorNodeDevice already reports unknownPartitions > 0. The reconciler
# has no autonomous orphan-partition cleanup (a kernel partition with a
# 777777*-* UUID but no MeshStorVolume claim persists across pod restarts
# and redeploys), and downstream absolute-zero orphan assertions
# (e.g. 2c1d-csi-restart during-create) would mis-attribute the stale orphan
# to the current test. Waits up to ${timeout}s (default 30) for MSND status
# to populate after CSI start before judging. Dies on detection so the
# operator wipes the stale 777777*-* partitions before continuing.
assert_no_pre_existing_orphans() {
	local timeout="${1:-30}"
	local elapsed=0
	while [ "${elapsed}" -lt "${timeout}" ]; do
		local populated
		populated=$(kubectl get msnd -o jsonpath='{range .items[*]}{.status.updatedAt}{"\n"}{end}' 2>/dev/null \
			| grep -c .)
		if [ "${populated:-0}" -gt 0 ]; then
			local total
			total=$(kubectl get msnd -o jsonpath='{range .items[*]}{.status.unknownPartitions}{"\n"}{end}' 2>/dev/null \
				| awk '{s+=$1} END{print s+0}')
			if [ "${total}" = "0" ]; then
				log "OK: no pre-existing orphan partitions across ${populated} MSND(s)"
				return 0
			fi
			log "Pre-existing orphan partition distribution:"
			kubectl get msnd -o jsonpath='{range .items[*]}{.spec.node}{" "}{.spec.device}{" "}{.status.unknownPartitions}{"\n"}{end}' \
				| awk '$3 > 0 {printf "  %s %s: %s unknown partitions\n", $1, $2, $3}'
			die "Cluster carries ${total} pre-existing orphan partition(s); refusing to run tests. Wipe stale 777777*-* partitions on the listed devices and retry."
		fi
		sleep 5
		elapsed=$((elapsed + 5))
	done
	die "MSND status did not populate within ${timeout}s; cannot verify orphan partition baseline"
}

# _report_unknown_partitions prints a structured unknown-partition report via log().
# Args: msnd baseline_count current_count node device
_report_unknown_partitions() {
	local msnd="$1" baseline="$2" current="$3" node="$4" device="$5"
	log "UNKNOWN PARTITION DETECTED: msnd=${msnd} node=${node:-?} device=${device:-?}"
	log "  unknownPartitions: ${baseline} -> ${current}"
	log "  msnd: kubectl get msnd ${msnd} -o yaml"
	log "  preserved logs: ${_TEST_LOG_DIR}"
}

# assert_no_new_unknown_partitions diffs the current MSND state against the
# baseline captured by snapshot_unknown_partitions_baseline. Returns 0 if no
# MSND has more unknown partitions now than at the baseline, 1 otherwise.
# When E2E_ALLOW_UNKNOWN_PARTITIONS=true the check is skipped (logged and
# returns 0). MSNDs that vanished between snapshots are skipped with a warning;
# MSNDs that appeared between snapshots are treated as baseline=0 (so any
# current>0 fails). A missing status.unknownPartitions field reads as 0 on
# both sides.
assert_no_new_unknown_partitions() {
	if [ "${E2E_ALLOW_UNKNOWN_PARTITIONS:-false}" = "true" ]; then
		log "OK: unknown-partition check skipped (E2E_ALLOW_UNKNOWN_PARTITIONS=true)"
		return 0
	fi
	if [ -z "${_UNKNOWN_PARTITIONS_BASELINE_FILE}" ] || [ ! -f "${_UNKNOWN_PARTITIONS_BASELINE_FILE}" ]; then
		log "WARNING: no unknown-partition baseline; skipping unknown-partition check"
		return 0
	fi

	local current_file="${_TEST_LOG_DIR}/unknown-partitions-current.txt"
	: >"${current_file}"
	kubectl get msnd \
		-o jsonpath='{range .items[*]}{.metadata.name}{" "}{.status.unknownPartitions}{"\n"}{end}' \
		2>/dev/null \
		| awk -v out="${current_file}" '
			NF == 0 { next }
			{ count = ($2 == "") ? 0 : $2; printf "%s %s\n", $1, count >> out }
		' || true

	local failed=0
	local msnd baseline_count
	while IFS=' ' read -r msnd baseline_count; do
		[ -z "${msnd}" ] && continue
		local current_line current_count
		current_line=$(awk -v m="${msnd}" '$1 == m { print; exit }' "${current_file}")
		if [ -z "${current_line}" ]; then
			log "WARNING: MSND ${msnd} present in baseline but missing in current snapshot; skipping"
			continue
		fi
		current_count=$(echo "${current_line}" | awk '{print $2}')
		current_count="${current_count:-0}"
		baseline_count="${baseline_count:-0}"
		if [ "${current_count}" -gt "${baseline_count}" ]; then
			local node device
			node=$(kubectl get msnd "${msnd}" -o jsonpath='{.spec.node}' 2>/dev/null) || node=""
			device=$(kubectl get msnd "${msnd}" -o jsonpath='{.spec.device}' 2>/dev/null) || device=""
			_report_unknown_partitions "${msnd}" "${baseline_count}" "${current_count}" "${node}" "${device}"
			failed=1
		fi
	done <"${_UNKNOWN_PARTITIONS_BASELINE_FILE}"

	local current_count_new
	while IFS=' ' read -r msnd current_count_new; do
		[ -z "${msnd}" ] && continue
		if awk -v m="${msnd}" '$1 == m { found=1; exit } END { exit !found }' "${_UNKNOWN_PARTITIONS_BASELINE_FILE}"; then
			continue
		fi
		current_count_new="${current_count_new:-0}"
		if [ "${current_count_new}" -gt 0 ]; then
			local node device
			node=$(kubectl get msnd "${msnd}" -o jsonpath='{.spec.node}' 2>/dev/null) || node=""
			device=$(kubectl get msnd "${msnd}" -o jsonpath='{.spec.device}' 2>/dev/null) || device=""
			_report_unknown_partitions "${msnd}" "0" "${current_count_new}" "${node}" "${device}"
			failed=1
		fi
	done <"${current_file}"

	if [ "${failed}" -ne 0 ]; then
		log "FAIL: new unknown partition(s) detected during test"
		return 1
	fi
	log "OK: no new unknown partitions during test"
	return 0
}

# ---------- cluster setup / teardown ----------

setup_namespace() {
	log "Creating test namespace ${TEST_NAMESPACE}"
	kubectl create namespace "${TEST_NAMESPACE}" --dry-run=client -o yaml | kubectl apply -f -
	# Copy image pull secret from CSI namespace so workload images can be pulled on all nodes.
	if kubectl get secret -n "${CSI_NAMESPACE}" ghcr.io >/dev/null 2>&1; then
		kubectl get secret -n "${CSI_NAMESPACE}" ghcr.io -o json \
			| jq 'del(.metadata.namespace,.metadata.resourceVersion,.metadata.uid,.metadata.creationTimestamp)' \
			| kubectl apply -n "${TEST_NAMESPACE}" -f - >&2
		kubectl patch -n "${TEST_NAMESPACE}" serviceaccount default \
			--type merge -p '{"imagePullSecrets":[{"name":"ghcr.io"}]}' >&2
	fi
}

setup_storageclass() {
	log "Creating StorageClass ${STORAGE_CLASS}"
	log "subsystem: ${SUBSYSTEM:-omitted}"
	log "bitmap: ${BITMAP:-omitted}"
	log "sector: ${SECTOR_SIZE:-omitted}"
	{
		cat <<EOF
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
  name: ${STORAGE_CLASS}
  labels:
    app.kubernetes.io/managed-by: meshstor-e2e
provisioner: ${PROVISIONER}
reclaimPolicy: Delete
volumeBindingMode: Immediate
allowVolumeExpansion: true
parameters:
  replicaCount: "${REPLICA_COUNT}"
  stripeWidth: "${STRIPE_WIDTH}"
EOF
		[ -n "${SUBSYSTEM:-}" ] && printf '  subsystem: "%s"\n' "${SUBSYSTEM}"
		[ -n "${BITMAP:-}" ] && printf '  bitmap: "%s"\n' "${BITMAP}"
		[ -n "${SECTOR_SIZE:-}" ] && printf '  sectorSize: "%s"\n' "${SECTOR_SIZE}"
		[ -n "${MEMBER_MISSING_TIMEOUT:-}" ] && printf '  memberMissingTimeout: "%s"\n' "${MEMBER_MISSING_TIMEOUT}"
	} | kubectl apply -f -
}

# detect_sector_size exports SECTOR_SIZE (only when unset) to the logical block
# size present on the most nodes, so the default StorageClass provisions on any
# cluster regardless of drive LBS instead of relying on the driver's 512
# default happening to match the hardware. An explicit SECTOR_SIZE is respected.
detect_sector_size() {
	if [ -n "${SECTOR_SIZE:-}" ]; then
		return 0
	fi
	local best="" elapsed=0
	# Node-device CRs are published shortly after the CSI node pods start.
	while [ "${elapsed}" -lt 30 ]; do
		best=$(kubectl get msnd -o jsonpath='{range .items[*]}{.spec.sectorSize}{" "}{.spec.node}{"\n"}{end}' 2>/dev/null \
			| awk '$1 != "" && $1 != 0 { if (!seen[$1","$2]++) cnt[$1]++ } END { b=""; bc=-1; for (s in cnt) if (cnt[s]+0 > bc) { bc=cnt[s]+0; b=s } print b }')
		[ -n "${best}" ] && break
		sleep 2
		elapsed=$((elapsed + 2))
	done
	if [ -n "${best}" ]; then
		export SECTOR_SIZE="${best}"
		log "Auto-detected SECTOR_SIZE=${SECTOR_SIZE} (logical_block_size available on the most nodes)"
	fi
}

setup_test_env() {
	setup_namespace
	wait_csi_ready
	check_clock_skew
	detect_sector_size
	setup_storageclass
}

# check_clock_skew compares this host's clock against a cluster node's and
# refuses to run when they disagree. No part of the harness depends on the two
# agreeing any more, but a skewed host makes every harness timestamp misleading
# against the driver's own klog lines, and a run nobody can read afterwards is
# not worth the hour it takes. Abort rather than produce one.
#
# When the cluster clock cannot be read at all the check is skipped rather than
# fatal: an un-execable pod says nothing about the clock, and failing the suite
# over it would trade one unreadable run for no run at all. The skip is logged,
# never silent.
check_clock_skew() {
	local pod cluster_epoch skew
	pod=$(kubectl get pods -n "${CSI_NAMESPACE}" -l "${CSI_NODE_SELECTOR}" \
		-o jsonpath='{.items[0].metadata.name}' 2>/dev/null) || true
	if [ -z "${pod}" ]; then
		log "WARNING: no node pod to read the cluster clock from - clock check skipped"
		return
	fi

	cluster_epoch=$(kubectl exec -n "${CSI_NAMESPACE}" "${pod}" -c csi-plugin \
		-- date +%s 2>/dev/null) || true
	case "${cluster_epoch}" in
	'' | *[!0-9]*)
		log "WARNING: could not read the cluster clock from ${pod} - clock check skipped"
		return
		;;
	esac

	skew=$(($(date +%s) - cluster_epoch))
	if [ "${skew}" -lt 0 ]; then
		skew=$((-skew))
	fi
	if [ "${skew}" -le 5 ]; then
		return
	fi

	log "ERROR: this host's clock differs from the cluster's by ${skew}s"
	log "ERROR: harness timestamps would not line up with driver klog times"
	die "fix the clock before running e2e: sudo timedatectl set-ntp true"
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

# Tests register their per-test cleanup function by assigning its name to
# _TEST_CLEANUP_FN after init_test. on_test_exit invokes it.
_TEST_CLEANUP_FN=""

# assert_shared_volume_healed verifies the shared workload's volume returned
# to Synced with all EXPECTED_DEVICES active. Waits up to `timeout` seconds
# for auto-heal. Returns 0 on healthy/healed, 1 on timeout.
#
# Rationale: when tests run orchestrated from all.sh they reuse a single
# shared workload. A disruptive test that leaves the shared volume degraded
# silently corrupts the baseline of whichever test runs next. Running this
# at the END of every test attributes the damage to the producer, and the
# auto-heal window gives the reconciler time to recover on its own before
# we fail the suite. In standalone mode there is no shared volume — callers
# should gate the invocation on E2E_ENV_READY.
#
# One heal outlasts the default timeout. A cut can land between md's
# bitmap header write and its superblock write, leaving a remote partition
# whose bitmap events are behind its own superblock. The node driver refuses
# to re-add that partition on every pass, and replaces it with a new partition
# and a full sync only when the volume's memberMissingTimeout (900 s by
# default) expires. When the timeout runs out while this test's node driver
# logs hold that refusal for the shared volume, the wait grows once by the
# volume's memberMissingTimeout. The replacement's sync then gets about the
# same `timeout` any other heal gets, since the partition went Missing before
# this check began.
assert_shared_volume_healed() {
	local timeout="${1:-300}"
	local shared_name="${E2E_WORKLOAD:-shared}"
	local shared_pvc="e2e-pvc-${shared_name}"

	local shared_vol
	shared_vol=$(get_pv_from_pvc "${shared_pvc}")
	if [ -z "${shared_vol}" ]; then
		log "  post-test: shared PVC ${shared_pvc} has no bound PV (skipping auto-heal check)"
		return 0
	fi

	force_ngv "${shared_vol}"
	local phase active partitions
	phase=$(kubectl get msvol "${shared_vol}" -o jsonpath='{.status.phase}' 2>/dev/null) || phase=""
	active=$(kubectl get msvol "${shared_vol}" -o jsonpath='{.status.activeDevices}' 2>/dev/null) || active=0
	active="${active:-0}"
	partitions=$(kubectl get msvol "${shared_vol}" -o jsonpath='{.status.partitions}' 2>/dev/null \
		| jq 'length' 2>/dev/null) || partitions=0
	partitions="${partitions:-0}"
	if [ "${phase}" = "Synced" ] \
		&& [ "${active}" = "${EXPECTED_DEVICES}" ] \
		&& [ "${partitions}" = "${EXPECTED_DEVICES}" ]; then
		return 0
	fi

	log "WARNING: post-test shared volume ${shared_vol} unhealthy (phase=${phase:-?}, active=${active}/${EXPECTED_DEVICES}, partitions=${partitions}/${EXPECTED_DEVICES}); waiting up to ${timeout}s for auto-heal"

	local elapsed=0 missing_timeout=""
	while [ "${elapsed}" -lt "${timeout}" ]; do
		force_ngv "${shared_vol}"
		phase=$(kubectl get msvol "${shared_vol}" -o jsonpath='{.status.phase}' 2>/dev/null) || phase=""
		active=$(kubectl get msvol "${shared_vol}" -o jsonpath='{.status.activeDevices}' 2>/dev/null) || active=0
		active="${active:-0}"
		partitions=$(kubectl get msvol "${shared_vol}" -o jsonpath='{.status.partitions}' 2>/dev/null \
			| jq 'length' 2>/dev/null) || partitions=0
		partitions="${partitions:-0}"
		if [ "${phase}" = "Synced" ] \
			&& [ "${active}" = "${EXPECTED_DEVICES}" ] \
			&& [ "${partitions}" = "${EXPECTED_DEVICES}" ]; then
			log "WARNING: post-test shared volume auto-healed after ${elapsed}s — previous test left it degraded"
			return 0
		fi
		sleep 2
		elapsed=$((elapsed + 2))
		if [ "${elapsed}" -ge "${timeout}" ] && [ -z "${missing_timeout}" ] \
			&& torn_bitmap_refusal_logged "${shared_vol}"; then
			missing_timeout=$(get_msvol_field "${shared_vol}" '{.spec.memberMissingTimeout}')
			# The driver reads a value below its 60 s floor as its 900 s
			# default (GetMemberMissingTimeout); so does an unreadable one here.
			if ! [ "${missing_timeout:-0}" -ge 60 ] 2>/dev/null; then
				missing_timeout=900
			fi
			log "WARNING: post-test shared volume ${shared_vol}: a node driver refuses to re-add a partition whose bitmap events are behind its superblock; it is replaced when the ${missing_timeout}s memberMissingTimeout expires, waiting up to ${missing_timeout}s more"
			timeout=$((timeout + missing_timeout))
		fi
	done

	log "FAIL: post-test shared volume ${shared_vol} did not heal within ${timeout}s (phase=${phase:-?}, active=${active}/${EXPECTED_DEVICES}, partitions=${partitions}/${EXPECTED_DEVICES})"
	return 1
}

# torn_bitmap_refusal_logged reports whether this test's node driver logs hold
# a refused re-add of a partition of <vol_name> whose bitmap events are behind
# its own superblock. Every pass logs the refusal again until the partition is
# replaced, so a test that starts with the partition already refused sees it too.
torn_bitmap_refusal_logged() {
	local vol_name="$1"
	[ -n "${_TEST_LOG_DIR}" ] || return 1
	grep -hsF "re-add of reconnected member refused" "${_TEST_LOG_DIR}"/node-*.log \
		| grep -F "pvc=\"${vol_name}\"" \
		| grep -qF "are behind the superblock"
}

# on_test_exit is the standard EXIT trap handler installed by init_test. It:
#   1. puts back a rebuild speed limit annotation save_rebuild_limit recorded
#   2. runs the test's registered cleanup function (${_TEST_CLEANUP_FN})
#   3. runs the post-test shared-volume auto-heal guard (orchestrated mode)
#   4. calls stop_log_collection, which also asserts no CSI restarts
#   5. runs cleanup_all in standalone mode
#   6. exits with the worst-of exit code
on_test_exit() {
	local exit_code="$1"

	# Outside the test's own cleanup, whose errors are dropped below, and before
	# the heal check, which waits for rebuilds a held node would keep crawling.
	if ! restore_rebuild_limit; then
		[ "${exit_code}" -eq 0 ] && exit_code=1
	fi

	if [ -n "${_TEST_CLEANUP_FN}" ] && declare -F "${_TEST_CLEANUP_FN}" >/dev/null; then
		"${_TEST_CLEANUP_FN}" 2>/dev/null || true
	fi

	if [ "${E2E_ENV_READY:-}" = "true" ]; then
		if ! assert_shared_volume_healed 300; then
			[ "${exit_code}" -eq 0 ] && exit_code=1
		fi
	fi

	# Promote any soft fail() calls to a non-zero exit code so stop_log_collection
	# preserves logs and all.sh records the test in its failed= accumulator.
	if [ "${E2E_FAIL:-0}" -gt 0 ] && [ "${exit_code}" -eq 0 ]; then
		exit_code=1
	fi

	# stop_log_collection re-raises to 1 when it detects a CSI restart;
	# `|| exit_code=$?` captures that without tripping `set -e`.
	stop_log_collection "${exit_code}" || exit_code=$?

	if [ -z "${E2E_ENV_READY:-}" ]; then
		cleanup_all || true
	fi

	exit "${exit_code}"
}

# init_test sets up the environment, starts log collection, and registers the
# standard EXIT trap (on_test_exit). When run from all.sh (E2E_ENV_READY=true),
# only workloads are cleaned up. When run standalone, the full environment is
# created and torn down. Logs are preserved on failure and removed on success.
init_test() {
	local test_name
	test_name=$(basename "$0" .sh)
	test_name="${test_name#test-}"

	if [ -z "${E2E_ENV_READY:-}" ]; then
		setup_test_env
	fi
	start_log_collection "${test_name}"
	snapshot_csi_restart_baseline
	snapshot_unknown_partitions_baseline
	# shellcheck disable=SC2154
	trap '_e=$?; on_test_exit "$_e"' EXIT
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
	local sc="${2:-${STORAGE_CLASS}}"
	local size="${3:-${PVC_SIZE}}"
	local node="${4:-}"
	local pvc="e2e-pvc-${name}"
	local deploy="e2e-workload-${name}"

	log "Creating workload: ${name}${node:+ (pinned to ${node})}"
	{
		cat <<EOF
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: ${pvc}
  labels:
    meshstor-e2e: workload
spec:
  accessModes: [ReadWriteOnce]
  storageClassName: ${sc}
  resources:
    requests:
      storage: ${size}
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
EOF
		if [ -n "${node}" ]; then
			cat <<EOF
      nodeSelector:
        kubernetes.io/hostname: ${node}
EOF
		fi
		cat <<EOF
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
	} | kubectl apply -n "${TEST_NAMESPACE}" -f - >&2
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

# wait_workload_replaced waits until the workload has a Running pod whose
# UID differs from pre_pod and that has begun writing. Use after a
# disruption that should have evicted the workload's pod: a silent
# auto-heal regression (no eviction) fails this gate. wait_workload_ready
# is insufficient on its own because an evicted pod stays in phase=Running
# until terminationGracePeriod expires, so a UID comparison taken right
# after wait_workload_ready can still see the old pod.
wait_workload_replaced() {
	local name="$1" pre_pod="$2" timeout="${3:-300}"
	local deploy="e2e-workload-${name}"
	log "Waiting up to ${timeout}s for ${name} pod to be replaced (was ${pre_pod})..."

	local elapsed=0
	while [ "${elapsed}" -lt "${timeout}" ]; do
		local pod
		pod=$(kubectl get pods -n "${TEST_NAMESPACE}" -l "app=${deploy}" \
			--field-selector=status.phase=Running \
			-o jsonpath='{range .items[*]}{.metadata.name} {.metadata.deletionTimestamp}{"\n"}{end}' 2>/dev/null \
			| awk -v pre="${pre_pod}" '$1 != pre && $2 == "" {print $1; exit}')
		if [ -n "${pod}" ]; then
			local count
			count=$(kubectl exec -n "${TEST_NAMESPACE}" "${pod}" -c writer -- \
				sh -c 'wc -l < /volume/writes.log 2>/dev/null || echo 0' 2>/dev/null) || count=0
			if [ "${count}" -gt 5 ]; then
				log "Workload ${name} replaced: pod=${pod} (was ${pre_pod}), writes=${count}"
				return 0
			fi
		fi
		sleep 5
		elapsed=$((elapsed + 5))
	done
	die "Workload ${name} pod was not replaced within ${timeout}s (pre_pod=${pre_pod}); eviction path did not fire"
}

# restage_workload runs one real NodeUnstageVolume → NodeStageVolume of the
# workload's volume on the node its pod runs on. A pod delete is not one: the
# Deployment starts the replacement before the old pod is gone, and on the same
# node kubelet keeps the volume staged. This scales the Deployment to 0, waits
# until NodeUnstageVolume stopped the MD device on the node, and scales it back
# to 1 with every other node tainted until the new pod is bound there. The taint
# leaves the driver's placement alone (see taint_node) and the Deployment
# unchanged, so the shared workload can be restaged too.
restage_workload() {
	local name="$1" timeout="${2:-300}"
	local deploy="e2e-workload-${name}" node vol_name others other waited scaled=0 bound=""
	node=$(get_workload_node "${name}")
	[ -n "${node}" ] || die "restage ${name}: no running pod"
	vol_name=$(get_pv_from_pvc "e2e-pvc-${name}")
	[ -n "${vol_name}" ] || die "restage ${name}: no PV"

	log "Restaging ${name} on ${node}: scaling ${deploy} to 0"
	kubectl -n "${TEST_NAMESPACE}" scale deployment "${deploy}" --replicas=0 >/dev/null \
		|| die "restage ${name}: scale to 0 failed"
	waited=0
	while [ -n "$(kubectl get pods -n "${TEST_NAMESPACE}" -l "app=${deploy}" -o name 2>/dev/null)" ]; do
		[ "${waited}" -lt 180 ] || die "restage ${name}: pod still present 180s after the scale to 0"
		sleep 2
		waited=$((waited + 2))
	done
	# NodeUnstageVolume stops the MD device: one still on the node means the
	# volume never unstaged.
	waited=0
	while [ -n "$(find_volume_md_on_node "${node}" "${vol_name}" 2>/dev/null)" ]; do
		[ "${waited}" -lt 120 ] || die "restage ${name}: MD device still on ${node} 120s after the pod left: not unstaged"
		sleep 2
		waited=$((waited + 2))
	done
	log "Restaging ${name}: unstaged on ${node}; scaling ${deploy} to 1"

	others=$(get_cluster_nodes | tr ' ' '\n' | grep -vxF "${node}" || true)
	for other in ${others}; do taint_node "${other}" >/dev/null; done
	kubectl -n "${TEST_NAMESPACE}" scale deployment "${deploy}" --replicas=1 >/dev/null && scaled=1
	waited=0
	while [ "${scaled}" = 1 ] && [ -z "${bound}" ] && [ "${waited}" -lt 60 ]; do
		sleep 1
		waited=$((waited + 1))
		bound=$(kubectl get pods -n "${TEST_NAMESPACE}" -l "app=${deploy}" -o jsonpath='{.items[0].spec.nodeName}' 2>/dev/null || true)
	done
	for other in ${others}; do untaint_node "${other}"; done
	[ "${scaled}" = 1 ] || die "restage ${name}: scale to 1 failed"
	[ "${bound}" = "${node}" ] || die "restage ${name}: new pod bound to '${bound}', not ${node}"
	wait_workload_ready "${name}" "${timeout}"
}

# ---------- write progress ----------

# wait_writes_resume polls until the write count exceeds prev_count + SETTLE_WRITES,
# proving that I/O resumed after disruption.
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
	log "FAIL: writes did not resume after ${SETTLE_TIMEOUT}s"
	return 1
}

# ---------- write gap detection ----------

# detect_write_gaps checks for timestamp gaps in the write log.
# It reads lines from start_line+1 to end_line and reports any consecutive
# pair whose difference exceeds GAP_THRESHOLD seconds.
# Returns 0 if no gaps found, 1 if gaps detected.
# Output: one line per gap in the format "gap=Ns at line L (T1 -> T2)"
detect_write_gaps() {
	local pod="$1" start_line="$2" end_line="$3"
	local range_start=$((start_line + 1))

	# Nothing to check if fewer than 2 lines in range.
	if [ "${end_line}" -le "${range_start}" ]; then
		return 0
	fi

	local timestamps
	timestamps=$(kubectl exec -n "${TEST_NAMESPACE}" "${pod}" -c writer -- \
		sh -c "sed -n '${range_start},${end_line}p' /volume/writes.log" 2>/dev/null) || return 0

	local gaps
	gaps=$(echo "${timestamps}" | awk -v threshold="${GAP_THRESHOLD}" -v start="${start_line}" '
		NR == 1 { prev = $1; prev_nr = NR; next }
		{
			diff = $1 - prev
			if (diff > threshold) {
				printf "gap=%ds at line %d (%d -> %d)\n", diff, prev_nr + start, prev, $1
			}
			prev = $1
			prev_nr = NR
		}
	')

	if [ -n "${gaps}" ]; then
		echo "${gaps}"
		return 1
	fi
	return 0
}

# ---------- data integrity ----------

# write_checksum_data writes random data and stores its SHA256 checksum.
# Arguments: $1 = pod, $2 = name (stored under /volume/integrity/<name>),
#            $3 = size in MB (default: 1)
write_checksum_data() {
	local pod="$1" name="$2" size_mb="${3:-1}"
	log "Writing ${size_mb}MB checksum data: ${name}"
	kubectl exec -n "${TEST_NAMESPACE}" "${pod}" -c writer -- \
		sh -c "mkdir -p /volume/integrity && \
			dd if=/dev/urandom bs=1M count=${size_mb} 2>/dev/null | \
			tee /volume/integrity/${name}.bin | \
			sha256sum | awk '{print \$1}' > /volume/integrity/${name}.sha256 && \
			sync /volume/integrity/${name}.bin /volume/integrity/${name}.sha256"
}

# verify_checksum_data re-checksums the data file and compares to stored hash.
# Arguments: $1 = pod, $2 = name
# Returns 0 on match, 1 on mismatch, failed read or genuinely-missing file.
#
# The data is read with direct I/O: the page cache of the node that wrote the
# file would answer a normal read without the array. One member serves the
# read; assert_mirrors_match compares the members.
#
# The existence check and the integrity compare run in ONE pod-side exec, so the
# verdict is atomic and a transient `kubectl exec`/transport failure (nonzero
# exit) is distinguishable from a real data verdict (exit 0 plus a known token).
# Transport failures are retried; only an exit-0 verdict that the file is absent
# is reported as data loss. Two separate execs that blamed ANY nonzero exit on
# a missing file would misreport a flaky exec as data loss. Keeping the
# missing/exec-failure verdicts distinct also turns a genuine post-recycle
# file loss into an unambiguous, escalatable signal.
verify_checksum_data() {
	local pod="$1" name="$2"
	local out rc attempt=0
	local max_attempts=5

	while :; do
		rc=0
		out=$(kubectl exec -n "${TEST_NAMESPACE}" "${pod}" -c writer -- sh -c '
			d=/volume/integrity n=$1
			[ -f "$d/$n.sha256" ] || { echo MISSING_SHA; exit 0; }
			[ -f "$d/$n.bin" ]    || { echo MISSING_BIN; exit 0; }
			exp=$(cat "$d/$n.sha256")
			act=$(set -o pipefail; dd if="$d/$n.bin" bs=1M iflag=direct status=none | sha256sum | awk "{print \$1}") \
				|| { echo READ_FAILED; exit 0; }
			[ "$exp" = "$act" ] && echo OK || echo "MISMATCH exp=$exp act=$act"
		' sh "${name}") || rc=$?
		if [ "${rc}" -eq 0 ]; then
			break
		fi
		attempt=$((attempt + 1))
		if [ "${attempt}" -ge "${max_attempts}" ]; then
			log "  FAIL: ${name}: kubectl exec failed ${max_attempts}x (transport error, not a data verdict)"
			return 1
		fi
		sleep 2
	done

	case "${out}" in
	OK)
		log "  OK: checksum match for ${name}"
		return 0
		;;
	MISSING_SHA)
		log "  FAIL: checksum file genuinely absent on volume (exec OK): ${name}.sha256"
		return 1
		;;
	MISSING_BIN)
		log "  FAIL: data file genuinely absent on volume (exec OK): ${name}.bin"
		return 1
		;;
	READ_FAILED)
		log "  FAIL: data file cannot be read (the dd error is above; not a checksum verdict): ${name}.bin"
		return 1
		;;
	*)
		log "  FAIL: checksum verify for ${name}: ${out:-<no output>}"
		return 1
		;;
	esac
}

# acked_lines POD OUT writes to OUT the distinct lines of the write log that
# the writer had acknowledged when POD read it. The writer appends a line only
# after the fsync of the one before returned, or after it gave up on that one
# and logged so: every value but the last one counts, and nothing counts once
# the writer gave up. rc 1 when nothing counts.
acked_lines() {
	local pod="$1" out="$2" raw last
	raw=$(timeout 25 kubectl exec -n "${TEST_NAMESPACE}" "${pod}" -c writer -- cat /volume/writes.log 2>/dev/null) || return 1
	# A give-up is logged before the next line is written; the pause lets the log catch up.
	sleep 2
	if {
		kubectl logs -n "${TEST_NAMESPACE}" "${pod}" -c writer 2>/dev/null
		kubectl logs -n "${TEST_NAMESPACE}" "${pod}" -c writer --previous 2>/dev/null
	} | grep -q 'write failed after'; then
		log "  ${pod}: the writer gave up on a write; none of its lines count as acknowledged"
		return 1
	fi
	last=$(printf '%s\n' "${raw}" | tail -n 1)
	printf '%s\n' "${raw}" | grep -v -x -F -e "${last}" | grep . | LC_ALL=C sort -u >"${out}"
	[ -s "${out}" ]
}

# volume_lines POD OUT writes to OUT the distinct lines of the write log as POD
# reads it now.
volume_lines() {
	timeout 25 kubectl exec -n "${TEST_NAMESPACE}" "$1" -c writer -- cat /volume/writes.log 2>/dev/null | grep . | LC_ALL=C sort -u >"$2"
}

# ---------- MD/MS namespace helpers ----------

# list_md_devices NODE
# Print the basename of every md*/ms* RAID array on NODE, one per line.
# Returns 0 even when no arrays exist. Mirrors the Go-side prefix logic in
# pkg/blkid/common.go:IsMDArrayName — meshstor-md publishes arrays under
# the ms* namespace when /proc/msstat exists; upstream md_mod uses md*.
list_md_devices() {
	local node="$1"
	exec_on_csi_pod "${node}" \
		sh -c 'ls -d /sys/block/m[ds][0-9]* 2>/dev/null | sed "s|/sys/block/||"' \
		2>/dev/null || true
}

# md_sysfs_subdir NAME
# Echo "ms" for ms-prefixed arrays, "md" otherwise. Mirrors
# pkg/blkid/common.go:MDSysfsSubdir. The meshstor-md kernel module
# publishes its attribute group under /sys/block/msX/ms/... rather than
# /sys/block/msX/md/...
md_sysfs_subdir() {
	case "$1" in
	ms*) echo ms ;;
	*) echo md ;;
	esac
}

# cat_mdstat NODE
# Concatenate /proc/mdstat and /proc/msstat from NODE. Returns whichever
# files exist (or empty if neither). Used by tests that grep mdstat for
# an active raid level, where the level string itself is namespace-agnostic.
cat_mdstat() {
	local node="$1"
	exec_on_csi_pod "${node}" \
		sh -c 'cat /proc/mdstat /proc/msstat 2>/dev/null' \
		2>/dev/null || true
}

# ---------- resource leak detection ----------

# snapshot_resources captures per-node resource counts to temp files.
# Arguments: $1 = label (e.g., "before", "after")
snapshot_resources() {
	local label="$1"
	local snap_dir
	if [ -n "${_TEST_LOG_DIR}" ]; then
		snap_dir="${_TEST_LOG_DIR}/snapshots/${label}"
	else
		snap_dir="/tmp/meshstor-e2e-snap-${label}"
	fi
	mkdir -p "${snap_dir}"

	local all_nodes
	all_nodes=$(kubectl get nodes -o jsonpath='{.items[*].metadata.name}' 2>/dev/null)

	for node in ${all_nodes}; do
		# NVMe-oF connected subsystems (meshstor only).
		exec_on_csi_pod "${node}" \
			sh -c 'cat /sys/class/nvme/*/subsysnqn 2>/dev/null | grep meshstor || true' \
			2>/dev/null >"${snap_dir}/${node}.nvmeof_nqns" || true
		grep -c . "${snap_dir}/${node}.nvmeof_nqns" >"${snap_dir}/${node}.nvmeof_count" 2>/dev/null \
			|| echo 0 >"${snap_dir}/${node}.nvmeof_count"

		# Active MD/MS devices (both namespaces).
		list_md_devices "${node}" >"${snap_dir}/${node}.md_devices" || true
		grep -c . "${snap_dir}/${node}.md_devices" >"${snap_dir}/${node}.md_count" 2>/dev/null \
			|| echo 0 >"${snap_dir}/${node}.md_count"

		# NVMe-oF target subsystems (configfs).
		exec_on_csi_pod "${node}" \
			sh -c 'ls -d /sys/kernel/config/nvmet/subsystems/nqn.*meshstor* 2>/dev/null | wc -l' \
			2>/dev/null >"${snap_dir}/${node}.target_count" || echo 0 >"${snap_dir}/${node}.target_count"
	done

	# Partition count from MeshStorNodeDevice CRs.
	get_total_partition_count >"${snap_dir}/total_partition_count"

	# Store snap_dir path for retrieval (hyphens replaced — not valid in variable names).
	local var_label="${label//-/_}"
	eval "_SNAP_DIR_${var_label}='${snap_dir}'"
	log "Resource snapshot '${label}' saved to ${snap_dir}"
}

# assert_no_resource_leaks compares two snapshots and fails on leaks.
# Arguments: $1 = before label, $2 = after label
assert_no_resource_leaks() {
	local before="$1" after="$2"
	local before_var="${before//-/_}" after_var="${after//-/_}"
	local before_dir after_dir
	eval "before_dir=\${_SNAP_DIR_${before_var}}"
	eval "after_dir=\${_SNAP_DIR_${after_var}}"

	[ -z "${before_dir}" ] && die "No snapshot found for label '${before}'"
	[ -z "${after_dir}" ] && die "No snapshot found for label '${after}'"

	local ok=true
	local all_nodes
	all_nodes=$(kubectl get nodes -o jsonpath='{.items[*].metadata.name}' 2>/dev/null)

	# NVMe-oF subsystems (host controllers) and nvmet targets are intentionally
	# long-lived shared infrastructure: their NQN is keyed per node-pair
	# (nqn:transport:source:target), so one controller/subsystem multiplexes
	# every partition flowing between two nodes. An empty controller/subsystem
	# left after a partition departs is reused by the next one, not a leak — so
	# they are deliberately not audited here. Only MD devices and partition CRs
	# are per-volume and must return to baseline.
	for node in ${all_nodes}; do
		local b_md a_md
		b_md=$(cat "${before_dir}/${node}.md_count" 2>/dev/null) || b_md=0
		a_md=$(cat "${after_dir}/${node}.md_count" 2>/dev/null) || a_md=0

		if [ "${a_md}" -gt "${b_md}" ]; then
			log "  FAIL: ${node} MD devices leaked: ${b_md} -> ${a_md}"
			ok=false
		fi
	done

	local b_parts a_parts
	b_parts=$(cat "${before_dir}/total_partition_count" 2>/dev/null) || b_parts=0
	a_parts=$(cat "${after_dir}/total_partition_count" 2>/dev/null) || a_parts=0
	if [ "${a_parts}" -gt "${b_parts}" ]; then
		log "  FAIL: partition count leaked: ${b_parts} -> ${a_parts}"
		ok=false
	fi

	if [ "${ok}" = true ]; then
		log "  OK: no resource leaks (${before} -> ${after})"
		return 0
	fi
	return 1
}

# ---------- NVMe-oF connection verification ----------

# assert_nvmeof_connections verifies remote NVMe-oF connection count and health.
# Arguments: $1 = node, $2 = vol_name, $3 = expected remote connection count
assert_nvmeof_connections() {
	local node="$1" vol_name="$2" expected="$3"
	local ok=true

	local partition_nodes
	partition_nodes=$(get_msvol_partition_nodes "${vol_name}")

	local remote_count=0
	for remote_node in ${partition_nodes}; do
		[ "${remote_node}" = "${node}" ] && continue

		local nqns
		nqns=$(exec_on_csi_pod "${node}" \
			sh -c "cat /sys/class/nvme/*/subsysnqn 2>/dev/null" 2>/dev/null \
			| grep "meshstor.*:${remote_node}:" || true)

		local nqn
		for nqn in ${nqns}; do
			[ -z "${nqn}" ] && continue
			remote_count=$((remote_count + 1))

			# Verify the controller is live.
			local state
			state=$(exec_on_csi_pod "${node}" \
				sh -c "for d in /sys/class/nvme/*/subsysnqn; do \
					if grep -q '${nqn}' \"\${d}\" 2>/dev/null; then \
						cat \"\$(dirname \"\${d}\")/state\" 2>/dev/null; \
						break; \
					fi; \
				done" 2>/dev/null) || state="unknown"

			if [ "${state}" != "live" ]; then
				log "  FAIL: NVMe-oF ${nqn} state=${state}, expected live"
				ok=false
			fi
		done
	done

	if [ "${remote_count}" != "${expected}" ]; then
		log "  FAIL: NVMe-oF remote connections on ${node}: ${remote_count}, expected ${expected}"
		ok=false
	else
		log "  OK: NVMe-oF remote connections on ${node}: ${remote_count}"
	fi

	[ "${ok}" = true ]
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

	errors=$(kubectl logs -n "${TEST_NAMESPACE}" "${pod}" -c writer 2>/dev/null \
		| grep -c "write failed" 2>/dev/null) || errors=0
	# Also check previous container logs in case the container was restarted
	# after hitting persistent write errors. Without --previous, those errors
	# would be lost and only the restartCount change would signal the problem.
	prev_errors=$(kubectl logs -n "${TEST_NAMESPACE}" "${pod}" -c writer --previous 2>/dev/null \
		| grep -c "write failed" 2>/dev/null) || prev_errors=0
	errors=$((errors + prev_errors))
	[ "${errors}" -eq 0 ] && errors=""

	echo "${pod} ${uid} ${restart_count} ${write_count} ${errors:+HAS_ERRORS}"
}

assert_no_interruption() {
	local test_name="$1" before="$2" after="$3"
	local vol_name="${4:-}"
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
	if [ "${a_writes}" -gt "${b_writes}" ]; then
		local gap_output
		if gap_output=$(detect_write_gaps "${a_pod}" "${b_writes}" "${a_writes}"); then
			: # no gaps
		else
			log "  FAIL: write gaps detected during disruption window:"
			echo "${gap_output}" | while IFS= read -r line; do
				log "    ${line}"
			done
			ok=false
		fi
	fi
	if [ -n "${vol_name}" ]; then
		local failed
		failed=$(kubectl get msvol "${vol_name}" \
			-o jsonpath='{.status.failedDevices}' 2>/dev/null)
		if [ "${failed:-0}" != "0" ]; then
			log "  FAIL: volume still has ${failed} failed devices after rebuild"
			ok=false
		fi
	fi

	if [ "${ok}" = true ]; then
		log "  writes progressed ${b_writes} -> ${a_writes} (no gaps >${GAP_THRESHOLD}s), restarts unchanged at ${a_restarts}"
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
		kubectl get pods -n "${CSI_NAMESPACE}" -l "${CSI_NODE_SELECTOR}" \
			--field-selector="spec.nodeName=${node}" \
			-o jsonpath='{.items[0].metadata.name}' 2>/dev/null
	)
	[ -z "${pod}" ] && die "No CSI node pod found on node ${node}"
	kubectl delete pod -n "${CSI_NAMESPACE}" "${pod}"
	log "Deleted CSI node pod ${pod}"
}

restart_all_csi_nodes() {
	log "Deleting all CSI node pods"
	kubectl delete pods -n "${CSI_NAMESPACE}" -l "${CSI_NODE_SELECTOR}"
}

restart_csi_controller() {
	log "Deleting CSI controller pod"
	kubectl delete pods -n "${CSI_NAMESPACE}" -l "${CSI_CONTROLLER_SELECTOR}"
}

# exec_on_csi_pod runs a command inside the csi-plugin container on a given node.
exec_on_csi_pod() {
	local node="$1"
	shift
	local pod
	pod=$(
		kubectl get pods -n "${CSI_NAMESPACE}" -l "${CSI_NODE_SELECTOR}" \
			--field-selector="spec.nodeName=${node}" \
			-o jsonpath='{.items[0].metadata.name}' 2>/dev/null
	)
	[ -z "${pod}" ] && die "No CSI node pod found on node ${node}"
	kubectl exec -n "${CSI_NAMESPACE}" "${pod}" -c csi-plugin -- "$@"
}

# trigger_ngv forces NodeGetVolumeStats on the meshstor-csi-node pod hosting
# the workload. NodeGetVolumeStats is the only call that translates kernel MD
# member states (in_sync / spare-with-slot / faulty) into CR partition states,
# but kubelet drives it on a slow polling cadence (default 60s, jittered) —
# so a fast rebuild can complete before kubelet polls and the transient
# Syncing/Replacing shape never reaches the CR. Tests that assert on those
# transients call this before each sample to bypass the kubelet cadence.
# Best-effort: failures are swallowed so polling loops keep making progress.
trigger_ngv() {
	local vol_name="$1" target_node="$2"
	exec_on_csi_pod "${target_node}" \
		/usr/local/bin/csi-client node stats --volume-id="${vol_name}" \
		>/dev/null 2>&1 || true
}

# force_ngv is the bulk form of trigger_ngv for the steady-state CR-wait
# helpers. It triggers NodeGetVolumeStats on the array owner and on every node
# that holds a member of the volume so a wait loop no longer has to sit through
# the kubelet stats-poll cadence (~60s, jittered) before the CR's
# phase/activeDevices/syncPercentage/partition states catch up to the live
# kernel MD state. The node set is status.nodeName plus
# status.partitions[*].nodeID, deduplicated. Only the owner's call does real
# work, and the owner can hold no member at all (every copy remote), so it is
# named on its own; on every other node the volume is not mounted and the call
# is a swallowed no-op.
# Same data-safety as trigger_ngv: this is the exact RPC kubelet already issues
# autonomously, just sooner. A pure read of /proc/mdstat+sysfs patched into the
# CR status — no GPT/partition edit, no MD member add/remove, no NVMe-oF
# export/import, no mount/format. It cannot fabricate state: phase=Synced,
# active<N, or Syncing only appear when the kernel genuinely reports them.
force_ngv() {
	local vol_name="$1" node
	for node in $(get_msvol_field "${vol_name}" '{.status.nodeName} {.status.partitions[*].nodeID}' | tr ' ' '\n' | sort -u); do
		[ -z "${node}" ] && continue
		trigger_ngv "${vol_name}" "${node}"
	done
}

# wait_replacement_initiated polls the csi-plugin log on ${node} for the
# durable "partition replacement initiated" line that initiateReplaceMember
# emits the moment it issues `mdadm --replace` (internal/volume/replacement.go).
# This is a deterministic signal that the replacement state machine fired for
# ${vol_name} with the new local on ${node}, unlike sampling the ephemeral
# kernel "Syncing" member state which can rebuild away between
# NodeGetVolumeStats polls on a fast NVMe-RDMA cluster. Returns 0 on match.
wait_replacement_initiated() {
	local vol_name="$1" node="$2" timeout="${3:-120}"
	local pod elapsed=0
	pod=$(kubectl get pods -n "${CSI_NAMESPACE}" -l "${CSI_NODE_SELECTOR}" \
		--field-selector="spec.nodeName=${node}" \
		-o jsonpath='{.items[0].metadata.name}' 2>/dev/null)
	[ -z "${pod}" ] && return 1
	while [ "${elapsed}" -lt "${timeout}" ]; do
		if kubectl logs -n "${CSI_NAMESPACE}" "${pod}" -c csi-plugin 2>/dev/null \
			| grep -F "partition replacement initiated" \
			| grep -F "${vol_name}" \
			| grep -qF "@${node}"; then
			return 0
		fi
		sleep 2
		elapsed=$((elapsed + 2))
	done
	return 1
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

# simulate_network_partition blocks NVMe-oF data-plane traffic between two nodes.
# Uses iptables to DROP packets — simulates an unclean network failure where
# TCP connections hang and kernel NVMe-oF timeouts fire.
# Arguments: $1 = node, $2 = target_node
simulate_network_partition() {
	local node="$1" target_node="$2"
	local target_ip
	target_ip=$(kubectl get node "${target_node}" \
		-o jsonpath='{.status.addresses[?(@.type=="InternalIP")].address}' 2>/dev/null)
	[ -z "${target_ip}" ] && die "Cannot determine IP for node ${target_node}"

	local port="${NVMEOF_PORT:-4420}"
	log "Simulating network partition: ${node} -X-> ${target_node} (${target_ip}:${port})"

	exec_on_csi_pod "${node}" \
		sh -c "iptables -A OUTPUT -d ${target_ip} -p tcp --dport ${port} -j DROP && \
			iptables -A INPUT -s ${target_ip} -p tcp --sport ${port} -j DROP"
}

# restore_network removes iptables rules created by simulate_network_partition.
# Safe to call even if no rules exist. Must be called in cleanup traps.
# Arguments: $1 = node, $2 = target_node
restore_network() {
	local node="$1" target_node="$2"
	local target_ip
	target_ip=$(kubectl get node "${target_node}" \
		-o jsonpath='{.status.addresses[?(@.type=="InternalIP")].address}' 2>/dev/null)
	[ -z "${target_ip}" ] && return 0

	local port="${NVMEOF_PORT:-4420}"
	log "Restoring network: ${node} <-> ${target_node}"

	exec_on_csi_pod "${node}" \
		sh -c "iptables -D OUTPUT -d ${target_ip} -p tcp --dport ${port} -j DROP 2>/dev/null; \
			iptables -D INPUT -s ${target_ip} -p tcp --sport ${port} -j DROP 2>/dev/null" \
		2>/dev/null || true
}

# wait_msvol_active_devices polls until the volume has the expected active device count.
wait_msvol_active_devices() {
	local vol_name="$1" timeout="${2:-300}"
	log "Waiting up to ${timeout}s for ${vol_name} to have ${EXPECTED_DEVICES} active devices..."

	local elapsed=0
	while [ "${elapsed}" -lt "${timeout}" ]; do
		force_ngv "${vol_name}"
		local active
		active=$(kubectl get msvol "${vol_name}" -o jsonpath='{.status.activeDevices}' 2>/dev/null) || active=0
		if [ "${active}" = "${EXPECTED_DEVICES}" ]; then
			log "Volume ${vol_name} has ${active}/${EXPECTED_DEVICES} active devices"
			return 0
		fi
		sleep 2
		elapsed=$((elapsed + 2))
	done
	local active
	active=$(kubectl get msvol "${vol_name}" -o jsonpath='{.status.activeDevices}' 2>/dev/null) || active=0
	log "Timed out: volume ${vol_name} has ${active}/${EXPECTED_DEVICES} active devices after ${timeout}s"
	return 1
}

# wait_msvol_active_devices_below waits for status.activeDevices to drop below
# a threshold. Useful immediately after a disruption to let the driver observe
# the failure before polling for recovery (which would otherwise return on
# stale pre-disruption status). Returns 0 on observed drop, 1 on timeout.
wait_msvol_active_devices_below() {
	local vol_name="$1" threshold="$2" timeout="${3:-30}"
	log "Waiting up to ${timeout}s for ${vol_name} active devices to drop below ${threshold}..."

	local elapsed=0
	while [ "${elapsed}" -lt "${timeout}" ]; do
		force_ngv "${vol_name}"
		local active
		active=$(kubectl get msvol "${vol_name}" -o jsonpath='{.status.activeDevices}' 2>/dev/null) || active=0
		active="${active:-0}"
		if [ "${active}" -lt "${threshold}" ]; then
			log "Volume ${vol_name} observed at ${active} active devices (<${threshold})"
			return 0
		fi
		sleep 2
		elapsed=$((elapsed + 2))
	done
	local active
	active=$(kubectl get msvol "${vol_name}" -o jsonpath='{.status.activeDevices}' 2>/dev/null) || active=0
	log "Drop below ${threshold} not observed within ${timeout}s (current: ${active})"
	return 1
}

# wait_msvol_rebuild_started polls until rebuild is observably in flight,
# either by phase=Syncing or by syncPercentage being a non-empty value below
# 100%. Use after a degradation gate to guarantee the second disruption in a
# compound test lands while recovery is actually under way (not after it
# completed in a millisecond, not before it started).
# Returns 0 once observed, 1 on timeout.
wait_msvol_rebuild_started() {
	local vol_name="$1" timeout="${2:-30}"
	log "Waiting up to ${timeout}s for ${vol_name} rebuild to start..."

	local elapsed=0
	while [ "${elapsed}" -lt "${timeout}" ]; do
		force_ngv "${vol_name}"
		local phase sync_pct
		phase=$(get_msvol_field "${vol_name}" '{.status.phase}')
		sync_pct=$(get_msvol_field "${vol_name}" '{.status.syncPercentage}')
		if [ "${phase}" = "Syncing" ]; then
			log "Rebuild started: phase=Syncing (${elapsed}s)"
			return 0
		fi
		if [ -n "${sync_pct}" ] && [ "${sync_pct}" != "100%" ]; then
			log "Rebuild started: syncPercentage=${sync_pct} (${elapsed}s)"
			return 0
		fi
		sleep 2
		elapsed=$((elapsed + 2))
	done
	log "Rebuild start not observed within ${timeout}s"
	return 1
}

# wait_msvol_heal polls until the volume is fully healed: phase=Synced,
# status.activeDevices=EXPECTED_DEVICES, and the CR partition count
# (status.partitions length) also equals EXPECTED_DEVICES. Use after any
# disruption that may transiently leave excess CR entries -- migration
# triggering an initiateRetireOrphan, mdadm --replace in flight, etc.
# wait_msvol_active_devices is not enough on its own: activeDevices
# tracks kernel members, so it can hit EXPECTED_DEVICES while a
# CR-only orphan still inflates status.partitions.
# Returns 0 when healed (logs the elapsed time), 1 on timeout (logs
# the last observed phase/active/partition counts).
wait_msvol_heal() {
	local vol_name="$1" timeout="${2:-300}"
	log "Waiting up to ${timeout}s for ${vol_name} to heal (phase=Synced, active=${EXPECTED_DEVICES}, partitions=${EXPECTED_DEVICES})..."

	local elapsed=0
	local phase="" active=0 current_count=0
	while [ "${elapsed}" -lt "${timeout}" ]; do
		force_ngv "${vol_name}"
		phase=$(kubectl get msvol "${vol_name}" -o jsonpath='{.status.phase}' 2>/dev/null) || phase=""
		active=$(kubectl get msvol "${vol_name}" -o jsonpath='{.status.activeDevices}' 2>/dev/null) || active=0
		active="${active:-0}"
		current_count=$(snapshot_msvol_partition_nodes "${vol_name}" | grep -c . || true)
		if [ "${phase}" = "Synced" ] \
			&& [ "${active}" = "${EXPECTED_DEVICES}" ] \
			&& [ "${current_count}" = "${EXPECTED_DEVICES}" ]; then
			log "Volume ${vol_name} healed in ${elapsed}s"
			return 0
		fi
		sleep 2
		elapsed=$((elapsed + 2))
	done
	log "Timed out: ${vol_name} did not heal within ${timeout}s (phase=${phase:-?}, active=${active}/${EXPECTED_DEVICES}, partitions=${current_count}/${EXPECTED_DEVICES})"
	return 1
}

# ---------- replacement helpers ----------

# get_msvol_partition_nodes returns all partition node IDs for a volume.
get_msvol_partition_nodes() {
	local vol_name="$1"
	kubectl get msvol "${vol_name}" \
		-o jsonpath='{.status.partitions[*].nodeID}' 2>/dev/null
}

# snapshot_msvol_partition_nodes prints sorted, newline-separated nodeIDs
# from status.partitions[*]. Use for relocation assertions where node
# identity matters but partition UUIDs may legitimately change.
snapshot_msvol_partition_nodes() {
	local vol_name="$1"
	kubectl get msvol "${vol_name}" \
		-o jsonpath='{range .status.partitions[*]}{.nodeID}{"\n"}{end}' 2>/dev/null \
		| sort
}

# msvol_partition_states prints the .state of every partition in
# status.partitions[*] as a single sorted, space-separated string.
# Sorting + joining gives a canonical multiset representation that the
# caller can compare directly against an expected shape -- e.g. for
# 2c1d during a cross-node migration the expected transient string is
# "Synced Synced Syncing" (Synced sorts before Syncing alphabetically).
msvol_partition_states() {
	local vol_name="$1"
	kubectl get msvol "${vol_name}" \
		-o jsonpath='{range .status.partitions[*]}{.state}{"\n"}{end}' 2>/dev/null \
		| sort | paste -sd' ' -
}

# watch_msvol_member_faults records, until killed, every partition of <vol>
# seen in a state a healthy owner handoff never produces (Faulty, Missing,
# Deleting), one "<uuid>@<node>=<state>" line per sighting in <outfile>. Run
# it in the background across a reschedule and assert the file stayed empty:
# a new owner that claimed the volume while the old owner's array still ran
# used to fault the very members it then assembled (the owner-claim unexport
# race), which the final placement assertion only caught minutes later.
watch_msvol_member_faults() {
	local vol_name="$1" outfile="$2" faulted
	: >"${outfile}"
	while true; do
		faulted=$(kubectl get msvol "${vol_name}" \
			-o jsonpath='{range .status.partitions[*]}{.partitionUUID}@{.nodeID}={.state}{"\n"}{end}' 2>/dev/null \
			| grep -E '=(Faulty|Missing|Deleting)$' || true)
		if [ -n "${faulted}" ]; then
			echo "${faulted}" >>"${outfile}"
		fi
		sleep 2
	done
}

# snapshot_msvol_partitions prints sorted, newline-separated
# "<nodeID> <partitionUUID>" lines from status.partitions[*]. Captures
# both location and identity so a silent rebuild (UUID change) is
# detected even when the node set is unchanged.
snapshot_msvol_partitions() {
	local vol_name="$1"
	kubectl get msvol "${vol_name}" \
		-o jsonpath='{range .status.partitions[*]}{.nodeID}{" "}{.partitionUUID}{"\n"}{end}' 2>/dev/null \
		| sort
}

# partition_uuid_for_column resolves the GPT partition UUID backing column
# <yy> of <vol> on <node>, from the msvol CR. Echoes the UUID (rc 0) or nothing
# (rc 1) if no such column exists on that node.
partition_uuid_for_column() {
	local vol_name="$1" node="$2" yy="$3"
	local n2 u2 seq
	while read -r n2 u2; do
		[ "${n2}" = "${node}" ] || continue
		[ -n "${u2}" ] || continue
		seq=$(partition_uuid_seq "${u2}")
		if [ "${seq}" = "${yy}" ]; then
			echo "${u2}"
			return 0
		fi
	done <<EOF
$(snapshot_msvol_partitions "${vol_name}")
EOF
	return 1
}

# assert_members_unchanged_except asserts every node NOT in <changed_nodes>
# (space-separated) holds the exact same set of partition UUIDs in <after> as in
# <before> (both are snapshot_msvol_partitions output: "<node> <uuid>" lines).
# Proves no healthy member was churned by a surplus spare.
assert_members_unchanged_except() {
	local test_name="$1" before="$2" after="$3" changed_nodes="$4"
	local node before_set after_set all_before_nodes
	all_before_nodes=$(echo "${before}" | awk 'NF>=1 {print $1}' | sort -u)
	for node in ${all_before_nodes}; do
		case " ${changed_nodes} " in *" ${node} "*) continue ;; esac
		before_set=$(echo "${before}" | awk -v n="${node}" '$1==n {print $2}' | sort)
		after_set=$(echo "${after}" | awk -v n="${node}" '$1==n {print $2}' | sort)
		if [ "${before_set}" != "${after_set}" ]; then
			fail "${test_name}: healthy node ${node} churned (before: $(echo "${before_set}" | tr '\n' ',') after: $(echo "${after_set}" | tr '\n' ','))"
			return 1
		fi
	done
	pass "${test_name}: no churn of healthy members (changed nodes allowed: ${changed_nodes})"
	return 0
}

# wait_msvol_partition_nodes polls until snapshot_msvol_partition_nodes
# matches the expected sorted whitespace-separated node list. Returns 0
# on match, 1 on timeout.
wait_msvol_partition_nodes() {
	local vol_name="$1" expected="$2" timeout="${3:-300}"
	local expected_sorted
	expected_sorted=$(printf '%s\n' ${expected} | sort)
	log "Waiting up to ${timeout}s for ${vol_name} partition nodes to equal: $(echo ${expected_sorted} | tr '\n' ' ')"

	local elapsed=0
	while [ "${elapsed}" -lt "${timeout}" ]; do
		local current
		current=$(snapshot_msvol_partition_nodes "${vol_name}")
		if [ "${current}" = "${expected_sorted}" ]; then
			log "Volume ${vol_name} partition nodes match expected (${elapsed}s)"
			return 0
		fi
		sleep 5
		elapsed=$((elapsed + 5))
	done
	local current
	current=$(snapshot_msvol_partition_nodes "${vol_name}")
	log "Timed out: ${vol_name} partition nodes=$(echo ${current} | tr '\n' ' '), expected=$(echo ${expected_sorted} | tr '\n' ' ')"
	return 1
}

# assert_msvol_partitions_unchanged asserts the current
# (nodeID, partitionUUID) snapshot equals a previously-captured snapshot.
# Used for transient and drain-staging buckets — catches both location
# drift and silent UUID-changing rebuilds.
assert_msvol_partitions_unchanged() {
	local test_name="$1" vol_name="$2" pre_snapshot="$3"
	local post_snapshot
	post_snapshot=$(snapshot_msvol_partitions "${vol_name}")
	if [ "${pre_snapshot}" = "${post_snapshot}" ]; then
		pass "${test_name}: partition set+UUIDs unchanged"
		return 0
	fi
	log "  pre:  $(echo "${pre_snapshot}" | tr '\n' ';')"
	log "  post: $(echo "${post_snapshot}" | tr '\n' ';')"
	fail "${test_name}: partition snapshot changed after disruption"
	return 1
}

# assert_single_msvol_for_pvc asserts that exactly one MeshStorVolume CR
# is bound to the given PVC. Catches retry-leaked-sibling bugs where a
# disrupted CreateVolume creates a volume on retry without abandoning
# the original.
# Arguments: $1 = test_name, $2 = pvc
assert_single_msvol_for_pvc() {
	local test_name="$1" pvc="$2"
	local pv_name
	pv_name=$(get_pv_from_pvc "${pvc}")
	if [ -z "${pv_name}" ]; then
		fail "${test_name}: no PV bound to PVC ${pvc}"
		return 1
	fi
	# The PV's name is the MeshStorVolume name. Count MeshStorVolumes
	# whose name equals that — should be exactly one.
	local count
	count=$(kubectl get msvol -o jsonpath='{.items[*].metadata.name}' 2>/dev/null \
		| tr ' ' '\n' | grep -cFx "${pv_name}" || true)
	if [ "${count}" != "1" ]; then
		fail "${test_name}: expected 1 MeshStorVolume for PVC ${pvc}, found ${count}"
		return 1
	fi
	pass "${test_name}: exactly one MeshStorVolume for PVC ${pvc}"
	return 0
}

# assert_msvol_healthy asserts CR phase=Synced, activeDevices=totalDevices=
# EXPECTED_DEVICES, failedDevices=0. Use after CreateVolume completes to
# verify the volume is fully synced rather than degraded-but-bound.
# Arguments: $1 = test_name, $2 = vol_name
assert_msvol_healthy() {
	local test_name="$1" vol_name="$2"
	force_ngv "${vol_name}"
	local phase active total failed
	phase=$(get_msvol_field "${vol_name}" '{.status.phase}')
	active=$(get_msvol_field "${vol_name}" '{.status.activeDevices}')
	total=$(get_msvol_field "${vol_name}" '{.status.totalDevices}')
	failed=$(get_msvol_field "${vol_name}" '{.status.failedDevices}')
	active="${active:-0}"
	total="${total:-0}"
	failed="${failed:-0}"

	local ok=true
	if [ "${phase}" != "Synced" ]; then
		log "  FAIL: phase=${phase}, expected Synced"
		ok=false
	fi
	if [ "${active}" != "${EXPECTED_DEVICES}" ]; then
		log "  FAIL: activeDevices=${active}, expected ${EXPECTED_DEVICES}"
		ok=false
	fi
	if [ "${total}" != "${EXPECTED_DEVICES}" ]; then
		log "  FAIL: totalDevices=${total}, expected ${EXPECTED_DEVICES}"
		ok=false
	fi
	if [ "${failed}" != "0" ]; then
		log "  FAIL: failedDevices=${failed}, expected 0"
		ok=false
	fi

	if [ "${ok}" = true ]; then
		pass "${test_name}: volume healthy (phase=Synced active=${active}/${total} failed=0)"
		return 0
	fi
	fail "${test_name}: volume not healthy"
	return 1
}

# assert_no_orphan_partitions asserts that this test created no orphan
# partitions — a kernel partition on a node that no MeshStorVolume claims
# (e.g. a CreateVolume retry leak where a disrupted attempt left a partition
# behind). The check is a DELTA against the per-test baseline captured by
# init_test (snapshot_unknown_partitions_baseline): only MeshStorNodeDevices
# whose unknownPartitions grew since this test started are attributed here.
# Orphans inherited from earlier tests in the same suite run are excluded —
# the reconciler has no autonomous orphan-partition cleanup, so a leak from a
# prior test would otherwise be mis-attributed to this one (an absolute
# cluster-wide zero check did exactly that). When no baseline is available the
# delta cannot be computed, so it falls back to the absolute cluster-wide
# check rather than silently passing.
# Arguments: $1 = test_name
assert_no_orphan_partitions() {
	local test_name="$1"

	if [ -z "${_UNKNOWN_PARTITIONS_BASELINE_FILE}" ] || [ ! -f "${_UNKNOWN_PARTITIONS_BASELINE_FILE}" ]; then
		log "WARNING: no unknown-partition baseline; using absolute orphan check"
		local total
		total=$(kubectl get msnd -o jsonpath='{range .items[*]}{.status.unknownPartitions}{"\n"}{end}' 2>/dev/null \
			| awk '{s+=$1} END{print s+0}')
		if [ "${total}" != "0" ]; then
			log "  Orphan distribution:"
			kubectl get msnd -o jsonpath='{range .items[*]}{.spec.node}{" "}{.status.unknownPartitions}{"\n"}{end}' \
				| awk '$2 > 0 {printf "    %s: %s unknown partitions\n", $1, $2}'
			fail "${test_name}: ${total} unknown (orphan) partitions cluster-wide, expected 0"
			return 1
		fi
		pass "${test_name}: no orphan partitions cluster-wide"
		return 0
	fi

	local current_file="${_TEST_LOG_DIR}/orphan-current-${test_name}.txt"
	: >"${current_file}"
	kubectl get msnd \
		-o jsonpath='{range .items[*]}{.metadata.name}{" "}{.status.unknownPartitions}{"\n"}{end}' \
		2>/dev/null \
		| awk -v out="${current_file}" '
			NF == 0 { next }
			{ count = ($2 == "") ? 0 : $2; printf "%s %s\n", $1, count >> out }
		' || true

	local total_new=0 failed=0 header_printed=0
	local msnd current_count baseline_count
	while IFS=' ' read -r msnd current_count; do
		[ -z "${msnd}" ] && continue
		current_count="${current_count:-0}"
		baseline_count=$(awk -v m="${msnd}" '$1 == m { print $2; exit }' "${_UNKNOWN_PARTITIONS_BASELINE_FILE}")
		baseline_count="${baseline_count:-0}"
		if [ "${current_count}" -gt "${baseline_count}" ]; then
			if [ "${header_printed}" -eq 0 ]; then
				log "  New orphan distribution (baseline -> current):"
				header_printed=1
			fi
			local node
			node=$(kubectl get msnd "${msnd}" -o jsonpath='{.spec.node}' 2>/dev/null) || node=""
			log "    ${node:-${msnd}}: ${baseline_count} -> ${current_count} unknown partitions"
			total_new=$((total_new + current_count - baseline_count))
			failed=1
		fi
	done <"${current_file}"

	if [ "${failed}" -ne 0 ]; then
		fail "${test_name}: ${total_new} new unknown (orphan) partition(s) since test start, expected 0"
		return 1
	fi
	pass "${test_name}: no new orphan partitions since test start"
	return 0
}

# assert_msvol_partition_nodes_excludes asserts that node is NOT in
# status.partitions[*].nodeID.
assert_msvol_partition_nodes_excludes() {
	local test_name="$1" vol_name="$2" node="$3"
	local nodes
	nodes=$(snapshot_msvol_partition_nodes "${vol_name}" | tr '\n' ' ')
	case " ${nodes}" in
	*" ${node} "*)
		fail "${test_name}: partition still on excluded node ${node} (nodes: ${nodes})"
		return 1
		;;
	esac
	pass "${test_name}: partition set excludes ${node}"
	return 0
}

# assert_msvol_partition_nodes_includes asserts that node IS in
# status.partitions[*].nodeID.
assert_msvol_partition_nodes_includes() {
	local test_name="$1" vol_name="$2" node="$3"
	local nodes
	nodes=$(snapshot_msvol_partition_nodes "${vol_name}" | tr '\n' ' ')
	case " ${nodes}" in
	*" ${node} "*)
		pass "${test_name}: partition set includes ${node}"
		return 0
		;;
	esac
	fail "${test_name}: partition not on expected node ${node} (nodes: ${nodes})"
	return 1
}

# assert_msvol_partition_set_consistent asserts exactly EXPECTED_DEVICES
# partitions exist on EXPECTED_DEVICES distinct nodes (no duplicates,
# correct count). Cheap consistency check usable in any bucket.
assert_msvol_partition_set_consistent() {
	local test_name="$1" vol_name="$2"
	local nodes count distinct
	nodes=$(snapshot_msvol_partition_nodes "${vol_name}")
	count=$(echo "${nodes}" | grep -c . || true)
	distinct=$(echo "${nodes}" | sort -u | grep -c . || true)
	if [ "${count}" != "${EXPECTED_DEVICES}" ]; then
		fail "${test_name}: partition count=${count}, expected ${EXPECTED_DEVICES}"
		return 1
	fi
	if [ "${distinct}" != "${count}" ]; then
		fail "${test_name}: ${count} partitions on ${distinct} distinct nodes (duplicates)"
		return 1
	fi
	pass "${test_name}: partition set consistent (${count} on ${distinct} nodes)"
	return 0
}

# _node_aligned_copies_ok is a quiet predicate: rc 0 iff exactly <n> nodes each
# hold a COMPLETE copy of <vol> (one member per column 1..stripeWidth) and
# NO node is a partial/fragment (or holds a duplicate column). stripeWidth is read
# from the volume spec.
_node_aligned_copies_ok() {
	local vol_name="$1" n="$2"
	local stripe_width snap nodes node seq full fragments
	stripe_width=$(get_msvol_field "${vol_name}" '{.spec.stripeWidth}')
	[ -z "${stripe_width}" ] && return 1
	snap=$(snapshot_msvol_partitions "${vol_name}")
	nodes=$(echo "${snap}" | awk 'NF>=1 {print $1}' | sort -u)
	full=0
	fragments=0
	for node in ${nodes}; do
		local cols="" covered distinct n2 u2
		while read -r n2 u2; do
			[ "${n2}" = "${node}" ] || continue
			[ -n "${u2}" ] || continue
			seq=$(partition_uuid_seq "${u2}")
			cols="${cols} ${seq}"
		done <<EOF
${snap}
EOF
		covered=$(echo "${cols}" | tr ' ' '\n' | grep -c '[0-9]' || true)
		distinct=$(echo "${cols}" | tr ' ' '\n' | grep '[0-9]' | sort -u | wc -l)
		if [ "${distinct}" = "${stripe_width}" ] && [ "${covered}" = "${stripe_width}" ]; then
			full=$((full + 1))
		else
			fragments=$((fragments + 1))
		fi
	done
	[ "${fragments}" -eq 0 ] && [ "${full}" = "${n}" ]
}

# assert_node_aligned_copies asserts exactly <n> clean node-aligned complete
# copies of <vol>, no fragments. Emits pass/fail.
assert_node_aligned_copies() {
	local test_name="$1" vol_name="$2" n="$3"
	if _node_aligned_copies_ok "${vol_name}" "${n}"; then
		pass "${test_name}: ${n} node-aligned complete copies, no fragments"
		return 0
	fi
	fail "${test_name}: not ${n} clean node-aligned copies (partitions: $(snapshot_msvol_partitions "${vol_name}" | tr '\n' ';'))"
	return 1
}

# wait_node_aligned_copies polls until phase=Synced AND exactly <n> clean
# node-aligned copies, up to <timeout> seconds (default 300). rc 1 on timeout.
wait_node_aligned_copies() {
	local vol_name="$1" n="$2" timeout="${3:-300}"
	local elapsed=0 phase
	log "Waiting up to ${timeout}s for ${vol_name} to converge to ${n} node-aligned copies..."
	while [ "${elapsed}" -lt "${timeout}" ]; do
		force_ngv "${vol_name}"
		phase=$(get_msvol_field "${vol_name}" '{.status.phase}')
		if [ "${phase}" = "Synced" ] && _node_aligned_copies_ok "${vol_name}" "${n}"; then
			log "Volume ${vol_name} converged to ${n} node-aligned copies"
			return 0
		fi
		sleep 2
		elapsed=$((elapsed + 2))
	done
	return 1
}

# wait_relocated polls until <vol> reaches the RELOCATED end state: phase=Synced,
# <include_node> holds a copy, <exclude_node> holds none, and exactly <ncopies>
# node-aligned copies. Polling the specific relocated topology (not just "<n>
# copies") avoids racing the pre-disruption converged state, which still shows the
# original two copies for a tick or two after the trigger fires.
wait_relocated() {
	local vol_name="$1" timeout="$2" exclude_node="$3" include_node="$4" ncopies="$5"
	local elapsed=0 nodes phase
	log "Waiting up to ${timeout}s for ${vol_name} to relocate (drop ${exclude_node}, gain ${include_node}, ${ncopies} aligned copies)..."
	while [ "${elapsed}" -lt "${timeout}" ]; do
		force_ngv "${vol_name}"
		phase=$(get_msvol_field "${vol_name}" '{.status.phase}')
		nodes=" $(snapshot_msvol_partition_nodes "${vol_name}" | tr '\n' ' ')"
		if [ "${phase}" = "Synced" ] \
			&& printf '%s' "${nodes}" | grep -q " ${include_node} " \
			&& ! printf '%s' "${nodes}" | grep -q " ${exclude_node} " \
			&& _node_aligned_copies_ok "${vol_name}" "${ncopies}"; then
			log "Volume ${vol_name} relocated (${exclude_node} dropped, ${include_node} gained)"
			return 0
		fi
		sleep 2
		elapsed=$((elapsed + 2))
	done
	return 1
}

# wait_replacement_logged polls the csi-plugin log on <owner> (the array owner) for
# the durable "partition replacement initiated" line for <vol> -- the slot/column-key
# preserving relocate-seat --replace. Unlike wait_replacement_initiated, it does
# NOT constrain which node the replaced member sits on: in a doomed-copy
# relocation the replaced survivor is on the DRAINED node, not the owner, so the
# log line's "@<node>" is the drained node.
wait_replacement_logged() {
	local vol_name="$1" owner="$2" timeout="${3:-120}"
	local pod elapsed=0
	pod=$(kubectl get pods -n "${CSI_NAMESPACE}" -l "${CSI_NODE_SELECTOR}" \
		--field-selector="spec.nodeName=${owner}" \
		-o jsonpath='{.items[0].metadata.name}' 2>/dev/null)
	[ -z "${pod}" ] && return 1
	while [ "${elapsed}" -lt "${timeout}" ]; do
		if kubectl logs -n "${CSI_NAMESPACE}" "${pod}" -c csi-plugin 2>/dev/null \
			| grep -F "partition replacement initiated" \
			| grep -qF "${vol_name}"; then
			return 0
		fi
		sleep 3
		elapsed=$((elapsed + 3))
	done
	return 1
}

# mark_partition_want_replacement <vol> <partition_uuid> marks one copy of
# <vol> WantReplacement the way the volume owner writes that mark
# (ApplyVolumeIntentPartition in internal/k8s/volumes.go): a forced server-side
# apply of that single entry on the status subresource under the entry's own
# intent field manager, carrying the fields an intent apply carries: never slot
# or column, and generation 0 only for an entry that has none. The driver marks
# a copy when the data has to be moved off it; a test uses this to start that
# move on a healthy copy.
#
# Two refusals keep the write inside what the driver itself does. Only a Synced
# entry is marked: the owner never marks a copy that is already being replaced
# or deleted, and the mark written over such a state would undo a step in
# flight. And the entry's intent field manager must already be among the CR's
# managed fields, as it is for every entry the driver wrote: when it is not,
# the manager name built here no longer matches the driver's, and the apply
# would add a foreign owner to the entry instead of acting as the driver.
# rc 1 with the reason logged when it refuses, when the apply fails or when
# the entry does not read WantReplacement afterwards.
mark_partition_want_replacement() {
	local vol_name="$1" partition_uuid="$2"
	local cr entry node nsid state size generation manager marked
	cr=$(kubectl get msvol "${vol_name}" -o json --show-managed-fields 2>/dev/null) || cr=""
	entry=$(printf '%s' "${cr}" | jq -c --arg uuid "${partition_uuid}" '.status.partitions[]? | select(.partitionUUID == $uuid)' 2>/dev/null) || entry=""
	if [ -z "${entry}" ]; then
		log "mark_partition_want_replacement: ${vol_name} has no partition ${partition_uuid}"
		return 1
	fi
	node=$(printf '%s' "${entry}" | jq -r '.nodeID')
	nsid=$(printf '%s' "${entry}" | jq -r '.nvmeofNamespaceID')
	state=$(printf '%s' "${entry}" | jq -r '.state // ""')
	size=$(printf '%s' "${entry}" | jq -r '.size // ""')
	generation=$(printf '%s' "${entry}" | jq -r '.generation // ""')
	if [ "${state}" != "Synced" ]; then
		log "mark_partition_want_replacement: ${partition_uuid}@${node} is ${state:-without a state}, only a Synced copy is marked"
		return 1
	fi
	manager="${DRIVER_INTENT_FIELD_MANAGER}-${node}-${nsid}"
	if ! printf '%s' "${cr}" | jq -e --arg manager "${manager}" 'any(.metadata.managedFields[]?; .manager == $manager)' >/dev/null 2>&1; then
		log "mark_partition_want_replacement: ${vol_name} has no field manager ${manager} (it has: $(printf '%s' "${cr}" | jq -r '[.metadata.managedFields[]?.manager] | unique | join(" ")' 2>/dev/null))"
		return 1
	fi
	log "Marking ${partition_uuid}@${node} of ${vol_name} WantReplacement"
	{
		cat <<EOF
apiVersion: csi.meshstor.io/v1
kind: MeshStorVolume
metadata:
  name: ${vol_name}
status:
  partitions:
  - nodeID: "${node}"
    nvmeofNamespaceID: ${nsid}
    partitionUUID: "${partition_uuid}"
    state: WantReplacement
    updatedAt: "$(date -u +%Y-%m-%dT%H:%M:%SZ)"
EOF
		[ -n "${size}" ] && printf '    size: "%s"\n' "${size}"
		[ -z "${generation}" ] && printf '    generation: 0\n'
	} | kubectl apply --server-side --force-conflicts --subresource=status --field-manager="${manager}" -f - >&2 || return 1
	marked=$(get_msvol_field "${vol_name}" "{.status.partitions[?(@.partitionUUID==\"${partition_uuid}\")].state}")
	if [ "${marked}" != "WantReplacement" ]; then
		log "mark_partition_want_replacement: ${partition_uuid}@${node} reads ${marked:-no state} after the apply"
		return 1
	fi
}

# get_cluster_nodes returns all worker node names, space-separated.
get_cluster_nodes() {
	kubectl get nodes -o jsonpath='{.items[*].metadata.name}' 2>/dev/null
}

# ---------- workload helpers ----------

# ensure_workload sets up the workload, reusing the shared one in orchestrated
# mode or creating a fresh one in standalone mode. Prints the workload name.
ensure_workload() {
	local name="${E2E_WORKLOAD:-$1}"
	if [ -z "${E2E_WORKLOAD:-}" ]; then
		create_workload "${name}"
		wait_workload_ready "${name}"
	fi
	printf '%s' "${name}"
}

# write_count extracts the write-count field from a capture_state string.
write_count() {
	echo "$1" | awk '{print $4}'
}

# ---------- volume helpers ----------

# derive_md_uuid: compute the expected MD device UUID for a PVC.
# Mirrors internal/volumeid/identity.go GetMDDeviceUUID:
#   MDPrefix ("77777801-") + volumeID[13:40]
# The prefix replaces the "pvc-XXXXXXXX" head of the volume ID (13 chars)
# and preserves the remaining 27 characters (4-4-4-12 uuid tail).
# Input:  pvc-3b953d47-1a44-48d7-81dd-8e11629195fe
# Output: 77777801-1a44-48d7-81dd-8e11629195fe
derive_md_uuid() {
	local volume_id="$1"
	printf '77777801-%s\n' "${volume_id:13:27}"
}

# derive_fs_uuid: compute the expected filesystem UUID for a PVC.
# Mirrors internal/volumeid/identity.go GetFilesystemUUID:
#   FSPrefix ("77777901-") + volumeID[13:40]
# Input:  pvc-3b953d47-1a44-48d7-81dd-8e11629195fe
# Output: 77777901-1a44-48d7-81dd-8e11629195fe
derive_fs_uuid() {
	local volume_id="$1"
	printf '77777901-%s\n' "${volume_id:13:27}"
}

# partition_uuid_seq decodes the column (YY / PartitionUUIDSeq) encoded in
# a partition UUID's first group "777777YY". Echoes the integer YY. The driver
# formats YY as two DECIMAL digits (volumeid: "%02d"), so decode it as decimal:
# a hex decode agrees only for YY <= 9.
partition_uuid_seq() {
	local uuid="$1"
	printf '%d\n' "$((10#${uuid:6:2}))"
}

# assert_msvol_columns_match_uuid asserts that <node>'s rows of <vol> form a
# complete, correctly placed copy: every status.partitions[] row on <node> that
# carries an observed column sits in the mirror column its partition UUID names
# (YY of "777777YY-..."), those columns are exactly 1..stripeWidth (one member
# per column, none doubled, none missing), and at least one row was checked.
# On the meshstor md fork an unpinned `mdadm --add` seats a fresh partition into
# the lowest free slot of ANY column, which the CR then reports as a complete
# copy; the driver pins every fresh add into its own column, and this turns
# that into a check. A row without a column (a Created row not yet seated)
# skips the per-row check but still leaves its column missing from the set.
# Best-effort on top: the volume owner's csi-plugin log (csilog prefixes every
# line with pvc=<vol>) must carry no mirror-column divergence line for <vol>;
# the alarm is deduplicated and a container restart drops earlier lines.
assert_msvol_columns_match_uuid() {
	local test_name="$1" vol_name="$2" node="$3"
	local rows uuid column yy checked=0 mismatched="" columns=""
	rows=$(kubectl get msvol "${vol_name}" \
		-o jsonpath="{range .status.partitions[?(@.nodeID=='${node}')]}{.partitionUUID}{\" \"}{.column}{\"\n\"}{end}" 2>/dev/null) || true
	while read -r uuid column; do
		if [ -z "${uuid}" ] || [ -z "${column}" ]; then
			continue
		fi
		yy=$(partition_uuid_seq "${uuid}")
		checked=$((checked + 1))
		columns="${columns}${column} "
		[ "${column}" = "${yy}" ] || mismatched="${mismatched} ${uuid}:column=${column},uuid-yy=${yy}"
	done <<EOF
${rows}
EOF
	local stripe_width want_columns got_columns
	stripe_width=$(get_msvol_field "${vol_name}" '{.spec.stripeWidth}')
	want_columns=$(seq 1 "${stripe_width:-1}" | paste -sd' ' -)
	got_columns=$(printf '%s' "${columns}" | tr ' ' '\n' | grep . | sort -n | uniq | paste -sd' ' -)
	local owner pod divergences=0
	owner=$(get_msvol_field "${vol_name}" '{.status.nodeName}')
	pod=$(kubectl get pods -n "${CSI_NAMESPACE}" -l "${CSI_NODE_SELECTOR}" \
		--field-selector="spec.nodeName=${owner}" \
		-o jsonpath='{.items[0].metadata.name}' 2>/dev/null) || true
	if [ -n "${pod}" ]; then
		divergences=$(kubectl logs -n "${CSI_NAMESPACE}" "${pod}" -c csi-plugin 2>/dev/null \
			| grep -F "mirror-column divergence" | grep -cF "${vol_name}" || true)
	fi
	if [ "${checked}" -lt 1 ]; then
		fail "${test_name}: no row of ${vol_name} on ${node} carries an observed column (rows: $(printf '%s' "${rows}" | tr '\n' ';'))"
		return 1
	fi
	if [ -n "${mismatched}" ]; then
		fail "${test_name}: ${node} member(s) seated outside their UUID column:${mismatched}"
		return 1
	fi
	if [ "${got_columns}" != "${want_columns}" ]; then
		fail "${test_name}: ${node} holds members in columns [${got_columns}], want exactly one per column [${want_columns}]"
		return 1
	fi
	if [ "${divergences:-0}" != "0" ]; then
		fail "${test_name}: ${owner} logged ${divergences} mirror-column divergence line(s) for ${vol_name}"
		return 1
	fi
	pass "${test_name}: ${node} holds one member in each of columns [${want_columns}], each in its UUID column, no divergence logged"
	return 0
}

# assert_one_column_per_drive asserts that on every node holding partitions of
# <vol> each one sits on a drive of its own: a drive holding two columns takes
# both with it when it fails. Call it once the volume has settled, with no
# replaced partition left beside its successor. Emits pass/fail.
# shellcheck disable=SC2016 # the script expands in the csi-plugin container
assert_one_column_per_drive() {
	local test_name="$1" vol_name="$2" snap node uuids drives count distinct layout="" bad=""
	snap=$(snapshot_msvol_partitions "${vol_name}")
	for node in $(echo "${snap}" | awk 'NF == 2 { print $1 }' | sort -u); do
		uuids=$(echo "${snap}" | awk -v node="${node}" '$1 == node && NF == 2 { print $2 }' | paste -sd' ' -)
		# shellcheck disable=SC2086 # one argument per partition
		drives=$(exec_on_csi_pod "${node}" sh -c '
			for uuid in "$@"; do
				dev=$(readlink -f "/dev/disk/by-partuuid/${uuid}") || exit 1
				sys=$(readlink -f "/sys/class/block/${dev##*/}") || exit 1
				[ -e "${sys}/partition" ] || exit 1
				sys="${sys%/*}"
				echo "${sys##*/}"
			done
		' _ ${uuids} 2>/dev/null | sort) || drives=""
		count=$(echo "${uuids}" | wc -w)
		distinct=$(echo "${drives}" | sort -u | grep -c . || true)
		layout="${layout} ${node}=$(echo "${drives}" | paste -sd, -)"
		[ "${distinct}" = "${count}" ] || bad="${bad} ${node}(${count} partitions, ${distinct} drives)"
	done
	if [ -z "${layout}" ] || [ -n "${bad}" ]; then
		fail "${test_name}: not one column per drive:${bad:- no partitions found} [${layout# }]"
		return 1
	fi
	pass "${test_name}: every column on a drive of its own [${layout# }]"
	return 0
}

# find_volume_md_on_node echoes the MD/MS device basename (e.g. md0 or ms0) that
# backs <vol> on <node>, by matching the derived MD UUID against each array's
# sysfs uuid. Echoes empty (rc 0) if the array is not assembled on that node.
find_volume_md_on_node() {
	local node="$1" vol_name="$2"
	local expected_md_uuid
	expected_md_uuid=$(derive_md_uuid "${vol_name}")
	exec_on_csi_pod "${node}" sh -c "for md in /sys/block/m[ds][0-9]*; do
		name=\$(basename \"\$md\")
		case \"\$name\" in ms*) sub=ms ;; *) sub=md ;; esac
		uuid=\$(cat \"\$md/\$sub/uuid\" 2>/dev/null || true)
		if [ \"\$uuid\" = \"${expected_md_uuid}\" ]; then echo \"\$name\"; exit 0; fi
	done" 2>/dev/null
}

# wait_md_idle <node> <md_dir> <timeout> polls <md_dir>/sync_action until it
# reads idle, and prints every other action it read on the way. Returns 1 on
# timeout.
wait_md_idle() {
	local node="$1" md_dir="$2" timeout="$3" elapsed=0 action seen=""
	while :; do
		action=$(exec_on_csi_pod "${node}" cat "${md_dir}/sync_action" 2>/dev/null) || action=""
		if [ "${action}" = "idle" ]; then
			echo "${seen}"
			return 0
		fi
		case " ${seen} " in
		*" ${action:-unreadable} "*) ;;
		*) seen="${seen:+${seen} }${action:-unreadable}" ;;
		esac
		if [ "${elapsed}" -ge "${timeout}" ]; then
			echo "${seen}"
			return 1
		fi
		sleep 2
		elapsed=$((elapsed + 2))
	done
}

# md_progress NODE MD_DIR prints "<done> <total>" sectors of the running
# rebuild, empty when none runs.
md_progress() {
	exec_on_csi_pod "$1" cat "$2/sync_completed" 2>/dev/null | awk '$1 ~ /^[0-9]+$/ && $3 ~ /^[0-9]+$/ {print $1, $3}' || true
}

# watch_broken NODE MD_NAME SECS prints "broken" as soon as /proc/{md,ms}stat
# on NODE shows MD_NAME broken, which md does from the first failed write on,
# and prints nothing when SECS seconds pass without it.
watch_broken() {
	exec_on_csi_pod "$1" sh -c 'end=$(($(date +%s) + $2))
		while [ "$(date +%s)" -lt "${end}" ]; do
			if cat /proc/mdstat /proc/msstat 2>/dev/null | awk -v d="$1" "\$1 == d && \$2 == \":\" && \$3 == \"broken\" {f = 1} END {exit !f}"; then
				echo broken
				exit 0
			fi
			sleep 0.2 2>/dev/null || sleep 1
		done' _ "$2" "$3" 2>/dev/null || true
}

# assert_mirrors_match <test_name> <vol_name> <node> lets md compare the
# partitions of the volume's array on <node>, its owner. md compares only
# members in sync, so a degraded array fails. The check covers the whole array
# and repairs nothing: a difference an earlier test left counts too.
# shellcheck disable=SC2016 # the sh -c scripts expand in the csi-plugin container
assert_mirrors_match() {
	local test_name="$1" vol_name="$2" node="$3"
	local md_name md_dir degraded seen last_action mismatch check_ran=false ok=true
	md_name=$(find_volume_md_on_node "${node}" "${vol_name}") || md_name=""
	if [ -z "${md_name}" ]; then
		log "  arrays on ${node}: $(list_md_devices "${node}" | tr '\n' ' ')"
		die "Array of ${vol_name} is not assembled on its owner ${node}"
	fi
	md_dir="/sys/block/${md_name}/$(md_sysfs_subdir "${md_name}")"
	wait_md_idle "${node}" "${md_dir}" 300 >/dev/null \
		|| die "Array ${md_name} on ${node} is not idle; cannot start a check"
	degraded=$(exec_on_csi_pod "${node}" cat "${md_dir}/degraded" 2>/dev/null) || degraded=""
	if [ "${degraded}" != "0" ]; then
		log "  FAIL: ${md_name} on ${node} is degraded (degraded=${degraded:-unreadable})"
		ok=false
	fi

	log "Starting an MD check on ${md_name} (${node})"
	exec_on_csi_pod "${node}" sh -c 'echo check > "$1"' _ "${md_dir}/sync_action" \
		|| die "Could not start an MD check on ${md_name}"
	if ! seen=$(wait_md_idle "${node}" "${md_dir}" 900); then
		log "  FAIL: check on ${md_name} still running after 900s (saw: ${seen}); interrupting it"
		exec_on_csi_pod "${node}" sh -c 'echo idle > "$1"' _ "${md_dir}/sync_action" 2>/dev/null || true
		ok=false
	fi

	last_action=$(exec_on_csi_pod "${node}" cat "${md_dir}/last_sync_action" 2>/dev/null) || last_action=""
	mismatch=$(exec_on_csi_pod "${node}" cat "${md_dir}/mismatch_cnt" 2>/dev/null) || mismatch=""
	case " ${seen} ${last_action} " in
	*" check "*) check_ran=true ;;
	esac
	log "  sync_action read [${seen}] before idle; last_sync_action=${last_action:-unreadable}"
	if [ "${check_ran}" != true ]; then
		log "  FAIL: no MD check ran on ${md_name}"
		ok=false
	fi

	if [ "${ok}" = true ] && [ "${mismatch}" = "0" ]; then
		pass "${test_name}: mirror copies match (mismatch_cnt=0)"
		return 0
	fi
	fail "${test_name}: mirror copies match (mismatch_cnt=${mismatch:-unreadable})"
	return 1
}

# md_stable_writes NODE VOLUME echoes two values: queue/stable_writes of the
# volume's MD array on NODE, then 1 when any member device reports 1 (else 0).
# md copies the flag from its members when the array starts, so an array on a
# drive that reports 1 shows 1 without the StorageClass option. A partition has
# no queue of its own; its disk's is read. Empty when the array is not on NODE.
md_stable_writes() {
	local node="$1" vol_name="$2" md_name
	md_name=$(find_volume_md_on_node "${node}" "${vol_name}") || md_name=""
	[ -n "${md_name}" ] || return 0
	exec_on_csi_pod "${node}" sh -c "member=0
		for slave in /sys/block/${md_name}/slaves/*; do
			dev=\$(readlink -f \"\$slave\")
			[ -d \"\$dev/queue\" ] || dev=\$(dirname \"\$dev\")
			[ \"\$(cat \"\$dev/queue/stable_writes\")\" = 1 ] && member=1
		done
		echo \"\$(cat /sys/block/${md_name}/queue/stable_writes) \${member}\"" 2>/dev/null
}

# resolve_md_member_device echoes the kernel device name (e.g. nvme3n1) of the MD
# member of array <md_name> on <node> that backs partition <partition_uuid>.
# It only considers CURRENT holders of the array (/sys/block/<md>/<sub>/dev-*,
# sub = ms or md), and
# matches each holder by its NVMe nguid (which carries the partition UUID for both
# local namespaces and remote NVMe-oF imports) with a /dev/disk/by-partuuid
# fallback for raw-partition members. It FAILS CLOSED (empty output, rc 1) unless
# exactly one current holder matches -- never guess a member to fail/remove.
resolve_md_member_device() {
	local node="$1" md_name="$2" partition_uuid="$3"
	exec_on_csi_pod "${node}" sh -c '
		md_name="$1"; uuid="$2"
		# Member info lives under the subsystem subdir: ms* arrays (meshstor
		# namespace) use /ms, standard arrays use /md.
		case "${md_name}" in ms*) sub=ms ;; *) sub=md ;; esac
		holders="/sys/block/${md_name}/${sub}"
		[ -d "${holders}" ] || exit 1
		match=""; count=0
		real=$(readlink -f "/dev/disk/by-partuuid/${uuid}" 2>/dev/null || true)
		for dev in "${holders}"/dev-*; do
			[ -e "${dev}" ] || continue
			d=$(basename "${dev}"); d="${d#dev-}"
			nguid=$(cat "/sys/class/block/${d}/nguid" 2>/dev/null || true)
			if [ "${nguid}" = "${uuid}" ]; then
				match="${match} ${d}"; count=$((count + 1)); continue
			fi
			if [ -n "${real}" ] && [ "$(basename "${real}")" = "${d}" ]; then
				match="${match} ${d}"; count=$((count + 1))
			fi
		done
		[ "${count}" -eq 1 ] || exit 1
		echo "${match# }"
	' _ "${md_name}" "${partition_uuid}"
}

# wipe_one_column is the deterministic doomed-copy trigger. It removes
# column <yy> of <vol> contributed by <member_node> from the live array, tears
# down that partition's NVMe-oF export, and DELETES its backing GPT partition, so
# the node genuinely cannot host the column. A mere wipefs is NOT enough: the
# driver re-imports a still-present partition (empty superblock), classifies it as
# an empty spare, and re-seats it in place via addFreshSpareSerialized within the
# grace, healing the copy without relocation. Fully removing the partition forces
# Missing->Deleting->doomed once the SC's memberMissingTimeout elapses, so the
# volume relocates the copy onto a fresh node.
#
# Two hosts: the array owner is the workload node (status.nodeName); the backing
# partition physically lives on <member_node>. When <member_node> IS the owner
# (doomed-local case) both operations collapse onto one host.
#
# DATA SAFETY: at replicaCount>=2 the other copy of column <yy> keeps the array
# readable; the member to fail is resolved by exact UUID via the fail-closed
# resolve_md_member_device, so the wrong member is never failed.
wipe_one_column() {
	local member_node="$1" vol_name="$2" yy="$3"
	local owner uuid md_name dev subsys

	owner=$(get_msvol_field "${vol_name}" '{.status.nodeName}')
	[ -z "${owner}" ] && die "wipe_one_column: cannot resolve volume owner (status.nodeName) for ${vol_name}"

	uuid=$(partition_uuid_for_column "${vol_name}" "${member_node}" "${yy}") || true
	[ -z "${uuid}" ] && die "wipe_one_column: no partition for column YY=${yy} on node ${member_node} in ${vol_name}"

	md_name=$(find_volume_md_on_node "${owner}" "${vol_name}")
	[ -z "${md_name}" ] && die "wipe_one_column: array for ${vol_name} not assembled on owner ${owner}"

	dev=$(resolve_md_member_device "${owner}" "${md_name}" "${uuid}") || true
	[ -z "${dev}" ] && die "wipe_one_column: could not uniquely resolve the MD member for ${uuid} on ${owner} (refusing to guess)"

	case "${md_name}" in ms*) subsys=ms ;; *) subsys=md ;; esac
	log "wipe_one_column: failing column YY=${yy} (node ${member_node}, partition ${uuid}, member /dev/${dev}) from /dev/${md_name} on owner ${owner}"
	# Fail + remove are best-effort and idempotent: the driver's faulty-member
	# handling may auto-remove the failed member before our --remove runs (a race),
	# so tolerate failure and verify the end state -- the member must no longer be a
	# holder of the array.
	exec_on_csi_pod "${owner}" mdadm "--subsys=${subsys}" --manage "/dev/${md_name}" --fail "/dev/${dev}" >/dev/null 2>&1 || true
	exec_on_csi_pod "${owner}" mdadm "--subsys=${subsys}" --manage "/dev/${md_name}" --remove "/dev/${dev}" >/dev/null 2>&1 || true
	if exec_on_csi_pod "${owner}" sh -c "[ -e /sys/block/${md_name}/${subsys}/dev-${dev} ]"; then
		die "wipe_one_column: member /dev/${dev} still in array /dev/${md_name} after fail/remove"
	fi

	log "wipe_one_column: removing NVMe-oF export and GPT partition for ${uuid} on ${member_node}"
	if ! exec_on_csi_pod "${member_node}" sh -c '
		uuid="$1"
		dev=$(readlink -f "/dev/disk/by-partuuid/${uuid}" 2>/dev/null || true)
		[ -n "${dev}" ] || { echo "by-partuuid/${uuid} already absent"; exit 0; }
		cur=$(blkid -o value -s PARTUUID "${dev}" 2>/dev/null || true)
		[ -z "${cur}" ] || [ "${cur}" = "${uuid}" ] || { echo "UUID mismatch on ${dev}: have ${cur} want ${uuid}" >&2; exit 1; }
		case "${dev}" in
			*[0-9]p[0-9]*) partnum="${dev##*p}"; disk="${dev%p*}" ;;
			*) echo "cannot parse nvme partition ${dev}" >&2; exit 1 ;;
		esac
		# Tear down only this column nvmet namespace (matched by nguid==uuid) so the
		# kernel releases the block device and the owner cannot re-import and heal it
		# in place. Other namespaces (other columns/volumes) are left untouched.
		for ns in /sys/kernel/config/nvmet/subsystems/*/namespaces/*; do
			[ -d "${ns}" ] || continue
			ng=$(cat "${ns}/device_nguid" 2>/dev/null || true)
			dp=$(cat "${ns}/device_path" 2>/dev/null || true)
			if [ "${ng}" = "${uuid}" ] || [ "${dp}" = "/dev/disk/by-partuuid/${uuid}" ] || [ "${dp}" = "${dev}" ]; then
				echo 0 > "${ns}/enable" 2>/dev/null || true
				rmdir "${ns}" 2>/dev/null || true
				echo "tore down nvmet namespace ${ns}"
			fi
		done
		wipefs -a "${dev}" 2>/dev/null || true
		parted -s "${disk}" rm "${partnum}" >/dev/null 2>&1 || true
		partprobe "${disk}" 2>/dev/null || true
		sleep 1
		if [ -e "/dev/disk/by-partuuid/${uuid}" ]; then
			echo "partition ${uuid} still present after removal (export may still hold it)" >&2
			exit 2
		fi
		echo "removed ${disk} partition ${partnum} and its export (was ${uuid})"
	' _ "${uuid}"; then
		die "wipe_one_column: failed to remove backing partition ${uuid} on ${member_node}"
	fi
}

# get_pv_from_pvc retrieves the PV name bound to a PVC.
get_pv_from_pvc() {
	local pvc="$1"
	kubectl get pvc -n "${TEST_NAMESPACE}" "${pvc}" \
		-o jsonpath='{.spec.volumeName}' 2>/dev/null || true
}

# get_msvol_field retrieves a single field from a MeshStorVolume CR using jsonpath.
get_msvol_field() {
	local vol_name="$1" jsonpath="$2"
	kubectl get msvol "${vol_name}" -o jsonpath="${jsonpath}" 2>/dev/null || true
}

# msvol_capacity_bytes prints a volume's spec.capacity (a resource.Quantity)
# normalized to a byte count. Prints nothing when the field is absent. It always
# succeeds, so callers can assign it under `set -e` and then test the result
# (die on empty, compare as bytes, etc.). Centralizing the spec.capacity jsonpath
# here keeps a future field rename a one-line change rather than a fleet-wide hunt.
msvol_capacity_bytes() {
	local raw
	raw=$(get_msvol_field "$1" '{.spec.capacity}')
	[ -z "${raw}" ] && return 0
	parse_human_size "${raw}" || true
}

# wait_msvol_phase polls until the MeshStorVolume CR reaches the expected phase.
wait_msvol_phase() {
	local vol_name="$1" phase="$2" timeout="${3:-300}"
	log "Waiting up to ${timeout}s for ${vol_name} phase=${phase}..."

	local elapsed=0
	while [ "${elapsed}" -lt "${timeout}" ]; do
		force_ngv "${vol_name}"
		local current
		current=$(get_msvol_field "${vol_name}" '{.status.phase}')
		if [ "${current}" = "${phase}" ]; then
			log "Volume ${vol_name} reached phase ${phase} (${elapsed}s)"
			return 0
		fi
		sleep 2
		elapsed=$((elapsed + 2))
	done
	local current
	current=$(get_msvol_field "${vol_name}" '{.status.phase}')
	log "Timed out: volume ${vol_name} phase=${current}, expected=${phase} after ${timeout}s"
	return 1
}

# wait_msvol_sync polls until the MeshStorVolume CR reaches the given sync percentage.
wait_msvol_sync() {
	local vol_name="$1" percentage="$2" timeout="${3:-300}"
	log "Waiting up to ${timeout}s for ${vol_name} sync=${percentage}%..."

	local elapsed=0
	while [ "${elapsed}" -lt "${timeout}" ]; do
		force_ngv "${vol_name}"
		local current
		current=$(get_msvol_field "${vol_name}" '{.status.syncPercentage}')
		if [ "${current}" = "${percentage}%" ]; then
			log "Volume ${vol_name} sync at ${percentage}% (${elapsed}s)"
			return 0
		fi
		sleep 2
		elapsed=$((elapsed + 2))
	done
	local current
	current=$(get_msvol_field "${vol_name}" '{.status.syncPercentage}')
	log "Timed out: volume ${vol_name} sync=${current}%, expected=${percentage}% after ${timeout}s"
	return 1
}

# wait_pvc_bound waits for a PVC to become Bound.
wait_pvc_bound() {
	local pvc="$1" timeout="${2:-300}"
	log "Waiting up to ${timeout}s for PVC ${pvc} to be Bound..."

	local elapsed=0
	while [ "${elapsed}" -lt "${timeout}" ]; do
		local phase
		phase=$(kubectl get pvc -n "${TEST_NAMESPACE}" "${pvc}" \
			-o jsonpath='{.status.phase}' 2>/dev/null) || phase=""
		if [ "${phase}" = "Bound" ]; then
			log "PVC ${pvc} is Bound (${elapsed}s)"
			return 0
		fi
		sleep 5
		elapsed=$((elapsed + 5))
	done
	die "PVC ${pvc} not Bound after ${timeout}s"
}

# wait_msvol_deleted waits for a MeshStorVolume CR to be fully removed.
wait_msvol_deleted() {
	local vol_name="$1" timeout="${2:-120}"
	log "Waiting up to ${timeout}s for msvol ${vol_name} deletion..."

	local elapsed=0
	while [ "${elapsed}" -lt "${timeout}" ]; do
		if ! kubectl get msvol "${vol_name}" >/dev/null 2>&1; then
			log "MeshStorVolume ${vol_name} deleted (${elapsed}s)"
			return 0
		fi
		sleep 5
		elapsed=$((elapsed + 5))
	done
	log "Timed out: msvol ${vol_name} still exists after ${timeout}s"
	return 1
}

# wait_pv_deleted waits for a PV to be fully removed.
wait_pv_deleted() {
	local pv_name="$1" timeout="${2:-120}"
	log "Waiting up to ${timeout}s for PV ${pv_name} deletion..."

	local elapsed=0
	while [ "${elapsed}" -lt "${timeout}" ]; do
		if ! kubectl get pv "${pv_name}" >/dev/null 2>&1; then
			log "PV ${pv_name} deleted (${elapsed}s)"
			return 0
		fi
		sleep 5
		elapsed=$((elapsed + 5))
	done
	log "Timed out: PV ${pv_name} still exists after ${timeout}s"
	return 1
}

# count_msvol_crs counts all MeshStorVolume CRs in the cluster.
count_msvol_crs() {
	kubectl get msvol --no-headers 2>/dev/null | wc -l | tr -d ' '
}

# partition_exists_on_node checks if a partition UUID exists on a node.
partition_exists_on_node() {
	local node="$1" partition_uuid="$2"
	exec_on_csi_pod "${node}" \
		sh -c "ls /dev/disk/by-partuuid/${partition_uuid} 2>/dev/null" >/dev/null 2>&1
}

# partition_importers prints the nodes that <node> exports the partition
# <partition_uuid> to, one per line; nothing when the partition is not exported.
# An exporting subsystem is named <prefix>:<transport>:<exporter>:<importer>.
# Returns non-zero when the node could not be asked.
partition_importers() {
	local node="$1" partition_uuid="$2" device_paths
	# shellcheck disable=SC2016 # expanded by the shell in the csi-plugin container
	device_paths=$(exec_on_csi_pod "${node}" sh -c '
		for path in /sys/kernel/config/nvmet/subsystems/*/namespaces/*/device_path; do
			grep -qsF "$1" "${path}" && echo "${path}"
		done
		true
	' _ "${partition_uuid}") || return 1
	echo "${device_paths}" | sed -nE 's|.*/subsystems/[^/]*:([^/:]+)/namespaces/.*|\1|p' | sort -u
}

# partition_export_order reads what the driver on <node> logged about its exports
# of the partition <partition_uuid> and prints one word:
#   removed-first  every export to a new node followed the removal of the last one
#   overlap        an export followed another one with no removal in between, so
#                  two nodes could write the partition at once
#   no-move        the log holds no removal followed by an export
partition_export_order() {
	local node="$1" partition_uuid="$2" pod
	pod=$(kubectl get pods -n "${CSI_NAMESPACE}" -l "${CSI_NODE_SELECTOR}" \
		--field-selector="spec.nodeName=${node}" \
		-o jsonpath='{.items[0].metadata.name}' 2>/dev/null)
	kubectl logs -n "${CSI_NAMESPACE}" "${pod}" -c csi-plugin 2>/dev/null \
		| awk -v uuid="${partition_uuid}" '
			!index($0, uuid) { next }
			/"unexported partition"/ { last = "removal" }
			/"exported partition"/ {
				if (last == "export") overlap = 1
				if (last == "removal") moved = 1
				last = "export"
			}
			END { print overlap ? "overlap" : moved ? "removed-first" : "no-move" }'
}

# count_nvmeof_subsystems counts meshstor NVMe-oF subsystems on a node.
count_nvmeof_subsystems() {
	local node="$1"
	exec_on_csi_pod "${node}" \
		sh -c 'cat /sys/class/nvme/*/subsysnqn 2>/dev/null | grep -c meshstor || echo 0'
}

# create_pvc creates a PVC without a workload deployment.
create_pvc() {
	local name="$1" size="${2:-${PVC_SIZE}}" sc="${3:-${STORAGE_CLASS}}"
	log "Creating PVC: ${name} (size=${size}, sc=${sc})"
	cat <<EOF | kubectl apply -n "${TEST_NAMESPACE}" -f - >&2
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: ${name}
  labels:
    meshstor-e2e: workload
spec:
  accessModes: [ReadWriteOnce]
  storageClassName: ${sc}
  resources:
    requests:
      storage: ${size}
EOF
}

# delete_pvc deletes a PVC by name.
delete_pvc() {
	local name="$1"
	log "Deleting PVC: ${name}"
	kubectl delete pvc "${name}" -n "${TEST_NAMESPACE}" --ignore-not-found 2>/dev/null || true
}

# create_storageclass creates a StorageClass with custom parameters. Arguments
# 4 to 8 may be empty, which counts as omitted.
create_storageclass() {
	local name="$1" replica_count="$2" stripe_width="${3:-1}"
	local subsystem="${4:-${SUBSYSTEM:-}}" bitmap="${5:-${BITMAP:-}}" sector_size="${6:-${SECTOR_SIZE:-}}"
	local member_missing_timeout="${7:-${MEMBER_MISSING_TIMEOUT:-}}" stable_writes="${8:-}"
	log "Creating StorageClass ${name} (replica_count=${replica_count}, stripe_width=${stripe_width}, subsystem=${subsystem:-<default>}, bitmap=${bitmap:-<default>}, sector_size=${sector_size:-<default>}, member_missing_timeout=${member_missing_timeout:-<default>}, stable_writes=${stable_writes:-<default>})"
	# StorageClass parameters are immutable, so kubectl apply over a stale
	# same-named SC left by an interrupted run fails with "updates to parameters
	# are forbidden". Delete first; the SC is test-owned and created before the
	# workload, so removing it here is safe.
	delete_storageclass "${name}"
	{
		cat <<EOF
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
  name: ${name}
  labels:
    app.kubernetes.io/managed-by: meshstor-e2e
provisioner: ${PROVISIONER}
reclaimPolicy: Delete
volumeBindingMode: Immediate
allowVolumeExpansion: true
parameters:
  replicaCount: "${replica_count}"
  stripeWidth: "${stripe_width}"
EOF
		[ -n "${subsystem}" ] && printf '  subsystem: "%s"\n' "${subsystem}"
		[ -n "${bitmap}" ] && printf '  bitmap: "%s"\n' "${bitmap}"
		[ -n "${sector_size}" ] && printf '  sectorSize: "%s"\n' "${sector_size}"
		[ -n "${member_missing_timeout}" ] && printf '  memberMissingTimeout: "%s"\n' "${member_missing_timeout}"
		[ -n "${stable_writes}" ] && printf '  stableWrites: "%s"\n' "${stable_writes}"
	} | kubectl apply -f -
}

# delete_storageclass deletes a StorageClass by name.
delete_storageclass() {
	local name="$1"
	kubectl delete storageclass "${name}" --ignore-not-found 2>/dev/null || true
}

# resize_pvc patches a PVC to request a new size.
resize_pvc() {
	local name="$1" new_size="$2"
	log "Resizing PVC ${name} to ${new_size}"
	kubectl patch pvc "${name}" -n "${TEST_NAMESPACE}" \
		--type merge -p "{\"spec\":{\"resources\":{\"requests\":{\"storage\":\"${new_size}\"}}}}"
}

# wait_pvc_capacity polls until PVC .status.capacity.storage equals the expected size.
# This signals that both controller and node expansion have completed.
wait_pvc_capacity() {
	local name="$1" expected="$2" timeout="${3:-600}"
	log "Waiting up to ${timeout}s for PVC ${name} capacity=${expected}..."

	local elapsed=0
	while [ "${elapsed}" -lt "${timeout}" ]; do
		local current
		current=$(kubectl get pvc -n "${TEST_NAMESPACE}" "${name}" \
			-o jsonpath='{.status.capacity.storage}' 2>/dev/null) || current=""
		if [ "${current}" = "${expected}" ]; then
			log "PVC ${name} capacity is ${expected} (${elapsed}s)"
			return 0
		fi
		sleep 5
		elapsed=$((elapsed + 5))
	done
	local current
	current=$(kubectl get pvc -n "${TEST_NAMESPACE}" "${name}" \
		-o jsonpath='{.status.capacity.storage}' 2>/dev/null) || current=""
	log "Timed out: PVC ${name} capacity=${current}, expected=${expected} after ${timeout}s"
	return 1
}

# get_pod_fs_size returns the filesystem size in bytes for a mount path inside the workload pod.
get_pod_fs_size() {
	local name="$1" mount_path="$2"
	local pod
	pod=$(get_workload_pod "${name}")
	[ -z "${pod}" ] && die "No running pod found for ${name}"
	kubectl exec -n "${TEST_NAMESPACE}" "${pod}" -c writer -- \
		df -B1 "${mount_path}" 2>/dev/null | awk 'NR==2 {print $2}'
}

# get_write_count returns the number of lines written to the data file in the workload pod.
get_write_count() {
	local name="$1"
	local pod
	pod=$(get_workload_pod "${name}")
	[ -z "${pod}" ] && die "No running pod found for ${name}"
	kubectl exec -n "${TEST_NAMESPACE}" "${pod}" -c writer -- \
		sh -c 'wc -l < /volume/writes.log 2>/dev/null || echo 0' 2>/dev/null
}

# ---------- blocking a grow in place ----------

# A partition grows in place only into the free space directly behind it, and
# where a new partition lands is the driver's choice. A test that needs a
# resize to leave the in-place path measures that space and adds blocker
# volumes, small single-copy volumes whose pod is pinned to the node, until
# the grow no longer fits. Each one may land in another free region first, so
# several can be needed.
BLOCKER_SC_NAME="${BLOCKER_SC_NAME:-mesh-tcp-blocker-e2e}"
BLOCKER_SIZE="${BLOCKER_SIZE:-1Gi}"
# With 2 or more, each blocker takes an equal part of BLOCKER_SIZE on that many
# drives: a node fills one drive before it uses the next, so single-drive
# blockers can fill a striped volume's first drive before one reaches another.
BLOCKER_STRIPE_WIDTH="${BLOCKER_STRIPE_WIDTH:-1}"
MAX_BLOCKERS="${MAX_BLOCKERS:-8}"
_BLOCKER_COUNT=0
_BLOCKER_VOLUMES=""

# Free space read from sysfs runs to the raw end of a drive and ignores the
# 1 MiB partition alignment, so it can read up to this much too high.
FREE_SPACE_SLACK_BYTES=$((1024 * 1024))

# partition_free_space prints "<behind> <biggest>" in bytes for partition
# <uuid> of <volume> on <node>. <behind> is the free space directly behind the
# partition, up to the next partition on its drive or the drive's end: growing
# in place by more than that is impossible. <biggest> is the biggest free
# region on any of the node's drives the volume can use for the partition's
# column (those of its sector size, or all of them when it has none set, less
# the drives holding another column of the volume): a new partition up to that
# size still fits. Both are read from sysfs (start and size are in 512-byte
# units whatever the logical block size) and can read FREE_SPACE_SLACK_BYTES
# too high.
# shellcheck disable=SC2016 # the script expands in the csi-plugin container
partition_free_space() {
	local node="$1" vol_name="$2" uuid="$3" sector drives column others
	sector=$(get_msvol_field "${vol_name}" '{.spec.sectorSize}')
	drives=$(kubectl get msnd -o jsonpath='{range .items[*]}{.spec.node}{" "}{.spec.sectorSize}{" "}{.spec.device}{"\n"}{end}' 2>/dev/null \
		| awk -v node="${node}" -v want="${sector:-0}" '$1 == node && (want == 0 || $2 == want) { print $3 }' \
		| paste -sd' ' -)
	column=$(partition_uuid_seq "${uuid}")
	others=$(snapshot_msvol_partitions "${vol_name}" | while read -r other_node other_uuid; do
		if [ "${other_node}" = "${node}" ] && [ -n "${other_uuid}" ] && [ "$(partition_uuid_seq "${other_uuid}")" != "${column}" ]; then
			echo "${other_uuid}"
		fi
	done | paste -sd' ' -)
	# shellcheck disable=SC2086 # one argument per drive
	exec_on_csi_pod "${node}" sh -c '
		uuid="$1"; others="$2"; shift 2
		taken=""
		for other in ${others}; do
			dev=$(readlink -f "/dev/disk/by-partuuid/${other}") || continue
			sys=$(readlink -f "/sys/class/block/${dev##*/}") || continue
			[ -e "${sys}/partition" ] || continue
			sys="${sys%/*}"
			taken="${taken} ${sys##*/} "
		done
		dev=$(readlink -f "/dev/disk/by-partuuid/${uuid}") || exit 1
		sys=$(readlink -f "/sys/class/block/${dev##*/}") || exit 1
		[ -e "${sys}/partition" ] || exit 1
		end=$(($(cat "${sys}/start") + $(cat "${sys}/size")))
		behind=$(cat "${sys%/*}/size")
		for start in "${sys%/*}"/*/start; do
			[ -e "${start}" ] || continue
			s=$(cat "${start}")
			if [ "${s}" -ge "${end}" ] && [ "${s}" -lt "${behind}" ]; then behind="${s}"; fi
		done
		behind=$((behind - end))
		biggest=0
		for drive in "$@"; do
			case "${taken}" in *" ${drive} "*) continue ;; esac
			cursor=2048
			for row in $(for start in "/sys/block/${drive}"/*/start; do
				[ -e "${start}" ] || continue
				echo "$(cat "${start}"):$(cat "${start%/start}/size")"
			done | sort -n -t: -k1,1); do
				s="${row%%:*}"
				if [ "${s}" -gt "${cursor}" ] && [ $((s - cursor)) -gt "${biggest}" ]; then biggest=$((s - cursor)); fi
				if [ $((s + ${row##*:})) -gt "${cursor}" ]; then cursor=$((s + ${row##*:})); fi
			done
			total=$(cat "/sys/block/${drive}/size")
			if [ "${total}" -gt "${cursor}" ] && [ $((total - cursor)) -gt "${biggest}" ]; then biggest=$((total - cursor)); fi
		done
		echo "$((behind * 512)) $((biggest * 512))"
	' _ "${uuid}" "${others}" ${drives} 2>/dev/null
}

# block_grow_in_place arranges for partition <uuid> of <volume> on <node> to
# have no room to grow in place by <grow> bytes: it adds blocker volumes on
# the node until less free space than that lies behind the partition, then
# checks that the node still has a free region for a new partition of <new>
# bytes. rc 1, with the reason logged as a SKIP under <label>, when the node's
# drive layout does not allow it. The blockers stay until delete_blockers.
block_grow_in_place() {
	local label="$1" node="$2" vol_name="$3" uuid="$4" grow_bytes="$5" new_bytes="$6"
	local blocker_bytes free behind biggest name added=0
	blocker_bytes=$(($(parse_human_size "${BLOCKER_SIZE}") / BLOCKER_STRIPE_WIDTH))
	while :; do
		free=$(partition_free_space "${node}" "${vol_name}" "${uuid}") || free=""
		[ -n "${free}" ] || die "${label}: cannot read the free space around ${uuid} on ${node}"
		behind="${free%% *}"
		biggest="${free##* }"
		if [ "${behind}" -lt "${grow_bytes}" ]; then
			break
		fi
		if [ "${added}" -ge "${MAX_BLOCKERS}" ]; then
			log "  SKIP: ${label}: ${behind} bytes still free behind ${uuid} on ${node} after ${added} blocker volume(s), growing in place needs only ${grow_bytes}"
			return 1
		fi
		if [ "${biggest}" -lt $((blocker_bytes + FREE_SPACE_SLACK_BYTES)) ]; then
			log "  SKIP: ${label}: biggest free region on ${node} is ${biggest} bytes, too small for a ${BLOCKER_SIZE} blocker volume"
			return 1
		fi
		if ! kubectl get storageclass "${BLOCKER_SC_NAME}" >/dev/null 2>&1; then
			create_storageclass "${BLOCKER_SC_NAME}" 1 "${BLOCKER_STRIPE_WIDTH}"
		fi
		_BLOCKER_COUNT=$((_BLOCKER_COUNT + 1))
		added=$((added + 1))
		name="blocker-${_BLOCKER_COUNT}"
		log "Blocker ${_BLOCKER_COUNT} on ${node}: ${behind} bytes free behind ${uuid}, growing in place needs ${grow_bytes}"
		create_workload "${name}" "${BLOCKER_SC_NAME}" "${BLOCKER_SIZE}" "${node}"
		wait_workload_ready "${name}"
		_BLOCKER_VOLUMES="${_BLOCKER_VOLUMES} $(get_pv_from_pvc "e2e-pvc-${name}")"
	done
	if [ "${biggest}" -lt $((new_bytes + FREE_SPACE_SLACK_BYTES)) ]; then
		log "  SKIP: ${label}: biggest free region on ${node} is ${biggest} bytes, a new partition needs ${new_bytes}"
		return 1
	fi
	log "${label}: ${behind} bytes free behind ${uuid} on ${node} (growing in place needs ${grow_bytes}), ${biggest} bytes free for a new partition"
	return 0
}

# delete_blockers deletes every blocker volume block_grow_in_place added and
# waits for their MeshStorVolume CRs to go. rc 1 when one is still there.
delete_blockers() {
	local i volume rc=0
	for i in $(seq 1 "${_BLOCKER_COUNT}"); do
		delete_workload "blocker-${i}"
	done
	if [ "${_BLOCKER_COUNT}" -gt 0 ]; then
		delete_storageclass "${BLOCKER_SC_NAME}"
	fi
	for volume in ${_BLOCKER_VOLUMES}; do
		wait_msvol_deleted "${volume}" 300 || rc=1
	done
	_BLOCKER_COUNT=0
	_BLOCKER_VOLUMES=""
	return "${rc}"
}

# cordon_node prevents new pods from being scheduled on a node.
cordon_node() {
	local node="$1"
	log "Cordoning node ${node}"
	kubectl cordon "${node}"
}

# uncordon_node re-enables scheduling on a node.
uncordon_node() {
	local node="$1"
	log "Uncordoning node ${node}"
	kubectl uncordon "${node}"
}

# taint_node applies a NoSchedule taint that blocks the test workload pod
# without setting Spec.Unschedulable. The driver inspects Unschedulable
# (treats it as PreferredDrainSource) but never inspects taints, so this
# steers the kube-scheduler without triggering driver-side partition migration.
taint_node() {
	local node="$1"
	log "Tainting node ${node} with meshstor.io/e2e-no-schedule=true:NoSchedule"
	kubectl taint node "${node}" meshstor.io/e2e-no-schedule=true:NoSchedule --overwrite
}

# untaint_node removes the e2e NoSchedule taint. Idempotent: the trailing
# `-` form succeeds whether the taint is present or not, so this is safe
# to call from cleanup paths on every node unconditionally.
untaint_node() {
	local node="$1"
	log "Untainting node ${node}"
	kubectl taint node "${node}" meshstor.io/e2e-no-schedule- 2>/dev/null || true
}

# ---------- node label helpers ----------

# strip_selected_block_devices_label removes the meshstor.io/selected-block-devices
# label from a node and prints the previous value to stdout so callers can save
# it for restore. Prints an empty line if the label was absent. The node is then
# excluded from partition placement because PreSelectedDevices is empty.
strip_selected_block_devices_label() {
	local node="$1"
	local value
	value=$(kubectl get node "${node}" \
		-o jsonpath='{.metadata.labels.meshstor\.io/selected-block-devices}' 2>/dev/null) || value=""
	if [ -n "${value}" ]; then
		log "Stripping meshstor.io/selected-block-devices from ${node} (was ${value})"
		kubectl label node "${node}" meshstor.io/selected-block-devices- >/dev/null 2>&1 || true
	else
		log "Node ${node} has no meshstor.io/selected-block-devices label"
	fi
	printf '%s' "${value}"
}

# restore_selected_block_devices_label writes value back to the
# meshstor.io/selected-block-devices label on node, then waits for the node's
# reconciler to repopulate MeshStorNodeDevice CRs. No-op if value is empty.
#
# The wait closes a baseline-capture race: while the label was stripped,
# UpdateDeviceStats deleted every MSND for this node. If the next test
# snapshots its unknown-partition baseline before the reconciler ticks again,
# the baseline omits this node entirely, and any pre-existing orphan
# partition surfaces as a freshly-appearing MSND with unknown>0 and trips
# assert_no_new_unknown_partitions.
restore_selected_block_devices_label() {
	local node="$1" value="$2"
	if [ -z "${value}" ]; then
		return 0
	fi
	log "Restoring meshstor.io/selected-block-devices=${value} on ${node}"
	kubectl label node "${node}" \
		"meshstor.io/selected-block-devices=${value}" --overwrite >/dev/null 2>&1 || true

	local elapsed=0 count=0 prev=-1 stable=0
	while [ "${elapsed}" -lt 60 ]; do
		count=$(kubectl get msnd \
			-o jsonpath='{range .items[*]}{.spec.node}{"\n"}{end}' 2>/dev/null \
			| grep -c "^${node}$" || true)
		count="${count:-0}"
		if [ "${count}" -ge 1 ] && [ "${count}" = "${prev}" ]; then
			stable=$((stable + 1))
			if [ "${stable}" -ge 2 ]; then
				return 0
			fi
		else
			stable=0
		fi
		prev="${count}"
		sleep 1
		elapsed=$((elapsed + 1))
	done
	log "WARNING: timed out waiting for ${node} MSNDs to repopulate after label restore (count=${count})"
}

# The node whose meshstor.io/rebuild-speed-limit annotation save_rebuild_limit
# recorded, and the annotation's value then (empty: the node had none).
_SAVED_REBUILD_LIMIT_NODE=""
_SAVED_REBUILD_LIMIT=""

# save_rebuild_limit records node's meshstor.io/rebuild-speed-limit annotation,
# so restore_rebuild_limit, which on_test_exit runs too, puts it back however
# the test ends. Call it before the test first changes the annotation. One node
# at a time; rc 1 when the annotation cannot be read.
save_rebuild_limit() {
	local node="$1"
	_SAVED_REBUILD_LIMIT=$(kubectl get node "${node}" \
		-o jsonpath='{.metadata.annotations.meshstor\.io/rebuild-speed-limit}') || return 1
	_SAVED_REBUILD_LIMIT_NODE="${node}"
}

# hold_rebuild_limit saves node's annotation and sets it to the smallest
# rebuild speed limit, 8Ki (bits per second), which the node driver raises to
# each array's sync_speed_min and writes on every reconcile tick, so a rebuild
# on that node crawls at md's floor until restore_rebuild_limit. A
# sync_speed_max written by hand lasts only until the next tick. Call it before
# the array reaches the node, so a tick that read the old limit has ended by
# then. rc 1 when the annotation cannot be read or set.
hold_rebuild_limit() {
	local node="$1"
	save_rebuild_limit "${node}" || return 1
	kubectl annotate node "${node}" meshstor.io/rebuild-speed-limit=8Ki --overwrite >/dev/null || return 1
}

# restore_rebuild_limit puts the saved node's annotation back to its saved
# value. A node left at 8Ki makes every later rebuild there crawl, and every
# later test that waits for one time out, so it tries for about ten seconds
# and, when it gives up, logs the command that fixes the node and returns 1. A
# no-op when nothing is saved or the annotation already has its saved value, so
# a test can call it on release and on_test_exit again.
restore_rebuild_limit() {
	[ -z "${_SAVED_REBUILD_LIMIT_NODE}" ] && return 0
	local node="${_SAVED_REBUILD_LIMIT_NODE}" current tries=0
	local -a annotate_args=(meshstor.io/rebuild-speed-limit-)
	if [ -n "${_SAVED_REBUILD_LIMIT}" ]; then
		annotate_args=("meshstor.io/rebuild-speed-limit=${_SAVED_REBUILD_LIMIT}" --overwrite)
	fi
	while [ "${tries}" -lt 5 ]; do
		if current=$(kubectl get node "${node}" -o jsonpath='{.metadata.annotations.meshstor\.io/rebuild-speed-limit}') \
			&& [ "${current}" = "${_SAVED_REBUILD_LIMIT}" ]; then
			_SAVED_REBUILD_LIMIT_NODE=""
			return 0
		fi
		if kubectl annotate node "${node}" "${annotate_args[@]}" >/dev/null; then
			_SAVED_REBUILD_LIMIT_NODE=""
			return 0
		fi
		tries=$((tries + 1))
		sleep 2
	done
	log "ERROR: cannot put the meshstor.io/rebuild-speed-limit annotation of ${node} back to '${_SAVED_REBUILD_LIMIT}'; rebuilds on ${node} crawl at md's floor until someone runs: kubectl annotate node ${node} ${annotate_args[*]}"
	return 1
}

# drain_node evicts pods from a node (standard Kubernetes maintenance).
# Uses --ignore-daemonsets so CSI node pods stay running for unstage.
# Arguments: $1 = node
drain_node() {
	local node="$1"
	log "Draining node ${node}"
	kubectl drain "${node}" --ignore-daemonsets --delete-emptydir-data --timeout=120s
}

# undrain_node re-enables scheduling on a drained node.
# Arguments: $1 = node
undrain_node() {
	local node="$1"
	log "Undraining node ${node}"
	kubectl uncordon "${node}"
}

# wait_pod_on_different_node waits for a workload pod to run on a different node than the given one.
# It checks ALL Running pods (not just items[0]) because the old terminating pod
# may still show status.phase=Running while the new pod is already Running elsewhere.
wait_pod_on_different_node() {
	local name="$1" original_node="$2" timeout="${3:-300}"
	log "Waiting up to ${timeout}s for workload ${name} to run on a different node than ${original_node}..."

	local elapsed=0
	while [ "${elapsed}" -lt "${timeout}" ]; do
		local nodes
		nodes=$(kubectl get pods -n "${TEST_NAMESPACE}" -l "app=e2e-workload-${name}" \
			--field-selector=status.phase=Running \
			-o jsonpath='{range .items[*]}{.spec.nodeName}{"\n"}{end}' 2>/dev/null) || nodes=""
		local n
		for n in ${nodes}; do
			if [ -n "${n}" ] && [ "${n}" != "${original_node}" ]; then
				log "Workload ${name} now on node ${n} (was ${original_node})"
				return 0
			fi
		done
		sleep 5
		elapsed=$((elapsed + 5))
	done
	die "Workload ${name} did not move off ${original_node} after ${timeout}s"
}

# wait_pod_on_node waits for a Running workload pod to land on the given node.
# Fails if the timeout elapses with no Running pod on target_node. If the
# deployment is multi-replica and a pod is Running on a different node, that
# does not satisfy this check — the target_node must host a Running pod.
wait_pod_on_node() {
	local name="$1" target_node="$2" timeout="${3:-300}"
	log "Waiting up to ${timeout}s for workload ${name} to run on node ${target_node}..."

	local elapsed=0
	while [ "${elapsed}" -lt "${timeout}" ]; do
		local nodes
		nodes=$(kubectl get pods -n "${TEST_NAMESPACE}" -l "app=e2e-workload-${name}" \
			--field-selector=status.phase=Running \
			-o jsonpath='{range .items[*]}{.spec.nodeName}{"\n"}{end}' 2>/dev/null) || nodes=""
		local n
		for n in ${nodes}; do
			if [ "${n}" = "${target_node}" ]; then
				log "Workload ${name} is on node ${target_node} (${elapsed}s)"
				return 0
			fi
		done
		sleep 5
		elapsed=$((elapsed + 5))
	done
	die "Workload ${name} did not land on ${target_node} after ${timeout}s"
}
