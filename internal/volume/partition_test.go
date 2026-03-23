// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume_test

import (
	"context"
	"errors"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/nodeinfo"
	"github.com/meshstor/meshstor-csi/internal/volume"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

func TestCleanupLocalVolumeCR_NilVolumeCR(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	deleted, err := volume.CleanupLocalVolumeCR(ctx, nil, "vol-1", "node-1", nil, nil) //nolint:staticcheck // nil is valid for removedPartitions
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !deleted {
		t.Fatal("expected deleted=true for nil volumeCR")
	}
}

func TestRemoveLocalPartition_NilPartition(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	err := volume.RemoveLocalPartition(ctx, nil, "node-1", nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestRemoveLocalPartition_PartitionUUIDMismatch(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	partition := &blkid.DeviceInfo{
		Name:          "nvme0n1p1",
		PartitionUUID: "local-uuid",
	}
	volumeCR := &meshstorv1.MeshStorVolume{
		Spec: meshstorv1.MeshStorVolumeSpec{
			NVMEoFNamespaceIDs: []uint32{1},
		},
		Status: meshstorv1.MeshStorVolumeStatus{
			Partitions: []meshstorv1.MeshStorVolumePartition{
				{
					NodeID:        "node-1",
					PartitionUUID: "different-uuid",
					State:         k8s.StateCreated,
				},
			},
		},
	}

	// Should not remove when UUIDs don't match
	err := volume.RemoveLocalPartition(ctx, partition, "node-1", volumeCR)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestCreateLocalPartitions_InvalidNode(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	volumeCR := &meshstorv1.MeshStorVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "vol-1"},
		Spec: meshstorv1.MeshStorVolumeSpec{
			CapacityBytes: 1024 * 1024 * 1024,
		},
	}

	// Empty node ID should fail
	_, err := volume.CreateLocalPartitions(ctx, volumeCR, nodeinfo.NodeInfo{}, nil)
	if err == nil {
		t.Fatal("expected error for empty node ID")
	}
	if !errors.Is(err, volume.ErrInvalidNode) {
		t.Fatalf("expected ErrInvalidNode, got: %v", err)
	}
}
