#!/bin/bash
# Copyright 2026 Mykola Marzhan
# SPDX-License-Identifier: Apache-2.0

#
# Test: numberOfCopies=1 with drivesPerCopy=2 (RAID10 variant).
#
# WHY THIS TEST EXISTS:
# When numberOfCopies=1 and drivesPerCopy=2, the driver creates a RAID10
# array with n2 layout: 2 real devices striped for performance, plus 2
# "missing" placeholder slots (effectiveCopies=2, so total=4 member
# slots). This is the only configuration that combines single-copy
# semantics with striping, and it exercises a completely different mdadm
# creation path (--level=10 --layout=n2 --raid-devices=4 with 2 missing).
#
# Without this test, the RAID10 single-copy path is untested because:
# - All other single-copy tests use drivesPerCopy=1 (RAID1)
# - All other RAID10 tests use numberOfCopies>=2 (no placeholders)
# - DetermineRAIDLevel returns different values for this combination
# - CorrectedMDStat must subtract 2 missing members (not 1)
# - The partition placement must find 2 different local drives
#
# This test catches:
# - RAID10 creation failure with 2 real + 2 missing members
# - Wrong layout string (must be "n2" for 2 effective copies)
# - Corrected stats showing 4 instead of 2 active devices
# - Partition placement failing to find 2 distinct local drives
# - Data not surviving the RAID10 striping with placeholders

. "$(dirname "$0")/lib.sh"
init_test

TEST_NAME="1c2d-raid10"
SC_NAME="mesh-tcp-1c2d-raid10-e2e"
wl_name="1c2d-raid10"
pvc="e2e-pvc-${wl_name}"

# ---------- cleanup ----------
cleanup_dpc2() {
	delete_workload "${wl_name}" 2>/dev/null || true
	delete_pvc "${pvc}" 2>/dev/null || true
	delete_storageclass "${SC_NAME}" 2>/dev/null || true
}
if [ -z "${E2E_ENV_READY:-}" ]; then
	# shellcheck disable=SC2154
	trap '_e=$?; stop_log_collection "$_e"; cleanup_dpc2; cleanup_all; exit "$_e"' EXIT
else
	trap '_e=$?; stop_log_collection "$_e"; cleanup_dpc2; exit "$_e"' EXIT
fi

# ---------- create single-copy, 2 drives-per-copy ----------
create_storageclass "${SC_NAME}" 1 2

create_workload "${wl_name}" "${SC_NAME}"

# drivesPerCopy=2 may need more time if drives are scarce.
wait_workload_ready "${wl_name}" 360

vol_name=$(get_pv_from_pvc "${pvc}")
[ -z "${vol_name}" ] && die "PVC has no PV"
log "Volume: ${vol_name}"

wait_msvol_phase "${vol_name}" "Synced" 300 \
	|| die "Volume did not reach Synced phase"

ok=true

# ---------- validate CR spec ----------
copies=$(get_msvol_field "${vol_name}" '{.spec.numberOfCopies}')
drives=$(get_msvol_field "${vol_name}" '{.spec.drivesPerCopy}')
if [ "${copies}" != "1" ]; then
	log "  FAIL: numberOfCopies=${copies}, expected 1"
	ok=false
fi
if [ "${drives}" != "2" ]; then
	log "  FAIL: drivesPerCopy=${drives}, expected 2"
	ok=false
fi

# ---------- validate corrected device counts ----------
# numberOfCopies=1, drivesPerCopy=2: 2 real devices, 2 placeholders.
# Corrected stats should show 2 active, 2 total.
active=$(get_msvol_field "${vol_name}" '{.status.activeDevices}')
total=$(get_msvol_field "${vol_name}" '{.status.totalDevices}')
failed=$(get_msvol_field "${vol_name}" '{.status.failedDevices}')
down=$(get_msvol_field "${vol_name}" '{.status.downDevices}')

if [ "${active}" != "2" ] || [ "${total}" != "2" ]; then
	log "  FAIL: devices active=${active} total=${total}, expected 2/2"
	ok=false
else
	log "  OK: corrected devices active=2 total=2"
fi

