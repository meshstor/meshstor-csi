#!/bin/bash
# Copyright Mykola Marzhan 2025, 2026
# SPDX-License-Identifier: Apache-2.0
#
# Install the chart onto a fresh/ambient Kind cluster, verify all pods
# reach Ready, then uninstall. One run per ci/*-values.yaml fixture.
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

cleanup() {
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
      --set image.tag=edge \
      --wait --timeout=5m

  kubectl -n "$NS" wait --for=condition=Ready \
      --timeout=2m pod -l app.kubernetes.io/instance="$RELEASE"

  kubectl get crd meshstorvolumes.csi.meshstor.io >/dev/null
  kubectl get crd meshstornodedevices.csi.meshstor.io >/dev/null

  helm uninstall "$RELEASE" -n "$NS" --wait --timeout=2m
done

echo
echo "install-smoke: all fixtures passed"
