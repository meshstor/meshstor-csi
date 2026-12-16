#!/bin/bash
# Copyright 2026 Mykola Marzhan
# SPDX-License-Identifier: Apache-2.0

#
# Test: a 2-replica volume must heal after its remote replica joins late.
#
# WHY THIS TEST EXISTS:
# When the remote replica cannot connect within NodeStage's 30s wait
# (partitionConnectionTimeout), NodeStage proceeds with the local partition
# alone and builds a DEGRADED array (one member + one "missing" slot). The
# remote replica connects moments later and the reconciler adds it with
# `mdadm --add`. In the field that late member lands as a non-rebuilding idle
# hot-spare (sysfs slot=none, kernel "spare" flag) on the still-degraded
# array, and the driver never reclaims it:
#
#   - NodeGetVolumeStats advances Phase to Synced only when every member is
#     in_sync, and to Syncing only while a sync is actually running. An idle
#     spare on a degraded array is neither, so Phase stays at the "Requested"
#     value RequestVolumePartitions set at create time.
#   - The reconciler treats the array as complete: HasAllMembers counts the
#     idle spare as present (local in_sync + spare == replicaCount), so the
#     IntegrateEmptyPartitions / IntegrateNonEmptyPartitions paths skip it.
#   - ProcessPartitionReplacement only consumes an idle spare to replace a
#     faulty / want_replacement member; a degraded array with a *missing*
#     slot has none, so the spare is never driven into the slot.
#
# Net effect: activeDevices sticks at 1/2 and the volume never reaches Synced.
# Originally seen in test-volume-multiple (2-copy scenario), where the third
# concurrently-created volume's remote lagged past the 30s wait.
#
# HOW THIS REPRODUCES IT (no mdadm/sysfs manipulation):
# An iptables block of the primary->remote NVMe-oF data plane is installed
# *before* the workload is staged, so NodeStage's remote wait deterministically
# times out and the driver builds the degraded array on its own. The block is
# then removed, the remote connects, and the driver's own reconciler adds it.
# The test only injects a network fault; everything else is the driver's normal
# code path. It asserts the observable outcome — the volume returns to
# EXPECTED_DEVICES active / Synced — and fails if the late member is stranded.
#
# ROOT CAUSE (confirmed live) AND THE FIX THIS TEST NOW GUARDS:
# The strand was cross-node logical_block_size (LBS) heterogeneity. The array's
# LBS is fixed to the *local* member at `mdadm --create`; if the late remote
# member has a larger LBS (e.g. 4096 > 512), the newer md that ms_mod is built
# from rejects it in mddev_stack_new_rdev() and leaves it
# bound-but-never-activated -> slot=none, no recovery. Host RHEL-6.12 in-tree md
# lacks that guard, so SUBSYSTEM=md rebuilds cleanly; loop devices (all 512)
# never trip it.
#
# The driver now declares a uniform per-volume sectorSize (StorageClass
# `sectorSize`, default 4096) and admits only devices whose SectorSize matches,
# so every member shares one LBS and a late member can never exceed the array
# -> the strand is structurally unassemblable, and this test reaches
# EXPECTED_DEVICES on ms. The volume's members all use the StorageClass
# sectorSize (set via SECTOR_SIZE); it must match devices present on at least
# EXPECTED_DEVICES nodes, else provisioning fails loudly (by design). A pre-add
# LBS guard rejects any residual mismatch with a clear error rather than
# stranding silently. SUBSYSTEM=md still passes (no guard).
#

. "$(dirname "$0")/lib.sh"
init_test

TEST_NAME="2c1d-idle-spare-recovery"
wl_name="idle-spare"
pvc="e2e-pvc-${wl_name}"

# ---------- per-test state (for cleanup) ----------
primary=""
blocked_remotes=""

