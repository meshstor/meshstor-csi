#!/bin/bash
# Copyright 2026 Mykola Marzhan
# SPDX-License-Identifier: Apache-2.0

#
# Test: the node driver keeps md's sync knobs on a MeshStor array at the
# node's rebuild settings.
#
# WHY THIS TEST EXISTS:
# The driver protects application writes during a rebuild by writing two md
# knobs on every MeshStor array each reconcile tick: sync_speed_max (the
# node's rebuild speed limit) and sync_io_depth. md forgets both whenever an
# array is assembled, so only the tick keeps them in place. If the tick stops
# writing them, or ignores the node label, rebuilds fall back to kernel
# defaults that halve application write throughput, and no other test would
# notice because none measures speed. This one asserts values only.

. "$(dirname "$0")/lib.sh"
init_test

TEST_NAME="rebuild-throttle"
LABEL_KEY="meshstor.io/rebuild-speed-limit"
KNOB_TIMEOUT="${KNOB_TIMEOUT:-60}"

wl=$(ensure_workload "rebuild-throttle")
vol_name=$(get_pv_from_pvc "e2e-pvc-${wl}")
[ -z "${vol_name}" ] && die "Cannot determine PV name"
owner=$(get_msvol_field "${vol_name}" '{.status.nodeName}')
[ -z "${owner}" ] && die "Volume ${vol_name} has no owner node"
md_name=$(find_volume_md_on_node "${owner}" "${vol_name}") || md_name=""
[ -z "${md_name}" ] && die "No array for ${vol_name} on ${owner}"
md_dir="/sys/block/${md_name}/$(md_sysfs_subdir "${md_name}")"

original_label=$(kubectl get node "${owner}" \
	-o jsonpath='{.metadata.labels.meshstor\.io/rebuild-speed-limit}')

restore_label() {
	if [ -n "${original_label}" ]; then
		kubectl label node "${owner}" "${LABEL_KEY}=${original_label}" --overwrite >/dev/null 2>&1 || true
	else
		kubectl label node "${owner}" "${LABEL_KEY}-" >/dev/null 2>&1 || true
	fi
}
_TEST_CLEANUP_FN=restore_label

read_knob() {
	exec_on_csi_pod "${owner}" cat "${md_dir}/$1" 2>/dev/null || true
}

# wait_knob KNOB PATTERN polls until the knob's content matches the shell pattern.
wait_knob() {
	local knob="$1" pattern="$2" elapsed=0 value=""
	while [ "${elapsed}" -lt "${KNOB_TIMEOUT}" ]; do
		value=$(read_knob "${knob}")
		# shellcheck disable=SC2254 # the pattern is meant to glob
		case "${value}" in
		${pattern})
			log "  OK: ${knob} = ${value}"
			return 0
			;;
		esac
		sleep 2
		elapsed=$((elapsed + 2))
	done
	log "  FAIL: ${knob} = '${value}', want ${pattern}"
	return 1
}

# quantity_to_bytes Q prints the bytes of a quantity with a decimal or binary suffix.
quantity_to_bytes() {
	awk -v q="$1" 'BEGIN {
		n = split("Ki:1024 Mi:1048576 Gi:1073741824 Ti:1099511627776 k:1e3 M:1e6 G:1e9 T:1e12", units, " ")
		for (i = 1; i <= n; i++) {
			split(units[i], unit, ":")
			if (substr(q, length(q) - length(unit[1]) + 1) == unit[1]) {
				printf "%.0f", substr(q, 1, length(q) - length(unit[1])) * unit[2]
				exit
			}
		}
		printf "%.0f", q
	}'
}

# speed_max_pattern Q prints what sync_speed_max must read for a limit of Q:
# KiB per second, never below the array's own sync_speed_min.
speed_max_pattern() {
	local bytes kib floor
	bytes=$(quantity_to_bytes "$1")
	if [ "${bytes}" = "0" ]; then
		echo "* (system)"
		return
	fi
	kib=$((bytes / 1024))
	floor=$(read_knob sync_speed_min | awk '{print $1}')
	if [ "${floor:-0}" -gt "${kib}" ]; then
		kib="${floor}"
	fi
	echo "${kib} (local)"
}

node_args=$(kubectl get daemonset -n "${CSI_NAMESPACE}" "${DS_NAME}" \
	-o jsonpath='{.spec.template.spec.containers[*].args}' 2>/dev/null) || node_args=""
default_limit=$(printf '%s' "${node_args}" | grep -o -e '--default-rebuild-speed-limit=[^",]*' | head -n 1 | cut -d= -f2 || true)
default_limit="${default_limit:-400M}"
depth=$(printf '%s' "${node_args}" | grep -o -e '--rebuild-sync-io-depth=[0-9]*' | head -n 1 | cut -d= -f2 || true)
depth="${depth:-4}"

ok=true

log "Step 1: deployed defaults (limit ${default_limit}, depth ${depth}) with no node label"
kubectl label node "${owner}" "${LABEL_KEY}-" >/dev/null 2>&1 || true
wait_knob sync_speed_max "$(speed_max_pattern "${default_limit}")" || ok=false
depth_knob=$(exec_on_csi_pod "${owner}" sh -c "[ -e ${md_dir}/sync_io_depth ] && echo present || echo absent" 2>/dev/null) || depth_knob=""
if [ "${depth_knob}" = "absent" ]; then
	log "  kernel on ${owner} has no sync_io_depth; depth check skipped"
elif [ "${depth_knob}" != "present" ]; then
	log "  FAIL: cannot tell whether ${owner} has sync_io_depth"
	ok=false
elif [ "${depth}" = "0" ]; then
	wait_knob sync_io_depth "* (system)" || ok=false
else
	wait_knob sync_io_depth "${depth} (local)" || ok=false
fi

log "Step 2: the node label overrides the limit"
kubectl label node "${owner}" "${LABEL_KEY}=256Mi" --overwrite >/dev/null
wait_knob sync_speed_max "$(speed_max_pattern 256Mi)" || ok=false

log "Step 3: label 0 hands the limit back to the kernel"
kubectl label node "${owner}" "${LABEL_KEY}=0" --overwrite >/dev/null
wait_knob sync_speed_max "* (system)" || ok=false

log "Step 4: removing the label returns the deployed default"
kubectl label node "${owner}" "${LABEL_KEY}-" >/dev/null
wait_knob sync_speed_max "$(speed_max_pattern "${default_limit}")" || ok=false

if [ "${ok}" = true ]; then
	pass "${TEST_NAME}"
else
	fail "${TEST_NAME}"
fi
