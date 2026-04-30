#!/bin/bash
# Copyright 2026 Mykola Marzhan
# SPDX-License-Identifier: Apache-2.0

#
# Test: heavy I/O with disruption and checksum verification.
#
# WHY THIS TEST EXISTS:
# Current tests write tiny amounts of data (a marker file, a line per second).
# Silent corruption affecting 1 in 10,000 blocks is invisible with small writes
# but catastrophic at scale. This test writes 100MB of checksum-verified data
# across multiple phases: baseline, degraded RAID, post-rebuild, and post-restage.
# This catches:
# - Bit flips during RAID rebuild (wrong member selected as source)
# - Partial writes during failover (torn pages)
# - Stale data from wrong superblock after reassembly
# - Non-deterministic read corruption (data reads differently each time)

. "$(dirname "$0")/lib.sh"
init_test

TEST_NAME="2c1d-data-integrity-stress"
wl=$(ensure_workload "integrity")

# Phase 4 pins the deployment to the original node so the restage lands on the
# same node. Without the pin, a restage onto a different node legitimately
# relocates partitions (NodeStageVolume creates a local replica and the
# replacement state machine evicts the slowest remote — see
# internal/csidriver/csi_node.go and internal/volume/replacement.go), which
# would make assert_msvol_partitions_unchanged fail. Remove the pin on exit so
# subsequent shared-workload tests start unpinned; the resulting rolling
# update is absorbed by the post-test auto-heal window in on_test_exit.
cleanup_data_integrity_stress() {
	[ -z "${wl:-}" ] && return 0
	kubectl patch deploy -n "${TEST_NAMESPACE}" "e2e-workload-${wl}" --type=json \
		-p='[{"op":"remove","path":"/spec/template/spec/nodeSelector"}]' \
		>/dev/null 2>&1 || true
}
_TEST_CLEANUP_FN=cleanup_data_integrity_stress

node=$(get_workload_node "${wl}")
[ -z "${node}" ] && die "Cannot determine workload node"

pvc="e2e-pvc-${wl}"
vol_name=$(get_pv_from_pvc "${pvc}")
[ -z "${vol_name}" ] && die "Cannot determine PV name"
wait_msvol_phase "${vol_name}" "Synced" 300 \
	|| die "Volume did not reach Synced phase"

pre_snap=$(snapshot_msvol_partitions "${vol_name}")
ok=true

# ==========================================================================
#  Phase 1: Write baseline data (50MB)
# ==========================================================================

log "Writing 5 x 10MB checksum files (baseline)"
pod=$(get_workload_pod "${wl}")
i=1
while [ "${i}" -le 5 ]; do
	write_checksum_data "${pod}" "baseline-${i}" 10
	i=$((i + 1))
done

# Verify all immediately.
i=1
while [ "${i}" -le 5 ]; do
	if ! verify_checksum_data "${pod}" "baseline-${i}"; then
		log "  FAIL: baseline-${i} failed immediate verification"
		ok=false
	fi
	i=$((i + 1))
done
pass "${TEST_NAME}: baseline 50MB written and verified"

# ==========================================================================
#  Phase 2: Write during degraded RAID (50MB more)
# ==========================================================================

nqn=$(find_remote_member_nqn "${node}" "${vol_name}") || true
if [ -n "${nqn}" ]; then
	log "Disconnecting remote member for degraded I/O"
	disconnect_nvmeof_subsystem "${node}" "${nqn}"

	# Wait for degraded state.
	elapsed=0
	while [ "${elapsed}" -lt 60 ]; do
		active=$(get_msvol_field "${vol_name}" '{.status.activeDevices}')
		[ "${active:-0}" -lt "${EXPECTED_DEVICES}" ] && break
		sleep 5
		elapsed=$((elapsed + 5))
	done

	log "Writing 5 x 10MB checksum files during degraded state"
	pod=$(get_workload_pod "${wl}")
	i=1
	while [ "${i}" -le 5 ]; do
		write_checksum_data "${pod}" "degraded-${i}" 10
		i=$((i + 1))
	done

	# Wait for reconnect and rebuild.
	wait_msvol_active_devices "${vol_name}" 300 \
		|| die "RAID did not rebuild"
else
	log "SKIP: no remote member to disconnect, writing without degradation"
	pod=$(get_workload_pod "${wl}")
	i=1
	while [ "${i}" -le 5 ]; do
		write_checksum_data "${pod}" "degraded-${i}" 10
		i=$((i + 1))
	done
fi

# ==========================================================================
#  Phase 3: Verify all 10 files after rebuild
# ==========================================================================

