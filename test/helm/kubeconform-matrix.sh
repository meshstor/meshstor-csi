#!/bin/bash
# Copyright Mykola Marzhan 2025, 2026
# SPDX-License-Identifier: Apache-2.0
#
# Validate rendered chart manifests against Kubernetes schemas (public)
# and our CRD-derived schemas.
#
# Usage:
#   test/helm/kubeconform-matrix.sh               # runs full matrix
#   test/helm/kubeconform-matrix.sh 1.33.0        # single version

set -euo pipefail

REPO_ROOT="$(cd "$(dirname "$0")/../.." && pwd)"
CHART_DIR="$REPO_ROOT/charts/meshstor-csi"
CONFIG_DIR="$REPO_ROOT/config"
BUILD_DIR="$REPO_ROOT/build/kubeconform"
KUBECONFORM="${KUBECONFORM:-kubeconform}"

if [[ $# -gt 0 ]]; then
  K8S_VERSIONS=("$@")
else
  K8S_VERSIONS=(1.27.0 1.30.0 1.33.0)
fi

mkdir -p "$BUILD_DIR/schemas"
for crd in "$CONFIG_DIR"/crd/bases/*.yaml; do
  python3 "$REPO_ROOT/hack/openapi2jsonschema.py" "$crd" --output "$BUILD_DIR/schemas"
done

UPSTREAM_SCHEMA='https://raw.githubusercontent.com/yannh/kubernetes-json-schema/master/{{.NormalizedKubernetesVersion}}-standalone-strict/{{.ResourceKind}}{{.KindSuffix}}.json'

# CustomResourceDefinition schemas are not published in yannh's per-version
# bundles (only in `master-standalone-strict`), so skip that kind. Our CRDs
# come from controller-gen, which already validates their structure.
SKIP_KINDS=CustomResourceDefinition

fail=0
for k8s_ver in "${K8S_VERSIONS[@]}"; do
  for fixture in "$CHART_DIR"/ci/*-values.yaml; do
    echo "=== kubeconform k8s=$k8s_ver fixture=$(basename "$fixture") ==="
    if ! helm template meshstor "$CHART_DIR" -f "$fixture" \
      | "$KUBECONFORM" -strict -summary \
          -kubernetes-version "$k8s_ver" \
          -skip "$SKIP_KINDS" \
          -schema-location default \
          -schema-location "$UPSTREAM_SCHEMA" \
          -schema-location "$BUILD_DIR/schemas/{{.ResourceKind}}_{{.ResourceAPIVersion}}.json"
    then
      fail=1
    fi
  done
done

exit "$fail"
