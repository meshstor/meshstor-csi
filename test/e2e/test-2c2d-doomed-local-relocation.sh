#!/bin/bash
# Copyright 2026 Mykola Marzhan
# SPDX-License-Identifier: Apache-2.0
#
# Test: doomed LOCAL (workload-node) copy eviction at replicaCount=2,
#       stripeWidth=2 -- the only end-to-end coverage of the volume-side
#       mdadm --replace of a LOCAL member.
#
# WHY THIS TEST EXISTS:
# findWantReplacementCandidate is local-inclusive: a doomed copy on the
# workload node is relocated onto a fresh REMOTE node, and the operator is asked
# (via an error log only) to reschedule the pod. The reconciler half is unit-
# covered (TestRequestMissingPartitions_DoomedLocalCopyRelocated); what no layer
# covers is the volume-side --replace executing against a LOCAL member and the
# array converging all-remote. Headline assertion: the workload node ends holding
# ZERO local members.
#
# Design: copies on A (workload, owner) and B; C free. wipe_one_column removes
# column YY=2 from A so A becomes a partial {YY1} (doomed-local). The driver logs
# the "please evict the pod" error, provisions a fresh copy on C, and relocates
# A's survivor onto it -> two REMOTE copies (B and C), A holds no local member.
# Then we reschedule the pod off A to re-localize, and assert final convergence.

. "$(dirname "$0")/lib.sh"
init_test
require_sector_capacity 2 2

TEST_NAME="2c2d-doomed-local-relocation"
SC_NAME="mesh-tcp-2c2d-doomed-local-e2e"
wl_name="doomed-local"
pvc="e2e-pvc-${wl_name}"
MMT=60

cleanup_doomed_local() {
	if [ -n "${_fault_watcher_pid:-}" ]; then
		kill "${_fault_watcher_pid}" 2>/dev/null || true
	fi
	all_nodes=$(kubectl get nodes -o jsonpath='{.items[*].metadata.name}' 2>/dev/null)
	for n in ${all_nodes}; do kubectl uncordon "${n}" 2>/dev/null || true; done
	delete_workload "${wl_name}" 2>/dev/null || true
	delete_pvc "${pvc}" 2>/dev/null || true
	delete_storageclass "${SC_NAME}" 2>/dev/null || true
}
_TEST_CLEANUP_FN=cleanup_doomed_local

# wait_local_deficit_logged greps the owner node's csi-plugin log for the doomed-
# local advisory. Scoped to the owner pod (which only logs for volumes it owns),
# so the message alone is a unique signal -- we do not assume the log line embeds
# the volume name.
wait_local_deficit_logged() {
	local node="$1" timeout="${2:-180}"
	local pod elapsed=0
	pod=$(kubectl get pods -n "${CSI_NAMESPACE}" -l "${CSI_NODE_SELECTOR}" \
		--field-selector="spec.nodeName=${node}" \
		-o jsonpath='{.items[0].metadata.name}' 2>/dev/null)
	[ -z "${pod}" ] && return 1
	while [ "${elapsed}" -lt "${timeout}" ]; do
		if kubectl logs -n "${CSI_NAMESPACE}" "${pod}" -c csi-plugin 2>/dev/null \
			| grep -qF "local node lacks a full copy"; then
			return 0
		fi
		sleep 3
		elapsed=$((elapsed + 3))
	done
	return 1
}

# ---------- provision a 2c2d volume with a short missing timeout ----------
create_storageclass "${SC_NAME}" 2 2 "" "" "" "${MMT}"
create_workload "${wl_name}" "${SC_NAME}" "2Gi"
wait_workload_ready "${wl_name}"

vol_name=$(get_pv_from_pvc "${pvc}")
[ -z "${vol_name}" ] && die "Cannot determine PV name from PVC"
log "Volume: ${vol_name}"
wait_msvol_phase "${vol_name}" "Synced" 300 || die "Volume did not reach Synced"

node_a=$(get_workload_node "${wl_name}")
[ -z "${node_a}" ] && die "Cannot determine workload node"
node_b=""
for n in $(snapshot_msvol_partition_nodes "${vol_name}"); do
	[ "${n}" != "${node_a}" ] && node_b="${n}" && break
done
[ -z "${node_b}" ] && die "Cannot determine the remote copy node"
node_c=""
for n in $(kubectl get nodes -o jsonpath='{.items[*].metadata.name}'); do
	case " ${node_a} ${node_b} " in *" ${n} "*) ;; *)
		node_c="${n}"
		break
		;;
	esac
done
[ -z "${node_c}" ] && die "No free third node for the relocation target"
log "A(owner/workload)=${node_a}  B(remote copy)=${node_b}  C(free)=${node_c}"

# ---------- baselines ----------
pod=$(get_workload_pod "${wl_name}")
write_checksum_data "${pod}" "doomed-local" 1
before=$(capture_state "${wl_name}")
pre_snap=$(snapshot_msvol_partitions "${vol_name}")

# ---------- trigger: doom the LOCAL copy by removing its YY=2 column ----------
wipe_one_column "${node_a}" "${vol_name}" 2