log "Verifying all 10 checksum files after rebuild"
pod=$(get_workload_pod "${wl}")
i=1
while [ "${i}" -le 5 ]; do
	if ! verify_checksum_data "${pod}" "baseline-${i}"; then
		log "  FAIL: baseline-${i} corrupted after rebuild"
		ok=false
	fi
	if ! verify_checksum_data "${pod}" "degraded-${i}"; then
		log "  FAIL: degraded-${i} corrupted after rebuild"
		ok=false
	fi
	i=$((i + 1))
done

if [ "${ok}" = true ]; then
	pass "${TEST_NAME}: all 100MB intact after rebuild"
else
	fail "${TEST_NAME}: corruption detected after rebuild"
fi

assert_msvol_partitions_unchanged "${TEST_NAME}-rebuild" "${vol_name}" "${pre_snap}"

# ==========================================================================
#  Phase 4: Verify after pod restart (restage path)
# ==========================================================================

log "Triggering same-node restage by pinning deployment to ${node}"
kubectl patch deploy -n "${TEST_NAMESPACE}" "e2e-workload-${wl}" --type=merge \
	-p "{\"spec\":{\"template\":{\"spec\":{\"nodeSelector\":{\"kubernetes.io/hostname\":\"${node}\"}}}}}" \
	>/dev/null || die "failed to pin deployment to ${node}"
kubectl rollout status -n "${TEST_NAMESPACE}" "deploy/e2e-workload-${wl}" --timeout=300s \
	|| die "rolling restage did not complete"

# kubectl rollout status reports success once Deployment.status.replicas
# drops, which happens as soon as the old pod's deletionTimestamp is set
# (FilterActivePods in the RS controller excludes terminating pods). The old
# pod can still sit in etcd as phase=Running through its
# terminationGracePeriodSeconds. Poll until get_workload_pod returns the
# replacement, not the terminating predecessor.
log "Waiting for ${pod} to terminate"
new_pod=""
elapsed=0
while [ "${elapsed}" -lt 60 ]; do
	candidate=$(get_workload_pod "${wl}")
	if [ -n "${candidate}" ] && [ "${candidate}" != "${pod}" ]; then
		new_pod="${candidate}"
		break
	fi
	sleep 1
	elapsed=$((elapsed + 1))
done
[ -z "${new_pod}" ] && die "restage did not replace ${pod} within 60s"
new_node=$(kubectl get pod -n "${TEST_NAMESPACE}" "${new_pod}" -o jsonpath='{.spec.nodeName}' 2>/dev/null)
[ "${new_node}" = "${node}" ] || die "new pod on ${new_node:-?}, expected ${node}"
log "Restage complete: pod=${new_pod} on ${new_node}"
log "Verifying all 10 files after restage"

i=1
while [ "${i}" -le 5 ]; do
	if ! verify_checksum_data "${new_pod}" "baseline-${i}"; then
		log "  FAIL: baseline-${i} corrupted after restage"
		ok=false
	fi
	if ! verify_checksum_data "${new_pod}" "degraded-${i}"; then
		log "  FAIL: degraded-${i} corrupted after restage"
		ok=false
	fi
	i=$((i + 1))
done

assert_msvol_partitions_unchanged "${TEST_NAME}-restage" "${vol_name}" "${pre_snap}"

# ==========================================================================
#  Phase 5: Double-read consistency check
# ==========================================================================

log "Double-read consistency check (non-deterministic corruption detection)"
i=1
while [ "${i}" -le 5 ]; do
	for prefix in baseline degraded; do
		hash1=$(kubectl exec -n "${TEST_NAMESPACE}" "${new_pod}" -c writer -- \
			sh -c "sha256sum /volume/integrity/${prefix}-${i}.bin 2>/dev/null | awk '{print \$1}'" 2>/dev/null) || hash1=""
		hash2=$(kubectl exec -n "${TEST_NAMESPACE}" "${new_pod}" -c writer -- \
			sh -c "sha256sum /volume/integrity/${prefix}-${i}.bin 2>/dev/null | awk '{print \$1}'" 2>/dev/null) || hash2=""
		if [ -n "${hash1}" ] && [ "${hash1}" != "${hash2}" ]; then
			log "  FAIL: ${prefix}-${i} read differently twice: ${hash1} vs ${hash2}"
			ok=false
		fi
	done
	i=$((i + 1))
done

if [ "${ok}" = true ]; then
	pass "${TEST_NAME}"
else
	fail "${TEST_NAME}"
fi
