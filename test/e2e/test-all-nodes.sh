#!/bin/bash
# Copyright 2026 Mykola Marzhan
# SPDX-License-Identifier: Apache-2.0

#
# Test: restart all CSI node pods simultaneously.
#
# Verifies that a cluster-wide node plugin disruption does not interrupt I/O.

. "$(dirname "$0")/lib.sh"
init_test

wl=$(ensure_workload "all-nodes")

before=$(capture_state "${wl}")
log "Pre-disruption: ${before}"

restart_all_csi_nodes

wait_csi_ready
wait_writes_resume "${wl}" "$(write_count "${before}")"

after=$(capture_state "${wl}")
log "Post-disruption: ${after}"

assert_no_interruption "all-nodes" "${before}" "${after}"
