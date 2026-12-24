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
# by the developer locally). Does NOT create loop devices — the CSI driver
# will run but cannot provision volumes in this environment. That is OK
# for a smoke test; real storage is exercised by the e2e suite.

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

echo
echo "install-smoke: all fixtures passed"
