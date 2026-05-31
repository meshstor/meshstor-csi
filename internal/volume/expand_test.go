// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume //nolint:testpackage // tests unexported functions

import (
	"context"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"k8s.io/apimachinery/pkg/api/resource"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/nodeinfo"
	"github.com/meshstor/meshstor-csi/internal/nvmeof"
	"github.com/meshstor/meshstor-csi/internal/volumeid"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/pkg/goparted"
)

func TestExpandRemotePartitions_SkipsWhenNotExpanding(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Status.Phase = k8s.PhaseSynced

	err := ExpandRemotePartitions(ctx, nil, volumeCR, nodeinfo.NodeInfo{NodeID: "node-a"}, nodeinfo.NodeInfo{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestExpandRemotePartitions_SkipsWhenExpansionInFlight(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Name = "pvc-test-volume"
	volumeCR.Spec.Capacity = *resource.NewQuantity(2<<30, resource.BinarySI) // 2 GiB target
	volumeCR.Spec.StripeWidth = 1
	volumeCR.Spec.NVMEoFNamespaceIDs = []uint32{1, 2}
	volumeCR.Status.Phase = k8s.PhaseExpanding
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: "node-a", PartitionUUID: "uuid-old", State: k8s.StateSynced, Size: *resource.NewQuantity(1<<30, resource.BinarySI)},
		{NodeID: "node-a", PartitionUUID: "uuid-new", State: k8s.StateCreated, Size: *resource.NewQuantity(2<<30, resource.BinarySI)},
	}

	// nonDeletingCount for node-a = 2, StripeWidth = 1 → 2 > 1 → skip
	err := ExpandRemotePartitions(ctx, nil, volumeCR, nodeinfo.NodeInfo{NodeID: "node-a"}, nodeinfo.NodeInfo{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// Verify no new partitions were added (count stays at 2)
	count := 0
	for _, p := range volumeCR.Status.Partitions {
		if p.NodeID == "node-a" { //nolint:goconst // test value, not worth a constant
			count++
		}
	}
	if count != 2 {
		t.Fatalf("expected 2 partitions for node-a, got %d", count)
	}
}

func TestExpandRemotePartitions_SkipsWhenPartitionAlreadyCorrectSize(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Name = "pvc-test-volume"
	volumeCR.Spec.Capacity = *resource.NewQuantity(1<<30, resource.BinarySI) // 1 GiB target
	volumeCR.Spec.StripeWidth = 1
	volumeCR.Spec.NVMEoFNamespaceIDs = []uint32{1, 2}
	volumeCR.Status.Phase = k8s.PhaseExpanding
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: "node-a", PartitionUUID: "uuid-a", State: k8s.StateSynced, Size: *resource.NewQuantity(1<<30, resource.BinarySI)},
	}

	err := ExpandRemotePartitions(ctx, nil, volumeCR, nodeinfo.NodeInfo{NodeID: "node-a"}, nodeinfo.NodeInfo{})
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

func TestExpandRemotePartitions_CreatesExpansionPartition(t *testing.T) { //nolint:paralleltest,funlen // gomonkey, test setup
	ctx := context.Background()
	k8sClient := &k8s.Client{}

	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Name = "pvc-test-expand"
	volumeCR.Spec.Capacity = *resource.NewQuantity(2<<30, resource.BinarySI) // 2 GiB target
	volumeCR.Spec.StripeWidth = 1
	volumeCR.Spec.SectorSize = 4096
	volumeCR.Spec.NVMEoFNamespaceIDs = []uint32{1, 2}
	volumeCR.Status.Phase = k8s.PhaseExpanding
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: "node-a", PartitionUUID: "77777701-aaaa-44a4-9b2a-07d927c803a7", State: k8s.StateSynced, Size: *resource.NewQuantity(1<<30, resource.BinarySI), NVMEoFNamespaceID: 1},
	}

	patches := gomonkey.NewPatches()

	// FindPartitionsByVolumeID: return only the old partition (no existing expansion on disk)
	patches.ApplyFunc(volumeid.FindPartitionsByVolumeID,
		func(_ context.Context, _ string) ([]blkid.DeviceInfo, error) {
			return []blkid.DeviceInfo{
				{Name: "nvme0n1p3", PartitionUUID: "77777701-aaaa-44a4-9b2a-07d927c803a7", Size: 1 << 30, ParentName: "nvme0n1"},
			}, nil
		})

	// selectAvailableDevices: return a device with enough space, and assert the
	// volume's sector size is threaded through (regression guard for the arg).
	patches.ApplyFunc(selectAvailableDevices,
		func(_ context.Context, _ nodeinfo.NodeInfo, _ uint64, _ []blkid.DeviceInfo, _ bool, sectorSize uint16) ([]meshstorv1.MeshStorNodeDevice, error) {
			if sectorSize != volumeCR.Spec.SectorSize {
				t.Fatalf("selectAvailableDevices got sectorSize=%d, want %d", sectorSize, volumeCR.Spec.SectorSize)
			}

			return []meshstorv1.MeshStorNodeDevice{
				{Spec: meshstorv1.MeshStorNodeDeviceSpec{Device: "nvme0n1"}},
			}, nil
		})

	// createPartitionsOnDevices: return a new expansion partition
	patches.ApplyFunc(createPartitionsOnDevices,
		func(_ context.Context, _ string, _ string, _ []meshstorv1.MeshStorNodeDevice, _ uint64, _ []blkid.DeviceInfo, _ int, _ bool, _ int) ([]blkid.DeviceInfo, error) {
			return []blkid.DeviceInfo{
				{Name: "nvme0n1p5", PartitionUUID: "uuid-new", Size: 2 << 30, ParentName: "nvme0n1"},
			}, nil
		})

	// GrowPartition: fail so we fall through to create-new-partition path
	patches.ApplyFunc(goparted.GrowPartition,
		func(_ context.Context, _ string, _ string, _ uint64) error {
			return goparted.ErrNoSuitableFreeRegionFound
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
				Size:          *resource.NewQuantity(sizeBytes, resource.BinarySI),
			})

			return volumeCR, nil
		})

	t.Cleanup(patches.Reset)

	err := ExpandRemotePartitions(ctx, k8sClient, volumeCR, nodeinfo.NodeInfo{NodeID: "node-a"}, nodeinfo.NodeInfo{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if capturedState != k8s.StateCreated {
		t.Fatalf("expected state %s, got %s", k8s.StateCreated, capturedState)
	}
	if capturedUUID != "uuid-new" {
		t.Fatalf("expected UUID uuid-new, got %s", capturedUUID)
	}
	if capturedSize != 2<<30 {
		t.Fatalf("expected size %d, got %d", 2<<30, capturedSize)
	}
}

func TestExpandRemotePartitions_FindsExistingPartitionOnDisk(t *testing.T) { //nolint:paralleltest // gomonkey
	ctx := context.Background()
	k8sClient := &k8s.Client{}

	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Name = "pvc-test-findorcreate"
	volumeCR.Spec.Capacity = *resource.NewQuantity(2<<30, resource.BinarySI)
	volumeCR.Spec.StripeWidth = 1
	volumeCR.Spec.NVMEoFNamespaceIDs = []uint32{1, 2}
	volumeCR.Status.Phase = k8s.PhaseExpanding
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: "node-a", PartitionUUID: "77777701-aaaa-44a4-9b2a-07d927c803a7", State: k8s.StateSynced, Size: *resource.NewQuantity(1<<30, resource.BinarySI), NVMEoFNamespaceID: 1},
	}

	patches := gomonkey.NewPatches()

	// FindPartitionsByVolumeID: return old + existing expansion partition on disk
	patches.ApplyFunc(volumeid.FindPartitionsByVolumeID,
		func(_ context.Context, _ string) ([]blkid.DeviceInfo, error) {
			return []blkid.DeviceInfo{
				{Name: "nvme0n1p3", PartitionUUID: "77777701-aaaa-44a4-9b2a-07d927c803a7", Size: 1 << 30, ParentName: "nvme0n1"},
				{Name: "nvme0n1p5", PartitionUUID: "77777701-bbbb-44a4-9b2a-07d927c803a7", Size: 2 << 30, ParentName: "nvme0n1"},
			}, nil
		})

	// GrowPartition: fail so we fall through to create-new-partition path
	patches.ApplyFunc(goparted.GrowPartition,
		func(_ context.Context, _ string, _ string, _ uint64) error {
			return goparted.ErrNoSuitableFreeRegionFound
		})

	var capturedUUID string
	patches.ApplyMethodFunc(k8sClient, "UpdateVolumeLocalPartition",
		func(_ context.Context, volumeCR *meshstorv1.MeshStorVolume, nodeID string, partitionUUID string, state string, sizeBytes int64) (*meshstorv1.MeshStorVolume, error) {
			capturedUUID = partitionUUID
			volumeCR.Status.Partitions = append(volumeCR.Status.Partitions, meshstorv1.MeshStorVolumePartition{
				NodeID:        nodeID,
				PartitionUUID: partitionUUID,
				State:         state,
				Size:          *resource.NewQuantity(sizeBytes, resource.BinarySI),
			})

			return volumeCR, nil
		})
	t.Cleanup(patches.Reset)

	err := ExpandRemotePartitions(ctx, k8sClient, volumeCR, nodeinfo.NodeInfo{NodeID: "node-a"}, nodeinfo.NodeInfo{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if capturedUUID != "77777701-bbbb-44a4-9b2a-07d927c803a7" {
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
				{NodeID: "node-a", State: k8s.StateCreated},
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

func TestTryGrowPartition_GrowSucceeds(t *testing.T) { //nolint:paralleltest,funlen // gomonkey
	ctx := context.Background()
	k8sClient := &k8s.Client{}

	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Name = "pvc-test-grow"
	volumeCR.Status.NodeName = "consumer-node"

	partition := meshstorv1.MeshStorVolumePartition{
		NodeID:            "node-a",
		PartitionUUID:     "uuid-old",
		State:             k8s.StateSynced,
		Size:              *resource.NewQuantity(1<<30, resource.BinarySI),
		NVMEoFNamespaceID: 1,
	}

	localNode := nodeinfo.NodeInfo{
		NodeID:       "node-a",
		TCPAddresses: "10.0.0.1",
	}
	remoteNode := nodeinfo.NodeInfo{
		NodeID:       "consumer-node",
		TCPAddresses: "10.0.0.2",
	}

	patches := gomonkey.NewPatches()

	patches.ApplyFunc(volumeid.FindPartitionsByVolumeID,
		func(_ context.Context, _ string) ([]blkid.DeviceInfo, error) {
			return []blkid.DeviceInfo{
				{Name: "nvme0n1p3", PartitionUUID: "uuid-old", Size: 1 << 30, ParentName: "nvme0n1"},
			}, nil
		})

	var growCalled bool
	patches.ApplyFunc(goparted.GrowPartition,
		func(_ context.Context, deviceName string, partitionUUID string, _ uint64) error {
			growCalled = true
			if deviceName != "nvme0n1" {
				t.Fatalf("expected deviceName nvme0n1, got %s", deviceName)
			}
			if partitionUUID != "uuid-old" { //nolint:goconst // test fixture string
				t.Fatalf("expected partitionUUID uuid-old, got %s", partitionUUID)
			}

			return nil
		})

	var reenableCalled bool
	patches.ApplyFunc(nvmeof.ReenablePartitionExport,
		func(partition nvmeof.Partition, localNodeID string) error {
			reenableCalled = true
			if partition.PartitionUUID != "uuid-old" {
				t.Fatalf("expected PartitionUUID uuid-old, got %s", partition.PartitionUUID)
			}
			if partition.RemoteNodeID != "consumer-node" {
				t.Fatalf("expected RemoteNodeID consumer-node, got %s", partition.RemoteNodeID)
			}
			if localNodeID != "node-a" {
				t.Fatalf("expected localNodeID node-a, got %s", localNodeID)
			}

			return nil
		})

	var updatedSize int64
	patches.ApplyMethodFunc(k8sClient, "UpdatePartitionSize",
		func(_ context.Context, _ *meshstorv1.MeshStorVolume, _ string, sizeBytes int64) error {
			updatedSize = sizeBytes

			return nil
		})

	t.Cleanup(patches.Reset)

	grown, err := tryGrowPartition(ctx, k8sClient, volumeCR, partition, 2<<30, localNode, remoteNode)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !grown {
		t.Fatal("expected grown=true")
	}
	if !growCalled {
		t.Fatal("GrowPartition was not called")
	}
	if !reenableCalled {
		t.Fatal("ReenablePartitionExport was not called")
	}
	if updatedSize != 2<<30 {
		t.Fatalf("expected updated size %d, got %d", 2<<30, updatedSize)
	}
}

func TestTryGrowPartition_GrowFails(t *testing.T) { //nolint:paralleltest // gomonkey
	ctx := context.Background()

	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Name = "pvc-test-grow-fail"

	partition := meshstorv1.MeshStorVolumePartition{
		NodeID:        "node-a",
		PartitionUUID: "uuid-old",
		State:         k8s.StateSynced,
		Size:          *resource.NewQuantity(1<<30, resource.BinarySI),
	}

	patches := gomonkey.NewPatches()

	patches.ApplyFunc(volumeid.FindPartitionsByVolumeID,
		func(_ context.Context, _ string) ([]blkid.DeviceInfo, error) {
			return []blkid.DeviceInfo{
				{Name: "nvme0n1p3", PartitionUUID: "uuid-old", Size: 1 << 30, ParentName: "nvme0n1"},
			}, nil
		})

	patches.ApplyFunc(goparted.GrowPartition,
		func(_ context.Context, _ string, _ string, _ uint64) error {
			return goparted.ErrNoSuitableFreeRegionFound
		})

	t.Cleanup(patches.Reset)

	grown, err := tryGrowPartition(ctx, nil, volumeCR, partition, 2<<30, nodeinfo.NodeInfo{NodeID: "node-a"}, nodeinfo.NodeInfo{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if grown {
		t.Fatal("expected grown=false when GrowPartition fails")
	}
}

func TestTryGrowPartition_PartitionNotOnDisk(t *testing.T) { //nolint:paralleltest // gomonkey
	ctx := context.Background()

	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Name = "pvc-test-not-on-disk"

	partition := meshstorv1.MeshStorVolumePartition{
		NodeID:        "node-a",
		PartitionUUID: "uuid-missing",
		State:         k8s.StateSynced,
		Size:          *resource.NewQuantity(1<<30, resource.BinarySI),
	}

	patches := gomonkey.NewPatches()
	patches.ApplyFunc(volumeid.FindPartitionsByVolumeID,
		func(_ context.Context, _ string) ([]blkid.DeviceInfo, error) {
			return []blkid.DeviceInfo{
				{Name: "nvme0n1p3", PartitionUUID: "uuid-other", Size: 1 << 30, ParentName: "nvme0n1"},
			}, nil
		})
	t.Cleanup(patches.Reset)

	grown, err := tryGrowPartition(ctx, nil, volumeCR, partition, 2<<30, nodeinfo.NodeInfo{NodeID: "node-a"}, nodeinfo.NodeInfo{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if grown {
		t.Fatal("expected grown=false when partition not found on disk")
	}
}
