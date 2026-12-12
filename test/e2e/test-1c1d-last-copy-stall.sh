#!/bin/bash
# Copyright 2026 Mykola Marzhan
# SPDX-License-Identifier: Apache-2.0

#
# Test: a replicaCount=1 volume comes back by itself after a network stall
#       cut off the only complete copy during its relocation.
#
# WHY THIS TEST EXISTS:
# While a replicaCount=1 volume relocates, the array on the new node holds
# the original partition as a remote member and a new local partition that is
# still being rebuilt from it. The remote member is then the last complete
# copy. If the path to it stalls, md fails that member and the array breaks:
# the only partition left is half-rebuilt. The driver must not start the md
# array from that half-rebuilt partition and must bring the volume back once
# the path returns, with no manual step. A short stall keeps the NVMe-oF
# controller and a long one loses it, which are different recovery paths.
# test-1c1d-relocation.sh and test-2c1d-network-partition.sh never lose the
# last copy.
# A case whose stall does not break the md array did not reach the last copy
# and is a SKIP with the numbers.
# This test catches:
# - The array staying broken after the path returns (pod never runs again)
# - A half-rebuilt partition started as if it were complete
# - Acknowledged writes missing after the recovery
# - A partition left in a state other than Synced
# - A volume that reads with errors over its whole size

. "$(dirname "$0")/lib.sh"
init_test

TEST_NAME="1c1d-last-copy-stall"
SC_NAME="mesh-tcp-1c1d-last-copy-stall-e2e"
# Margin a rebuild must outlast on top of the stall itself.
WINDOW_MARGIN="${WINDOW_MARGIN:-180}"
# Longest the test waits for the controller to leave live or to be lost.
CTRL_WAIT_CAP="${CTRL_WAIT_CAP:-120}"
# Seconds of the short stall: past fast_io_fail_tmo (1 s) and under
# ctrl-loss-tmo (3 s) as the driver connects.
STALL_SHORT_SECS="${STALL_SHORT_SECS:-2}"
RECOVERY_TIMEOUT="${RECOVERY_TIMEOUT:-600}"
# Longest the md array is watched for a break, from the start of a stall.
BROKEN_WATCH_SECS="${BROKEN_WATCH_SECS:-60}"

require_sector_capacity 1 2

# ---------- cleanup on exit ----------
_stall_node=""
_stall_remote=""
_stall_workloads=""
_stall_watch_pid=""
_stall_files=""
cleanup_stall() {
	local n w f
	stop_broken_watch
	for f in ${_stall_files}; do
		rm -f "${f}"
	done
	if [ -n "${_stall_node}" ]; then
		restore_network "${_stall_node}" "${_stall_remote}" 2>/dev/null || true
	fi
	for n in $(get_cluster_nodes); do
		kubectl uncordon "${n}" >/dev/null 2>&1 || true
	done
	for w in ${_stall_workloads}; do
		delete_workload "${w}" 2>/dev/null || true
	done
	delete_storageclass "${SC_NAME}" 2>/dev/null || true
}
_TEST_CLEANUP_FN=cleanup_stall

ok=true
check() {
	local desc="$1" value="$2" condition="$3"
	if eval "${condition}"; then
		log "  OK: ${desc} = ${value}"
	else
		log "  FAIL: ${desc} = '${value}' (condition: ${condition})"
		ok=false
	fi
}

# remote_ctrls NODE IP prints "<ctrl>:<state>:<id>" for every NVMe-oF
# controller on NODE that connects to IP, one per line. <id> is the inode of
# the controller's sysfs directory: the kernel gives a new controller a new
# one, also when it reuses the name. rc 1 when NODE could not be read.
remote_ctrls() {
	exec_on_csi_pod "$1" sh -c 'for d in /sys/class/nvme/nvme*; do
		grep -q "traddr=$1," "$d/address" 2>/dev/null && echo "$(basename "$d"):$(cat "$d/state" 2>/dev/null):$(stat -L -c %i "$d" 2>/dev/null)"
	done; true' _ "$2" 2>/dev/null
}

