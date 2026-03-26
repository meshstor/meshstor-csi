#!/bin/bash
# Copyright 2026 Mykola Marzhan
# SPDX-License-Identifier: Apache-2.0

#
# Test: restart CSI components (controller, all nodes, single node).
#
# Verifies that restarting each CSI component does not interrupt workload I/O.

. "$(dirname "$0")/lib.sh"
init_test

run_disruption() {
	local scenario="$1"
	local wl
	wl=$(ensure_workload "${scenario}")

	local node=""
	node=$(get_workload_node "${wl}")
	[ -z "${node}" ] && die "Cannot determine workload node"

	local before
	before=$(capture_state "${wl}")
	log "Pre-disruption (${scenario}): ${before}"

	case "${scenario}" in
	controller) restart_csi_controller ;;
	all-nodes) restart_all_csi_nodes ;;
	single-node) restart_csi_node_on "${node}" ;;
	esac

	wait_csi_ready
	wait_writes_resume "${wl}" "$(write_count "${before}")"

	local after
	after=$(capture_state "${wl}")
	log "Post-disruption (${scenario}): ${after}"

	assert_no_interruption "${scenario}" "${before}" "${after}"
}

run_disruption "controller"
run_disruption "all-nodes"
run_disruption "single-node"
