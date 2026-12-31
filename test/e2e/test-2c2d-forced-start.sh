#!/bin/bash
# Copyright 2026 Mykola Marzhan
# SPDX-License-Identifier: Apache-2.0

#
# Test: a striped volume whose md array mdadm refuses to start comes back by
#       itself, from the right partitions.
#
# WHY THIS TEST EXISTS:
# With two mirror columns one column can lose its last complete partition
# while the other column goes on. md then calls the md array broken but keeps
# updating the superblocks it still reaches, so the partition that dropped out
# ends two or more events behind, although it holds every write its column
# acknowledged. A plain start leaves it out and fails ("not enough devices"),
# and the volume would stay down until a human forces the start. The driver
# forces it by itself (assemblyPartitions in internal/volume/freshness.go).
# With one column (test-1c1d-last-copy-stall.sh) md starts such a partition
# without force, so no test with stripeWidth=1 reaches this code.
#
# Design: node A runs the pod and holds a partition of each column, node B the
# other two. A's partition of column 1 is wiped and copied again from B, with
# the copy held at md's slowest speed. Then A loses the path to B: column 1 has
# only the half-copied partition left, column 2 goes on with A's own one.
#
# The path returns only after the driver has stopped the md array on A: until
# then md would write its newest event counter to B's partitions as soon as it
# reaches them, and a plain start would do. The case counts only when B's
# partition of column 1 is two or more events behind then, which is what mdadm
# refuses. A cluster that cannot produce that is a SKIP with the numbers.
#
# This test catches:
# - A volume that stays down after such a loss
# - A half-copied partition started as if it were complete
# - Acknowledged writes missing after the forced start
# - Mirrors that differ silently once the volume is whole again

. "$(dirname "$0")/lib.sh"
init_test

TEST_NAME="2c2d-forced-start"
SC_NAME="mesh-tcp-2c2d-forced-start-e2e"
wl="2c2d-forced-start"
pvc="e2e-pvc-${wl}"
# After a forced start md does not take B's partition of column 2 back from the
# bitmap; the driver replaces it once this many seconds have passed. It must
# outlast the time A's wiped partition waits to be added again.
MEMBER_MISSING_SECS=180
# Longest the test waits for md to call the md array broken, and after that for
# the driver to stop it.
BROKEN_WAIT_SECS="${BROKEN_WAIT_SECS:-60}"
STOPPED_WAIT_SECS="${STOPPED_WAIT_SECS:-60}"
# What must be left of the copy, beyond these two waits, when the path is cut.
COPY_MARGIN_SECS="${COPY_MARGIN_SECS:-60}"

# The third node takes the partitions that replace node B's.
require_sector_capacity 2 3

node_a=""
node_b=""
acked_file=$(mktemp)
volume_file=$(mktemp)
cleanup_forced_start() {
	if [ -n "${node_a}" ] && [ -n "${node_b}" ]; then
		restore_network "${node_a}" "${node_b}" 2>/dev/null || true
	fi
	rm -f "${acked_file}" "${volume_file}"
	delete_workload "${wl}" 2>/dev/null || true
	delete_storageclass "${SC_NAME}" 2>/dev/null || true
}
_TEST_CLEANUP_FN=cleanup_forced_start

# partition_events NODE PARTITION_UUID prints the event counter in the md
# superblock of a partition of NODE.
partition_events() {
	exec_on_csi_pod "$1" mdadm --examine "/dev/disk/by-partuuid/$2" 2>/dev/null | awk '$1 == "Events" {print $3}' || true
}

# ---------- a striped volume with a whole copy on the pod's node ----------
# Pinned, so the pod that replaces the evicted one starts on the same node.
node_a=$(kubectl get msnd -o jsonpath='{range .items[*]}{.spec.sectorSize}{" "}{.spec.node}{"\n"}{end}' \
	| awk -v want="${SECTOR_SIZE:-${DRIVER_DEFAULT_SECTOR_SIZE}}" '$1 == want {drives[$2]++} END {for (node in drives) if (drives[node] >= 2) print node}' \
	| sort | head -n 1)
create_storageclass "${SC_NAME}" 2 2 "" "" "" "${MEMBER_MISSING_SECS}"
create_workload "${wl}" "${SC_NAME}" "4Gi" "${node_a}"
wait_workload_ready "${wl}" 300
vol_name=$(get_pv_from_pvc "${pvc}")
[ -z "${vol_name}" ] && die "${TEST_NAME}: cannot determine PV name from PVC"
log "Volume: ${vol_name}"
EXPECTED_DEVICES=4 wait_msvol_heal "${vol_name}" 300 \
	|| die "${TEST_NAME}: volume did not reach 4 active partitions"

