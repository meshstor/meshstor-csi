#!/bin/bash
# Copyright Mykola Marzhan 2025, 2026
# SPDX-License-Identifier: Apache-2.0
#
# Install the chart onto a fresh/ambient Kind cluster, verify all pods
# reach Ready, then uninstall. One run per ci/*-values.yaml fixture.
# IMAGE_TAG picks a driver image tag in the chart's default repository; when
# it is unset, the edge image of `make docker-build` is installed.
# Both come from ghcr.io, not from repo.meshstor.io, which counts downloads.
#
# Assumes a running Kind cluster (created by `helm/kind-action` in CI or
# by the developer locally).
#
# TEST_DISK, the kernel name of a whole disk with an empty GPT (e.g. sda),
# adds a run of `helm test`: the driver makes a one-replica volume on that
# disk. A Kind cluster needs test/helm/kind-config.yaml and a writable /sys
# for it, as .github/workflows/helm.yml sets up. Without TEST_DISK the driver
# runs but has no disk to make volumes on. Replication is not covered here:
# Kind nodes share one kernel, and so one set of disks.

set -euo pipefail

REPO_ROOT="$(cd "$(dirname "$0")/../.." && pwd)"
CHART_DIR="$REPO_ROOT/charts/meshstor-csi"
NS="meshstor-smoke"
RELEASE="smoke"

if [ -n "${IMAGE_TAG:-}" ]; then
  image_args=(--set image.tag="$IMAGE_TAG")
else
  image_args=(--set image.repository=meshstor/meshstor-csi-edge --set image.tag=edge)
fi

cleanup() {
  local status=$?
  # On a failure, show why the pods are not Ready before the uninstall removes them.
  if [ "$status" -ne 0 ]; then
    kubectl -n "$NS" get daemonset,statefulset,pods -o wide || true
    kubectl -n "$NS" get events --sort-by=.lastTimestamp || true
    kubectl -n "$NS" describe pods || true
    kubectl -n "$NS" describe pvc || true
    kubectl get msvol,msnd -o yaml || true
    kubectl -n "$NS" logs -l app.kubernetes.io/instance="$RELEASE" --all-containers --prefix --tail=50 || true
    kubectl -n "$NS" logs -l app.kubernetes.io/instance="$RELEASE" --all-containers --prefix --tail=50 --previous || true
  fi
  helm uninstall "$RELEASE" -n "$NS" --ignore-not-found --wait --timeout=2m || true
  kubectl delete ns "$NS" --ignore-not-found --wait=false
}
trap cleanup EXIT

for fixture in "$CHART_DIR"/ci/*-values.yaml; do
  name="$(basename "$fixture" .yaml)"
  echo
  echo "========================================"
  echo "=== $name"
  echo "========================================"

  helm upgrade --install "$RELEASE" "$CHART_DIR" \
      --namespace "$NS" --create-namespace \
      --values "$fixture" \
      --set image.registry=ghcr.io \
      "${image_args[@]}" \
      --wait --timeout=5m

  kubectl -n "$NS" wait --for=condition=Ready \
      --timeout=2m pod -l app.kubernetes.io/instance="$RELEASE"

  kubectl get crd meshstorvolumes.csi.meshstor.io >/dev/null
  kubectl get crd meshstornodedevices.csi.meshstor.io >/dev/null

  # Foreground: --wait then also waits out the pods, so the next fixture's
  # Ready wait, by the same release label, never meets this one's pods.
  helm uninstall "$RELEASE" -n "$NS" --cascade=foreground --wait --timeout=2m
done

if [ -n "${TEST_DISK:-}" ]; then
  echo
  echo "========================================"
  echo "=== helm test on /dev/$TEST_DISK"
  echo "========================================"

  kubectl label nodes --all --overwrite meshstor.io/selected-block-devices="$TEST_DISK"

  helm upgrade --install "$RELEASE" "$CHART_DIR" \
      --namespace "$NS" --create-namespace \
      --set image.registry=ghcr.io \
      "${image_args[@]}" \
      --set tests.enabled=true \
      --set tests.storageClassName=meshstor-local-storage \
      --wait --timeout=5m

  status=0
  report="$(helm test "$RELEASE" -n "$NS" --timeout=3m)" || status=$?
  echo "$report"
  [ "$status" -eq 0 ] || exit "$status"
  # `helm test` also succeeds when the chart has no test at all.
  if ! grep -q 'Phase: *Succeeded' <<<"$report"; then
    echo "install-smoke: helm test ran no test" >&2
    exit 1
  fi

  # The claim goes with the test pod, and the driver then deletes the volume.
  deadline=$((SECONDS + 120))
  while true; do
    left="$(kubectl -n "$NS" get pvc,msvol -o name)"
    [ -n "$left" ] || break
    if [ "$SECONDS" -ge "$deadline" ]; then
      echo "install-smoke: still there 2 minutes after helm test: ${left//$'\n'/ }" >&2
      exit 1
    fi
    sleep 2
  done

  helm uninstall "$RELEASE" -n "$NS" --cascade=foreground --wait --timeout=2m
fi

echo
echo "install-smoke: passed"
