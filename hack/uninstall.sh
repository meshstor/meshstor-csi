#!/bin/sh
# Copyright 2025, 2026 Mykola Marzhan
# SPDX-License-Identifier: Apache-2.0

set -o errexit

kubectl delete -n meshstor -f ./test/workload-image/test-replicated.yaml || :
kubectl delete -f deploy || :
for node in $(kubectl get nodes -o jsonpath='{.items[*].status.addresses[?(@.type=="InternalIP")].address}'); do
  ssh "$node" sudo crictl rmi ghcr.io/meshstor/meshstor-csi-edge:edge || :
done
