#!/bin/bash
# Copyright 2026 Mykola Marzhan
# SPDX-License-Identifier: Apache-2.0

#
# Test: three-way replication (numberOfCopies=3).
#
# WHY THIS TEST EXISTS:
# The default e2e configuration uses numberOfCopies=2 for all tests. But
# production environments often use 3-way replication for critical data.
# Three copies changes the RAID1 geometry (3 members), increases NVMe-oF
# connections per volume (2 remote imports instead of 1), and stresses
# the partition placement algorithm (must find 3 distinct nodes with
# sufficient space). If the driver only works with 2 copies, operators
# discover the bug when upgrading their production StorageClass.
#
# This test also validates that with 3 copies, the volume can survive a
# single member disconnection - the core availability promise of 3-way
# replication. This catches:
# - RAID1 creation failing with 3 members (mdadm argument errors)
# - Partition placement unable to find 3 distinct nodes
# - NVMe-oF import logic limited to 1 remote connection
# - CR partition count capped at 2
# - RAID not degrading gracefully with 2/3 members active

. "$(dirname "$0")/lib.sh"
init_test

TEST_NAME="storageclass-copies-3"
SC_NAME="mesh-tcp-3way-e2e"
wl_name="three-copy"
pvc="e2e-pvc-${wl_name}"

# Check cluster has enough nodes.
node_count=$(kubectl get nodes --no-headers 2>/dev/null | wc -l)
if [ "${node_count}" -lt 3 ]; then
	log "SKIP: ${TEST_NAME} requires at least 3 nodes, have ${node_count}"
	exit 0
fi

# ---------- cleanup ----------
cleanup_three() {
	delete_workload "${wl_name}" 2>/dev/null || true
	delete_pvc "${pvc}" 2>/dev/null || true
	delete_storageclass "${SC_NAME}" 2>/dev/null || true
}
if [ -z "${E2E_ENV_READY:-}" ]; then
	trap '_e=$?; stop_log_collection "$_e"; cleanup_three; cleanup_all; exit "$_e"' EXIT
else
	trap '_e=$?; stop_log_collection "$_e"; cleanup_three; exit "$_e"' EXIT
fi

# ---------- create 3-way StorageClass ----------
create_storageclass "${SC_NAME}" 3 1

create_workload "${wl_name}" "${SC_NAME}"

wait_workload_ready "${wl_name}" 300

vol_name=$(get_pv_from_pvc "${pvc}")
[ -z "${vol_name}" ] && die "PVC has no PV"
log "Volume: ${vol_name}"

# ---------- validate 3-way replication ----------
# Wait for all 3 members to sync.
local_expected=3
wait_msvol_phase "${vol_name}" "Synced" 300 \
	|| die "Volume did not reach Synced phase"

ok=true

copies=$(get_msvol_field "${vol_name}" '{.spec.numberOfCopies}')
if [ "${copies}" != "3" ]; then
	log "  FAIL: numberOfCopies=${copies}, expected 3"
	ok=false
fi

active=$(get_msvol_field "${vol_name}" '{.status.activeDevices}')
total=$(get_msvol_field "${vol_name}" '{.status.totalDevices}')
if [ "${active}" != "3" ] || [ "${total}" != "3" ]; then
	log "  FAIL: devices active=${active} total=${total}, expected 3/3"
	ok=false
fi

# Verify 3 partitions on 3 different nodes.
partition_nodes=$(kubectl get msvol "${vol_name}" \
	-o jsonpath='{range .status.partitions[*]}{.nodeID}{"\n"}{end}' 2>/dev/null)
partition_count=$(echo "${partition_nodes}" | grep -c . || echo 0)
unique_count=$(echo "${partition_nodes}" | sort -u | grep -c . || echo 0)

if [ "${partition_count}" != "3" ]; then
	log "  FAIL: partition count=${partition_count}, expected 3"
	ok=false
fi
if [ "${unique_count}" != "3" ]; then
	log "  FAIL: partitions on ${unique_count} unique nodes, expected 3"
	ok=false
fi

