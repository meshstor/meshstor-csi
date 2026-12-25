#!/bin/bash
# Copyright 2026 Mykola Marzhan
# SPDX-License-Identifier: Apache-2.0

#
# Test: three-way replication (replicaCount=3).
#
# WHY THIS TEST EXISTS:
# The default e2e configuration uses replicaCount=2 for all tests. But
# production environments often use 3-way replication for critical data.
# Three replicas changes the RAID1 geometry (3 members), increases NVMe-oF
# connections per volume (2 remote imports instead of 1), and stresses
# the partition placement algorithm (must find 3 distinct nodes with
# sufficient space). If the driver only works with 2 replicas, operators
# discover the bug when upgrading their production StorageClass.
#
# This test also validates that with 3 replicas, the volume keeps serving
# reads and writes while two members are disconnected at once - the core
# availability promise of 3-way replication. This catches:
# - RAID1 creation failing with 3 members (mdadm argument errors)
# - Partition placement unable to find 3 distinct nodes
# - NVMe-oF import logic limited to 1 remote connection
# - CR partition count capped at 2
# - RAID not degrading gracefully with 2/3 or 1/3 members active
# - Data written at 1/3 members lost or damaged once the others are back
# - A member that never comes back and is not replaced either

. "$(dirname "$0")/lib.sh"
init_test

TEST_NAME="3c1d-replication"
SC_NAME="mesh-tcp-3way-e2e"
wl_name="three-copy"
pvc="e2e-pvc-${wl_name}"
MMT=60 # driver-enforced floor for memberMissingTimeout (internal/k8s/types.go)

# Check cluster has enough nodes.
node_count=$(kubectl get nodes --no-headers 2>/dev/null | wc -l)
if [ "${node_count}" -lt 3 ]; then
	log "SKIP: ${TEST_NAME} requires at least 3 nodes, have ${node_count}"
	exit 0
fi

# ---------- cleanup ----------
# Tracks remote nodes currently iptables-partitioned from the workload node.
# cleanup_three iterates this so a mid-test die does not leave packet-drop
# rules in place for the next test in all.sh. Cleared each time the test
# explicitly restores network.
partitioned_3c1d=""

cleanup_three() {
	for r in ${partitioned_3c1d}; do
		[ -n "${node:-}" ] && restore_network "${node}" "${r}" 2>/dev/null || true
	done
	partitioned_3c1d=""
	delete_workload "${wl_name}" 2>/dev/null || true
	delete_pvc "${pvc}" 2>/dev/null || true
	delete_storageclass "${SC_NAME}" 2>/dev/null || true
}
_TEST_CLEANUP_FN=cleanup_three

# ---------- create 3-way StorageClass ----------
# Two cuts in a row can tear the bitmap header of the member cut second. The
# driver refuses to re-add it and replaces it after memberMissingTimeout; the
# suite default of 900s would outlast this test.
create_storageclass "${SC_NAME}" 3 1 "" "" "" "${MMT}"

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

replica_count=$(get_msvol_field "${vol_name}" '{.spec.replicaCount}')
if [ "${replica_count}" != "3" ]; then
	log "  FAIL: replicaCount=${replica_count}, expected 3"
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
# Use iptables rather than `nvme disconnect`: clean disconnect produces a
# sub-second degraded window because the reconciler re-imports within ~1s
# (verified on this kernel). kubelet's NodeGetVolumeStats poll (≤60s) cannot
# reliably observe that window. iptables holds the partition until
# restore_network, giving the degradation gate a stable state to verify.
node=$(get_workload_node "${wl_name}")
before=$(capture_state "${wl_name}")

partition_nodes=$(get_msvol_partition_nodes "${vol_name}")
site1_remote=""
for pn in ${partition_nodes}; do
	if [ "${pn}" != "${node}" ]; then
		site1_remote="${pn}"
		break
	fi
done

if [ -n "${site1_remote}" ]; then
	log "Partitioning 1 of 3 members (${node} -X-> ${site1_remote})"
	simulate_network_partition "${node}" "${site1_remote}"
	partitioned_3c1d="${partitioned_3c1d} ${site1_remote}"

	# Hard gate: active must drop below 3. Threshold hardcoded (not
	# EXPECTED_DEVICES) because lib.sh defaults REPLICA_COUNT to 2.
	wait_msvol_active_devices_below "${vol_name}" 3 150 \
		|| die "${TEST_NAME}: array did not degrade after partitioning 1 of 3 members (active=$(get_msvol_field "${vol_name}" '{.status.activeDevices}')/3)"
	active=$(get_msvol_field "${vol_name}" '{.status.activeDevices}')
	log "Active devices after partition: ${active}/3"

	# Restore network and wait for rebuild back to 3.
	restore_network "${node}" "${site1_remote}"
	partitioned_3c1d=$(echo " ${partitioned_3c1d} " | sed "s/ ${site1_remote} / /g" | tr -s ' ')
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
	log "  SKIP: could not find a remote partition node for degradation test"
