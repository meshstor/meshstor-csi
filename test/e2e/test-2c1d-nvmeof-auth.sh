#!/bin/bash
# Copyright 2026 Mykola Marzhan
# SPDX-License-Identifier: Apache-2.0

#
# Test: NVMe-oF DH-HMAC-CHAP authentication and key rotation.
#
# WHY THIS TEST EXISTS:
# Every NVMe-oF export requires DH-HMAC-CHAP: an exporting node keys every
# nvmet host entry with the cluster keys from the Secret
# meshstor-csi-nvmeof-auth, and an importing node passes them to every
# `nvme connect`. No other test can tell an authenticated connect from an open
# one, so a regression that left a host entry keyless, connected without keys
# or kept a stale key after a rotation would pass the whole suite. This test
# asserts, on the live cluster:
#  1. A host spoofing the importer's NQN is refused with a wrong key and with
#     no key, and the importer's own sessions stay live.
#  2. A host holding the Secret's keys connects to a throwaway export whose
#     host entry the exporter's re-key pass keyed on its own.
#  3. Deleting the Secret rotates the keys: the controller recreates it, every
#     node re-keys every host entry, and a new volume stages.
#  4. A live import still holding the pre-rotation key is refused when it
#     reconnects: its controller goes, the member drops, the node reconnects
#     with the new keys and the array heals without data loss.
#  5. A malformed Secret blocks new stages without touching established
#     sessions; deleting it recovers.
#  6. Every import of the shared volume reconnects with the current keys and
#     no node keeps a controller with an older key, so no later test meets a
#     controller that one transport blip would remove.
#
# Key material never reaches the output: the Secret's keys reach the
# csi-plugin container only on `kubectl exec` stdin, key text in nvme-cli
# output is redacted, and keys are compared by SHA-256 only.

. "$(dirname "$0")/lib.sh"
init_test

TEST_NAME="2c1d-nvmeof-auth"
MESHSTOR_NQN_PREFIX="nqn.2025-12.io.meshstor"
# The throwaway NQNs must not carry MESHSTOR_NQN_PREFIX: the reconciler treats
# every connected subsystem with that prefix as one of its imports.
throwaway_suffix=$(printf '%04x%04x' "${RANDOM}" "${RANDOM}")
THROWAWAY_NQN="nqn.2026-11.io.meshstor-e2e:auth-probe-${throwaway_suffix}"
THROWAWAY_HOST_NQN="nqn.2026-11.io.meshstor-e2e:host-${throwaway_suffix}"

# State the cleanup reads; set before anything can fail so set -u holds.
wl=""
vol_name=""
importer_node=""
outsider_node=""
remote_member_count=0
spoofed_nqn=""
throwaway_export_node=""
secret_malformed=false
keys_rotated=false
imports_reconnected=false
reconnected_imports=""
stage_baseline_seconds=""
section_failures=0
current_rotated_at=""
current_host_key=""
current_controller_key=""
current_host_key_hash=""

# read_current_keys loads the Secret, in one GET, into current_rotated_at,
# current_host_key, current_controller_key and current_host_key_hash. Returns
# 1 unless both fields hold a DHHC-1 key. The keys stay in these variables and
# reach a pod only on kubectl exec stdin.
read_current_keys() {
	local record rest encoded_host_key encoded_controller_key
	record=$(kubectl get secret -n "${CSI_NAMESPACE}" "${AUTH_SECRET_NAME}" \
		-o jsonpath='{.metadata.annotations.meshstor\.io/rotated-at}|{.data.hostKey}|{.data.ctrlKey}' \
		2>/dev/null) || record=""
	current_rotated_at="${record%%|*}"
	rest="${record#*|}"
	encoded_host_key="${rest%%|*}"
	encoded_controller_key="${rest#*|}"
	# The driver trims surrounding whitespace; a valid key holds none inside.
	current_host_key=$(printf '%s' "${encoded_host_key}" | base64 -d 2>/dev/null | tr -d '[:space:]') || current_host_key=""
	current_controller_key=$(printf '%s' "${encoded_controller_key}" | base64 -d 2>/dev/null | tr -d '[:space:]') || current_controller_key=""
	current_host_key_hash=$(printf '%s' "${current_host_key}" | sha256sum | cut -c1-64)
	case "${current_host_key}" in
	DHHC-1:*) ;;
	*) return 1 ;;
	esac
	case "${current_controller_key}" in
	DHHC-1:*) ;;
	*) return 1 ;;
	esac
}

# connect_with_keys runs `nvme connect` in the csi-plugin container on node $1
# with host key $2 and controller key $3; the remaining arguments go to
# nvme connect. The keys travel on kubectl exec stdin, out of the API request
# URI and this host's process list. libnvme prints its option string, secrets
# included, on some failures, so any key text in the output is redacted.
connect_with_keys() {
	local node="$1" host_key="$2" controller_key="$3" pod
	shift 3
	pod=$(kubectl get pods -n "${CSI_NAMESPACE}" -l "${CSI_NODE_SELECTOR}" \
		--field-selector="spec.nodeName=${node}" \
		-o jsonpath='{.items[0].metadata.name}' 2>/dev/null) || pod=""
	if [ -z "${pod}" ]; then
		echo "no CSI node pod on ${node}"
		return 1
	fi
	# shellcheck disable=SC2016
	printf '%s\n%s\n' "${host_key}" "${controller_key}" \
		| kubectl exec -i -n "${CSI_NAMESPACE}" "${pod}" -c csi-plugin -- sh -c '
			read -r hostKey
			read -r controllerKey
			output=$(nvme connect "$@" --dhchap-secret "$hostKey" --dhchap-ctrl-secret "$controllerKey" 2>&1)
			status=$?
			printf "%s\n" "$output" | sed -e "s/DHHC-1:[^,[:space:]]*/<redacted>/g"
			exit "$status"
		' sh "$@"
}

