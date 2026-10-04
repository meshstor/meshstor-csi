// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package csidriver //nolint:testpackage // it tests internal functions

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/nvmeof"
)

// errConfigfs stands in for a failed nvmet namespace removal.
var errConfigfs = errors.New("configfs: permission denied")

// patchNamespaceRemoval records every nvmet namespace removal the Stage asks
// for, as "unexport" in the fixture's step order and by partition UUID, and
// answers each with removeErr.
func patchNamespaceRemoval(t *testing.T, order *[]string, removeErr error) *[]string {
	t.Helper()
	unexported := &[]string{}
	patches := gomonkey.ApplyFunc(nvmeof.RemoveNamespaceByPartitionUUID,
		func(partitionUUID string) (bool, error) {
			*unexported = append(*unexported, partitionUUID)
			*order = append(*order, "unexport")

			return removeErr == nil, removeErr
		})
	t.Cleanup(patches.Reset)

	return unexported
}

func rankColumn(volumeCR *meshstorv1.MeshStorVolume) error {
	volumeCR.Status.Partitions[0].Column = stageColumn(1)

	return nil
}

// This node's own partitions leave the export set only on its next Probe tick,
// unordered against the assemble. A previous owner that still has them open
// over NVMe-oF would write into members of the array this node is about to
// build, so the Stage drops those namespaces itself, before any create.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestStageUnexportsItsOwnPartitionsBeforeCreatingTheArray(t *testing.T) {
	order := patchStageCreatePath(t, rankColumn)
	unexported := patchNamespaceRemoval(t, order, nil)

	server := &nodeServer{k8sClient: &k8s.Client{}, nodeID: stageNodeID}
	_, err := server.NodeStageVolume(context.Background(), stageRequest(t))
	if err != nil {
		t.Fatalf("stage failed: %v", err)
	}
	if !slices.Equal(*unexported, []string{stagePartUUID}) {
		t.Fatalf("unexported = %v, want exactly this node's partition %s", *unexported, stagePartUUID)
	}
	if len(*order) < 2 || (*order)[0] != "unexport" || (*order)[1] != "create" {
		t.Fatalf("order = %v, want the unexport right before the create", *order)
	}
}

// A namespace that cannot be removed may still be open on the previous owner;
// building the array on that partition would put two writers on it. The Stage
// fails closed with Unavailable and kubelet retries.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestStageFailsClosedWhenItsOwnPartitionStaysExported(t *testing.T) {
	order := patchStageCreatePath(t, rankColumn)
	patchNamespaceRemoval(t, order, errConfigfs)

	server := &nodeServer{k8sClient: &k8s.Client{}, nodeID: stageNodeID}
	_, err := server.NodeStageVolume(context.Background(), stageRequest(t))
	if status.Code(err) != codes.Unavailable {
		t.Fatalf("want Unavailable, got %v", err)
	}
	if slices.Contains(*order, "create") {
		t.Fatalf("the array was created on a partition that is still exported; order = %v", *order)
	}
}
