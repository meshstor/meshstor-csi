#!/bin/bash
# Copyright 2026 Mykola Marzhan
# SPDX-License-Identifier: Apache-2.0

#
# Test: an idle volume loses the node of a remote partition.
#
# WHY THIS TEST EXISTS:
# md has no notification for a member whose block device was deleted: it
# marks a member faulty only when a read or a write to it fails. A remote
# partition's block device is deleted a few seconds after its node is lost,
# so on a volume nobody writes to md keeps the lost member in_sync and
# refuses to remove it. The owner must tell md itself
# (`mdadm --fail detached`) and then remove the member, and it must do so
# without writing anything into the volume's filesystem, which belongs to
# the pod.
#
# The other loss tests run a pod that writes all the time, so md learns of
# the loss from the pod's own failed writes and they never reach this path.
#
# This catches:
# - A lost member that stays listed in the md array of an idle volume
# - The owner trying the removal before md was told (md refuses it)
# - The driver writing a file of its own into the volume
# - An idle volume that does not heal, or loses data, when the node returns

. "$(dirname "$0")/lib.sh"
init_test

TEST_NAME="2c1d-nvmeof-remote-loss-idle-volume"
SC_NAME="mesh-tcp-2c1d-idle-loss-e2e"
pod_name="2c1d-idle-loss"
pvc="e2e-pvc-${pod_name}"
FAIL_DETACHED_LINE='ran mdadm --fail detached before removing a missing MD device member'
REMOVE_REFUSED_LINE='failed to remove faulty MD device member'

require_sector_capacity 1 2

node=""
remote_node=""
cleanup_idle_loss() {
	# Never skipped once the nodes are known: the restore is safe without rules,
	# and a restore that failed below must not leave the cut on the node.
	if [ -n "${node}" ] && [ -n "${remote_node}" ]; then
		restore_network "${node}" "${remote_node}" 2>/dev/null || true
	fi
	kubectl -n "${TEST_NAMESPACE}" delete pod "${pod_name}" --ignore-not-found --wait=true 2>/dev/null || true
	delete_pvc "${pvc}" 2>/dev/null || true
	delete_storageclass "${SC_NAME}" 2>/dev/null || true
}
_TEST_CLEANUP_FN=cleanup_idle_loss

snapshot_resources "before-${TEST_NAME}"

create_storageclass "${SC_NAME}" 2 1
create_pvc "${pvc}" 1Gi "${SC_NAME}"
wait_pvc_bound "${pvc}"
vol_name=$(get_pv_from_pvc "${pvc}")
[ -z "${vol_name}" ] && die "${TEST_NAME}: cannot determine PV name from PVC"
log "Volume: ${vol_name}"

# The pod only sleeps: after the checksum file below, nothing writes to the
# volume. Container name and mount path are the ones the checksum helpers use.
cat <<EOF | kubectl apply -n "${TEST_NAMESPACE}" -f -
apiVersion: v1
kind: Pod
metadata:
  name: ${pod_name}
  labels:
    meshstor-e2e: workload
spec:
  restartPolicy: Never
  containers:
  - name: writer
    image: busybox:1
    command: ["sh", "-c", "sleep 3600"]
    volumeMounts:
    - name: data
      mountPath: /volume
  volumes:
  - name: data
    persistentVolumeClaim:
      claimName: ${pvc}
EOF

elapsed=0
phase=""
while [ "${elapsed}" -lt 180 ]; do
	phase=$(kubectl -n "${TEST_NAMESPACE}" get pod "${pod_name}" -o jsonpath='{.status.phase}' 2>/dev/null || true)
	[ "${phase}" = "Running" ] && break
	sleep 3
	elapsed=$((elapsed + 3))
done
[ "${phase}" = "Running" ] || die "${TEST_NAME}: pod did not reach Running (phase=${phase})"

node=$(kubectl -n "${TEST_NAMESPACE}" get pod "${pod_name}" -o jsonpath='{.spec.nodeName}')
pod_uid=$(kubectl -n "${TEST_NAMESPACE}" get pod "${pod_name}" -o jsonpath='{.metadata.uid}')
[ -z "${node}" ] && die "${TEST_NAME}: cannot determine the pod's node"
log "Pod on node ${node}"

