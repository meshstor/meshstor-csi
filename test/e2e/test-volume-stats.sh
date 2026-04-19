#!/bin/bash
# Copyright 2026 Mykola Marzhan
# SPDX-License-Identifier: Apache-2.0

#
# Test: volume stats (df) report sane values and track usage changes.
#
# WHY THIS TEST EXISTS:
# Kubernetes monitoring and alerting depend on accurate volume usage
# reporting. kubectl top, PVC capacity alerts, and autoscaling policies all
# rely on the filesystem stats exposed through the CSI NodeGetVolumeStats
# RPC (reflected in df output). If stats are wrong:
# - Total size may be wildly different from requested PVC size
# - Used space may show 0 even when data exists (broken XFS statfs)
# - Available space may not change when files are written or deleted
# - Monitoring dashboards show garbage data, alerts never fire
#
# MeshStor uses XFS on top of MD RAID on top of NVMe-oF partitions - a
# deep stack where any layer could corrupt stat reporting. This test
# verifies the full stack produces sane numbers by checking df output
# inside the workload pod and validating that writes increase usage.

. "$(dirname "$0")/lib.sh"
init_test

TEST_NAME="volume-stats"
wl=$(ensure_workload "vol-stats")

pod=$(get_workload_pod "${wl}")
[ -z "${pod}" ] && die "No running pod found"

# Wait for volume to be synced (filesystem is ready).
pvc="e2e-pvc-${wl}"
vol_name=$(get_pv_from_pvc "${pvc}")
[ -z "${vol_name}" ] && die "Cannot determine PV name"
wait_msvol_phase "${vol_name}" "Synced" 300 \
	|| die "Volume did not reach Synced phase"

# ---------- check baseline stats ----------
log "Checking filesystem stats inside workload pod"

# Get df output for /volume mount.
df_output=$(kubectl exec -n "${TEST_NAMESPACE}" "${pod}" -c writer -- \
	df -k /volume 2>/dev/null) || die "df failed inside pod"
log "df output:\n${df_output}"

# Parse df: filesystem, 1K-blocks, used, available, use%, mounted-on
# The second line has the actual data.
total_kb=$(echo "${df_output}" | awk 'NR==2{print $2}')
used_kb=$(echo "${df_output}" | awk 'NR==2{print $3}')
avail_kb=$(echo "${df_output}" | awk 'NR==2{print $4}')

[ -z "${total_kb}" ] && die "Could not parse df output"

ok=true

# Total should be roughly PVC_SIZE minus XFS overhead.
# Allow 30% overhead for XFS metadata.
pvc_bytes=$(parse_human_size "${PVC_SIZE}")
pvc_kb=$((pvc_bytes / 1024))
min_total=$((pvc_kb * 70 / 100))
if [ "${total_kb}" -gt "${min_total}" ] && [ "${total_kb}" -le "${pvc_kb}" ]; then
	log "  OK: total=${total_kb}KB (expected ~${pvc_kb}KB minus XFS overhead)"
else
	log "  FAIL: total=${total_kb}KB, expected between ${min_total}KB and ${pvc_kb}KB"
	ok=false
fi

# Used should be > 0 (writes.log exists).
if [ "${used_kb}" -gt 0 ]; then
	log "  OK: used=${used_kb}KB (>0, data exists)"
else
	log "  FAIL: used=${used_kb}KB, expected >0"
	ok=false
fi

# Available should be > 0.
if [ "${avail_kb}" -gt 0 ]; then
	log "  OK: available=${avail_kb}KB (>0)"
else
	log "  FAIL: available=${avail_kb}KB, expected >0"
	ok=false
fi

# ---------- write a large file and verify usage increases ----------
log "Writing 10MB file to verify usage increases"
kubectl exec -n "${TEST_NAMESPACE}" "${pod}" -c writer -- \
	dd if=/dev/zero of=/volume/bigfile bs=1M count=10 2>/dev/null || true

sleep 2

used_after=$(kubectl exec -n "${TEST_NAMESPACE}" "${pod}" -c writer -- \
	df -k /volume 2>/dev/null | awk 'NR==2{print $3}') || used_after=0

if [ "${used_after}" -gt "${used_kb}" ]; then
	log "  OK: usage increased ${used_kb}KB -> ${used_after}KB after write"
	pass "${TEST_NAME}: stats track usage changes"
else
	log "  FAIL: usage did not increase - ${used_kb}KB -> ${used_after}KB"
	fail "${TEST_NAME}: stats not tracking writes"
	ok=false
fi

# ---------- delete file and verify usage decreases ----------
kubectl exec -n "${TEST_NAMESPACE}" "${pod}" -c writer -- \
	rm -f /volume/bigfile 2>/dev/null || true

sleep 2

used_final=$(kubectl exec -n "${TEST_NAMESPACE}" "${pod}" -c writer -- \
	df -k /volume 2>/dev/null | awk 'NR==2{print $3}') || used_final=0

if [ "${used_final}" -lt "${used_after}" ]; then
	log "  OK: usage decreased ${used_after}KB -> ${used_final}KB after delete"
	pass "${TEST_NAME}: stats reflect file deletion"
else
	log "  FAIL: usage did not decrease after deletion (${used_after}KB -> ${used_final}KB)"
	fail "${TEST_NAME}: stats not reflecting file deletion"
	ok=false
fi

# ---------- check inode stats ----------
log "Checking inode stats"
inode_output=$(kubectl exec -n "${TEST_NAMESPACE}" "${pod}" -c writer -- \
	df -i /volume 2>/dev/null) || die "df -i failed inside pod"

inode_total=$(echo "${inode_output}" | awk 'NR==2{print $2}')
inode_used=$(echo "${inode_output}" | awk 'NR==2{print $3}')

if [ -n "${inode_total}" ] && [ "${inode_total}" -gt 0 ]; then
	log "  OK: total inodes=${inode_total}"
else
	log "  FAIL: total inodes=${inode_total}, expected >0"
	ok=false
fi
if [ -n "${inode_used}" ] && [ "${inode_used}" -gt 0 ]; then
	log "  OK: used inodes=${inode_used}"
else
	log "  FAIL: used inodes=${inode_used}, expected >0"
	ok=false
fi

if [ "${ok}" = true ]; then
	pass "${TEST_NAME}"
else
	fail "${TEST_NAME}"
fi
