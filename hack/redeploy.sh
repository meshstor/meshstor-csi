#!/bin/sh
# Copyright 2025, 2026 Mykola Marzhan
# SPDX-License-Identifier: Apache-2.0

set -o errexit

kubectl delete -n meshstor -f ./test/workload-image/test-replicated.yaml || :
make
make lint || :
sudo make test
# echo "$GHCR_PASSWORD" | buildah login --password-stdin --username meshkola ghcr.io
make docker-push
kubectl delete -f deploy || :
sudo crictl rmi ghcr.io/meshstor/meshstor-csi:edge || :
kubectl create ns meshstor
kubectl create secret -n meshstor docker-registry ghcr.io --docker-server=ghcr.io --docker-email=mykola@meshstor.io --docker-username=meshkola --docker-password=$GHCR_PASSWORD
kubectl apply -f deploy
kubectl apply -n meshstor -f ./test/workload-image/test-replicated.yaml

# watch -n 1 kubectl get -A -o wide pods,pvc,pv,msvol,msnd
# kubectl logs -n meshstor -c csi-plugin pod/meshstor-csi-node-xxxxx -f | egrep -v 'call started|call finished'
# kubectl exec -n meshstor -it pod/meshstor-test-xxxxxxxxxx-xxxxx -- /bin/sh