# ---------- converge: relocated all-remote (B + C); A holds no local member ----------
# Like the remote case, the doomed-LOCAL path has a long lead time; wait on the
# RELOCATED topology (A dropped, C gained) rather than a plain "2 copies" wait,
# which would return instantly on the still-converged pre-trigger state.
wait_relocated "${vol_name}" 900 "${node_a}" "${node_c}" 2 \
	|| fail "${TEST_NAME}: volume did not relocate ${node_a}->${node_c} within 900s"
assert_node_aligned_copies "${TEST_NAME}" "${vol_name}" 2
assert_msvol_columns_match_uuid "${TEST_NAME}" "${vol_name}" "${node_c}"
# Headline: the workload node ends all-remote (no local member).
assert_msvol_partition_nodes_excludes "${TEST_NAME}-allremote" "${vol_name}" "${node_a}"
assert_msvol_partition_nodes_includes "${TEST_NAME}-allremote" "${vol_name}" "${node_b}"
assert_msvol_partition_nodes_includes "${TEST_NAME}-allremote" "${vol_name}" "${node_c}"

# ---------- confirm the durable doomed-local advisory + relocate-seat --replace ----------
# Both are logged by convergence; grep the owner pod with a short window. The grace
# was ${MMT}s.
if wait_local_deficit_logged "${node_a}" 120; then
	pass "${TEST_NAME}: doomed-local advisory logged on ${node_a}"
else
	fail "${TEST_NAME}: no 'local node lacks a full copy' log on ${node_a} after convergence"
fi
if wait_replacement_logged "${vol_name}" "${node_a}" 120; then
	pass "${TEST_NAME}: local survivor relocation (--replace) initiated on ${node_a}"
else
	fail "${TEST_NAME}: no 'partition replacement initiated' for ${vol_name} on ${node_a} after convergence"
fi

# ---------- no churn of B's healthy members ----------
post_snap=$(snapshot_msvol_partitions "${vol_name}")
assert_members_unchanged_except "${TEST_NAME}" "${pre_snap}" "${post_snap}" "${node_a} ${node_c}"

# ---------- data integrity + I/O continuity mid-flight ----------
mid_pod=$(get_workload_pod "${wl_name}")
verify_checksum_data "${mid_pod}" "doomed-local" \
	|| fail "${TEST_NAME}: checksum data corrupted across the local relocation"
mid=$(capture_state "${wl_name}")
assert_no_interruption "${TEST_NAME}-relocate" "${before}" "${mid}" "${vol_name}"

# ---------- reschedule off A to re-localize ----------
log "Rescheduling the pod off ${node_a} to re-establish a local copy"
_fault_log=$(mktemp)
watch_msvol_member_faults "${vol_name}" "${_fault_log}" &
_fault_watcher_pid=$!
cordon_node "${node_a}"
old_pod=$(get_workload_pod "${wl_name}")
kubectl delete pod -n "${TEST_NAMESPACE}" "${old_pod}" --grace-period=0
wait_pod_on_different_node "${wl_name}" "${node_a}" 300
wait_workload_ready "${wl_name}" 300
new_node=$(get_workload_node "${wl_name}")
log "Workload rescheduled to ${new_node}"
uncordon_node "${node_a}"

wait_node_aligned_copies "${vol_name}" 2 600 \
	|| fail "${TEST_NAME}-reschedule: did not re-converge to 2 node-aligned copies within 600s"
kill "${_fault_watcher_pid}" 2>/dev/null || true
wait "${_fault_watcher_pid}" 2>/dev/null || true
_fault_watcher_pid=""
if [ -s "${_fault_log}" ]; then
	fail "${TEST_NAME}-reschedule: members faulted across the owner handoff: $(sort -u "${_fault_log}" | paste -sd' ' -)"
else
	pass "${TEST_NAME}-reschedule: no member faulted across the owner handoff"
fi
rm -f "${_fault_log}"
assert_node_aligned_copies "${TEST_NAME}-reschedule" "${vol_name}" 2
assert_msvol_columns_match_uuid "${TEST_NAME}-reschedule" "${vol_name}" "${new_node}"
assert_msvol_partition_nodes_includes "${TEST_NAME}-reschedule" "${vol_name}" "${new_node}"

# ---------- final integrity + no orphans ----------
# No assert_no_resource_leaks here: this test reschedules the workload, which
# legitimately MOVES the MD array to the new node, and the per-node md_count check
# flags that as a +1 on the new node (a false positive). The other reschedule
# tests (node-drain, data-persistence-across-nodes) omit it for the same reason;
# assert_no_orphan_partitions is the relocation-safe leak guard.
final_pod=$(get_workload_pod "${wl_name}")
verify_checksum_data "${final_pod}" "doomed-local" \
	|| fail "${TEST_NAME}: checksum data corrupted after reschedule"
assert_no_orphan_partitions "${TEST_NAME}"

pass "${TEST_NAME}: doomed local copy relocated all-remote, re-localized on reschedule, redundancy preserved"

# ---------- cleanup ----------
delete_workload "${wl_name}"
delete_pvc "${pvc}"
delete_storageclass "${SC_NAME}"