fi

# ---------- test 2-of-3 members disconnected ----------
# After full rebuild from previous test, partition 2 of the 3 members.
wait_msvol_phase "${vol_name}" "Synced" 300 || true

two_dc_pod=$(get_workload_pod "${wl_name}")
write_checksum_data "${two_dc_pod}" "two-cut-before" 1
before=$(capture_state "${wl_name}")
uuids_before=$(get_msvol_field "${vol_name}" '{.status.partitions[*].partitionUUID}')

# Partition the two remote nodes (skip the workload node).
dc_count=0
site2_remotes=""
partition_nodes=$(get_msvol_partition_nodes "${vol_name}")
for remote_node in ${partition_nodes}; do
	[ "${remote_node}" = "${node}" ] && continue
	[ "${dc_count}" -ge 2 ] && break
	log "Partitioning ${node} -X-> ${remote_node}"
	simulate_network_partition "${node}" "${remote_node}"
	site2_remotes="${site2_remotes} ${remote_node}"
	partitioned_3c1d="${partitioned_3c1d} ${remote_node}"
	dc_count=$((dc_count + 1))
done

if [ "${dc_count}" -ge 2 ]; then
	# Hard gate: with 2 of 3 members partitioned, active must drop below 2
	# (only the local member left). Without this gate the read check below
	# trivially passes on a still-healthy 3-member array.
	wait_msvol_active_devices_below "${vol_name}" 2 150 \
		|| die "${TEST_NAME}: array did not degrade to 1 of 3 members after 2 partitions (active=$(get_msvol_field "${vol_name}" '{.status.activeDevices}')/3)"
	active=$(get_msvol_field "${vol_name}" '{.status.activeDevices}')
	log "Active devices after 2 partitions: ${active}/3"

	# With 1 of 3 members, RAID1 must still take writes: the writer fsyncs
	# every line, and write_checksum_data syncs its file.
	degraded_count=$(get_write_count "${wl_name}")
	if wait_writes_resume "${wl_name}" "${degraded_count}" \
		&& write_checksum_data "${two_dc_pod}" "two-cut-during" 1; then
		pass "${TEST_NAME}: writes work with 2 of 3 members partitioned"
	else
		fail "${TEST_NAME}: writes failed with only 1 member active"
	fi

	# It must serve reads too.
	for blob in two-cut-before two-cut-during; do
		if verify_checksum_data "${two_dc_pod}" "${blob}"; then
			pass "${TEST_NAME}: ${blob} reads back with 2 of 3 members partitioned"
		else
			fail "${TEST_NAME}: ${blob} does not read back with only 1 member active"
		fi
	done

	# Restore networks and wait for rebuild back to 3 members.
	for r in ${site2_remotes}; do
		restore_network "${node}" "${r}"
		partitioned_3c1d=$(echo " ${partitioned_3c1d} " | sed "s/ ${r} / /g" | tr -s ' ')
	done
	elapsed=0
	while [ "${elapsed}" -lt 300 ]; do
		active=$(get_msvol_field "${vol_name}" '{.status.activeDevices}')
		[ "${active}" = "3" ] && break
		sleep 10
		elapsed=$((elapsed + 10))
	done

	# No volume name, so failedDevices is not checked: the state of the members
	# is judged below.
	after=$(capture_state "${wl_name}")
	assert_no_interruption "${TEST_NAME}-two-members-lost" "${before}" "${after}" || true
	for blob in two-cut-before two-cut-during; do
		verify_checksum_data "${two_dc_pod}" "${blob}" \
			|| fail "${TEST_NAME}: ${blob} damaged after 2 of 3 members were partitioned"
	done

	# All three members must be back and equal. A new partition that still syncs
	# in place of one with a torn bitmap header is fine too. A member from before
	# the cut that syncs is not: it says nothing about the torn one.
	syncing=$(get_msvol_field "${vol_name}" '{.status.partitions[?(@.state=="Syncing")].partitionUUID}')
	if [ "${active}" = "3" ]; then
		assert_mirrors_match "${TEST_NAME}" "${vol_name}" "${node}" || true
	elif [ "${active}" = "2" ] && [ -n "${syncing}" ] \
		&& [[ " ${uuids_before} " != *" ${syncing} "* ]] \
		&& torn_bitmap_refusal_logged "${vol_name}"; then
		pass "${TEST_NAME}: a new partition syncs in place of one with a torn bitmap header"
	else
		log "  partitions: $(get_msvol_field "${vol_name}" '{range .status.partitions[*]}{.nodeID}={.state} {end}')"
		torn_bitmap_refusal_logged "${vol_name}" \
			&& log "  the driver refused to re-add a partition with a torn bitmap header"
		fail "${TEST_NAME}: ${active:-?} of 3 members are active ${elapsed}s after the network came back"
	fi
else
	fail "${TEST_NAME}: partitioned ${dc_count} remote members, need 2"
fi

# ---------- cleanup ----------
cleanup_three
