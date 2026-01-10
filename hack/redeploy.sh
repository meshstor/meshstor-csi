#!/bin/sh

set -o errexit

make
make lint || :
sudo make test
make docker-push
kubectl delete -n meshstor -f ./hack/test-image/test-replicated.yaml || :
kubectl delete -f deploy || :
sudo crictl rmi ghcr.io/meshstor/meshstor-csi:edge || :
kubectl create ns meshstor
kubectl create secret -n meshstor docker-registry ghcr.io --docker-server=ghcr.io --docker-email=mykola@meshstor.io --docker-username=meshkola --docker-password=$GHCR_PASSWORD
kubectl apply -f deploy
kubectl apply -n meshstor -f ./hack/test-image/test-replicated.yaml