# Verify writes work.
pod=$(get_workload_pod "${wl_name}")
count=$(kubectl exec -n "${TEST_NAMESPACE}" "${pod}" -c writer -- \
	sh -c 'wc -l < /volume/writes.log 2>/dev/null || echo 0' 2>/dev/null) || count=0
if [ "${count}" -gt 5 ]; then
	log "  OK: writes working (${count} lines)"
else
	log "  FAIL: writes not progressing (${count} lines)"
	ok=false
fi

if [ "${ok}" = true ]; then
	pass "${TEST_NAME}: 3-way replication fully synced"
else
	fail "${TEST_NAME}"
fi

# ---------- test degradation tolerance ----------
node=$(get_workload_node "${wl_name}")
before=$(capture_state "${wl_name}")

nqn=$(find_remote_member_nqn "${node}" "${vol_name}") || true
if [ -n "${nqn}" ]; then
	log "Disconnecting 1 of 3 members to test degradation tolerance"
	disconnect_nvmeof_subsystem "${node}" "${nqn}"

	# With 3 copies, losing 1 should leave 2 active - still operational.
	sleep 15
	active=$(get_msvol_field "${vol_name}" '{.status.activeDevices}')
	log "Active devices after disconnect: ${active}/3"

	# Wait for rebuild.
	elapsed=0
	while [ "${elapsed}" -lt 300 ]; do
		active=$(get_msvol_field "${vol_name}" '{.status.activeDevices}')
		if [ "${active}" = "3" ]; then
			log "All 3 members rebuilt"
			break
		fi
		sleep 10
		elapsed=$((elapsed + 10))
	done

	wait_writes_resume "${wl_name}" "$(write_count "${before}")"
	after=$(capture_state "${wl_name}")
	assert_no_interruption "${TEST_NAME}-degradation" "${before}" "${after}" "${vol_name}"
else
	log "  SKIP: could not find remote NQN for degradation test"
fi

# ---------- test 2-of-3 members disconnected ----------
# After full rebuild from previous test, disconnect 2 members.
wait_msvol_phase "${vol_name}" "Synced" 300 || true

# Find and disconnect 2 remote members.
dc_count=0
partition_nodes=$(get_msvol_partition_nodes "${vol_name}")
for remote_node in ${partition_nodes}; do
	[ "${remote_node}" = "${node}" ] && continue
	[ "${dc_count}" -ge 2 ] && break
	nqn=$(exec_on_csi_pod "${node}" \
		sh -c "cat /sys/class/nvme/*/subsysnqn 2>/dev/null" \
		| grep "meshstor.*:${remote_node}:" | head -1 || true)
	if [ -n "${nqn}" ]; then
		log "Disconnecting member from ${remote_node}: ${nqn}"
		disconnect_nvmeof_subsystem "${node}" "${nqn}" || true
		dc_count=$((dc_count + 1))
	fi
done

if [ "${dc_count}" -ge 2 ]; then
	sleep 10
	active=$(get_msvol_field "${vol_name}" '{.status.activeDevices}')
	log "Active devices after 2 disconnects: ${active}/3"

	# With 1 of 3 members, RAID1 should still serve reads.
	two_dc_pod=$(get_workload_pod "${wl_name}")
	if [ -n "${two_dc_pod}" ]; then
		read_test=$(kubectl exec -n "${TEST_NAMESPACE}" "${two_dc_pod}" -c writer -- \
			sh -c 'cat /volume/writes.log 2>/dev/null | tail -1' 2>/dev/null) || read_test=""
		if [ -n "${read_test}" ]; then
			pass "${TEST_NAME}: reads work with 2 of 3 members disconnected"
		else
			fail "${TEST_NAME}: reads failed with only 1 member active"
		fi
	fi

	# Wait for rebuild.
	elapsed=0
	while [ "${elapsed}" -lt 300 ]; do
		active=$(get_msvol_field "${vol_name}" '{.status.activeDevices}')
		[ "${active}" = "3" ] && break
		sleep 10
		elapsed=$((elapsed + 10))
	done
else
	log "  SKIP: could not disconnect 2 remote members"
fi

# ---------- cleanup ----------
cleanup_three