# connected_nqns prints the subsystem NQN of every NVMe controller on a node.
connected_nqns() {
	exec_on_csi_pod "$1" sh -c 'cat /sys/class/nvme/*/subsysnqn 2>/dev/null' 2>/dev/null || true
}

# controllers_for_nqn prints "<controller> <sysfs inode> <state>" for every
# NVMe controller on node $1 whose subsystem NQN is $2. A controller created
# later may reuse a removed one's name; the inode tells them apart.
controllers_for_nqn() {
	# shellcheck disable=SC2016
	exec_on_csi_pod "$1" sh -c '
		for controller in /sys/class/nvme/nvme*; do
			[ "$(cat "$controller/subsysnqn" 2>/dev/null)" = "$1" ] || continue
			echo "${controller##*/} $(stat -L -c %i "$controller") $(cat "$controller/state" 2>/dev/null)"
		done
	' sh "$2" 2>/dev/null || true
}

# tcp_listeners prints "<port ID> <address> <linked subsystem count>" for every
# nvmet port on a node serving NVMe/TCP on NVMEOF_PORT. nvmet listens on a port
# only while at least one subsystem is linked into it. Fails when the pod
# cannot be reached, so an unreadable node is never mistaken for one without
# ports.
tcp_listeners() {
	# shellcheck disable=SC2016
	exec_on_csi_pod "$1" sh -c '
		for port in /sys/kernel/config/nvmet/ports/*; do
			[ "$(cat "$port/addr_trtype" 2>/dev/null)" = tcp ] || continue
			[ "$(cat "$port/addr_trsvcid" 2>/dev/null)" = "$1" ] || continue
			echo "${port##*/} $(cat "$port/addr_traddr") $(ls "$port/subsystems" | wc -l)"
		done
		exit 0
	' sh "${NVMEOF_PORT}" 2>/dev/null
}

# host_key_hashes prints EMPTY when a node has no nvmet host entry, otherwise
# the distinct SHA-256 hashes of its entries' dhchap_key values. Only hashes
# leave the pod. Fails when the pod cannot be reached.
host_key_hashes() {
	# shellcheck disable=SC2016
	exec_on_csi_pod "$1" sh -c '
		entries=$(ls /sys/kernel/config/nvmet/hosts/*/dhchap_key 2>/dev/null)
		if [ -z "$entries" ]; then
			echo EMPTY
			exit 0
		fi
		for entry in $entries; do
			tr -d "\n" < "$entry" | sha256sum | cut -c1-64
		done | sort -u
	' 2>/dev/null
}

# kernel_log_mark prints the stamp, in seconds since boot, of node $1's newest
# kernel log line. Fails when no stamped line can be read.
kernel_log_mark() {
	local mark
	mark=$(exec_on_csi_pod "$1" sh -c 'dmesg | tail -n 20' 2>/dev/null | sed -n 's/^\[ *\([0-9]*\.[0-9]*\)\].*/\1/p' | tail -n 1)
	[ -n "${mark}" ] || return 1
	echo "${mark}"
}

# auth_log_count prints how many lines of node $1's kernel log match $2 and
# carry a stamp after $3, a kernel_log_mark. A count of every match can stand
# still: once the log is full, each new line pushes the oldest out.
auth_log_count() {
	local lines
	# shellcheck disable=SC2016
	lines=$(exec_on_csi_pod "$1" sh -c 'dmesg | grep "$1"' sh "$2" 2>/dev/null) || true
	printf '%s\n' "${lines}" | awk -v mark="$3" '
		match($0, /^\[ *[0-9]+\.[0-9]+\]/) && substr($0, RSTART + 1, RLENGTH - 2) + 0 > mark + 0 { count++ }
		END { print count + 0 }'
}

# md_degraded_path prints the sysfs file holding the kernel's count of missing
# members of the shared volume's array on the importer node.
md_degraded_path() {
	local md_name
	md_name=$(find_volume_md_on_node "${importer_node}" "${vol_name}") || md_name=""
	case "${md_name}" in
	"") return 1 ;;
	ms*) echo "/sys/block/${md_name}/ms/degraded" ;;
	*) echo "/sys/block/${md_name}/md/degraded" ;;
	esac
}

# wait_array_whole waits up to $1 seconds until the kernel reports no missing
# member of the shared volume's array on the importer node in three reads in
# a row, 2 s apart. The CR cannot answer this: it holds one
# NodeGetVolumeStats read of the array's node, the only writer of phase and
# activeDevices. The stable zero rules out a stale read: a dead member still listed as
# active fails on the writer's next write, once a second. On success it
# triggers NodeGetVolumeStats on the importer, so CR checks that follow read
# live state.
wait_array_whole() {
	local timeout="$1" deadline degraded_path="" degraded="" zero_reads=0
	deadline=$((SECONDS + timeout))
	while [ "${SECONDS}" -lt "${deadline}" ]; do
		if [ -z "${degraded_path}" ]; then
			degraded_path=$(md_degraded_path) || degraded_path=""
		fi
		degraded=""
		if [ -n "${degraded_path}" ]; then
			degraded=$(exec_on_csi_pod "${importer_node}" cat "${degraded_path}" 2>/dev/null) || degraded=""
		fi
		if [ "${degraded}" = "0" ]; then
			zero_reads=$((zero_reads + 1))
		else
			zero_reads=0
		fi
		if [ "${zero_reads}" -ge 3 ]; then
			trigger_ngv "${vol_name}" "${importer_node}"
			return 0
		fi
		sleep 2
	done
	log "  the array of ${vol_name} on ${importer_node} still reads degraded='${degraded}' after ${timeout}s"
	return 1
}

