#!/bin/sh
# Copyright 2025, 2026 Mykola Marzhan
# SPDX-License-Identifier: Apache-2.0

set -o errexit
set -o xtrace

kubectl delete -n meshstor -f ./test/workload-image/test-replicated.yaml || :
kubectl delete ns meshstor-e2e || :
make
make lint || :
sudo make test
# echo "$GHCR_PASSWORD" | buildah login --password-stdin --username meshkola ghcr.io
make docker-push
kubectl delete -f deploy || :
for node in $(kubectl get nodes -o jsonpath='{.items[*].status.addresses[?(@.type=="InternalIP")].address}'); do
  ssh "$node" sudo crictl rmi ghcr.io/meshstor/meshstor-csi:edge || :
done
kubectl wait --for=delete ns/meshstor --timeout=2m || :
kubectl wait --for=delete ns/meshstor-e2e --timeout=2m || :
kubectl create ns meshstor --dry-run=client -o yaml | kubectl apply -f -
kubectl create ns meshstor-e2e --dry-run=client -o yaml | kubectl apply -f -
kubectl apply -f deploy

# watch -n 1 kubectl get -A -o wide pods,pvc,pv,msvol,msnd
# kubectl logs -n meshstor -c csi-plugin pod/meshstor-csi-node-xxxxx -f | egrep -v 'call started|call finished'
# kubectl exec -n meshstor -it pod/meshstor-test-xxxxxxxxxx-xxxxx -- /bin/sh
