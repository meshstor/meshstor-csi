#!/bin/bash
# Copyright 2026 Mykola Marzhan
# SPDX-License-Identifier: Apache-2.0
#
# Run all MeshStor CSI e2e disruption tests.

set -eu

E2E_DIR="$(dirname "$0")"

# Source lib for setup/cleanup helpers.
. "${E2E_DIR}/lib.sh"

# Create a shared log directory for all tests. Per-test subdirectories are
# created by start_log_collection and removed on success by stop_log_collection.
E2E_LOG_BASE=$(mktemp -d /tmp/meshstor-e2e-logs-XXXXXX)
export E2E_LOG_BASE
log "Test logs base directory: ${E2E_LOG_BASE}"
# skip creates this file; a test that created it is not counted as passed.
export E2E_SKIP_FILE="${E2E_LOG_BASE}/skipped"

# Set up shared test environment and workload once.
trap cleanup_all EXIT
setup_test_env
# Refuse to start if any MSND already reports unknownPartitions > 0. Stale
# orphans from a prior session bias absolute-zero orphan assertions
# downstream and the reconciler has no autonomous orphan-partition cleanup.
assert_no_pre_existing_orphans
create_workload "shared"
wait_workload_ready "shared"
# Wait for the shared volume's CR to reach Synced before any test runs. The
# CR's Phase/ActiveDevices are populated lazily by NodeGetVolumeStats (kubelet
# stats poll, ~60s default) — without this wait, the very first test's
# on_test_exit guard observes phase=Requested,active=0/2 on a freshly-staged
# (and otherwise healthy) shared volume and reports a spurious WARNING.
shared_pv=$(get_pv_from_pvc "e2e-pvc-shared")
[ -n "${shared_pv}" ] && wait_msvol_phase "${shared_pv}" "Synced" 150
export E2E_ENV_READY=true E2E_WORKLOAD=shared

# Collect the test scripts up front so the per-test header can report progress
# (passed/failed/skipped/total). The -e guard drops the literal glob when nothing matches.
testScripts=()
for testScriptPath in "${E2E_DIR}"/test-*.sh; do
	[ -e "${testScriptPath}" ] && testScripts+=("${testScriptPath}")
done
total=${#testScripts[@]}

failed=""
passedCount=0
failedCount=0
skipped=""
skippedCount=0
for testScriptPath in "${testScripts[@]}"; do
	testScriptName="${testScriptPath##*/}"
	testName="${testScriptName#test-}"
	testName="${testName%.sh}"

	testLogDir="${E2E_LOG_BASE}/${testName}"
	mkdir -p "${testLogDir}"

	echo "=== ${testName} (passed: ${passedCount}, failed: ${failedCount}, skipped: ${skippedCount}, total: ${total}) ==="
	rm -f "${E2E_SKIP_FILE}"
	"${testScriptPath}" 2>&1 | tee "${testLogDir}/script.log"
	rc=${PIPESTATUS[0]}
	if [ "${rc}" -ne 0 ]; then
		failed="${failed} ${testName}"
		failedCount=$((failedCount + 1))
	elif [ -e "${E2E_SKIP_FILE}" ]; then
		skipped="${skipped} ${testName}"
		skippedCount=$((skippedCount + 1))
	else
		passedCount=$((passedCount + 1))
	fi
	echo
done
rm -f "${E2E_SKIP_FILE}"

# Print log summary. If all tests passed the base dir is empty; remove it.
if [ -d "${E2E_LOG_BASE}" ] && [ -n "$(ls -A "${E2E_LOG_BASE}" 2>/dev/null)" ]; then
	echo "Preserved logs for failed tests in: ${E2E_LOG_BASE}"
	ls -1 "${E2E_LOG_BASE}"
else
	rm -rf "${E2E_LOG_BASE}"
fi

echo "passed: ${passedCount}, failed: ${failedCount}, skipped: ${skippedCount}, total: ${total}"
if [ -n "${skipped}" ]; then
	echo "SKIPPED:${skipped}"
fi
if [ -n "${failed}" ]; then
	echo "FAILED:${failed}"
	exit 1
fi
if [ -z "${skipped}" ]; then
	echo "ALL TESTS PASSED."
fi