part_a1=$(partition_uuid_for_column "${vol_name}" "${node_a}" 1) || part_a1=""
part_a2=$(partition_uuid_for_column "${vol_name}" "${node_a}" 2) || part_a2=""
if [ -z "${part_a1}" ] || [ -z "${part_a2}" ]; then
	skip "${TEST_NAME}: the pod's node ${node_a} got no whole copy: $(snapshot_msvol_partitions "${vol_name}" | tr '\n' ';')"
fi
for node in $(get_msvol_partition_nodes "${vol_name}"); do
	[ "${node}" != "${node_a}" ] && node_b="${node}"
done
part_b1=$(partition_uuid_for_column "${vol_name}" "${node_b}" 1) || part_b1=""
[ -z "${part_b1}" ] && die "${TEST_NAME}: no partition of column 1 outside ${node_a}"
log "A=${node_a}: ${part_a1} (column 1), ${part_a2} (column 2); B=${node_b}: ${part_b1} (column 1)"

md_name=$(find_volume_md_on_node "${node_a}" "${vol_name}") || md_name=""
[ -z "${md_name}" ] && die "${TEST_NAME}: no md array for ${vol_name} on ${node_a}"
md_sub=$(md_sysfs_subdir "${md_name}")
md_dir="/sys/block/${md_name}/${md_sub}"

pre_pod=$(get_workload_pod "${wl}")
write_checksum_data "${pre_pod}" "before-copy" 4

# ---------- A's partition of column 1 is copied again, slowly ----------
hold_rebuild_limit "${node_a}" || die "${TEST_NAME}: cannot hold the rebuild limit on ${node_a}"
elapsed=0
until exec_on_csi_pod "${node_a}" sh -c '[ "$(cut -d" " -f1 "$1/sync_speed_max")" = "$(cut -d" " -f1 "$1/sync_speed_min")" ]' _ "${md_dir}" 2>/dev/null; do
	[ "${elapsed}" -lt 60 ] || die "${TEST_NAME}: the rebuild limit did not reach ${md_name} within 60s"
	sleep 2
	elapsed=$((elapsed + 2))
done

member=$(resolve_md_member_device "${node_a}" "${md_name}" "${part_a1}") || member=""
[ -z "${member}" ] && die "${TEST_NAME}: ${part_a1} is no member of ${md_name}"
# One exec, so the driver has hardly any time to add the partition back unwiped.
exec_on_csi_pod "${node_a}" sh -c '
	mdadm "--subsys=$2" --manage "/dev/$1" --fail "/dev/$3" >/dev/null 2>&1
	tries=0
	while [ -e "/sys/block/$1/$2/dev-$3" ] && [ "${tries}" -lt 50 ]; do
		mdadm "--subsys=$2" --manage "/dev/$1" --remove "/dev/$3" >/dev/null 2>&1
		tries=$((tries + 1))
		sleep 0.1
	done
	wipefs -a "/dev/$3" >/dev/null' _ "${md_name}" "${md_sub}" "${member}" \
	|| die "${TEST_NAME}: could not take ${member} out of ${md_name} and wipe it"

log "Waiting for the driver to add ${part_a1} again and md to copy onto it..."
elapsed=0
progress=""
while [ -z "${progress}" ] || [ "${progress%% *}" = 0 ]; do
	[ "${elapsed}" -lt "${MEMBER_MISSING_SECS}" ] || die "${TEST_NAME}: no copy onto ${part_a1} after ${elapsed}s (states: $(msvol_partition_states "${vol_name}"))"
	sleep 5
	elapsed=$((elapsed + 5))
	force_ngv "${vol_name}"
	progress=$(md_progress "${node_a}" "${md_dir}")
done
write_checksum_data "${pre_pod}" "during-copy" 4

progress=$(md_progress "${node_a}" "${md_dir}")
speed=$(exec_on_csi_pod "${node_a}" cat "${md_dir}/sync_speed" 2>/dev/null) || speed=""
case "${speed}" in
'' | *[!0-9]*) speed=0 ;;
esac
if [ -z "${progress}" ] || [ "${speed}" -eq 0 ]; then
	skip "${TEST_NAME}: the copy onto ${part_a1} does not run any more (progress '${progress}', ${speed} KiB/s)"
