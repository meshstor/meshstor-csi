#!/bin/sh
# Copyright 2026 Mykola Marzhan
# SPDX-License-Identifier: Apache-2.0

#
# Test: restart the CSI node pod on the same node as the workload.
# Verifies that a single node plugin restart does not interrupt I/O.

. "$(dirname "$0")/lib.sh"
init_test

name="${E2E_WORKLOAD:-single-node}"

if [ -z "${E2E_WORKLOAD:-}" ]; then
	create_workload "${name}"
	wait_workload_ready "${name}"
fi

node=$(get_workload_node "${name}")
[ -z "${node}" ] && die "Cannot determine workload node"
log "Workload is on node ${node}"

before=$(capture_state "${name}")
log "Pre-disruption: ${before}"

# shellcheck disable=SC2086
set -- ${before}
b_writes=$4

restart_csi_node_on "${node}"

wait_csi_ready
wait_writes_resume "${name}" "${b_writes}"

after=$(capture_state "${name}")
log "Post-disruption: ${after}"

assert_no_interruption "single-node" "${before}" "${after}"

if [ -z "${E2E_WORKLOAD:-}" ]; then
	delete_workload "${name}"
fi
