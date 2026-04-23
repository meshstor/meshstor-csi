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

# Set up shared test environment and workload once.
trap cleanup_all EXIT
setup_test_env
create_workload "shared"
wait_workload_ready "shared"
export E2E_ENV_READY=true E2E_WORKLOAD=shared

failed=""
for testScriptPath in "${E2E_DIR}"/test-*.sh; do
	if [ ! -e "${testScriptPath}" ]; then
		continue
	fi

	testScriptName="${testScriptPath##*/}"
	testName="${testScriptName#test-}"
	testName="${testName%.sh}"

	testLogDir="${E2E_LOG_BASE}/${testName}"
	mkdir -p "${testLogDir}"

	echo "=== ${testName} ==="
	"${testScriptPath}" 2>&1 | tee "${testLogDir}/script.log"
	rc=${PIPESTATUS[0]}
	if [ "${rc}" -ne 0 ]; then
		failed="${failed} ${testName}"
	fi
	echo
done

# Print log summary. If all tests passed the base dir is empty; remove it.
if [ -d "${E2E_LOG_BASE}" ] && [ -n "$(ls -A "${E2E_LOG_BASE}" 2>/dev/null)" ]; then
	echo "Preserved logs for failed tests in: ${E2E_LOG_BASE}"
	ls -1 "${E2E_LOG_BASE}"
else
	rm -rf "${E2E_LOG_BASE}"
fi

if [ -n "${failed}" ]; then
	echo "FAILED:${failed}"
	exit 1
fi
echo "All tests passed."
