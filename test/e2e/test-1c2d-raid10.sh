#!/bin/bash
# Copyright 2026 Mykola Marzhan
# SPDX-License-Identifier: Apache-2.0

#
# Test: replicaCount=1 with stripeWidth=2 (RAID10 variant).
#
# WHY THIS TEST EXISTS:
# When replicaCount=1 and stripeWidth=2, the driver creates a RAID10
# array with n2 layout: 2 real devices striped for performance, plus 2
# "missing" placeholder slots (effectiveReplicaCount=2, so total=4 member
# slots). This is the only configuration that combines single-copy
# semantics with striping, and it exercises a completely different mdadm
# creation path (--level=10 --layout=n2 --raid-devices=4 with 2 missing).
#
# Without this test, the RAID10 single-copy path is untested because:
# - All other single-copy tests use stripeWidth=1 (RAID1)
# - All other RAID10 tests use replicaCount>=2 (no placeholders)
# - DetermineRAIDLevel returns different values for this combination
# - CorrectedMDStat must subtract 2 missing members (not 1)
# - The partition placement must find 2 different local drives
#
# This test catches:
# - RAID10 creation failure with 2 real + 2 missing members
# - Wrong layout string (must be "n2" for 2 effective replicas)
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
_TEST_CLEANUP_FN=cleanup_dpc2

# ---------- create single-copy, 2 drives-per-copy ----------
# replicaCount=1, stripeWidth=2 needs one node with two sector-matched drives.
# Skip when the cluster's drive mix can't satisfy that at the active sector size.
require_sector_capacity 2 1
create_storageclass "${SC_NAME}" 1 2

create_workload "${wl_name}" "${SC_NAME}"

# stripeWidth=2 may need more time if drives are scarce.
wait_workload_ready "${wl_name}" 360

vol_name=$(get_pv_from_pvc "${pvc}")
[ -z "${vol_name}" ] && die "PVC has no PV"
log "Volume: ${vol_name}"

wait_msvol_phase "${vol_name}" "Synced" 300 \
	|| die "Volume did not reach Synced phase"

ok=true

# ---------- validate CR spec ----------
replica_count=$(get_msvol_field "${vol_name}" '{.spec.replicaCount}')
drives=$(get_msvol_field "${vol_name}" '{.spec.stripeWidth}')
if [ "${replica_count}" != "1" ]; then
	log "  FAIL: replicaCount=${replica_count}, expected 1"
	ok=false
fi
if [ "${drives}" != "2" ]; then
	log "  FAIL: stripeWidth=${drives}, expected 2"
	ok=false
fi

# ---------- validate corrected device counts ----------
# replicaCount=1, stripeWidth=2: 2 real devices, 2 placeholders.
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
# replicaCount=1, stripeWidth=2 means 2 partitions (both local).
partition_count=$(kubectl get msvol "${vol_name}" \
	-o jsonpath='{range .status.partitions[*]}{.nodeID}{"\n"}{end}' 2>/dev/null \
	| grep -c . || echo 0)
if [ "${partition_count}" != "2" ]; then
	log "  FAIL: partition count=${partition_count}, expected 2"
	ok=false
else
	log "  OK: 2 partitions found"
fi

# ---------- inspect on-disk geometry ----------
node=$(get_workload_node "${wl_name}")
[ -z "${node}" ] && die "Cannot determine workload node"

# Find the MD array backing THIS volume by matching the derived MD UUID
# against each array's sysfs uuid. Picking by name (list_md_devices | head -1)
# is unsafe because stale arrays from prior runs accumulate under /sys/block/.
expected_md_uuid=$(derive_md_uuid "${vol_name}")
md_name=$(exec_on_csi_pod "${node}" \
	sh -c "for md in /sys/block/m[ds][0-9]*; do
			   name=\$(basename \"\$md\")
			   case \"\$name\" in ms*) sub=ms ;; *) sub=md ;; esac
			   uuid=\$(cat \"\$md/\$sub/uuid\" 2>/dev/null || true)
			   if [ \"\$uuid\" = \"${expected_md_uuid}\" ]; then
				   echo \"\$name\"
				   exit 0
			   fi
		   done" 2>/dev/null) || md_name=""
if [ -z "${md_name}" ]; then
	log "  FAIL: no MD array with uuid=${expected_md_uuid} on ${node}"
	ok=false
else
	log "  OK: found MD array ${md_name} (uuid=${expected_md_uuid})"
fi

# Sysfs (not /proc/mdstat): namespace-agnostic across md/ms subsystems
# and not dependent on the line-format kernel may change.
if [ -n "${md_name}" ]; then
	md_sub=$(md_sysfs_subdir "${md_name}")
	md_level=$(exec_on_csi_pod "${node}" \
		cat "/sys/block/${md_name}/${md_sub}/level" 2>/dev/null) || md_level=""
	md_raid_disks=$(exec_on_csi_pod "${node}" \
		cat "/sys/block/${md_name}/${md_sub}/raid_disks" 2>/dev/null) || md_raid_disks=""
	md_layout=$(exec_on_csi_pod "${node}" \
		cat "/sys/block/${md_name}/${md_sub}/layout" 2>/dev/null) || md_layout=""

	if [ "${md_level}" = "raid10" ]; then
		log "  OK: MD level=raid10 (${md_name})"
	else
		log "  FAIL: expected level=raid10, got '${md_level}'"
		ok=false
	fi

	if [ "${md_raid_disks}" = "4" ]; then
		log "  OK: raid_disks=4 (2 real + 2 missing placeholders)"
	else
		log "  FAIL: expected raid_disks=4, got '${md_raid_disks}'"
		ok=false
	fi

	# Lower 8 bits of layout = near_copies (kernel raid10.c). n2 → 2.
	if [ -n "${md_layout}" ] && [ "$((md_layout & 255))" = "2" ]; then
		log "  OK: RAID10 near_copies=2 (layout=${md_layout})"
	else
		log "  FAIL: expected near_copies=2 (n2), got layout='${md_layout}'"
		ok=false
	fi
fi

# Distinct-drive placement on the same node — the only test in the suite
# that exercises this property. Resolve each MD member's parent disk via
# /sys/block/<md>/slaves/<member>/.. (matches test-1c1d-volume-lifecycle).
if [ "${partition_count}" = "2" ] && [ -n "${md_name}" ]; then
	parent_disks=$(exec_on_csi_pod "${node}" \
		sh -c "for slave in /sys/block/${md_name}/slaves/*; do
				   [ -e \"\$slave\" ] || continue
				   basename \"\$(readlink -f \"\$slave/..\")\"
			   done" 2>/dev/null | sort -u)
	distinct_count=$(printf '%s\n' "${parent_disks}" | grep -c . || true)
	if [ "${distinct_count}" -ge 2 ]; then
		log "  OK: partitions on distinct drives ($(echo ${parent_disks} | tr '\n' ' '))"
	else
		log "  FAIL: partitions NOT on distinct drives (parents: ${parent_disks})"
		ok=false
	fi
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
wait_workload_replaced "${wl_name}" "${pod}" 300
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
