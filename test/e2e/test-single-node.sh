#!/bin/bash
# Copyright 2026 Mykola Marzhan
# SPDX-License-Identifier: Apache-2.0

#
# Test: restart the CSI node pod on the same node as the workload.
#
# Verifies that a single node plugin restart does not interrupt I/O.

. "$(dirname "$0")/lib.sh"
init_test

wl=$(ensure_workload "single-node")

node=$(get_workload_node "${wl}")
[ -z "${node}" ] && die "Cannot determine workload node"
log "Workload is on node ${node}"

before=$(capture_state "${wl}")
log "Pre-disruption: ${before}"

restart_csi_node_on "${node}"

wait_csi_ready
wait_writes_resume "${wl}" "$(write_count "${before}")"

after=$(capture_state "${wl}")
log "Post-disruption: ${after}"

assert_no_interruption "single-node" "${before}" "${after}"