# ---------- cleanup ----------
# Always remove any NVMe-oF block we installed (idempotent) so a failing run
# never strands the data plane, then delete the workload + PVC.
cleanup_idle_spare() {
	if [ -n "${primary}" ]; then
		for r in ${blocked_remotes}; do
			restore_network "${primary}" "${r}" 2>/dev/null || true
		done
	fi
	delete_workload "${wl_name}" 2>/dev/null || true
	delete_pvc "${pvc}" 2>/dev/null || true
}
_TEST_CLEANUP_FN=cleanup_idle_spare

# ==========================================================================
#  Local helpers
# ==========================================================================

# md_member_lines NODE MD — print "<member> slot=<slot> state=<state>" per member.
md_member_lines() {
	local node="$1" md="$2" sub
	sub=$(md_sysfs_subdir "${md}")
	exec_on_csi_pod "${node}" sh -c "
		for d in /sys/block/${md}/${sub}/dev-*; do
			[ -e \"\${d}\" ] || continue
			printf '%s slot=%s state=%s\n' \
				\"\$(basename \"\${d}\" | sed 's/^dev-//')\" \
				\"\$(cat \"\${d}/slot\" 2>/dev/null)\" \
				\"\$(cat \"\${d}/state\" 2>/dev/null)\"
		done" 2>/dev/null
}

# ==========================================================================
#  Setup: choose a worker primary and its remote peers
# ==========================================================================

[ "${EXPECTED_DEVICES}" -ge 2 ] || die "Test requires REPLICA_COUNT*STRIPE_WIDTH >= 2 (got ${EXPECTED_DEVICES})"

# Primary = a schedulable worker (avoid the control-plane, which is usually
# tainted NoSchedule). Remotes = every other node, so whichever node the
# replica is placed on is covered by the block.
#
# The block stops the primary from reaching any remote's NVMe-oF target, so it
# also cuts every other volume staged on the primary. In the suite that would
# include the shared workload's volume, which would run degraded through this
# test and rejoin late with it. The primary is therefore a worker that does
# not run the shared workload; only when every worker runs it does the test
# fall back to the first worker.
workers=$(kubectl get nodes -l '!node-role.kubernetes.io/control-plane' \
	-o jsonpath='{range .items[*]}{.metadata.name}{"\n"}{end}' 2>/dev/null)
[ -z "${workers}" ] && workers=$(kubectl get nodes -o jsonpath='{range .items[*]}{.metadata.name}{"\n"}{end}' 2>/dev/null)
shared_node=""
[ -n "${E2E_WORKLOAD:-}" ] && shared_node=$(get_workload_node "${E2E_WORKLOAD}")
primary=$(echo "${workers}" | grep -vxF -- "${shared_node}" | head -1)
if [ -z "${primary}" ]; then
	primary=$(echo "${workers}" | head -1)
	[ -n "${primary}" ] && log "WARNING: every worker runs the shared workload; the block on ${primary} also cuts the shared volume"
fi
[ -z "${primary}" ] && die "Could not determine a primary node"

remotes=$(kubectl get nodes -o jsonpath='{range .items[*]}{.metadata.name}{"\n"}{end}' 2>/dev/null \
	| grep -v "^${primary}$")
[ -z "${remotes}" ] && die "Need at least 2 nodes to place a remote replica"
log "Primary node: ${primary}; remote peers: $(echo "${remotes}" | paste -sd' ' -)"

# ==========================================================================
#  Inject (external only): block primary->remote NVMe-oF before staging
# ==========================================================================

log "Blocking primary->remote NVMe-oF data plane so NodeStage's remote wait times out"
for r in ${remotes}; do
	simulate_network_partition "${primary}" "${r}"
	blocked_remotes="${blocked_remotes} ${r}"
done

create_workload "${wl_name}" "${STORAGE_CLASS}" "${PVC_SIZE}" "${primary}"
wait_workload_ready "${wl_name}" 240 \
	|| die "Workload never became ready (NodeStage should still succeed degraded)"

vol_name=$(get_pv_from_pvc "${pvc}")
[ -z "${vol_name}" ] && die "Cannot determine PV name from PVC ${pvc}"
log "Volume: ${vol_name}"

pod=$(get_workload_pod "${wl_name}")
[ -n "${pod}" ] && write_checksum_data "${pod}" "idle-spare" 1

# Self-check: while still blocked, the array must be degraded (NodeStage built
# it from the local partition alone). This proves the scenario was actually
# exercised, so a later "healed" result is meaningful rather than the volume
# having simply never degraded. The array is found by the volume's md UUID: the
# primary can also run other volumes' arrays, the shared workload's among them.
md=$(find_volume_md_on_node "${primary}" "${vol_name}") || md=""
[ -z "${md}" ] && die "No MD device for ${vol_name} found on ${primary} after staging"
log "MD device on ${primary}: ${md}"
log "Array while remote still blocked (expect a single in_sync member, slot missing):"
md_member_lines "${primary}" "${md}" | sed 's/^/    /'
insync_blocked=$(md_member_lines "${primary}" "${md}" | grep -c 'in_sync' || true)
[ "${insync_blocked:-0}" -lt "${EXPECTED_DEVICES}" ] \
	|| die "Array already has ${EXPECTED_DEVICES} in_sync members while blocked; the timeout path was not exercised"
log "Confirmed: NodeStage built a degraded array (${insync_blocked} in_sync member(s) of ${EXPECTED_DEVICES})"

# ==========================================================================
#  Restore the network: the remote connects and the driver adds it late
# ==========================================================================

log "Restoring NVMe-oF data plane; the remote replica can now connect and be added"
for r in ${remotes}; do
	restore_network "${primary}" "${r}"
done
blocked_remotes=""

# ==========================================================================
#  Assert: the driver heals the volume to all members active
# ==========================================================================

log "Waiting for the late remote to be rebuilt into the array..."
heal_timeout=240
elapsed=0
healed=false
saw_idle_spare=false
while [ "${elapsed}" -lt "${heal_timeout}" ]; do
	trigger_ngv "${vol_name}" "${primary}"
	active=$(get_msvol_field "${vol_name}" '{.status.activeDevices}')
	if md_member_lines "${primary}" "${md}" | grep -q 'slot=none'; then
		saw_idle_spare=true
	fi
	if [ "${active:-0}" = "${EXPECTED_DEVICES}" ]; then
		healed=true
		break
	fi
	sleep 15
	elapsed=$((elapsed + 15))
done

log "Final array members:"
md_member_lines "${primary}" "${md}" | sed 's/^/    /'
log "Final volume: phase=$(get_msvol_field "${vol_name}" '{.status.phase}') active=$(get_msvol_field "${vol_name}" '{.status.activeDevices}')/${EXPECTED_DEVICES} states=[$(msvol_partition_states "${vol_name}")]"

if [ "${healed}" = "true" ]; then
	wait_msvol_phase "${vol_name}" "Synced" 60 || true
	pass "${TEST_NAME}: late remote rebuilt; volume reached ${EXPECTED_DEVICES}/${EXPECTED_DEVICES} active"
else
	hint=""
	[ "${saw_idle_spare}" = "true" ] && hint=" (member stranded at slot=none — idle spare never reclaimed)"
	fail "${TEST_NAME}: volume stuck at ${active:-?}/${EXPECTED_DEVICES} active after ${heal_timeout}s${hint}"
fi

# Data on the surviving member must be intact through the degraded window.
pod=$(get_workload_pod "${wl_name}")
if [ -n "${pod}" ] && verify_checksum_data "${pod}" "idle-spare"; then
	pass "${TEST_NAME}: data intact through degraded/late-rejoin window"
else
	fail "${TEST_NAME}: data corrupted after late-rejoin"
fi

# ---------- cleanup ----------
cleanup_idle_spare