# wait_importer_connections retries assert_nvmeof_connections on the importer
# for up to $1 seconds: after a member drop the importer reconnects only on
# its next 10 s tick. Only the last attempt logs its findings.
wait_importer_connections() {
	local deadline=$((SECONDS + $1))
	while [ "${SECONDS}" -lt "${deadline}" ]; do
		if assert_nvmeof_connections "${importer_node}" "${vol_name}" "${remote_member_count}" 2>/dev/null; then
			log "  OK: ${importer_node} holds ${remote_member_count} live remote connection(s)"
			return 0
		fi
		sleep 5
	done
	assert_nvmeof_connections "${importer_node}" "${vol_name}" "${remote_member_count}"
}

# write_count_advances returns 0 once workload $1's write count grows within
# $2 seconds.
write_count_advances() {
	local name="$1" timeout="$2" start current deadline
	start=$(get_write_count "${name}") || start=0
	deadline=$((SECONDS + timeout))
	while [ "${SECONDS}" -lt "${deadline}" ]; do
		sleep 1
		current=$(get_write_count "${name}") || current=0
		if [ "${current:-0}" -gt "${start:-0}" ]; then
			log "  OK: ${name} writes advance (${start} -> ${current})"
			return 0
		fi
	done
	log "  writes of ${name} stuck at ${start} for ${timeout}s"
	return 1
}