# ctrls_lost NODE IP IDS: rc 0 when NODE was read and none of the controllers
# IDS (ids from remote_ctrls) is left. A controller to IP with another id does
# not count: the driver connects a new one as soon as the old one is gone,
# while the path is still down.
ctrls_lost() {
	local now
	now=$(remote_ctrls "$1" "$2") || return 1
	! printf '%s\n' "${now}" | awk -F: -v ids="$3" '
		BEGIN { n = split(ids, a, " "); for (i = 1; i <= n; i++) want[a[i]] = 1 }
		$3 in want { f = 1 }
		END { exit !f }'
}

# stall_in_pod NODE IP SECS drops the NVMe-oF port to IP for SECS seconds in a
# single exec in the csi-plugin container of NODE and removes the rules before
# it exits, also when it is terminated.
stall_in_pod() {
	local port="${NVMEOF_PORT:-4420}"
	exec_on_csi_pod "$1" sh -c '
		undo() {
			iptables -D OUTPUT -d "$1" -p tcp --dport "$3" -j DROP 2>/dev/null
			iptables -D INPUT -s "$1" -p tcp --sport "$3" -j DROP 2>/dev/null
			true
		}
		trap undo EXIT
		trap "exit 1" HUP INT TERM
		iptables -A OUTPUT -d "$1" -p tcp --dport "$3" -j DROP &&
			iptables -A INPUT -s "$1" -p tcp --sport "$3" -j DROP || exit 1
		sleep "$2"' _ "$2" "$3" "${port}"
}

# ctrl_attr NODE CTRL ATTR prints a controller sysfs attribute, empty when absent.
ctrl_attr() {
	exec_on_csi_pod "$1" cat "/sys/class/nvme/$2/$3" 2>/dev/null || true
}

# md_progress NODE MD_DIR prints "<done> <total>" sectors of the running
# rebuild, empty when none runs.
md_progress() {
	exec_on_csi_pod "$1" cat "$2/sync_completed" 2>/dev/null | awk '$1 ~ /^[0-9]+$/ && $3 ~ /^[0-9]+$/ {print $1, $3}' || true
}

# watch_broken NODE MD_NAME SECS prints "broken" as soon as /proc/{md,ms}stat
# on NODE shows MD_NAME broken, which md does from the first failed write on,
# and prints nothing when SECS seconds pass without it.
watch_broken() {
	exec_on_csi_pod "$1" sh -c 'end=$(($(date +%s) + $2))
		while [ "$(date +%s)" -lt "${end}" ]; do
			if cat /proc/mdstat /proc/msstat 2>/dev/null | awk -v d="$1" "\$1 == d && \$2 == \":\" && \$3 == \"broken\" {f = 1} END {exit !f}"; then
				echo broken
				exit 0
			fi
			sleep 0.2 2>/dev/null || sleep 1
		done' _ "$2" "$3" 2>/dev/null || true
}

# stop_broken_watch ends a running watch_broken; a no-op when none runs.
stop_broken_watch() {
	[ -z "${_stall_watch_pid}" ] && return 0
	kill "${_stall_watch_pid}" 2>/dev/null || true
	wait "${_stall_watch_pid}" 2>/dev/null || true
	_stall_watch_pid=""
}

# acked_lines POD OUT writes to OUT the distinct lines of the write log that
# the writer had acknowledged when POD read it. The writer appends a line only
# after the fsync of the one before returned, or after it gave up on that one
# and logged so: every value but the last one counts, and nothing counts once
# the writer gave up. rc 1 when nothing counts.
acked_lines() {
	local pod="$1" out="$2" raw last
	raw=$(timeout 25 kubectl exec -n "${TEST_NAMESPACE}" "${pod}" -c writer -- cat /volume/writes.log 2>/dev/null) || return 1
	# A give-up is logged before the next line is written; the pause lets the log catch up.
	sleep 2
	if {
		kubectl logs -n "${TEST_NAMESPACE}" "${pod}" -c writer 2>/dev/null
		kubectl logs -n "${TEST_NAMESPACE}" "${pod}" -c writer --previous 2>/dev/null
	} | grep -q 'write failed after'; then
		log "  ${pod}: the writer gave up on a write; none of its lines count as acknowledged"
		return 1
	fi
	last=$(printf '%s\n' "${raw}" | tail -n 1)
	printf '%s\n' "${raw}" | grep -v -x -F -e "${last}" | grep . | LC_ALL=C sort -u >"${out}"
	[ -s "${out}" ]
}