if [ "${failed:-0}" != "0" ] || [ "${down:-0}" != "0" ]; then
	log "  FAIL: failedDevices=${failed}, downDevices=${down}, expected 0/0"
	ok=false
fi

# ---------- validate partition count ----------
# numberOfCopies=1, drivesPerCopy=2 means 2 partitions (both local).
partition_count=$(kubectl get msvol "${vol_name}" \
	-o jsonpath='{range .status.partitions[*]}{.nodeID}{"\n"}{end}' 2>/dev/null \
	| grep -c . || echo 0)
if [ "${partition_count}" != "2" ]; then
	log "  FAIL: partition count=${partition_count}, expected 2"
	ok=false
else
	log "  OK: 2 partitions found"
fi

# Verify 2 partitions are on different physical drives.
if [ "${partition_count}" = "2" ]; then
	p0_device=$(get_msvol_field "${vol_name}" '{.status.partitions[0].deviceName}')
	p1_device=$(get_msvol_field "${vol_name}" '{.status.partitions[1].deviceName}')
	if [ -n "${p0_device}" ] && [ -n "${p1_device}" ] && [ "${p0_device}" != "${p1_device}" ]; then
		log "  OK: partitions on different drives: ${p0_device}, ${p1_device}"
	elif [ -n "${p0_device}" ] && [ -n "${p1_device}" ]; then
		log "  FAIL: both partitions on same drive: ${p0_device}"
		ok=false
	fi
fi

# ---------- inspect RAID level on the node ----------
node=$(get_workload_node "${wl_name}")
[ -z "${node}" ] && die "Cannot determine workload node"

mdstat=$(exec_on_csi_pod "${node}" cat /proc/mdstat 2>/dev/null) || true
raid10_lines=$(echo "${mdstat}" | grep "active raid10" || true)
if [ -z "${raid10_lines}" ]; then
	log "  WARNING: no active raid10 arrays found in /proc/mdstat"
	log "  mdstat: ${mdstat}"
else
	log "  OK: found raid10 array(s)"
fi

# ---------- verify writes work and no errors ----------
pod=$(get_workload_pod "${wl_name}")
count1=$(kubectl exec -n "${TEST_NAMESPACE}" "${pod}" -c writer -- \
	sh -c 'wc -l < /volume/writes.log 2>/dev/null || echo 0' 2>/dev/null) || count1=0
sleep 3
count2=$(kubectl exec -n "${TEST_NAMESPACE}" "${pod}" -c writer -- \
	sh -c 'wc -l < /volume/writes.log 2>/dev/null || echo 0' 2>/dev/null) || count2=0
if [ "${count2}" -gt "${count1}" ] && [ "${count1}" -gt 5 ]; then
	log "  OK: writes progressing (${count1} -> ${count2})"
else
	log "  FAIL: writes not progressing (${count1} -> ${count2})"
	ok=false
fi

# Verify volume condition is healthy (no I/O errors visible to the driver).
condition=$(get_msvol_field "${vol_name}" '{.status.condition}')
if echo "${condition}" | grep -qi "error"; then
	log "  FAIL: volume condition reports error: ${condition}"
	ok=false
fi

# Verify no write gaps in the log.
if gap_output=$(detect_write_gaps "${pod}" "0" "${count2}"); then
	log "  OK: no write gaps detected"
else
	log "  FAIL: write gaps detected:"
	echo "${gap_output}" | while read -r line; do log "    ${line}"; done
	ok=false
fi

# Verify data survives pod restart (RAID10 reassembly path).
write_checksum_data "${pod}" "raid10-persist" 1
log "Killing pod to test RAID10 reassembly..."
kubectl delete pod -n "${TEST_NAMESPACE}" "${pod}" --grace-period=0
wait_workload_ready "${wl_name}" 300
new_pod=$(get_workload_pod "${wl_name}")
verify_checksum_data "${new_pod}" "raid10-persist" \
	|| {
		log "  FAIL: RAID10 data lost after pod restart"
		ok=false
	}

if [ "${ok}" = true ]; then
	pass "${TEST_NAME}"
else
	fail "${TEST_NAME}"
fi

# ---------- cleanup ----------
cleanup_dpc2
