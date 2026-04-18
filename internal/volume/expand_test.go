// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume //nolint:testpackage // tests unexported functions

import (
	"context"
	"testing"

	"github.com/agiledragon/gomonkey/v2"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/nodeinfo"
	"github.com/meshstor/meshstor-csi/internal/volumeid"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

func TestExpandRemoteVolume_SkipsWhenNotExpanding(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Status.Phase = k8s.PhaseSynced

	err := ExpandRemoteVolume(ctx, nil, volumeCR, nodeinfo.NodeInfo{NodeID: "node-a"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestExpandRemoteVolume_SkipsWhenExpansionInFlight(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Name = "pvc-test-volume"
	volumeCR.Spec.CapacityBytes = 2 << 30 // 2 GiB target
	volumeCR.Spec.DrivesPerCopy = 1
	volumeCR.Spec.NVMEoFNamespaceIDs = []uint32{1, 2}
	volumeCR.Status.Phase = k8s.PhaseExpanding
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: "node-a", PartitionUUID: "uuid-old", State: k8s.StateSynced, SizeBytes: 1 << 30},
		{NodeID: "node-a", PartitionUUID: "uuid-new", State: k8s.StateExpandCreated, SizeBytes: 2 << 30},
	}

	// nonDeletingCount for node-a = 2, DrivesPerCopy = 1 → 2 > 1 → skip
	err := ExpandRemoteVolume(ctx, nil, volumeCR, nodeinfo.NodeInfo{NodeID: "node-a"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// Verify no new partitions were added (count stays at 2)
	count := 0
	for _, p := range volumeCR.Status.Partitions {
		if p.NodeID == "node-a" {
			count++
		}
	}
	if count != 2 {
		t.Fatalf("expected 2 partitions for node-a, got %d", count)
	}
}

func TestExpandRemoteVolume_SkipsWhenPartitionAlreadyCorrectSize(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Name = "pvc-test-volume"
	volumeCR.Spec.CapacityBytes = 1 << 30 // 1 GiB target
	volumeCR.Spec.DrivesPerCopy = 1
	volumeCR.Spec.NVMEoFNamespaceIDs = []uint32{1, 2}
	volumeCR.Status.Phase = k8s.PhaseExpanding
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: "node-a", PartitionUUID: "uuid-a", State: k8s.StateSynced, SizeBytes: 1 << 30},
	}

	err := ExpandRemoteVolume(ctx, nil, volumeCR, nodeinfo.NodeInfo{NodeID: "node-a"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	count := 0
	for _, p := range volumeCR.Status.Partitions {
		if p.NodeID == "node-a" {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("expected 1 partition for node-a, got %d", count)
	}
}

func TestExpandRemoteVolume_CreatesExpansionPartition(t *testing.T) { //nolint:paralleltest,funlen // gomonkey, test setup
	ctx := context.Background()
	k8sClient := &k8s.Client{}

	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Name = "pvc-test-expand"
	volumeCR.Spec.CapacityBytes = 2 << 30 // 2 GiB target
	volumeCR.Spec.DrivesPerCopy = 1
	volumeCR.Spec.NVMEoFNamespaceIDs = []uint32{1, 2}
	volumeCR.Status.Phase = k8s.PhaseExpanding
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: "node-a", PartitionUUID: "uuid-old", State: k8s.StateSynced, SizeBytes: 1 << 30, NVMEoFNamespaceID: 1},
	}

	patches := gomonkey.NewPatches()

	// FindPartitionsByVolumeID: return only the old partition (no existing expansion on disk)
	patches.ApplyFunc(volumeid.FindPartitionsByVolumeID,
		func(_ context.Context, _ string) ([]blkid.DeviceInfo, error) {
			return []blkid.DeviceInfo{
				{Name: "nvme0n1p3", PartitionUUID: "uuid-old", Size: 1 << 30, ParentName: "nvme0n1"},
			}, nil
		})

	// selectAvailableDevices: return a device with enough space
	patches.ApplyFunc(selectAvailableDevices,
		func(_ context.Context, _ nodeinfo.NodeInfo, _ uint64, _ []blkid.DeviceInfo, _ bool) ([]meshstorv1.MeshStorNodeDevice, error) {
			return []meshstorv1.MeshStorNodeDevice{
				{Spec: meshstorv1.MeshStorNodeDeviceSpec{Device: "nvme0n1"}},
			}, nil
		})

	// createPartitionsOnDevices: return a new expansion partition
	patches.ApplyFunc(createPartitionsOnDevices,
		func(_ context.Context, _ string, _ []meshstorv1.MeshStorNodeDevice, _ uint64, _ []blkid.DeviceInfo, _ int, _ bool) ([]blkid.DeviceInfo, error) {
			return []blkid.DeviceInfo{
				{Name: "nvme0n1p5", PartitionUUID: "uuid-new", Size: 2 << 30, ParentName: "nvme0n1"},
			}, nil
		})

	// UpdateVolumeLocalPartition: capture the call and verify args
	var capturedState string
	var capturedUUID string
	var capturedSize int64
	patches.ApplyMethodFunc(k8sClient, "UpdateVolumeLocalPartition",
		func(_ context.Context, volumeCR *meshstorv1.MeshStorVolume, nodeID string, partitionUUID string, state string, sizeBytes int64) (*meshstorv1.MeshStorVolume, error) {
			capturedState = state
			capturedUUID = partitionUUID
			capturedSize = sizeBytes
			volumeCR.Status.Partitions = append(volumeCR.Status.Partitions, meshstorv1.MeshStorVolumePartition{
				NodeID:        nodeID,
				PartitionUUID: partitionUUID,
				State:         state,
				SizeBytes:     sizeBytes,
			})

			return volumeCR, nil
		})

	t.Cleanup(patches.Reset)

	err := ExpandRemoteVolume(ctx, k8sClient, volumeCR, nodeinfo.NodeInfo{NodeID: "node-a"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if capturedState != k8s.StateExpandCreated {
		t.Fatalf("expected state %s, got %s", k8s.StateExpandCreated, capturedState)
	}
	if capturedUUID != "uuid-new" {
		t.Fatalf("expected UUID uuid-new, got %s", capturedUUID)
	}
	if capturedSize != 2<<30 {
		t.Fatalf("expected size %d, got %d", 2<<30, capturedSize)
	}
}

func TestExpandRemoteVolume_FindsExistingPartitionOnDisk(t *testing.T) { //nolint:paralleltest // gomonkey
	ctx := context.Background()
	k8sClient := &k8s.Client{}

	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Name = "pvc-test-findorcreate"
	volumeCR.Spec.CapacityBytes = 2 << 30
	volumeCR.Spec.DrivesPerCopy = 1
	volumeCR.Spec.NVMEoFNamespaceIDs = []uint32{1, 2}
	volumeCR.Status.Phase = k8s.PhaseExpanding
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: "node-a", PartitionUUID: "uuid-old", State: k8s.StateSynced, SizeBytes: 1 << 30, NVMEoFNamespaceID: 1},
	}

	patches := gomonkey.NewPatches()

	// FindPartitionsByVolumeID: return old + existing expansion partition on disk
	patches.ApplyFunc(volumeid.FindPartitionsByVolumeID,
		func(_ context.Context, _ string) ([]blkid.DeviceInfo, error) {
			return []blkid.DeviceInfo{
				{Name: "nvme0n1p3", PartitionUUID: "uuid-old", Size: 1 << 30, ParentName: "nvme0n1"},
				{Name: "nvme0n1p5", PartitionUUID: "uuid-existing", Size: 2 << 30, ParentName: "nvme0n1"},
			}, nil
		})

	var capturedUUID string
	patches.ApplyMethodFunc(k8sClient, "UpdateVolumeLocalPartition",
		func(_ context.Context, volumeCR *meshstorv1.MeshStorVolume, nodeID string, partitionUUID string, state string, sizeBytes int64) (*meshstorv1.MeshStorVolume, error) {
			capturedUUID = partitionUUID
			volumeCR.Status.Partitions = append(volumeCR.Status.Partitions, meshstorv1.MeshStorVolumePartition{
				NodeID:        nodeID,
				PartitionUUID: partitionUUID,
				State:         state,
				SizeBytes:     sizeBytes,
			})

			return volumeCR, nil
		})
	t.Cleanup(patches.Reset)

	err := ExpandRemoteVolume(ctx, k8sClient, volumeCR, nodeinfo.NodeInfo{NodeID: "node-a"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if capturedUUID != "uuid-existing" {
		t.Fatalf("expected to reuse uuid-existing, got %s", capturedUUID)
	}
}

func TestCountNonDeletingPartitions(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		partitions []meshstorv1.MeshStorVolumePartition
		nodeID     string
		want       int
	}{
		{
			name:       "empty",
			partitions: nil,
			nodeID:     "node-a",
			want:       0,
		},
		{
			name: "counts_non_deleting",
			partitions: []meshstorv1.MeshStorVolumePartition{
				{NodeID: "node-a", State: k8s.StateSynced},
				{NodeID: "node-a", State: k8s.StateExpandCreated},
				{NodeID: "node-a", State: k8s.StateDeleting},
				{NodeID: "node-b", State: k8s.StateSynced},
			},
			nodeID: "node-a",
			want:   2,
		},
		{
			name: "all_deleting",
			partitions: []meshstorv1.MeshStorVolumePartition{
				{NodeID: "node-a", State: k8s.StateDeleting},
			},
			nodeID: "node-a",
			want:   0,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := countNonDeletingPartitions(tt.partitions, tt.nodeID)
			if got != tt.want {
				t.Fatalf("countNonDeletingPartitions()=%d, want %d", got, tt.want)
			}
		})
	}
}