# volume_lines POD OUT writes to OUT the distinct lines of the write log as POD
# reads it now.
volume_lines() {
	timeout 25 kubectl exec -n "${TEST_NAMESPACE}" "$1" -c writer -- cat /volume/writes.log 2>/dev/null | grep . | LC_ALL=C sort -u >"$2"
}

# wait_writes_after_stall waits for the workload to append 10 lines to its
# write log, however many pod restarts that takes.
wait_writes_after_stall() {
	local name="$1" timeout="$2" elapsed=0 pod count first=-1
	while [ "${elapsed}" -lt "${timeout}" ]; do
		pod=$(get_workload_pod "${name}")
		count=""
		if [ -n "${pod}" ]; then
			count=$(timeout 25 kubectl exec -n "${TEST_NAMESPACE}" "${pod}" -c writer -- \
				sh -c 'wc -l < /volume/writes.log' 2>/dev/null) || count=""
		fi
		if [ -n "${count}" ]; then
			[ "${first}" -lt 0 ] && first="${count}"
			if [ "${count}" -ge $((first + 10)) ]; then
				log "Workload ${name} writing again: ${first} -> ${count} lines (${elapsed}s)"
				return 0
			fi
		fi
		sleep 5
		elapsed=$((elapsed + 5))
	done
	log "Workload ${name} not writing again after ${timeout}s"
	return 1
}