# remove_throwaway_export disconnects the throwaway subsystem on the outsider
# node and removes, on the exporter, exactly the nvmet entries section 2
# created: the port and allowed_hosts links, the subsystem and the host entry.
# Every name carries this run's random suffix, so no other entry is touched.
# Returns 1 when an entry survives.
remove_throwaway_export() {
	if [ -z "${throwaway_export_node}" ]; then
		return 0
	fi
	if [ -n "${outsider_node}" ]; then
		(exec_on_csi_pod "${outsider_node}" nvme disconnect -n "${THROWAWAY_NQN}") >/dev/null 2>&1 || true
	fi
	# shellcheck disable=SC2016
	(exec_on_csi_pod "${throwaway_export_node}" sh -c '
		root=/sys/kernel/config/nvmet
		for link in "$root"/ports/*/subsystems/"$1"; do
			if [ -L "$link" ]; then
				rm -f "$link"
			fi
		done
		rm -f "$root/subsystems/$1/allowed_hosts/$2"
		if [ -d "$root/subsystems/$1" ]; then
			rmdir "$root/subsystems/$1"
		fi
		if [ -d "$root/hosts/$2" ]; then
			rmdir "$root/hosts/$2"
		fi
		[ ! -e "$root/subsystems/$1" ] && [ ! -e "$root/hosts/$2" ]
	' sh "${THROWAWAY_NQN}" "${THROWAWAY_HOST_NQN}") >/dev/null 2>&1 || return 1
	throwaway_export_node=""
}

# reconnect_remote_imports opens section 6: it drops every import the importer
# node holds from another member node of the shared volume, one subsystem at
# a time, so the importer's reconciler reconnects it with the current keys.
# Before each disconnect it requires the kernel array whole and the volume
# healed, and after it waits for a new live controller of that subsystem, so
# at most one member is ever missing. An import already reconnected since the
# last rotation is not dropped again. Without valid keys a dropped import
# could not reconnect, so it drops nothing then. Returns 1 when a gate fails.
reconnect_remote_imports() {
	local deadline remote nqn known_inodes reconnected
	deadline=$((SECONDS + 60))
	until read_current_keys; do
		if [ "${SECONDS}" -ge "${deadline}" ]; then
			log "  Secret ${AUTH_SECRET_NAME} holds no valid keys; not dropping any import"
			return 1
		fi
		sleep 2
	done
	for remote in $(get_msvol_partition_nodes "${vol_name}" | tr ' ' '\n' | sort -u); do
		if [ "${remote}" = "${importer_node}" ]; then
			continue
		fi
		for nqn in $(connected_nqns "${importer_node}" | grep "meshstor.*:${remote}:" | sort -u || true); do
			case " ${reconnected_imports} " in
			*" ${nqn} "*)
				log "  ${nqn} already reconnected with the current keys"
				continue
				;;
			esac
			if ! wait_array_whole 300 || ! wait_msvol_heal "${vol_name}" 300; then
				log "  ${vol_name} is not whole on ${importer_node}; not dropping ${nqn}"
				return 1
			fi
			known_inodes=$(controllers_for_nqn "${importer_node}" "${nqn}" | awk '{print $2}' | tr '\n' ' ')
			if ! disconnect_nvmeof_subsystem "${importer_node}" "${nqn}" >/dev/null; then
				log "  nvme disconnect of ${nqn} on ${importer_node} failed"
				return 1
			fi
			reconnected=false
			deadline=$((SECONDS + 120))
			while [ "${SECONDS}" -lt "${deadline}" ]; do
				sleep 2
				if controllers_for_nqn "${importer_node}" "${nqn}" \
					| awk -v known=" ${known_inodes}" '$3 == "live" && index(known, " " $2 " ") == 0 { found = 1 } END { exit !found }'; then
					reconnected=true
					break
				fi
			done
			if [ "${reconnected}" = false ]; then
				log "  ${importer_node} did not reconnect ${nqn} within 120s"
				return 1
			fi
			log "  ${importer_node} reconnected ${nqn} with the current keys"
			reconnected_imports="${reconnected_imports} ${nqn}"
		done
	done
	wait_array_whole 300 || return 1
	wait_msvol_heal "${vol_name}" 300 || return 1
	wait_importer_connections 120
}

# clear_stale_controllers closes section 6: it waits up to $1 seconds until no
# node holds a MeshStor controller whose host key differs from the Secret's.
# It disconnects such a controller when no md array holds a namespace of its
# subsystem: nothing uses it, and the node connects with the current keys at
# its next import. One that an array still uses is left alone and fails the
# wait if it stays. Returns 1 too when a node cannot be read or the Secret
# holds no valid keys.
clear_stale_controllers() {
	local deadline=$((SECONDS + $1)) nodes node stale remaining
	read_current_keys || return 1
	nodes=$(get_cluster_nodes) || return 1
	while :; do
		remaining=""
		for node in ${nodes}; do
			# shellcheck disable=SC2016
			stale=$(exec_on_csi_pod "${node}" sh -c '
				for controller in /sys/class/nvme/nvme*; do
					nqn=$(cat "$controller/subsysnqn" 2>/dev/null) || continue
					case "$nqn" in
					"$1":*) ;;
					*) continue ;;
					esac
					hash=$(tr -d "\n" < "$controller/dhchap_secret" | sha256sum | cut -c1-64)
					[ "$hash" = "$2" ] && continue
					verdict=unused
					for holder in /sys/block/nvme*/holders/*; do
						[ -e "$holder" ] || continue
						if [ "$(cat "${holder%/holders/*}/device/subsysnqn" 2>/dev/null)" = "$nqn" ]; then
							verdict="in use"
						fi
					done
					if [ "$verdict" = unused ]; then
						verdict="disconnect failed"
						nvme disconnect -n "$nqn" >/dev/null 2>&1 && verdict=disconnected
					fi
					echo "$nqn ($verdict)"
				done
				exit 0
			' sh "${MESHSTOR_NQN_PREFIX}" "${current_host_key_hash}" 2>/dev/null) || stale="unreadable"
			if [ -n "${stale}" ]; then
				remaining="${remaining} ${node}: ${stale//$'\n'/, };"
			fi
		done
		if [ -z "${remaining}" ]; then
			return 0
		fi
		log "  controllers with another host key:${remaining}"
		if [ "${SECONDS}" -ge "${deadline}" ]; then
			return 1
		fi
		sleep 5
	done
}

# end_section passes section $1 when no failure was recorded since it began.
end_section() {
	if [ "${E2E_FAIL}" -eq "${section_failures}" ]; then
		pass "${TEST_NAME}: section $1: $2"
	fi
}

# cleanup_auth undoes whatever the test left behind. It runs inside the EXIT
# trap, so every step that could call die runs in a subshell: an exit there
# would skip the log collection and heal guard of on_test_exit.
cleanup_auth() {
	if [ -n "${outsider_node}" ] && [ -n "${spoofed_nqn}" ]; then
		(exec_on_csi_pod "${outsider_node}" nvme disconnect -n "${spoofed_nqn}") >/dev/null 2>&1 || true
	fi
	remove_throwaway_export || true
	if [ "${secret_malformed}" = true ]; then
		# Deleting it rotates the keys, so every import is stale again.
		kubectl delete secret -n "${CSI_NAMESPACE}" "${AUTH_SECRET_NAME}" --ignore-not-found >/dev/null 2>&1 || true
		reconnected_imports=""
	fi
	delete_workload "auth-rotate" || true
	delete_workload "auth-malformed" || true
	if [ "${keys_rotated}" = true ] && [ "${imports_reconnected}" = false ] && [ -n "${vol_name}" ]; then
		(reconnect_remote_imports) || true
		(clear_stale_controllers 180) || true
	fi
}
_TEST_CLEANUP_FN=cleanup_auth

# ---------- roles and preconditions ----------
# Roles: importer (O) = the workload node; exporter (E) = a member node other
# than the importer; outsider (T) = a node that is neither the importer nor a
# member node. Only sections 1 and 2 need T.

wl=$(ensure_workload "nvmeof-auth")
importer_node=$(get_workload_node "${wl}")
[ -z "${importer_node}" ] && die "Cannot determine workload node"
vol_name=$(get_pv_from_pvc "e2e-pvc-${wl}")
[ -z "${vol_name}" ] && die "Cannot determine PV name from PVC"
log "Workload ${wl} on ${importer_node}, volume ${vol_name}"

wait_msvol_active_devices "${vol_name}" 180 \
	|| die "Volume did not reach ${EXPECTED_DEVICES} active devices"

read_current_keys \
	|| die "${TEST_NAME}: Secret ${CSI_NAMESPACE}/${AUTH_SECRET_NAME} holds no valid keys; is a build with NVMe-oF authentication deployed?"

all_nodes=$(get_cluster_nodes)
partition_nodes=$(get_msvol_partition_nodes "${vol_name}")
exporter_node=""
for n in ${partition_nodes}; do
	if [ "${n}" = "${importer_node}" ]; then
		continue
	fi
	remote_member_count=$((remote_member_count + 1))
	if [ -z "${exporter_node}" ]; then
		exporter_node="${n}"
	fi
done
[ -z "${exporter_node}" ] && die "${TEST_NAME}: no member of ${vol_name} outside ${importer_node} (members: ${partition_nodes})"
for n in ${all_nodes}; do
	case " ${importer_node} ${partition_nodes} " in
	*" ${n} "*) ;;
	*)
		outsider_node="${n}"
		break
		;;
	esac
done
log "Roles: importer=${importer_node} exporter=${exporter_node} outsider=${outsider_node:-none} (members: ${partition_nodes})"

exporter_port_id=""
exporter_address=""
exporter_listeners=$(tcp_listeners "${exporter_node}") \
	|| die "${TEST_NAME}: cannot read the nvmet ports of ${exporter_node}"
exporter_listener=$(printf '%s\n' "${exporter_listeners}" | awk '$3 > 0' | head -1)
read -r exporter_port_id exporter_address _ <<<"${exporter_listener}" || true
[ -z "${exporter_address}" ] && die "${TEST_NAME}: ${exporter_node} has no NVMe/TCP port on ${NVMEOF_PORT} with a linked subsystem"
log "Exporter ${exporter_node} listens on ${exporter_address}:${NVMEOF_PORT} (nvmet port ${exporter_port_id})"

importer_host_nqn="${MESHSTOR_NQN_PREFIX}:${importer_node}"
spoofed_nqn="${MESHSTOR_NQN_PREFIX}:tcp:${exporter_node}:${importer_node}"
connected_nqns "${importer_node}" | grep -qxF "${spoofed_nqn}" \
	|| die "${TEST_NAME}: ${importer_node} does not import ${spoofed_nqn}"

# ---------- 1. negative connects with the importer's NQN ----------
log "=== Section 1: a host spoofing ${importer_host_nqn} is refused ==="
section_failures=${E2E_FAIL}
if [ -z "${outsider_node}" ]; then
	log "SKIP section 1: no node without a member"
else
	wrong_host_key=$(exec_on_csi_pod "${outsider_node}" nvme gen-dhchap-key --nqn "${THROWAWAY_HOST_NQN}" 2>/dev/null | tr -d '\n') || wrong_host_key=""
	wrong_controller_key=$(exec_on_csi_pod "${outsider_node}" nvme gen-dhchap-key --nqn "${THROWAWAY_HOST_NQN}" 2>/dev/null | tr -d '\n') || wrong_controller_key=""
	case "${wrong_host_key}${wrong_controller_key}" in
	DHHC-1:*DHHC-1:*) ;;
	*) die "${TEST_NAME}: nvme gen-dhchap-key on ${outsider_node} produced no key" ;;
	esac
	kernel_mark=$(kernel_log_mark "${outsider_node}") || die "${TEST_NAME}: cannot read a stamped kernel log line on ${outsider_node}"
	# The kernel pairs each host ID with exactly one host NQN: a connect that
	# reuses the node's default ID under another NQN fails with EINVAL before
	# it reaches the target. Every connect under a foreign NQN gets its own ID.
	spoof_hostid=$(exec_on_csi_pod "${outsider_node}" cat /proc/sys/kernel/random/uuid 2>/dev/null | tr -d '\n') || spoof_hostid=""
	[ -n "${spoof_hostid}" ] || die "${TEST_NAME}: cannot read a random uuid on ${outsider_node}"
	spoof_arguments=(--transport tcp --traddr "${exporter_address}" --trsvcid "${NVMEOF_PORT}"
		--nqn "${spoofed_nqn}" --hostnqn "${importer_host_nqn}" --hostid "${spoof_hostid}"
		--nr-io-queues=1 --ctrl-loss-tmo=1)

	rc=0
	output=$(connect_with_keys "${outsider_node}" "${wrong_host_key}" "${wrong_controller_key}" "${spoof_arguments[@]}" 2>&1) || rc=$?
	if [ "${rc}" -eq 0 ]; then
		fail "${TEST_NAME}: section 1: ${outsider_node} connected to ${spoofed_nqn} as ${importer_host_nqn} with a wrong key"
		(exec_on_csi_pod "${outsider_node}" nvme disconnect -n "${spoofed_nqn}") >/dev/null 2>&1 || true
	else
		log "  OK: wrong-key connect refused (exit ${rc}): ${output//$'\n'/ }"
	fi

	rc=0
	output=$(exec_on_csi_pod "${outsider_node}" nvme connect "${spoof_arguments[@]}" 2>&1) || rc=$?
	if [ "${rc}" -eq 0 ]; then
		fail "${TEST_NAME}: section 1: ${outsider_node} connected to ${spoofed_nqn} as ${importer_host_nqn} without a key"
		(exec_on_csi_pod "${outsider_node}" nvme disconnect -n "${spoofed_nqn}") >/dev/null 2>&1 || true
	else
		log "  OK: keyless connect refused (exit ${rc}): ${output//$'\n'/ }"
	fi

	failures=$(auth_log_count "${outsider_node}" "authentication failed" "${kernel_mark}")
	if [ "${failures}" -gt 0 ]; then
		log "  OK: ${outsider_node} logged ${failures} new 'authentication failed' line(s)"
	else
		fail "${TEST_NAME}: section 1: ${outsider_node} logged no 'authentication failed' line after kernel time ${kernel_mark}"
	fi
	if connected_nqns "${outsider_node}" | grep -qxF "${spoofed_nqn}"; then
		fail "${TEST_NAME}: section 1: ${outsider_node} holds a controller for ${spoofed_nqn}"
	fi
	assert_nvmeof_connections "${importer_node}" "${vol_name}" "${remote_member_count}" \
		|| fail "${TEST_NAME}: section 1: the importer's sessions did not stay live"
	end_section 1 "a spoofed importer NQN is refused with a wrong key and with no key"
fi

# ---------- 2. positive connect on a throwaway export ----------
log "=== Section 2: the Secret's keys open a throwaway export ==="
section_failures=${E2E_FAIL}
if [ -z "${outsider_node}" ]; then
	log "SKIP section 2: no node without a member"
else
	throwaway_export_node="${exporter_node}"
	# shellcheck disable=SC2016
	exec_on_csi_pod "${exporter_node}" sh -c '
		set -e
		root=/sys/kernel/config/nvmet
		mkdir "$root/subsystems/$1"
		echo 0 > "$root/subsystems/$1/attr_allow_any_host"
		mkdir "$root/hosts/$2"
	' sh "${THROWAWAY_NQN}" "${THROWAWAY_HOST_NQN}" \
		|| die "${TEST_NAME}: cannot create the throwaway export on ${exporter_node}"
	log "Created ${THROWAWAY_NQN} and host entry ${THROWAWAY_HOST_NQN} on ${exporter_node}"

	# The exporter's re-key pass keys every host entry, not only its own.
	entry_keyed=false
	deadline=$((SECONDS + 20))
	while [ "${SECONDS}" -lt "${deadline}" ]; do
		# shellcheck disable=SC2016
		entry_hash=$(exec_on_csi_pod "${exporter_node}" sh -c \
			'tr -d "\n" < "/sys/kernel/config/nvmet/hosts/$1/dhchap_key" | sha256sum | cut -c1-64' \
			sh "${THROWAWAY_HOST_NQN}" 2>/dev/null) || entry_hash=""
		if [ "${entry_hash}" = "${current_host_key_hash}" ]; then
			entry_keyed=true
			break
		fi
		sleep 2
	done

	if [ "${entry_keyed}" = false ]; then
		fail "${TEST_NAME}: section 2: ${exporter_node} did not key host entry ${THROWAWAY_HOST_NQN} with the Secret's host key within 20s"
	else
		log "  OK: ${exporter_node} keyed ${THROWAWAY_HOST_NQN} with the Secret's host key"
		# shellcheck disable=SC2016
		exec_on_csi_pod "${exporter_node}" sh -c '
			set -e
			root=/sys/kernel/config/nvmet
			ln -s "$root/hosts/$2" "$root/subsystems/$1/allowed_hosts/$2"
			ln -s "$root/subsystems/$1" "$root/ports/$3/subsystems/$1"
		' sh "${THROWAWAY_NQN}" "${THROWAWAY_HOST_NQN}" "${exporter_port_id}" \
			|| die "${TEST_NAME}: cannot link the throwaway export on ${exporter_node}"

		kernel_mark=$(kernel_log_mark "${outsider_node}") || die "${TEST_NAME}: cannot read a stamped kernel log line on ${outsider_node}"
		# Own host ID for the foreign NQN, as in section 1.
		throwaway_hostid=$(exec_on_csi_pod "${outsider_node}" cat /proc/sys/kernel/random/uuid 2>/dev/null | tr -d '\n') || throwaway_hostid=""
		[ -n "${throwaway_hostid}" ] || die "${TEST_NAME}: cannot read a random uuid on ${outsider_node}"
		# %s%N divided down rather than %s%3N: not every date zero-pads %3N.
		started_ms=$(($(date +%s%N) / 1000000))
		exec_on_csi_pod "${outsider_node}" true >/dev/null 2>&1 || true
		baseline_ms=$(($(date +%s%N) / 1000000 - started_ms))
		started_ms=$(($(date +%s%N) / 1000000))
		rc=0
		output=$(connect_with_keys "${outsider_node}" "${current_host_key}" "${current_controller_key}" \
			--transport tcp --traddr "${exporter_address}" --trsvcid "${NVMEOF_PORT}" \
			--nqn "${THROWAWAY_NQN}" --hostnqn "${THROWAWAY_HOST_NQN}" --hostid "${throwaway_hostid}" \
			--nr-io-queues=1 --ctrl-loss-tmo=1 2>&1) || rc=$?
		connect_ms=$(($(date +%s%N) / 1000000 - started_ms))
		if [ "${rc}" -ne 0 ]; then
			fail "${TEST_NAME}: section 2: connect with the Secret's keys failed (exit ${rc}): ${output//$'\n'/ }"
		elif ! connected_nqns "${outsider_node}" | grep -qxF "${THROWAWAY_NQN}"; then
			fail "${TEST_NAME}: section 2: connect exited 0 but ${outsider_node} holds no controller for ${THROWAWAY_NQN}"
		else
			authenticated=$(auth_log_count "${outsider_node}" "qid 0: authenticated" "${kernel_mark}")
			log "  OK: ${outsider_node} connected in ${connect_ms} ms, a no-op exec takes ${baseline_ms} ms (${authenticated} new 'qid 0: authenticated' line(s))"
		fi
		if ! exec_on_csi_pod "${outsider_node}" nvme disconnect -n "${THROWAWAY_NQN}" >/dev/null; then
			fail "${TEST_NAME}: section 2: nvme disconnect -n ${THROWAWAY_NQN} failed on ${outsider_node}"
		fi
	fi

	if ! remove_throwaway_export; then
		fail "${TEST_NAME}: section 2: the throwaway export on ${exporter_node} could not be removed"
	fi
	end_section 2 "a host holding the Secret's keys connects to a throwaway export keyed by the re-key pass"
fi

# ---------- 3. rotation by deletion ----------
log "=== Section 3: deleting the Secret rotates the keys ==="
section_failures=${E2E_FAIL}
old_rotated_at="${current_rotated_at}"
old_host_key_hash="${current_host_key_hash}"
keys_rotated=true
kubectl delete secret -n "${CSI_NAMESPACE}" "${AUTH_SECRET_NAME}" >&2

secret_recreated=false
deadline=$((SECONDS + 30))
while [ "${SECONDS}" -lt "${deadline}" ]; do
	sleep 2
	if read_current_keys \
		&& [ "${current_rotated_at}" != "${old_rotated_at}" ] \
		&& [ "${current_host_key_hash}" != "${old_host_key_hash}" ]; then
		secret_recreated=true
		break
	fi
done
if [ "${secret_recreated}" = false ]; then
	fail "${TEST_NAME}: section 3: the controller did not recreate ${AUTH_SECRET_NAME} with new keys within 30s"
	die "${TEST_NAME}: no valid keys after the rotation; the remaining sections need them"
fi
log "  OK: ${AUTH_SECRET_NAME} recreated (rotated-at ${old_rotated_at:-unset} -> ${current_rotated_at})"

pending_nodes="${all_nodes}"
deadline=$((SECONDS + 30))
while :; do
	still_pending=""
	for n in ${pending_nodes}; do
		hashes=$(host_key_hashes "${n}") || hashes="unreadable"
		if [ "${hashes}" = "EMPTY" ]; then
			log "  OK: ${n} has no nvmet host entry"
		elif [ "${hashes}" = "${current_host_key_hash}" ]; then
			log "  OK: ${n} re-keyed every host entry"
		else
			still_pending="${still_pending} ${n}"
		fi
	done
	pending_nodes="${still_pending}"
	if [ -z "${pending_nodes}" ] || [ "${SECONDS}" -ge "${deadline}" ]; then
		break
	fi
	sleep 2
done
if [ -n "${pending_nodes}" ]; then
	fail "${TEST_NAME}: section 3: host entries not re-keyed with the new host key within 30s on:${pending_nodes}"
fi

write_count_advances "${wl}" 10 \
	|| fail "${TEST_NAME}: section 3: the shared workload stopped writing after the rotation"

# The create-to-Running time is section 5's baseline: its 45 s wait proves a
# blocked stage only when a fresh stage takes well under that.
stage_started=${SECONDS}
create_workload "auth-rotate"
while [ -z "$(get_workload_pod "auth-rotate")" ] && [ "$((SECONDS - stage_started))" -lt 300 ]; do
	sleep 1
done
stage_baseline_seconds=$((SECONDS - stage_started))
log "  auth-rotate reached Running ${stage_baseline_seconds}s after its create"
wait_workload_ready "auth-rotate"
delete_workload "auth-rotate"
end_section 3 "the Secret is recreated with new keys, every node re-keys and a new volume stages"

# ---------- 4. stale-key reconnect of the live import ----------
log "=== Section 4: a live import with the pre-rotation key is refused on reconnect ==="
section_failures=${E2E_FAIL}
member_nqn=""
controller_name=""
controller_inode=""
controller_state=""
degraded_path=""
if ! wait_array_whole 300 || ! wait_msvol_heal "${vol_name}" 300; then
	fail "${TEST_NAME}: section 4: ${vol_name} is not whole on ${importer_node}; not resetting a member's controller"
else
	pod=$(get_workload_pod "${wl}")
	write_checksum_data "${pod}" "nvmeof-auth" 1
	member_nqn=$(find_remote_member_nqn "${importer_node}" "${vol_name}") || member_nqn=""
	if [ -n "${member_nqn}" ]; then
		read -r controller_name controller_inode controller_state \
			<<<"$(controllers_for_nqn "${importer_node}" "${member_nqn}" | head -1)" || true
	fi
	degraded_path=$(md_degraded_path) || degraded_path=""
fi

if [ -n "${controller_name}" ] && [ "${controller_state}" = "live" ] && [ -n "${degraded_path}" ]; then
	log "Resetting ${controller_name} (${member_nqn}) on ${importer_node}; watching it and ${degraded_path}"
	# The reset's reconnect presents the pre-rotation key. The sysfs write
	# fails when the controller is not live afterwards, which is the expected
	# outcome. One in-pod loop watches both effects at 0.2 s: the node's next
	# 10 s tick reconnects with the new keys and re-adds the member, which can
	# close the degraded window before a CR poll would see it.
	# shellcheck disable=SC2016
	watch_result=$(exec_on_csi_pod "${importer_node}" sh -c '
		controller=/sys/class/nvme/$1
		echo 1 > "$controller/reset_controller" 2>/dev/null
		start=$(date +%s)
		gone=""
		degraded=""
		while :; do
			now=$(($(date +%s) - start))
			if [ -z "$gone" ]; then
				if [ ! -e "$controller" ] || [ "$(stat -L -c %i "$controller" 2>/dev/null)" != "$2" ]; then
					gone=$now
				elif [ "$now" -ge 30 ] && [ "$(cat "$controller/state" 2>/dev/null)" = live ]; then
					echo reauthenticated
					exit 0
				fi
			fi
			if [ -z "$degraded" ] && [ "$(cat "$3" 2>/dev/null || echo 0)" -gt 0 ]; then
				degraded=$now
			fi
			if { [ -n "$gone" ] && [ -n "$degraded" ]; } || [ "$now" -ge 60 ]; then
				break
			fi
			sleep 0.2 2>/dev/null || sleep 1
		done
		echo "gone=${gone:-never} degraded=${degraded:-never}"
	' sh "${controller_name}" "${controller_inode}" "${degraded_path}" 2>/dev/null) || watch_result=""
	case "${watch_result}" in
	reauthenticated)
		fail "${TEST_NAME}: section 4: controller re-authenticated: it did not hold the pre-rotation key (precondition broken)"
		;;
	gone=never*)
		fail "${TEST_NAME}: section 4: ${controller_name} still present 60s after the reset (${watch_result})"
		;;
	*degraded=never)
		fail "${TEST_NAME}: section 4: ${controller_name} went but the array never degraded (${watch_result})"
		;;
	gone=*)
		log "  OK: stale-key reconnect refused and the member dropped (seconds after the reset: ${watch_result})"
		;;
	*)
		fail "${TEST_NAME}: section 4: the reset watcher on ${importer_node} returned no verdict"
		;;
	esac

	if ! wait_array_whole 300 || ! wait_msvol_heal "${vol_name}" 300; then
		fail "${TEST_NAME}: section 4: ${vol_name} did not heal on ${importer_node} after the stale-key drop"
	fi
	verify_checksum_data "$(get_workload_pod "${wl}")" "nvmeof-auth" \
		|| fail "${TEST_NAME}: section 4: checksum data corrupted after the stale-key drop"
	wait_importer_connections 120 \
		|| fail "${TEST_NAME}: section 4: the importer did not reconnect every member within 120s"
elif [ "${E2E_FAIL}" -eq "${section_failures}" ]; then
	fail "${TEST_NAME}: section 4: no live controller or array to reset on ${importer_node} (nqn='${member_nqn}' controller='${controller_name}' state='${controller_state}' degraded='${degraded_path}')"
fi
end_section 4 "a stale-key reconnect is refused, the member drops and the array heals with the new keys"

# ---------- 5. malformed Secret ----------
log "=== Section 5: a malformed Secret blocks new stages only ==="
section_failures=${E2E_FAIL}
read_current_keys || die "${TEST_NAME}: ${AUTH_SECRET_NAME} holds no valid keys before section 5"
# Valid shape, wrong CRC-32: 36 zero bytes in padded base64.
malformed_key="DHHC-1:00:$(printf '%048d' 0 | tr 0 A):"
malformed_encoded=$(printf '%s' "${malformed_key}" | base64 -w0)
secret_malformed=true
keys_rotated=true
patched_at=${SECONDS}
kubectl patch secret -n "${CSI_NAMESPACE}" "${AUTH_SECRET_NAME}" --type=merge \
	-p "{\"data\":{\"hostKey\":\"${malformed_encoded}\"}}" >&2

create_workload "auth-malformed"
sleep 45
if [ -n "$(get_workload_pod "auth-malformed")" ]; then
	fail "${TEST_NAME}: section 5: auth-malformed is Running while the Secret is malformed"
else
	phases=$(kubectl get pods -n "${TEST_NAMESPACE}" -l "app=e2e-workload-auth-malformed" \
		-o jsonpath='{.items[*].status.phase}' 2>/dev/null) || phases=""
	# Only NodeStage logs this line, from its wait for the remote members, and
	# csilog puts the volume ID (the PV name) on it. The reconciler's per-tick
	# line starts the same way on every node whether or not a stage ran, so it
	# proves nothing here. The search starts at the first check, 45 s or more
	# after the patch, and runs to 60 s after the patch if that is later.
	stage_refused_line="NVMe-oF authentication keys unavailable during partition connection wait"
	pending_pv=""
	pending_node=""
	stage_refused_logged=false
	deadline=$((patched_at + 60))
	while :; do
		if [ -z "${pending_pv}" ]; then
			pending_pv=$(get_pv_from_pvc "e2e-pvc-auth-malformed")
		fi
		pending_node=$(kubectl get pods -n "${TEST_NAMESPACE}" -l "app=e2e-workload-auth-malformed" \
			-o jsonpath='{.items[0].spec.nodeName}' 2>/dev/null) || pending_node=""
		# An unscheduled pod has no node, so any node's log counts then.
		if [ -n "${pending_node}" ]; then
			log_pods=$(kubectl get pods -n "${CSI_NAMESPACE}" -l "${CSI_NODE_SELECTOR}" \
				--field-selector="spec.nodeName=${pending_node}" -o name 2>/dev/null) || log_pods=""
		else
			log_pods=$(kubectl get pods -n "${CSI_NAMESPACE}" -l "${CSI_NODE_SELECTOR}" -o name 2>/dev/null) || log_pods=""
		fi
		if [ -n "${pending_pv}" ]; then
			for log_pod in ${log_pods}; do
				if kubectl logs -n "${CSI_NAMESPACE}" "${log_pod}" -c csi-plugin --since="$((SECONDS - patched_at + 5))s" 2>/dev/null \
					| grep -F "${stage_refused_line}" | grep -qF "${pending_pv}"; then
					stage_refused_logged=true
				fi
			done
		fi
		if [ "${stage_refused_logged}" = true ] || [ "${SECONDS}" -ge "${deadline}" ]; then
			break
		fi
		sleep 5
	done
	searched_seconds=$((SECONDS - patched_at))
	# The 45 s wait proves a blocked stage on its own only when a fresh stage
	# (section 3) takes well under it.
	baseline_probative=false
	if [ -n "${stage_baseline_seconds}" ] && [ "${stage_baseline_seconds}" -le 30 ]; then
		baseline_probative=true
	else
		log "  NOTE: a fresh stage took ${stage_baseline_seconds:-?}s in section 3, not well under 45s: the non-Running check alone proves nothing"
	fi
	if [ -z "${pending_pv}" ]; then
		fail "${TEST_NAME}: section 5: e2e-pvc-auth-malformed did not bind within ${searched_seconds}s of the patch, so no stage was attempted"
	elif [ "${stage_refused_logged}" = true ]; then
		log "  OK: auth-malformed is not Running after 45s (phase: ${phases:-none}); ${pending_node:-a node} refused the stage of ${pending_pv}: '${stage_refused_line}'"
	elif [ "${baseline_probative}" = true ]; then
		log "  OK: auth-malformed is not Running after 45s (phase: ${phases:-none}) against a ${stage_baseline_seconds}s fresh-stage baseline; no '${stage_refused_line}' line for ${pending_pv} found"
	else
		fail "${TEST_NAME}: section 5: no proof the malformed Secret blocked the stage: no '${stage_refused_line}' line for ${pending_pv} on ${pending_node:-any node} up to ${searched_seconds}s after the patch, and the non-Running check is not probative"
	fi
fi
write_count_advances "${wl}" 10 \
	|| fail "${TEST_NAME}: section 5: the shared workload stopped writing while the Secret is malformed"

kubectl delete secret -n "${CSI_NAMESPACE}" "${AUTH_SECRET_NAME}" >&2
secret_malformed=false
# kubelet's mount retry backoff reaches two minutes.
wait_workload_ready "auth-malformed" 300
delete_workload "auth-malformed"
end_section 5 "a malformed Secret blocks new stages without touching live ones"

# ---------- 6. leave no one-strike controller behind ----------
log "=== Section 6: leave no controller with an older key on any node ==="
section_failures=${E2E_FAIL}
if ! reconnect_remote_imports; then
	fail "${TEST_NAME}: section 6: not every import of ${vol_name} on ${importer_node} reconnected with the current keys"
elif ! clear_stale_controllers 180; then
	fail "${TEST_NAME}: section 6: a node still holds a MeshStor controller with a host key other than the Secret's"
else
	imports_reconnected=true
fi
end_section 6 "every MeshStor controller on every node holds the current host key"
