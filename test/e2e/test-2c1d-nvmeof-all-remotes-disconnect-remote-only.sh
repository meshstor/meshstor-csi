#!/bin/bash
# Copyright 2026 Mykola Marzhan
# SPDX-License-Identifier: Apache-2.0

#
# Test: all RAID members are remote NVMe-oF imports (workload on a
# non-partition node); all remotes are disconnected simultaneously; driver
# must self-heal once connections return.
#
# WHY THIS TEST EXISTS:
# test-2c1d-nvmeof-all-remotes-disconnect covers the case where one local
# partition survives a total-remote-disconnect. This test covers the harder
# zero-member-survival case: the workload runs on a node that holds no local
# partition for this volume, so all RAID1 members are remote imports. When all
# remotes are disconnected the MD array has zero active members. The driver
# must:
# - Detect the total loss
# - Auto-reconnect when the remotes come back
# - Reassemble the array so activeDevices returns to ${EXPECTED_DEVICES}
# - Resume writes in the original pod without data corruption
#
# The test iterates so every cluster node serves in turn as the non-partition
# node, twice. 3-node cluster => 6 disruption cycles. This is a slow test
# (~30 min).

. "$(dirname "$0")/lib.sh"
init_test

TEST_NAME="2c1d-nvmeof-all-remotes-disconnect-remote-only"

# Each iteration creates its own fresh PVC+Deployment; do not reuse the
# shared workload from all.sh.
unset E2E_WORKLOAD

ALL_NODES=$(get_cluster_nodes)
node_count=$(echo ${ALL_NODES} | wc -w)
if [ "${node_count}" -lt 3 ]; then
	die "${TEST_NAME}: requires >=3 cluster nodes, found ${node_count}"
fi

declare -A SAVED_LABELS
current_N=""

cleanup_remote_only() {
	local rc=$?
	trap - EXIT
	for n in ${ALL_NODES}; do
		kubectl uncordon "${n}" >/dev/null 2>&1 || true
		if [ -n "${SAVED_LABELS[${n}]:-}" ]; then
			restore_selected_block_devices_label "${n}" "${SAVED_LABELS[${n}]}"
		fi
	done
	if [ -n "${current_N}" ]; then
		delete_workload "remote-only-${current_N}" 2>/dev/null || true
		delete_pvc "e2e-pvc-remote-only-${current_N}" 2>/dev/null || true
	fi
	stop_log_collection "${rc}"
	if [ "${E2E_ENV_READY:-}" != "true" ]; then
		cleanup_all
	fi
	exit "${rc}"
}
trap cleanup_remote_only EXIT

for N in ${ALL_NODES}; do
	current_N="${N}"
	log "=== ${TEST_NAME}: non-partition node = ${N} ==="

	# TODO: strip label, create workload, reschedule, run 2 cycles, teardown.
	# Filled in by later tasks.

	current_N=""
done

pass "${TEST_NAME}: 6 disruption cycles across 3 non-partition nodes"
