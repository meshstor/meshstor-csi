#!/bin/bash
# Copyright 2026 Mykola Marzhan
# SPDX-License-Identifier: Apache-2.0

#
# Test: restart the CSI controller pod.
#
# Verifies that a controller failover does not interrupt workload I/O.

. "$(dirname "$0")/lib.sh"
init_test

wl=$(ensure_workload "controller")

before=$(capture_state "${wl}")
log "Pre-disruption: ${before}"

restart_csi_controller

wait_csi_ready
wait_writes_resume "${wl}" "$(write_count "${before}")"

after=$(capture_state "${wl}")
log "Post-disruption: ${after}"

assert_no_interruption "controller" "${before}" "${after}"