# run_stall_case KIND stalls the path of a relocating volume and checks the
# recovery. KIND short restores the path as soon as the controller stops being
# live, long keeps it down until the controller is lost. rc 2 = the cluster
# cannot produce the window (reason logged), rc 1 = a failed assertion.
run_stall_case() {
	local kind="$1" wl vol_name original target n pod
	local ip md_name md_dir ctrls ctrl ctrl_ids lost p1 p2 rate remaining window need
	local kato loss_tmo bound t0 waited states elapsed read_rc
	local stall_pod new_pod stall_epoch stall_secs broken broken_file csi_pod left_out no_break
	local acked_before acked_stall acked_after volume_file acked_all acked_count missing missing_count missing_list
	wl="1c1d-stall-${kind}"
	_stall_workloads="${_stall_workloads} ${wl}"

	create_workload "${wl}" "${SC_NAME}"
	wait_pvc_bound "e2e-pvc-${wl}"
	wait_workload_ready "${wl}" 300
	vol_name=$(get_pv_from_pvc "e2e-pvc-${wl}")
	[ -z "${vol_name}" ] && die "Cannot determine PV name of ${wl}"
	wait_msvol_phase "${vol_name}" "Synced" 300 || die "${wl}: volume did not reach Synced"
	wait_msvol_sync "${vol_name}" "100" 300 || die "${wl}: sync did not reach 100%"

	original=$(get_workload_node "${wl}")
	[ -z "${original}" ] && die "Cannot determine workload node"
	target=""
	for n in $(get_cluster_nodes); do
		if [ "${n}" != "${original}" ]; then
			target="${n}"
			break
		fi
	done
	[ -z "${target}" ] && die "No second node to relocate to"
	log "Case ${kind}: relocating ${vol_name} from ${original} to ${target}"

	pod=$(get_workload_pod "${wl}")
	write_checksum_data "${pod}" "stall-${kind}" 1

	# Only the target stays schedulable, so every pod restart lands on it.
	for n in $(get_cluster_nodes); do
		[ "${n}" != "${target}" ] && cordon_node "${n}"
	done
	# The hold goes on before the array reaches the target.
	hold_rebuild_limit "${target}" || die "cannot hold the rebuild limit on ${target}"
	kubectl delete pod -n "${TEST_NAMESPACE}" "${pod}" --grace-period=0 >/dev/null
	wait_pod_on_node "${wl}" "${target}" 300
	wait_workload_ready "${wl}" 300
	wait_msvol_rebuild_started "${vol_name}" 120 || die "${wl}: relocation rebuild did not start"

	md_name=$(find_volume_md_on_node "${target}" "${vol_name}") || md_name=""
	[ -z "${md_name}" ] && die "Array of ${vol_name} is not assembled on ${target}"
	md_dir="/sys/block/${md_name}/$(md_sysfs_subdir "${md_name}")"

	# Measure the rebuild rate and the keep-alive and loss times.
	ip=$(kubectl get node "${original}" -o jsonpath='{.status.addresses[?(@.type=="InternalIP")].address}')
	ctrls=$(remote_ctrls "${target}" "${ip}") || ctrls=""
	ctrl=$(echo "${ctrls}" | head -n 1 | cut -d: -f1)
	[ -z "${ctrl}" ] && die "${wl}: ${target} has no NVMe-oF controller to ${original} (${ip})"
	ctrl_ids=$(echo "${ctrls}" | cut -d: -f3 | grep . | paste -sd' ' -) || ctrl_ids=""
	[ -z "${ctrl_ids}" ] && die "${wl}: cannot read the sysfs ids of ${target}'s controllers to ${original} (${ctrls})"
	kato=$(ctrl_attr "${target}" "${ctrl}" kato)
	loss_tmo=$(ctrl_attr "${target}" "${ctrl}" ctrl_loss_tmo)
	case "${loss_tmo}" in
	'' | *[!0-9]*)
		log "SKIP case ${kind}: ctrl_loss_tmo of ${ctrl} is '${loss_tmo:-unreadable}', the controller is never lost"
		return 2
		;;
	esac
	kato="${kato:-5}"
	case "${kato}" in *[!0-9]*) kato=5 ;; esac
	[ "${kato}" -eq 0 ] && kato=5
	bound=$((kato * 2 + loss_tmo))

	p1=$(md_progress "${target}" "${md_dir}")
	sleep 10
	p2=$(md_progress "${target}" "${md_dir}")
	if [ -z "${p1}" ] || [ -z "${p2}" ]; then
		log "SKIP case ${kind}: no running rebuild on ${md_name} (progress '${p1}' / '${p2}')"
		return 2
	fi
	rate=$(((${p2%% *} - ${p1%% *}) * 512 / 10))
	remaining=$(((${p2##* } - ${p2%% *}) * 512))
	window=$((remaining / (rate > 0 ? rate : 1)))
	need=$((bound + WINDOW_MARGIN))
	log "Rebuild on ${md_name}: ${rate} B/s, ${remaining} B left, ${window}s of window; kato=${kato}s ctrl_loss_tmo=${loss_tmo}s, needs ${need}s"
	if [ "${window}" -lt "${need}" ]; then
		log "SKIP case ${kind}: rebuild window ${window}s is shorter than the ${need}s a stall of ${bound}s plus ${WINDOW_MARGIN}s needs (rate ${rate} B/s, ${remaining} B left)"
		return 2
	fi

	# Lines the writer acknowledged during the relocation, read right before the stall.
	stall_pod=$(get_workload_pod "${wl}")
	acked_before=$(mktemp)
	acked_stall=$(mktemp)
	acked_after=$(mktemp)
	volume_file=$(mktemp)
	broken_file=$(mktemp)
	_stall_files="${_stall_files} ${acked_before} ${acked_stall} ${acked_after} ${volume_file} ${broken_file}"
	acked_lines "${stall_pod}" "${acked_before}" \
		|| die "${wl}: no acknowledged write-log lines readable from ${stall_pod} before the stall"

	# ---------- stall ----------
	stall_epoch=$(date +%s)
	watch_broken "${target}" "${md_name}" "${BROKEN_WATCH_SECS}" >"${broken_file}" &
	_stall_watch_pid=$!
	_stall_node="${target}"
	_stall_remote="${original}"
	waited=0
	if [ "${kind}" = short ]; then
		# One exec drops the path, sleeps and restores it inside the pod, so
		# kubectl latency does not count towards the stall.
		stall_in_pod "${target}" "${ip}" "${STALL_SHORT_SECS}" || log "  stall exec returned nonzero"
		restore_network "${target}" "${original}"
		_stall_node=""
		stall_secs="${STALL_SHORT_SECS}"
		log "Stalled ${target} -> ${original} for ${STALL_SHORT_SECS}s"
		if ctrls_lost "${target}" "${ip}" "${ctrl_ids}"; then
			log "SKIP case ${kind}: controller was lost by a ${STALL_SHORT_SECS}s stall (ctrl_loss_tmo ${loss_tmo}s, kato ${kato}s); no stall short of a loss"
			return 2
		fi
	else
		simulate_network_partition "${target}" "${original}"
		t0=$(date +%s)
		lost=false
		while [ "${waited}" -lt "${CTRL_WAIT_CAP}" ]; do
			if ctrls_lost "${target}" "${ip}" "${ctrl_ids}"; then
				lost=true
				break
			fi
			sleep 1
			waited=$(($(date +%s) - t0))
		done
		waited=$(($(date +%s) - t0))
		if [ "${lost}" = false ]; then
			restore_network "${target}" "${original}"
			_stall_node=""
			log "SKIP case ${kind}: controller ${ctrl} (id ${ctrl_ids}) still present after ${waited}s (ctrl_loss_tmo ${loss_tmo}s)"
			return 2
		fi
		log "Controller ${ctrl} (id ${ctrl_ids}) lost after ${waited}s; restoring the path"
		sleep 5
		restore_network "${target}" "${original}"
		_stall_node=""
		stall_secs=$(($(date +%s) - t0))
	fi
	# The old pod still reads when the md array did not break, or broke after the path returned.
	acked_lines "${stall_pod}" "${acked_stall}" || log "  ${stall_pod} no longer reads its write log after the stall"

	# ---------- recovery with no manual step ----------
	wait_writes_after_stall "${wl}" "${RECOVERY_TIMEOUT}" \
		|| {
			log "  FAIL: ${wl}: pod not writing again"
			return 1
		}
	restore_rebuild_limit || die "cannot restore the rebuild limit on ${target}"
	new_pod=$(get_workload_pod "${wl}")
	acked_lines "${new_pod}" "${acked_after}" || log "  no acknowledged write-log lines readable from ${new_pod} after the recovery"

	# The case counts only when the stall broke the md array.
	wait "${_stall_watch_pid}" 2>/dev/null || true
	_stall_watch_pid=""
	broken=$(cat "${broken_file}")
	left_out=false
	csi_pod=$(kubectl get pods -n "${CSI_NAMESPACE}" -l "${CSI_NODE_SELECTOR}" \
		--field-selector="spec.nodeName=${target}" -o jsonpath='{.items[0].metadata.name}' 2>/dev/null) || csi_pod=""
	if [ -n "${csi_pod}" ] && kubectl logs -n "${CSI_NAMESPACE}" "${csi_pod}" -c csi-plugin --since="$(($(date +%s) - stall_epoch + 10))s" 2>/dev/null \
		| grep -q 'skipping assembly of a partition whose rebuild did not finish'; then
		left_out=true
	fi
	no_break=""
	if [ -n "${broken}" ]; then
		log "  ${md_name} on ${target} read broken during the stall"
	elif [ "${new_pod}" != "${stall_pod}" ] && [ "${left_out}" = true ]; then
		log "  ${stall_pod} was replaced by ${new_pod} and the driver on ${target} left a half-rebuilt partition out of the assembly"
	else
		no_break="${md_name} never read broken within ${BROKEN_WATCH_SECS}s and no eviction with a left-out half-rebuilt partition followed"
	fi

	elapsed=0
	states=""
	while [ "${elapsed}" -lt 900 ]; do
		force_ngv "${vol_name}"
		states=$(msvol_partition_states "${vol_name}")
		if [ "$(get_msvol_field "${vol_name}" '{.status.phase}')" = Synced ] \
			&& [ -n "${states}" ] \
			&& [ -z "$(echo "${states}" | tr ' ' '\n' | grep -v '^Synced$' || true)" ]; then
			break
		fi
		sleep 5
		elapsed=$((elapsed + 5))
	done
	check "${wl}: partition states" "${states}" '[ -n "${states}" ] && [ -z "$(echo "${states}" | tr " " "\n" | grep -v "^Synced$" || true)" ]'

	pod=$(get_workload_pod "${wl}")
	verify_checksum_data "${pod}" "stall-${kind}" || ok=false

	# Every line the writer acknowledged before, during and after the stall is on the volume.
	volume_lines "${pod}" "${volume_file}"
	acked_all=$(LC_ALL=C sort -u "${acked_before}" "${acked_stall}" "${acked_after}")
	acked_count=$(printf '%s\n' "${acked_all}" | grep -c . || true)
	missing=$(printf '%s\n' "${acked_all}" | grep . | LC_ALL=C comm -23 - "${volume_file}" || true)
	missing_count=$(printf '%s\n' "${missing}" | grep -c . || true)
	missing_list=$(printf '%s\n' "${missing}" | grep . | head -n 5 | paste -sd' ' - || true)
	check "${wl}: acknowledged write-log lines missing from the volume" "${missing_count} of ${acked_count}${missing_list:+ (first: ${missing_list})}" \
		'[ "${missing_count}" = 0 ] && [ "${acked_count}" -gt 0 ]'

	md_name=$(find_volume_md_on_node "${target}" "${vol_name}") || md_name=""
	if [ -z "${md_name}" ]; then
		log "  FAIL: ${wl}: array not assembled on ${target} after the recovery"
		return 1
	fi
	read_rc=0
	exec_on_csi_pod "${target}" sh -c 'cat "$1" >/dev/null' _ "/dev/${md_name}" || read_rc=$?
	check "${wl}: whole-volume read of /dev/${md_name}" "rc=${read_rc}" '[ "${read_rc}" = 0 ]'

	# Release the node for the next case.
	for n in $(get_cluster_nodes); do
		kubectl uncordon "${n}" >/dev/null 2>&1 || true
	done
	delete_workload "${wl}"
	wait_msvol_deleted "${vol_name}" 180 || true
	if [ -n "${no_break}" ]; then
		log "SKIP case ${kind}: the stall did not break the md array: ${no_break} (stall ${stall_secs}s, kato ${kato}s, ctrl_loss_tmo ${loss_tmo}s, rebuild ${rate} B/s, window ${window}s)"
		return 2
	fi
	return 0
}

create_storageclass "${SC_NAME}" 1 1

ran=0
skipped=""
for kind in short long; do
	rc=0
	run_stall_case "${kind}" || rc=$?
	case "${rc}" in
	0) ran=$((ran + 1)) ;;
	2) skipped="${skipped} ${kind}" ;;
	*) ok=false ;;
	esac
	stop_broken_watch
	restore_rebuild_limit || ok=false
	for n in $(get_cluster_nodes); do
		kubectl uncordon "${n}" >/dev/null 2>&1 || true
	done
	[ "${ok}" = false ] && break
done

if [ "${ok}" = false ]; then
	fail "${TEST_NAME}"
elif [ "${ran}" -eq 0 ]; then
	skip "${TEST_NAME}: neither stall could be produced here (skipped:${skipped}); see the SKIP lines above for the numbers"
else
	[ -n "${skipped}" ] && log "NOTE: skipped cases:${skipped}"
	pass "${TEST_NAME} (${ran} case(s) ran)"
fi
