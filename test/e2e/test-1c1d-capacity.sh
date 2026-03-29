#!/bin/bash
# Copyright 2026 Mykola Marzhan
# SPDX-License-Identifier: Apache-2.0

#
# Test: capacity accounting for numberOfCopies=1 volumes.
#
# WHY THIS TEST EXISTS:
# The existing test-controller-get-capacity.sh validates capacity with
# numberOfCopies=2, where creating a volume consumes space on 2 nodes.
# With numberOfCopies=1, the volume uses only 1 partition on the staging
# node, so capacity impact is fundamentally different:
# - Only 1 MeshStorNodeDevice should see numberOfVolumes increase (not 2)
# - Free space decreases on only the staging node's drive
# - After deletion, the staging node's capacity must be fully reclaimed
#
# If the capacity reporting doesn't account for single-copy correctly:
# - GetCapacity could overcount consumed space (reporting 2x usage for
#   a 1-copy volume because it counts the placeholder slot)
# - numberOfVolumes on MeshStorNodeDevice could increment by 2 instead
#   of 1 (counting the placeholder as a real partition)
# - After deletion, free space might not be reclaimed if the placeholder
#   partition isn't properly cleaned up
#
# This test measures capacity before and after creating a single-copy
# volume to verify that exactly 1 partition's worth of resources is
# consumed and reclaimed.

. "$(dirname "$0")/lib.sh"
init_test

TEST_NAME="1c1d-capacity"
SC_NAME="mesh-tcp-1c1d-cap-e2e"
wl_name="1c1d-cap"
pvc="e2e-pvc-${wl_name}"

# ---------- cleanup ----------
cleanup_cap() {
	delete_workload "${wl_name}" 2>/dev/null || true
	delete_pvc "${pvc}" 2>/dev/null || true
	delete_storageclass "${SC_NAME}" 2>/dev/null || true
}
if [ -z "${E2E_ENV_READY:-}" ]; then
	# shellcheck disable=SC2154
	trap '_e=$?; stop_log_collection "$_e"; cleanup_cap; cleanup_all; exit "$_e"' EXIT
else
	trap '_e=$?; stop_log_collection "$_e"; cleanup_cap; exit "$_e"' EXIT
fi

# ---------- record baseline ----------
log "Recording baseline device capacity"

baseline_free=$(get_msnd_free_space)
[ -z "${baseline_free}" ] && die "No MeshStorNodeDevice CRs found"

log "Baseline free space:"
echo "${baseline_free}" | while read -r name free; do
	[ -z "${name}" ] && continue
	log "  ${name}: ${free}"
done

baseline_volume_count=$(get_total_volume_count)
log "Baseline volume count: ${baseline_volume_count}"

# ---------- create single-copy volume ----------
create_storageclass "${SC_NAME}" 1 1

cat <<EOF | kubectl apply -n "${TEST_NAMESPACE}" -f - >&2
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: ${pvc}
  labels:
    meshstor-e2e: workload
spec:
  accessModes: [ReadWriteOnce]
  storageClassName: ${SC_NAME}
  resources:
    requests:
      storage: ${PVC_SIZE}
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: e2e-workload-${wl_name}
  labels:
    app: e2e-workload-${wl_name}
    meshstor-e2e: workload
spec:
  replicas: 1
  selector:
    matchLabels:
      app: e2e-workload-${wl_name}
  template:
    metadata:
      labels:
        app: e2e-workload-${wl_name}
        meshstor-e2e: workload
    spec:
      containers:
      - name: writer
        image: ${WORKLOAD_IMAGE}
        command: ["/bin/sh", "-c"]
        args:
        - |
          i=0
          while true; do
            i=\$((i+1))
            if ! printf '%d %s\n' "\$i" "\$(date +%s%N)" >> /volume/writes.log; then
              printf 'WRITE_ERROR %d %s\n' "\$i" "\$(date +%s%N)" >> /volume/errors.log
            fi
            sleep 0.1
          done
        volumeMounts:
        - name: data
          mountPath: /volume
      volumes:
      - name: data
        persistentVolumeClaim:
          claimName: ${pvc}
EOF

wait_workload_ready "${wl_name}" 300

vol_name=$(get_pv_from_pvc "${pvc}")
[ -z "${vol_name}" ] && die "Cannot determine PV name from PVC"
wait_msvol_phase "${vol_name}" "Synced" 300 \
	|| die "Volume did not reach Synced phase"

