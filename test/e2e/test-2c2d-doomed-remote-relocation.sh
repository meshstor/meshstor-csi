#!/bin/bash
# Copyright 2026 Mykola Marzhan
# SPDX-License-Identifier: Apache-2.0
#
# Test: doomed REMOTE copy eviction + relocate-seat at replicaCount=2,
#       stripeWidth=2.
#
# WHY THIS TEST EXISTS:
# All replicaCount>=2 eviction coverage is 2c1d (stripeWidth=1), where a node is
# all-or-nothing and can never be a PARTIAL copy. Doomed-copy detection
# covers that case: a node covering fewer than stripeWidth columns past the
# Missing->Deleting grace is a deficit; its survivors are marked
# StateWantReplacement and relocated onto a fresh same-YY copy via the relocate-
# seat (a fresh spare seated into a full array + mdadm --replace). This drives
# that for a REMOTE doomed copy. It gates on a durable log line, not on
# catching B's survivor in StateWantReplacement: that mark is transient and
# races the --replace on fast transports.
#
# Design: copies on A (workload, owner) and B; C free. wipe_one_column removes
# column YY=2 from B so B becomes a partial {YY1}; with a 60s memberMissingTimeout
# it goes Missing->Deleting->doomed. The driver provisions a fresh full copy on C
# and relocates B's survivor onto it. We gate on the durable "partition
# replacement initiated" log, then assert convergence to two node-aligned copies
# (A + C), B drained, no churn of A's members, no orphans/leaks, uninterrupted IO.

. "$(dirname "$0")/lib.sh"
init_test
require_sector_capacity 2 2

TEST_NAME="2c2d-doomed-remote-relocation"
SC_NAME="mesh-tcp-2c2d-doomed-remote-e2e"
wl_name="doomed-remote"
pvc="e2e-pvc-${wl_name}"
MMT=60 # driver-enforced floor for memberMissingTimeout (internal/k8s/types.go)

cleanup_doomed_remote() {
	all_nodes=$(kubectl get nodes -o jsonpath='{.items[*].metadata.name}' 2>/dev/null)
	for n in ${all_nodes}; do kubectl uncordon "${n}" 2>/dev/null || true; done
	delete_workload "${wl_name}" 2>/dev/null || true
	delete_pvc "${pvc}" 2>/dev/null || true
	delete_storageclass "${SC_NAME}" 2>/dev/null || true
}
_TEST_CLEANUP_FN=cleanup_doomed_remote

# ---------- provision a 2c2d volume with a short missing timeout ----------
create_storageclass "${SC_NAME}" 2 2 "" "" "" "${MMT}"
create_workload "${wl_name}" "${SC_NAME}" "2Gi"
wait_workload_ready "${wl_name}"

vol_name=$(get_pv_from_pvc "${pvc}")
[ -z "${vol_name}" ] && die "Cannot determine PV name from PVC"
log "Volume: ${vol_name}"
wait_msvol_phase "${vol_name}" "Synced" 300 || die "Volume did not reach Synced"

# Identify A (workload/owner), B (the other copy node), C (free node).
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
log "A(owner)=${node_a}  B(remote copy)=${node_b}  C(free)=${node_c}"

# ---------- baselines: data, integrity, partitions, resources ----------
pod=$(get_workload_pod "${wl_name}")
write_checksum_data "${pod}" "doomed-remote" 1
before=$(capture_state "${wl_name}")
pre_snap=$(snapshot_msvol_partitions "${vol_name}")
snapshot_resources "${TEST_NAME}-before"

# ---------- trigger: doom B's copy by removing its YY=2 column ----------
wipe_one_column "${node_b}" "${vol_name}" 2

# ---------- converge: relocated copy (A + C), B drained ----------
# The doomed-copy path has a long lead time: the Missing->Deleting grace, then
# deficit detection, fresh-copy provisioning on C, NVMe-oF export/import, and only
# THEN the relocate-seat --replace (which fires near convergence, not early). Wait
# on the RELOCATED topology specifically (B dropped, C gained) -- a plain
# "2 node-aligned copies" wait would return instantly on the still-converged
# pre-trigger state before the disruption registers.
wait_relocated "${vol_name}" 900 "${node_b}" "${node_c}" 2 \
	|| fail "${TEST_NAME}: volume did not relocate ${node_b}->${node_c} within 900s"
assert_node_aligned_copies "${TEST_NAME}" "${vol_name}" 2
assert_msvol_columns_match_uuid "${TEST_NAME}" "${vol_name}" "${node_c}"
assert_msvol_partition_nodes_excludes "${TEST_NAME}" "${vol_name}" "${node_b}"
assert_msvol_partition_nodes_includes "${TEST_NAME}" "${vol_name}" "${node_c}"

# ---------- assert the relocate-seat --replace fired (durable log) ----------
# By convergence the slot/column-key-preserving --replace of B's YY1 survivor onto C has
# been logged; grep for the durable line (already present, so a short window
# suffices). MMT is referenced so shellcheck/readers see it is intentional.
log "Confirming relocate-seat --replace logged on owner ${node_a} (grace was ${MMT}s)"
if wait_replacement_logged "${vol_name}" "${node_a}" 120; then
	pass "${TEST_NAME}: relocate-seat replacement initiated on owner ${node_a}"
else
	fail "${TEST_NAME}: no 'partition replacement initiated' for ${vol_name} on ${node_a} after convergence"
fi

# ---------- no churn of A's healthy members ----------
post_snap=$(snapshot_msvol_partitions "${vol_name}")
assert_members_unchanged_except "${TEST_NAME}" "${pre_snap}" "${post_snap}" "${node_b} ${node_c}"

# ---------- data integrity + I/O continuity + no leaks/orphans ----------
new_pod=$(get_workload_pod "${wl_name}")
verify_checksum_data "${new_pod}" "doomed-remote" \
	|| fail "${TEST_NAME}: checksum data corrupted across the relocation"
after=$(capture_state "${wl_name}")
assert_no_interruption "${TEST_NAME}" "${before}" "${after}" "${vol_name}"
snapshot_resources "${TEST_NAME}-after"
assert_no_resource_leaks "${TEST_NAME}-before" "${TEST_NAME}-after"
assert_no_orphan_partitions "${TEST_NAME}"

pass "${TEST_NAME}: doomed remote copy relocated to a fresh node, redundancy preserved"

# ---------- cleanup ----------
delete_workload "${wl_name}"
delete_pvc "${pvc}"
delete_storageclass "${SC_NAME}"
