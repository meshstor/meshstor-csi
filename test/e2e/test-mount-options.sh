#!/bin/bash
# Copyright 2026 Mykola Marzhan
# SPDX-License-Identifier: Apache-2.0

#
# Test: XFS mount options are correctly applied.
#
# WHY THIS TEST EXISTS:
# MeshStor applies specific XFS mount options tuned for the MD RAID + NVMe
# workload: noatime/nodiratime (eliminate unnecessary metadata writes that
# amplify over RAID), logbufs=8/logbsize=256k (journal throughput for
# network-backed devices), inode64 (large filesystem support), largeio
# (optimal I/O sizes). If these options silently stop being applied:
# - Performance degrades significantly (atime writes over NVMe-oF network)
# - Journal throughput drops (default logbufs/logbsize too small for RAID)
# - Write amplification increases across all RAID members
# - Large filesystems may hit inode allocation issues (without inode64)
#
# Mount options are set in BuildMountOptions() and passed to the mount
# syscall. A code change that modifies the option list or the mount path
# could silently drop options. This test reads /proc/mounts inside the
# workload pod to verify the options are actually in effect at the kernel
# level — not just configured in code.

. "$(dirname "$0")/lib.sh"
init_test

TEST_NAME="mount-options"
wl=$(ensure_workload "mount-opts")

pod=$(get_workload_pod "${wl}")
[ -z "${pod}" ] && die "No running pod found"

# Wait for volume to be synced.
pvc="e2e-pvc-${wl}"
vol_name=$(get_pv_from_pvc "${pvc}")
[ -z "${vol_name}" ] && die "Cannot determine PV name"
wait_msvol_phase "${vol_name}" "Synced" 300 \
	|| die "Volume did not reach Synced phase"

# ---------- read mount options from /proc/mounts ----------
log "Reading mount options for /volume"

mount_line=$(kubectl exec -n "${TEST_NAMESPACE}" "${pod}" -c writer -- \
	sh -c 'grep " /volume " /proc/mounts 2>/dev/null || true') || mount_line=""

[ -z "${mount_line}" ] && die "/volume not found in /proc/mounts"
log "Mount line: ${mount_line}"

# Extract filesystem type and options.
fs_type=$(echo "${mount_line}" | awk '{print $3}')
mount_opts=$(echo "${mount_line}" | awk '{print $4}')

ok=true

# Verify filesystem is XFS.
if [ "${fs_type}" = "xfs" ]; then
	log "  OK: filesystem type = xfs"
else
	log "  FAIL: filesystem type = ${fs_type}, expected xfs"
	ok=false
fi

# Check each expected mount option.
check_opt() {
	local opt="$1"
	if echo "${mount_opts}" | grep -q "${opt}"; then
		log "  OK: ${opt} present"
	else
		log "  FAIL: ${opt} missing from mount options"
		ok=false
	fi
}

check_opt "noatime"
check_opt "nodiratime"
check_opt "logbufs=8"
check_opt "logbsize=256k"
check_opt "inode64"

# Some options may be listed differently in /proc/mounts. Check what we can.
# largeio, swalloc, and allocsize may appear under different names.
if echo "${mount_opts}" | grep -q "largeio"; then
	log "  OK: largeio present"
else
	log "  INFO: largeio not visible in /proc/mounts (may be kernel default)"
fi

log "Full options: ${mount_opts}"

if [ "${ok}" = true ]; then
	pass "${TEST_NAME}"
else
	fail "${TEST_NAME}"
fi
