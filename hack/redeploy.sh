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
make helm-docs-check
make helm-test
# echo "$GHCR_PASSWORD" | buildah login --password-stdin --username meshkola ghcr.io
make docker-push
kubectl delete ns meshstor || :
helm uninstall --namespace meshstor meshstor || :
kubectl delete storageclass -l app.kubernetes.io/instance=meshstor,app.kubernetes.io/name=meshstor-csi || :
for node in $(kubectl get nodes -o jsonpath='{.items[*].status.addresses[?(@.type=="InternalIP")].address}'); do
  ssh "$node" sudo crictl rmi ghcr.io/meshstor/meshstor-csi-edge:edge || :
done
kubectl wait --for=delete ns/meshstor --timeout=2m || :
kubectl wait --for=delete ns/meshstor-e2e --timeout=2m || :
kubectl create ns meshstor --dry-run=client -o yaml | kubectl apply -f -
kubectl create ns meshstor-e2e --dry-run=client -o yaml | kubectl apply -f -
kubectl create secret -n meshstor docker-registry ghcr.io --docker-server=ghcr.io --docker-email=mykola@meshstor.io --docker-username=meshkola --docker-password=$GHCR_PASSWORD
kubectl create secret -n meshstor-e2e docker-registry ghcr.io --docker-server=ghcr.io --docker-email=mykola@meshstor.io --docker-username=meshkola --docker-password=$GHCR_PASSWORD
helm install meshstor ./charts/meshstor-csi  --namespace meshstor --set image.registry=ghcr.io --set image.repository=meshstor/meshstor-csi-edge --set image.tag=edge --set crds.keep=false --set imagePullSecrets=ghcr.io --set controller.replicaCount=1

expected_sha=$(git rev-parse HEAD)
kubectl wait --for=condition=ready pod/meshstor-csi-controller-0 -n meshstor --timeout=5m
actual_sha=$(kubectl logs -n meshstor -c csi-plugin pod/meshstor-csi-controller-0 | grep -m1 'Driver version info' | sed -n 's/.*gitCommit="\([^"]*\)".*/\1/p')
if [ "$(git rev-parse HEAD)" != "$actual_sha" ]; then
  echo "git SHA mismatch" >&2
  exit 1
fi

# watch -n 1 kubectl get -A -o wide pods,pvc,pv,msvol,msnd
# kubectl logs -n meshstor -c csi-plugin pod/meshstor-csi-node-xxxxx -f | egrep -v 'call started|call finished'
# kubectl exec -n meshstor -it pod/meshstor-test-xxxxxxxxxx-xxxxx -- /bin/sh