# This volume has two members whatever REPLICA_COUNT the suite runs with.
EXPECTED_DEVICES=2 wait_msvol_heal "${vol_name}" 300 \
	|| die "${TEST_NAME}: volume did not reach 2 in-sync members"

md_name=$(find_volume_md_on_node "${node}" "${vol_name}")
[ -z "${md_name}" ] && die "${TEST_NAME}: no md array for ${vol_name} on ${node}"
md_sub=$(md_sysfs_subdir "${md_name}")
log "md array on ${node}: ${md_name}"

# Any node of a partition other than the pod's own is remote to the md array.
for partition_node in $(get_msvol_field "${vol_name}" '{.status.partitions[*].nodeID}'); do
	if [ "${partition_node}" != "${node}" ]; then
		remote_node="${partition_node}"
		break
	fi
done
[ -z "${remote_node}" ] && die "${TEST_NAME}: the volume has no partition outside ${node}"

pre_snap=$(snapshot_msvol_partitions "${vol_name}")

# md_writes echoes the number of writes the md array has completed.
md_writes() {
	exec_on_csi_pod "${node}" cat "/sys/block/${md_name}/stat" 2>/dev/null | awk '{print $5}'
}

writes_before=$(md_writes)
write_checksum_data "${pod_name}" "idle-loss" 1
writes_after=$(md_writes)

# The filesystem goes on writing its log for up to a minute after the last
# change. Wait until the md array has seen no write for 45s, so that the loss
# below meets a volume md has no reason to write to.
if [ -n "${writes_after}" ] && [ "${writes_after}" != "${writes_before}" ]; then
	log "Waiting for the volume to go idle (no write for 45s)..."
	elapsed=0
	quiet=0
	last="${writes_after}"
	while [ "${quiet}" -lt 45 ]; do
		[ "${elapsed}" -lt 300 ] || die "${TEST_NAME}: ${md_name} still sees writes after 300s; the volume never went idle"
		sleep 5
		elapsed=$((elapsed + 5))
		now=$(md_writes)
		if [ "${now}" = "${last}" ]; then
			quiet=$((quiet + 5))
		else
			quiet=0
			last="${now}"
		fi
	done
	log "Volume idle after ${elapsed}s (${last} writes in all)"
	writes_idle="${last}"
else
	log "${md_name} does not count its writes; waiting 90s for the filesystem to go idle"
	sleep 90
fi

csi_pod=$(kubectl get pods -n "${CSI_NAMESPACE}" -l "${CSI_NODE_SELECTOR}" \
	--field-selector="spec.nodeName=${node}" \
	-o jsonpath='{.items[0].metadata.name}' 2>/dev/null)
[ -z "${csi_pod}" ] && die "${TEST_NAME}: no CSI node pod on ${node}"

# count_owner_log_lines MESSAGE echoes how many lines of the owner's log carry
# MESSAGE for the md array.
count_owner_log_lines() {
	kubectl logs -n "${CSI_NAMESPACE}" "${csi_pod}" -c csi-plugin 2>/dev/null \
		| grep -F "$1" \
		| grep -cF "\"${md_name}\"" || true
}
told_before=$(count_owner_log_lines "${FAIL_DETACHED_LINE}")
refused_before=$(count_owner_log_lines "${REMOVE_REFUSED_LINE}")

# md_members echoes "<members listed> <members listed without a block device>".
md_members() {
	exec_on_csi_pod "${node}" sh -c "listed=0; gone=0
		for member in /sys/block/${md_name}/${md_sub}/dev-*; do
			[ -e \"\$member\" ] || continue
			listed=\$((listed + 1))
			[ -e \"\$member/block\" ] || gone=\$((gone + 1))
		done
		echo \"\$listed \$gone\"" 2>/dev/null || true
}
[ "$(md_members)" = "2 0" ] || die "${TEST_NAME}: ${md_name} lists '$(md_members)' (members, without a device) before the loss; expected '2 0'"

# ---------- lose the remote node ----------
log "Cutting ${node} -X-> ${remote_node}"
simulate_network_partition "${node}" "${remote_node}"

# The remote block device is deleted within seconds and the next reconcile
# pass (every 10s) must remove the member; 60s leaves room for several passes.
elapsed=0
members=""
while [ "${elapsed}" -lt 60 ]; do
	members=$(md_members)
	[ "${members}" = "1 0" ] && break
	sleep 2
	elapsed=$((elapsed + 2))
done
case "${members}" in
"1 0")
	pass "${TEST_NAME}: the lost member left ${md_name} within ${elapsed}s"
	;;
"2 0")
	die "${TEST_NAME}: the remote block device was still there 60s after the cut; the loss did not happen"
	;;