fi
left=$(((${progress##* } - ${progress%% *}) / 2 / speed))
need=$((BROKEN_WAIT_SECS + STOPPED_WAIT_SECS + COPY_MARGIN_SECS))
log "Copy onto ${part_a1}: ${progress% *} of ${progress##* } sectors at ${speed} KiB/s, ${left}s left, the test needs ${need}s"
[ "${left}" -ge "${need}" ] || skip "${TEST_NAME}: the copy ends in ${left}s, the test needs ${need}s"

# ---------- A loses B, and with it the last complete partition of column 1 ----------
acked_lines "${pre_pod}" "${acked_file}" \
	|| die "${TEST_NAME}: no acknowledged write-log lines readable before the cut"
cut_epoch=$(date +%s)
simulate_network_partition "${node_a}" "${node_b}"
[ "$(watch_broken "${node_a}" "${md_name}" "${BROKEN_WAIT_SECS}")" = broken ] \
	|| die "${TEST_NAME}: ${md_name} does not read broken ${BROKEN_WAIT_SECS}s after column 1 lost its last complete partition"

elapsed=0
while [ -n "$(find_volume_md_on_node "${node_a}" "${vol_name}")" ]; do
	[ "${elapsed}" -lt "${STOPPED_WAIT_SECS}" ] \
		|| die "${TEST_NAME}: the driver did not stop the broken ${md_name} within ${STOPPED_WAIT_SECS}s"
	sleep 1
	elapsed=$((elapsed + 1))
done
log "The driver stopped ${md_name} after ${elapsed}s"
events_a2=$(partition_events "${node_a}" "${part_a2}")
events_b1=$(partition_events "${node_b}" "${part_b1}")
if [ -z "${events_a2}" ] || [ -z "${events_b1}" ]; then
	die "${TEST_NAME}: cannot read the event counters (column 1 '${events_b1}', column 2 '${events_a2}')"
fi
[ "${events_a2}" -ge $((events_b1 + 2)) ] \
	|| skip "${TEST_NAME}: column 1 stopped at events ${events_b1}, column 2 at ${events_a2}: less than two apart, which mdadm starts without --force"
log "Column 1 stopped at events ${events_b1}, column 2 at ${events_a2}: mdadm refuses a plain start"
restore_network "${node_a}" "${node_b}"

# ---------- the driver brings the volume back, no manual step ----------
wait_workload_replaced "${wl}" "${pre_pod}" 300
new_pod=$(get_workload_pod "${wl}")

csi_pod=$(kubectl get pods -n "${CSI_NAMESPACE}" -l "${CSI_NODE_SELECTOR}" \
	--field-selector="spec.nodeName=${node_a}" -o jsonpath='{.items[0].metadata.name}')
start_line=$(kubectl logs -n "${CSI_NAMESPACE}" "${csi_pod}" -c csi-plugin --since="$(($(date +%s) - cut_epoch + 10))s" \
	| grep -F '"assembled MD device"' | grep -F "${vol_name}" | head -n 1) || start_line=""
log "First start after the cut: ${start_line:-none logged}"
case "${start_line}" in
*forced=true*) pass "${TEST_NAME}: the driver forced the start that mdadm refuses" ;;
*) fail "${TEST_NAME}: the md array came back, but not by a forced start" ;;
esac
case "${start_line}" in
*"${part_a1}"*) fail "${TEST_NAME}: the half-copied ${part_a1} was started as if it were complete" ;;
*"${part_a2}"*"${part_b1}"* | *"${part_b1}"*"${part_a2}"*) pass "${TEST_NAME}: started from the complete partition of each column" ;;
*) fail "${TEST_NAME}: not started from ${part_b1} and ${part_a2}" ;;
esac

# Column 1 is read from B's partition here: the copy onto A's is still held.
verify_checksum_data "${new_pod}" "before-copy" || fail "${TEST_NAME}: data written before the copy is damaged"
verify_checksum_data "${new_pod}" "during-copy" || fail "${TEST_NAME}: data written during the copy is damaged"
volume_lines "${new_pod}" "${volume_file}"
missing=$(LC_ALL=C comm -23 "${acked_file}" "${volume_file}" | grep -c . || true)
acked=$(grep -c . "${acked_file}" || true)
if [ "${missing}" = 0 ]; then
	pass "${TEST_NAME}: all ${acked} acknowledged write-log lines are on the volume"
else
	fail "${TEST_NAME}: ${missing} of ${acked} acknowledged write-log lines are missing"
fi

# ---------- whole again, and every mirror equal ----------
restore_rebuild_limit || die "${TEST_NAME}: cannot restore the rebuild limit on ${node_a}"
EXPECTED_DEVICES=4 wait_msvol_heal "${vol_name}" $((MEMBER_MISSING_SECS + 600)) \
	|| die "${TEST_NAME}: volume did not return to 4 active partitions"
quarantined=$(get_msvol_field "${vol_name}" '{.status.quarantinedPartitions[*].partitionUUID}')
[ -z "${quarantined}" ] || fail "${TEST_NAME}: partitions set aside as split-brain: ${quarantined}"
assert_mirrors_match "${TEST_NAME}" "${vol_name}" "${node_a}" || true
new_pod=$(get_workload_pod "${wl}")
verify_checksum_data "${new_pod}" "before-copy" || fail "${TEST_NAME}: data written before the copy is damaged after the heal"
verify_checksum_data "${new_pod}" "during-copy" || fail "${TEST_NAME}: data written during the copy is damaged after the heal"

[ "${E2E_FAIL}" -eq 0 ] && pass "${TEST_NAME}"