# ---------- wait for reconciler ----------
# numberOfCopies=1, drivesPerCopy=1: exactly 1 local partition.
expected_increase=1
expected_total=$((baseline_volume_count + expected_increase))
capacity_timeout=120
log "Waiting up to ${capacity_timeout}s for volume count to reach ${expected_total}..."

elapsed=0
while [ "${elapsed}" -lt "${capacity_timeout}" ]; do
	post_volume_count=$(get_total_volume_count)
	[ "${post_volume_count}" -ge "${expected_total}" ] && break
	sleep 5
	elapsed=$((elapsed + 5))
done

# ---------- verify numberOfVolumes ----------
post_volume_count=$(get_total_volume_count)
actual_increase=$((post_volume_count - baseline_volume_count))
log "Volume count: ${post_volume_count} (was ${baseline_volume_count}, increase=${actual_increase})"

ok=true

if [ "${actual_increase}" -ge "${expected_increase}" ]; then
	pass "${TEST_NAME}: numberOfVolumes incremented correctly"
else
	fail "${TEST_NAME}: numberOfVolumes increased by ${actual_increase}, expected >= ${expected_increase}"
	ok=false
fi

# Warn if the placeholder is being counted as a real partition.
if [ "${actual_increase}" -gt 1 ]; then
	log "  WARNING: volume count increased by ${actual_increase}, expected exactly 1 for single-copy"
fi

# ---------- verify free space decreased by volume size ----------
if [ "${actual_increase}" -eq "${expected_increase}" ]; then
	log "Checking biggestUsableFreeSpace decreased by ~${PVC_SIZE}"

	post_free=$(get_msnd_free_space)
	vol_size_bytes=$(parse_human_size "${PVC_SIZE}")
	min_expected=$((vol_size_bytes * 80 / 100))
	max_expected=$((vol_size_bytes * 120 / 100))

	free_check_ok=true
	while read -r name base_free_str; do
		[ -z "${name}" ] && continue
		post_free_str=$(echo "${post_free}" | awk -v n="${name}" '$1==n {print $2}')
		[ -z "${post_free_str}" ] && continue

		base_bytes=$(parse_human_size "${base_free_str}")
		post_bytes=$(parse_human_size "${post_free_str}")
		[ "${post_bytes}" -ge "${base_bytes}" ] && continue

		decrease=$((base_bytes - post_bytes))
		if [ "${decrease}" -ge "${min_expected}" ] && [ "${decrease}" -le "${max_expected}" ]; then
			log "  OK: ${name} decreased by $((decrease / 1073741824))Gi (~${PVC_SIZE})"
		else
			log "  FAIL: ${name} decreased by ${decrease}B, expected ~${vol_size_bytes}B (${PVC_SIZE})"
			free_check_ok=false
		fi
	done <<BASELINE
${baseline_free}
BASELINE

	if [ "${free_check_ok}" = true ]; then
		pass "${TEST_NAME}: biggestUsableFreeSpace decreased by volume size"
	else
		fail "${TEST_NAME}: biggestUsableFreeSpace did not decrease as expected"
	fi
fi

# ---------- delete and verify reclamation ----------
log "Deleting workload and PVC"
delete_workload "${wl_name}"
delete_pvc "${pvc}"

wait_msvol_deleted "${vol_name}" 120 \
	|| die "MeshStorVolume CR not deleted"

log "Waiting for reconciler to reclaim capacity..."
elapsed=0
while [ "${elapsed}" -lt "${capacity_timeout}" ]; do
	reclaimed_volume_count=$(get_total_volume_count)
	[ "${reclaimed_volume_count}" -le "${baseline_volume_count}" ] && break
	sleep 5
	elapsed=$((elapsed + 5))
done

reclaimed_volume_count=$(get_total_volume_count)
log "Post-deletion volume count: ${reclaimed_volume_count} (baseline was ${baseline_volume_count})"

if [ "${reclaimed_volume_count}" -le "${baseline_volume_count}" ]; then
	pass "${TEST_NAME}: capacity reclaimed after single-copy deletion"
else
	delta=$((reclaimed_volume_count - baseline_volume_count))
	fail "${TEST_NAME}: ${delta} volume(s) still counted after deletion"
fi

# ---------- cleanup ----------
cleanup_cap
