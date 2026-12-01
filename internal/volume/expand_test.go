// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume //nolint:testpackage // tests unexported functions

import (
	"context"
	"math/rand/v2"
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

func TestExpandRemotePartitions_SkipsWhenSlotAtTargetOnDisk(t *testing.T) { //nolint:paralleltest // gomonkey
	ctx := context.Background()
	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Name = "pvc-test-volume"
	volumeCR.Spec.Capacity = *resource.NewQuantity(1<<30, resource.BinarySI) // 1 GiB target
	volumeCR.Spec.StripeWidth = 1
	volumeCR.Spec.NVMEoFNamespaceIDs = []uint32{1, 2}
	volumeCR.Status.Phase = k8s.PhaseExpanding
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: "node-a", PartitionUUID: "77777701-aaaa-44a4-9b2a-07d927c803a7", State: k8s.StateSynced, Size: *resource.NewQuantity(1<<30, resource.BinarySI), NVMEoFNamespaceID: 1},
	}

	patches := gomonkey.NewPatches()
	patches.ApplyFunc(volumeid.FindPartitionsByVolumeID,
		func(_ context.Context, _ string) ([]blkid.DeviceInfo, error) {
			return []blkid.DeviceInfo{
				{Name: "nvme0n1p3", PartitionUUID: "77777701-aaaa-44a4-9b2a-07d927c803a7", Size: 1 << 30, ParentName: "nvme0n1"},
			}, nil
		})
	createCalled := false
	patches.ApplyFunc(createExpansionPartition,
		func(_ context.Context, _ *meshstorv1.MeshStorVolume, _ nodeinfo.NodeInfo, _ []blkid.DeviceInfo, _ uint64, _ int) (*blkid.DeviceInfo, error) {
			createCalled = true
			return nil, nil //nolint:nilnil // test stub
		})
	t.Cleanup(patches.Reset)

	err := ExpandRemotePartitions(ctx, nil, volumeCR, nodeinfo.NodeInfo{NodeID: "node-a"}, nodeinfo.NodeInfo{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if createCalled {
		t.Fatal("createExpansionPartition must NOT be called when the slot is at target on disk")
	}
}

func TestExpandRemotePartitions_SkipsWhenPartitionAlreadyCorrectSize(t *testing.T) { //nolint:paralleltest // gomonkey
	ctx := context.Background()
	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Name = "pvc-test-volume"
	volumeCR.Spec.Capacity = *resource.NewQuantity(1<<30, resource.BinarySI) // 1 GiB target
	volumeCR.Spec.StripeWidth = 1
	volumeCR.Spec.NVMEoFNamespaceIDs = []uint32{1, 2}
	volumeCR.Status.Phase = k8s.PhaseExpanding
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: "node-a", PartitionUUID: "77777701-aaaa-44a4-9b2a-07d927c803a7", State: k8s.StateSynced, Size: *resource.NewQuantity(1<<30, resource.BinarySI), NVMEoFNamespaceID: 1},
	}

	// The single slot is already at target on disk, and the CR entry already
	// records it at target with a matching UUID, so neither pass acts.
	patches := gomonkey.NewPatches()
	patches.ApplyFunc(volumeid.FindPartitionsByVolumeID,
		func(_ context.Context, _ string) ([]blkid.DeviceInfo, error) {
			return []blkid.DeviceInfo{
				{Name: "nvme0n1p3", PartitionUUID: "77777701-aaaa-44a4-9b2a-07d927c803a7", Size: 1 << 30, ParentName: "nvme0n1"},
			}, nil
		})
	t.Cleanup(patches.Reset)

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

	// FindPartitionsByVolumeID: before the create, only the undersized original
	// is on disk; after createPartitionsOnDevices runs, the re-read (Pass 2)
	// also sees the freshly staged at-target spare so it can be registered.
	created := false
	patches.ApplyFunc(volumeid.FindPartitionsByVolumeID,
		func(_ context.Context, _ string) ([]blkid.DeviceInfo, error) {
			disk := []blkid.DeviceInfo{
				{Name: "nvme0n1p3", PartitionUUID: "77777701-aaaa-44a4-9b2a-07d927c803a7", Size: 1 << 30, ParentName: "nvme0n1"},
			}
			if created {
				disk = append(disk, blkid.DeviceInfo{Name: "nvme0n1p5", PartitionUUID: "uuid-new", Size: 2 << 30, ParentName: "nvme0n1"})
			}

			return disk, nil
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
		func(
			_ context.Context, _ string, _ string, _ []meshstorv1.MeshStorNodeDevice, _ uint64, _ []blkid.DeviceInfo, _ int, _ bool, _ int, _ []meshstorv1.MeshStorVolumePartition,
		) ([]blkid.DeviceInfo, error) {
			created = true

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

	var revalidateCalled bool
	patches.ApplyFunc(nvmeof.RevalidatePartitionExportSize,
		func(partition nvmeof.Partition, localNodeID string) error {
			revalidateCalled = true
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
	if !revalidateCalled {
		t.Fatal("RevalidatePartitionExportSize was not called")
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

// TestExpandRemotePartitions_RegistersUnregisteredAtTarget proves the
// provision/register split: an at-target partition that exists on disk but is
// NOT yet in the CR must be registered by Pass 2, even though Pass 1's
// slotsNeedingExpansion sees the slot as already satisfied (so no second create).
func TestExpandRemotePartitions_RegistersUnregisteredAtTarget(t *testing.T) { //nolint:paralleltest // gomonkey
	ctx := context.Background()
	k8sClient := &k8s.Client{}

	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Name = "pvc-test-register"
	volumeCR.Spec.Capacity = *resource.NewQuantity(2<<30, resource.BinarySI)
	volumeCR.Spec.StripeWidth = 1
	volumeCR.Spec.NVMEoFNamespaceIDs = []uint32{1, 2}
	volumeCR.Status.Phase = k8s.PhaseExpanding
	// CR still only knows the old undersized partition.
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: "node-a", PartitionUUID: "77777701-aaaa-44a4-9b2a-07d927c803a7", State: k8s.StateSynced, Size: *resource.NewQuantity(1<<30, resource.BinarySI), NVMEoFNamespaceID: 1},
	}

	patches := gomonkey.NewPatches()
	// Disk shows old undersized + a NEW at-target spare not yet in the CR.
	patches.ApplyFunc(volumeid.FindPartitionsByVolumeID,
		func(_ context.Context, _ string) ([]blkid.DeviceInfo, error) {
			return []blkid.DeviceInfo{
				{Name: "nvme0n1p3", PartitionUUID: "77777701-aaaa-44a4-9b2a-07d927c803a7", Size: 1 << 30, ParentName: "nvme0n1"},
				{Name: "nvme0n1p5", PartitionUUID: "77777701-bbbb-44a4-9b2a-07d927c803a7", Size: 2 << 30, ParentName: "nvme0n1"},
			}, nil
		})
	createCalled := false
	patches.ApplyFunc(createExpansionPartition,
		func(_ context.Context, _ *meshstorv1.MeshStorVolume, _ nodeinfo.NodeInfo, _ []blkid.DeviceInfo, _ uint64, _ int) (*blkid.DeviceInfo, error) {
			createCalled = true
			return nil, nil //nolint:nilnil // test stub
		})
	var capturedUUID string
	patches.ApplyMethodFunc(k8sClient, "UpdateVolumeLocalPartition",
		func(_ context.Context, volumeCR *meshstorv1.MeshStorVolume, nodeID string, partitionUUID string, state string, sizeBytes int64) (*meshstorv1.MeshStorVolume, error) {
			capturedUUID = partitionUUID
			volumeCR.Status.Partitions = append(volumeCR.Status.Partitions, meshstorv1.MeshStorVolumePartition{
				NodeID: nodeID, PartitionUUID: partitionUUID, State: state, Size: *resource.NewQuantity(sizeBytes, resource.BinarySI),
			})

			return volumeCR, nil
		})
	t.Cleanup(patches.Reset)

	err := ExpandRemotePartitions(ctx, k8sClient, volumeCR, nodeinfo.NodeInfo{NodeID: "node-a"}, nodeinfo.NodeInfo{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if createCalled {
		t.Fatal("no create expected: an at-target partition for the slot already exists on disk")
	}
	if capturedUUID != "77777701-bbbb-44a4-9b2a-07d927c803a7" {
		t.Fatalf("expected the unregistered at-target partition to be registered, got %q", capturedUUID)
	}
}

// TestExpandRemotePartitions_RegistersCreatingSpare proves the register sweep
// records an at-target spare whose media still reads CREATING as Creating,
// not Created: the slot says the spare is not zeroed until its worker promotes it.
func TestExpandRemotePartitions_RegistersCreatingSpare(t *testing.T) { //nolint:paralleltest // gomonkey
	ctx := context.Background()
	k8sClient := &k8s.Client{}

	const spareUUID = "77777701-bbbb-44a4-9b2a-07d927c803a7"
	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Name = "pvc-test-register-creating"
	volumeCR.Spec.Capacity = *resource.NewQuantity(2<<30, resource.BinarySI)
	volumeCR.Spec.StripeWidth = 1
	volumeCR.Spec.NVMEoFNamespaceIDs = []uint32{1, 2}
	volumeCR.Status.Phase = k8s.PhaseExpanding
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: "node-a", PartitionUUID: "77777701-aaaa-44a4-9b2a-07d927c803a7", State: k8s.StateSynced, Size: *resource.NewQuantity(1<<30, resource.BinarySI), NVMEoFNamespaceID: 1},
	}

	patches := gomonkey.NewPatches()
	// Disk shows the old undersized member and an at-target spare not zeroed yet.
	patches.ApplyFunc(volumeid.FindPartitionsByVolumeID,
		func(_ context.Context, _ string) ([]blkid.DeviceInfo, error) {
			return []blkid.DeviceInfo{
				{Name: "nvme0n1p3", PartitionUUID: "77777701-aaaa-44a4-9b2a-07d927c803a7", Size: 1 << 30, ParentName: "nvme0n1"},
				{Name: "nvme0n1p5", PartitionUUID: spareUUID, Size: 2 << 30, ParentName: "nvme0n1", PartitionType: blkid.CreatingPartitionType},
			}, nil
		})
	createCalled := false
	patches.ApplyFunc(createExpansionPartition,
		func(_ context.Context, _ *meshstorv1.MeshStorVolume, _ nodeinfo.NodeInfo, _ []blkid.DeviceInfo, _ uint64, _ int) (*blkid.DeviceInfo, error) {
			createCalled = true
			return nil, nil //nolint:nilnil // test stub
		})
	var capturedUUID string
	var capturedState string
	patches.ApplyMethodFunc(k8sClient, "UpdateVolumeLocalPartition",
		func(_ context.Context, volumeCR *meshstorv1.MeshStorVolume, nodeID string, partitionUUID string, state string, sizeBytes int64) (*meshstorv1.MeshStorVolume, error) {
			capturedUUID = partitionUUID
			capturedState = state
			volumeCR.Status.Partitions = append(volumeCR.Status.Partitions, meshstorv1.MeshStorVolumePartition{
				NodeID: nodeID, PartitionUUID: partitionUUID, State: state, Size: *resource.NewQuantity(sizeBytes, resource.BinarySI),
			})

			return volumeCR, nil
		})
	t.Cleanup(patches.Reset)

	err := ExpandRemotePartitions(ctx, k8sClient, volumeCR, nodeinfo.NodeInfo{NodeID: "node-a"}, nodeinfo.NodeInfo{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if createCalled {
		t.Fatal("no create expected: an at-target partition for the slot already exists on disk")
	}
	if capturedUUID != spareUUID {
		t.Fatalf("expected the CREATING spare %s to be registered, got %q", spareUUID, capturedUUID)
	}
	if capturedState != k8s.StateCreating {
		t.Fatalf("expected a CREATING spare to register as %s, got %q", k8s.StateCreating, capturedState)
	}
}

// TestExpandRemotePartitions_DoesNotReviveDeletingPartition proves the
// register sweep never flips a StateDeleting partition back to StateCreated:
// an at-target on-disk partition whose only CR entry is StateDeleting must be
// left alone (the reconciler is removing it), not revived/re-exported.
func TestExpandRemotePartitions_DoesNotReviveDeletingPartition(t *testing.T) { //nolint:paralleltest // gomonkey
	ctx := context.Background()
	k8sClient := &k8s.Client{}

	const deletingUUID = "77777701-aaaa-44a4-9b2a-07d927c803a7"
	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Name = "pvc-test-no-revive"
	volumeCR.Spec.Capacity = *resource.NewQuantity(2<<30, resource.BinarySI)
	volumeCR.Spec.StripeWidth = 1
	volumeCR.Spec.NVMEoFNamespaceIDs = []uint32{1, 2}
	volumeCR.Status.Phase = k8s.PhaseExpanding
	// The slot's only CR entry is StateDeleting (at target size).
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: "node-a", PartitionUUID: deletingUUID, State: k8s.StateDeleting, Size: *resource.NewQuantity(2<<30, resource.BinarySI), NVMEoFNamespaceID: 1},
	}

	patches := gomonkey.NewPatches()
	// Disk still shows the at-target partition (physical removal not done yet).
	patches.ApplyFunc(volumeid.FindPartitionsByVolumeID,
		func(_ context.Context, _ string) ([]blkid.DeviceInfo, error) {
			return []blkid.DeviceInfo{
				{Name: "nvme0n1p3", PartitionUUID: deletingUUID, Size: 2 << 30, ParentName: "nvme0n1"},
			}, nil
		})
	// Stub staging so we isolate the revival concern (the slot will look
	// "needing" once the deleting partition is filtered out of Pass 1).
	patches.ApplyFunc(findOrStageExpansionSpare,
		func(_ context.Context, _ SplitBrainClient, _ *meshstorv1.MeshStorVolume, _ nodeinfo.NodeInfo, _ uint64, _ int) (*blkid.DeviceInfo, error) {
			return nil, nil //nolint:nilnil // test stub: do not create in this test
		})
	revived := false
	patches.ApplyMethodFunc(k8sClient, "UpdateVolumeLocalPartition",
		func(_ context.Context, volumeCR *meshstorv1.MeshStorVolume, _ string, partitionUUID string, state string, _ int64) (*meshstorv1.MeshStorVolume, error) {
			if partitionUUID == deletingUUID && state == k8s.StateCreated {
				revived = true
			}

			return volumeCR, nil
		})
	t.Cleanup(patches.Reset)

	err := ExpandRemotePartitions(ctx, k8sClient, volumeCR, nodeinfo.NodeInfo{NodeID: "node-a"}, nodeinfo.NodeInfo{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if revived {
		t.Fatal("StateDeleting partition was revived to StateCreated — must never happen")
	}
}

// TestFindOrStageExpansionSpare_SkipsDeletingCandidate proves the shared spare
// finder never reuses an on-disk partition whose CR entry is StateDeleting — it
// creates a fresh one instead. Otherwise the owner would AddMember a being-
// deleted partition into the live array.
func TestFindOrStageExpansionSpare_SkipsDeletingCandidate(t *testing.T) { //nolint:paralleltest // gomonkey
	ctx := context.Background()

	const deletingUUID = "77777701-aaaa-44a4-9b2a-07d927c803a7"
	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Name = "pvc-test-skip-deleting"
	volumeCR.Spec.StripeWidth = 1
	volumeCR.Spec.NVMEoFNamespaceIDs = []uint32{1, 2}
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: "node-a", PartitionUUID: deletingUUID, State: k8s.StateDeleting, Size: *resource.NewQuantity(2<<30, resource.BinarySI), NVMEoFNamespaceID: 1},
	}

	patches := gomonkey.NewPatches()
	// Disk shows the at-target same-YY (01) partition that is being deleted.
	patches.ApplyFunc(volumeid.FindPartitionsByVolumeID,
		func(_ context.Context, _ string) ([]blkid.DeviceInfo, error) {
			return []blkid.DeviceInfo{
				{Name: "nvme0n1p3", PartitionUUID: deletingUUID, Size: 2 << 30, ParentName: "nvme0n1"},
			}, nil
		})
	createCalled := false
	patches.ApplyFunc(createExpansionPartition,
		func(_ context.Context, _ *meshstorv1.MeshStorVolume, _ nodeinfo.NodeInfo, _ []blkid.DeviceInfo, _ uint64, _ int) (*blkid.DeviceInfo, error) {
			createCalled = true

			return &blkid.DeviceInfo{Name: "nvme0n1p5", PartitionUUID: "77777701-bbbb-44a4-9b2a-07d927c803a7", Size: 2 << 30}, nil
		})
	t.Cleanup(patches.Reset)

	spare, err := findOrStageExpansionSpare(ctx, &fakeSplitBrainClient{volumeCR: volumeCR}, volumeCR, nodeinfo.NodeInfo{NodeID: "node-a"}, 2<<30, 1)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !createCalled {
		t.Fatal("expected createExpansionPartition to be called — the deleting candidate must not be reused")
	}
	if spare == nil || spare.PartitionUUID == deletingUUID {
		t.Fatalf("findOrStageExpansionSpare returned the deleting candidate %v — must create a fresh one", spare)
	}
}

// TestFindOrStageExpansionSpare_QuarantinedIsNotReused: the quarantined u1 has
// the slot's YY and room enough, but reusing it would put the split-brain copy
// back into the md array. A new spare is staged, and its placement never sees u1.
func TestFindOrStageExpansionSpare_QuarantinedIsNotReused(t *testing.T) { //nolint:paralleltest // gomonkey
	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Name = quarantineVolume
	volumeCR.Spec.StripeWidth = 1
	volumeCR.Status.QuarantinedPartitions = []meshstorv1.MeshStorVolumePartition{quarantineRecord(quarantineNode, quarantineU1)}

	patches := gomonkey.NewPatches()
	patches.ApplyFunc(volumeid.FindPartitionsByVolumeID,
		func(_ context.Context, _ string) ([]blkid.DeviceInfo, error) {
			return []blkid.DeviceInfo{quarantinePartition("nvme0n1p1", quarantineU1)}, nil
		})
	var placedAmong []blkid.DeviceInfo
	createCalled := false
	patches.ApplyFunc(createExpansionPartition,
		func(_ context.Context, _ *meshstorv1.MeshStorVolume, _ nodeinfo.NodeInfo, existing []blkid.DeviceInfo, _ uint64, _ int) (*blkid.DeviceInfo, error) {
			createCalled = true
			placedAmong = existing

			return &blkid.DeviceInfo{Name: "nvme0n1p2", PartitionUUID: "77777701-bbbb-44a4-9b2a-07d927c803a7", Size: 2 << 30}, nil
		})
	t.Cleanup(patches.Reset)

	spare, err := findOrStageExpansionSpare(context.Background(), &fakeSplitBrainClient{volumeCR: volumeCR}, volumeCR, nodeinfo.NodeInfo{NodeID: quarantineNode}, 2<<30, 1)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !createCalled || spare == nil || spare.PartitionUUID == quarantineU1 {
		t.Fatalf("spare = %+v (created %v), want a new spare, never u1", spare, createCalled)
	}
	if len(placedAmong) != 0 {
		t.Fatalf("placement saw %v, want no partition: u1 is dropped from the scan", partitionUUIDsOf(placedAmong))
	}
}

// TestCreateExpansionPartition_AvoidsAnotherNodesQuarantinedUUID: the spare's
// first draw rebuilds the UUID of node-b's quarantined partition. The freshness
// gate matches a record by UUID alone, so the spare takes the second draw.
func TestCreateExpansionPartition_AvoidsAnotherNodesQuarantinedUUID(t *testing.T) { //nolint:paralleltest // gomonkey
	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Name = quarantineVolume
	volumeCR.Spec.StripeWidth = 1
	volumeCR.Status.QuarantinedPartitions = []meshstorv1.MeshStorVolumePartition{quarantineRecord("node-b", quarantineU1)}
	localNode := nodeinfo.NodeInfo{
		NodeID:             quarantineNode,
		PreSelectedDevices: []meshstorv1.MeshStorNodeDevice{{Spec: meshstorv1.MeshStorNodeDeviceSpec{Device: "nvme0n1"}}},
	}

	draws := []uint32{0x1111, 0x5555}
	patches := gomonkey.ApplyFunc(rand.Uint32, func() uint32 {
		draw := draws[0]
		draws = draws[min(1, len(draws)-1):]

		return draw
	})
	patches.ApplyFunc(goparted.CreatePartition,
		func(_ context.Context, deviceName string, partitionUUID string, _ string, sizeBytes uint64) (*blkid.DeviceInfo, error) {
			return &blkid.DeviceInfo{Name: deviceName + "p2", ParentName: deviceName, PartitionUUID: partitionUUID, Size: sizeBytes}, nil
		})
	t.Cleanup(patches.Reset)

	spare, err := createExpansionPartition(context.Background(), volumeCR, localNode, nil, 2<<30, 1)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if spare.PartitionUUID != "77777701-5555-44a4-9b2a-07d927c803a7" {
		t.Fatalf("spare UUID = %s, want the second draw: the first is node-b's quarantined UUID", spare.PartitionUUID)
	}
}