*)
	fail "${TEST_NAME}: ${md_name} lists '${members}' (members, without a device) 60s after the cut; expected '1 0'"
	;;
esac

# md refuses the removal of a member it holds in_sync, and the owner logs each
# refusal. With md told first there is none; a call that changed nothing, or
# a removal tried before it, shows here.
told=$(($(count_owner_log_lines "${FAIL_DETACHED_LINE}") - told_before))
refused=$(($(count_owner_log_lines "${REMOVE_REFUSED_LINE}") - refused_before))
if [ "${told}" -gt 0 ] && [ "${refused}" -eq 0 ]; then
	pass "${TEST_NAME}: the owner told md about the lost member and md let it go at the first try"
else
	fail "${TEST_NAME}: the owner's log for ${md_name} since the cut: ${told} '${FAIL_DETACHED_LINE}' line(s) and ${refused} '${REMOVE_REFUSED_LINE}' line(s); expected at least 1 and 0"
fi
log "Writes ${md_name} has completed, before the cut and now: ${writes_idle:-unknown} and $(md_writes)"

# ---------- the node returns ----------
restore_network "${node}" "${remote_node}"

EXPECTED_DEVICES=2 wait_msvol_heal "${vol_name}" 300 \
	|| die "${TEST_NAME}: volume did not heal within 300s of the node's return"

pod_uid_after=$(kubectl -n "${TEST_NAMESPACE}" get pod "${pod_name}" -o jsonpath='{.metadata.uid}' 2>/dev/null || true)
phase=$(kubectl -n "${TEST_NAMESPACE}" get pod "${pod_name}" -o jsonpath='{.status.phase}' 2>/dev/null || true)
if [ "${pod_uid_after}" = "${pod_uid}" ] && [ "${phase}" = "Running" ]; then
	pass "${TEST_NAME}: the pod kept running through the loss"
else
	fail "${TEST_NAME}: the pod did not survive (uid ${pod_uid} -> ${pod_uid_after}, phase=${phase})"
fi

verify_checksum_data "${pod_name}" "idle-loss" \
	|| fail "${TEST_NAME}: checksum data corrupted after the loss and the heal"

assert_msvol_partitions_unchanged "${TEST_NAME}" "${vol_name}" "${pre_snap}"

# One exec with a token for each answer: a failed exec is not read as "absent".
root_listing=$(kubectl -n "${TEST_NAMESPACE}" exec "${pod_name}" -c writer -- sh -c 'ls -A /volume && echo LISTED' 2>/dev/null || true)
case "${root_listing}" in
*LISTED*)
	unexpected=$(printf '%s\n' "${root_listing}" | grep -vx 'integrity' | grep -vx 'LISTED' | tr '\n' ' ' || true)
	if [ -z "${unexpected}" ]; then
		pass "${TEST_NAME}: the driver wrote nothing into the volume"
	else
		fail "${TEST_NAME}: the volume's root holds what the pod did not write: ${unexpected}"
	fi
	;;
*)
	fail "${TEST_NAME}: could not list the volume's root"
	;;
esac

cleanup_idle_loss

wait_pv_deleted "${vol_name}" 120 \
	|| die "${TEST_NAME}: PV ${vol_name} not deleted within 120s"

snapshot_resources "after-${TEST_NAME}"
if assert_no_resource_leaks "before-${TEST_NAME}" "after-${TEST_NAME}"; then
	pass "${TEST_NAME}: no resource leaks"
else
	fail "${TEST_NAME}: resource leaks detected"
fi
