// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/network"
	"github.com/meshstor/meshstor-csi/internal/volume"
	"github.com/meshstor/meshstor-csi/internal/volumeid"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

const testLocalNodeID = "local-node"

func TestGetVolumeCustomResourceByPartitionUUID(t *testing.T) {
	t.Parallel()

	volumeResource := meshstorv1.MeshStorVolume{
		ObjectMeta: metav1.ObjectMeta{
			Name: "volume-one",
		},
		Spec: meshstorv1.MeshStorVolumeSpec{
			NVMEoFNamespaceIDs: []uint32{7},
		},
		Status: meshstorv1.MeshStorVolumeStatus{
			NodeName: "local-node",
			Partitions: []meshstorv1.MeshStorVolumePartition{
				{
					NodeID:        "remote-node",
					PartitionUUID: "partition-uuid",
					State:         k8s.StateSynced,
				},
			},
		},
	}

	qualifiedName := fmt.Sprintf("%s:%s:%s:%s", blkid.NVMEoFSubsystemPrefix, network.TransportTCP, "remote-node", "local-node")
	devicePartition := blkid.DeviceInfo{
		PartitionUUID:       "partition-uuid",
		NVMEoFNamespaceID:   7,
		NVMEoFQualifiedName: qualifiedName,
	}

	volumeResourceResult, err := volume.FindVolumeCRByPartitionUUID(devicePartition, "local-node", []meshstorv1.MeshStorVolume{volumeResource})
	if err != nil {
		t.Fatalf("FindVolumeCRByPartitionUUID returned error: %v", err)
	}
	if volumeResourceResult == nil {
		t.Fatal("FindVolumeCRByPartitionUUID returned nil volume resource")
	}
	if volumeResourceResult.GetName() != volumeResource.GetName() {
		t.Fatalf("volume name=%q, want %q", volumeResourceResult.GetName(), volumeResource.GetName())
	}
	if volumeResourceResult.Status.NodeName != volumeResource.Status.NodeName {
		t.Fatalf("node name=%q, want %q", volumeResourceResult.Status.NodeName, volumeResource.Status.NodeName)
	}

	nonMatchingQualifiedName := fmt.Sprintf("%s:%s:%s:%s", blkid.NVMEoFSubsystemPrefix, network.TransportTCP, "other-node", "local-node")
	nonMatchingPartition := blkid.DeviceInfo{
		PartitionUUID:       "partition-uuid",
		NVMEoFNamespaceID:   7,
		NVMEoFQualifiedName: nonMatchingQualifiedName,
	}

	volumeResourceResult, err = volume.FindVolumeCRByPartitionUUID(nonMatchingPartition, "local-node", []meshstorv1.MeshStorVolume{volumeResource})
	if err == nil {
		t.Fatal("FindVolumeCRByPartitionUUID expected error, got nil")
	}
	if !errors.Is(err, volume.ErrVolumeCRNotFound) {
		t.Fatalf("FindVolumeCRByPartitionUUID error=%v, want ErrVolumeCRNotFound", err)
	}
	if volumeResourceResult != nil {
		t.Fatal("FindVolumeCRByPartitionUUID expected nil volume resource")
	}
}

func TestIntegrateEmptyPartitions_AddsSparesWhenMemberUndersized(t *testing.T) { //nolint:paralleltest,funlen // gomonkey, test setup
	ctx := context.Background()
	localNodeID := testLocalNodeID
	formattedAt := metav1.Time{Time: time.Now()}

	qualifiedName := fmt.Sprintf("%s:%s:%s:%s", blkid.NVMEoFSubsystemPrefix, network.TransportTCP, "remote-node", localNodeID)
	volumeCR := meshstorv1.MeshStorVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "pvc-expand-test"},
		Spec: meshstorv1.MeshStorVolumeSpec{
			Capacity:           *resource.NewQuantity(2<<30, resource.BinarySI),
			ReplicaCount:       2,
			StripeWidth:        1,
			NVMEoFNamespaceIDs: []uint32{1, 2, 3, 4},
			FormattedAt:        &formattedAt,
		},
		Status: meshstorv1.MeshStorVolumeStatus{
			Phase:    k8s.PhaseExpanding,
			NodeName: localNodeID,
			Partitions: []meshstorv1.MeshStorVolumePartition{
				{NodeID: "remote-node", PartitionUUID: "uuid-old", State: k8s.StateSynced, NVMEoFNamespaceID: 1},
				{NodeID: "remote-node", PartitionUUID: "uuid-new", State: k8s.StateCreated, NVMEoFNamespaceID: 2},
			},
		},
	}
	volumeCRs := []meshstorv1.MeshStorVolume{volumeCR}

	mdDeviceUUID := volumeid.GetMDDeviceUUID("pvc-expand-test")
	healthyMDDevices := map[string]blkid.DeviceInfo{
		mdDeviceUUID: {
			Name:   "md0",
			MDUUID: mdDeviceUUID,
			MDMembers: map[string]string{
				"nvme0n1p3": "in_sync",
				"nvme1n1":   "in_sync",
			},
			MDState:  "active",
			MDAction: "idle",
		},
	}

	// One local member undersized — drives the add-as-spare branch.
	devices := []blkid.DeviceInfo{
		{Name: "nvme0n1p3", Size: 1 << 30, MDState: "in_sync"},
		{Name: "nvme1n1", Size: 2 << 30, MDState: "in_sync"},
	}

	emptyPartitions := []blkid.DeviceInfo{
		{
			Name:                "nvme2n1",
			PartitionUUID:       "uuid-new",
			NVMEoFQualifiedName: qualifiedName,
			NVMEoFNamespaceID:   2,
		},
	}

	var addedPartitions []blkid.DeviceInfo
	patches := gomonkey.NewPatches()
	patches.ApplyFunc(volume.AddPartitionsToMDDevice,
		func(_ context.Context, _ string, _ string, _ string, _ bool, _ []blkid.DeviceInfo, partitions []blkid.DeviceInfo) error {
			addedPartitions = partitions

			return nil
		})
	t.Cleanup(patches.Reset)

	volume.IntegrateEmptyPartitions(ctx, emptyPartitions, localNodeID, volumeCRs, healthyMDDevices, devices)

	if len(addedPartitions) != 1 {
		t.Fatalf("expected 1 partition added, got %d", len(addedPartitions))
	}
	if addedPartitions[0].PartitionUUID != "uuid-new" {
		t.Fatalf("expected uuid-new, got %s", addedPartitions[0].PartitionUUID)
	}
}

func TestIntegrateEmptyPartitions_SkipsWhenAllMembersAtTarget(t *testing.T) { //nolint:paralleltest,funlen // gomonkey, test setup
	ctx := context.Background()
	localNodeID := testLocalNodeID
	formattedAt := metav1.Time{Time: time.Now()}

	qualifiedName := fmt.Sprintf("%s:%s:%s:%s", blkid.NVMEoFSubsystemPrefix, network.TransportTCP, "remote-node", localNodeID)
	volumeCR := meshstorv1.MeshStorVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "pvc-synced-test"},
		Spec: meshstorv1.MeshStorVolumeSpec{
			Capacity:           *resource.NewQuantity(2<<30, resource.BinarySI),
			ReplicaCount:       2,
			StripeWidth:        1,
			NVMEoFNamespaceIDs: []uint32{1, 2},
			FormattedAt:        &formattedAt,
		},
		Status: meshstorv1.MeshStorVolumeStatus{
			Phase:    k8s.PhaseSynced,
			NodeName: localNodeID,
			Partitions: []meshstorv1.MeshStorVolumePartition{
				{NodeID: "remote-node", PartitionUUID: "uuid-a", State: k8s.StateSynced, NVMEoFNamespaceID: 1},
			},
		},
	}
	volumeCRs := []meshstorv1.MeshStorVolume{volumeCR}

	mdDeviceUUID := volumeid.GetMDDeviceUUID("pvc-synced-test")
	healthyMDDevices := map[string]blkid.DeviceInfo{
		mdDeviceUUID: {
			Name:   "md0",
			MDUUID: mdDeviceUUID,
			MDMembers: map[string]string{
				"nvme0n1p3": "in_sync",
				"nvme1n1":   "in_sync",
			},
			MDState:  "active",
			MDAction: "idle",
		},
	}

	// All members at target — nothing to add, regardless of phase.
	devices := []blkid.DeviceInfo{
		{Name: "nvme0n1p3", Size: 2 << 30, MDState: "in_sync"},
		{Name: "nvme1n1", Size: 2 << 30, MDState: "in_sync"},
	}

	emptyPartitions := []blkid.DeviceInfo{
		{
			Name:                "nvme2n1",
			PartitionUUID:       "uuid-extra",
			NVMEoFQualifiedName: qualifiedName,
			NVMEoFNamespaceID:   2,
		},
	}

	addCalled := false
	patches := gomonkey.NewPatches()
	patches.ApplyFunc(volume.AddPartitionsToMDDevice,
		func(_ context.Context, _ string, _ string, _ string, _ bool, _ []blkid.DeviceInfo, _ []blkid.DeviceInfo) error {
			addCalled = true

			return nil
		})
	t.Cleanup(patches.Reset)

	volume.IntegrateEmptyPartitions(ctx, emptyPartitions, localNodeID, volumeCRs, healthyMDDevices, devices)

	if addCalled {
		t.Fatal("expected AddPartitionsToMDDevice to NOT be called when all members at target")
	}
}

func TestIntegrateEmptyPartitions_SelfHealsAfterPhaseFlip(t *testing.T) { //nolint:paralleltest,funlen // gomonkey, test setup
	ctx := context.Background()
	localNodeID := testLocalNodeID
	formattedAt := metav1.Time{Time: time.Now()}

	qualifiedName := fmt.Sprintf("%s:%s:%s:%s", blkid.NVMEoFSubsystemPrefix, network.TransportTCP, "remote-node", localNodeID)
	volumeCR := meshstorv1.MeshStorVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "pvc-phase-flip-test"},
		Spec: meshstorv1.MeshStorVolumeSpec{
			Capacity:           *resource.NewQuantity(2<<30, resource.BinarySI),
			ReplicaCount:       2,
			StripeWidth:        1,
			NVMEoFNamespaceIDs: []uint32{1, 2},
			FormattedAt:        &formattedAt,
		},
		Status: meshstorv1.MeshStorVolumeStatus{
			// Phase has flipped to Synced prematurely — the self-heal case.
			Phase:    k8s.PhaseSynced,
			NodeName: localNodeID,
			Partitions: []meshstorv1.MeshStorVolumePartition{
				{NodeID: "remote-node", PartitionUUID: "uuid-old", State: k8s.StateSynced, NVMEoFNamespaceID: 1},
				{NodeID: "remote-node", PartitionUUID: "uuid-new", State: k8s.StateCreated, NVMEoFNamespaceID: 2},
			},
		},
	}
	volumeCRs := []meshstorv1.MeshStorVolume{volumeCR}

	mdDeviceUUID := volumeid.GetMDDeviceUUID("pvc-phase-flip-test")
	healthyMDDevices := map[string]blkid.DeviceInfo{
		mdDeviceUUID: {
			Name:   "md0",
			MDUUID: mdDeviceUUID,
			MDMembers: map[string]string{
				"nvme0n1p3": "in_sync",
				"nvme1n1":   "in_sync",
			},
			MDState:  "active",
			MDAction: "idle",
		},
	}

	// One member still undersized — adding the fresh partition is the correct
	// action despite phase being Synced.
	devices := []blkid.DeviceInfo{
		{Name: "nvme0n1p3", Size: 2 << 30, MDState: "in_sync"},
		{Name: "nvme1n1", Size: 1 << 30, MDState: "in_sync"},
	}

	emptyPartitions := []blkid.DeviceInfo{
		{
			Name:                "nvme2n1",
			PartitionUUID:       "uuid-new",
			NVMEoFQualifiedName: qualifiedName,
			NVMEoFNamespaceID:   2,
		},
	}

	var addedPartitions []blkid.DeviceInfo
	patches := gomonkey.NewPatches()
	patches.ApplyFunc(volume.AddPartitionsToMDDevice,
		func(_ context.Context, _ string, _ string, _ string, _ bool, _ []blkid.DeviceInfo, partitions []blkid.DeviceInfo) error {
			addedPartitions = partitions

			return nil
		})
	t.Cleanup(patches.Reset)

	volume.IntegrateEmptyPartitions(ctx, emptyPartitions, localNodeID, volumeCRs, healthyMDDevices, devices)

	if len(addedPartitions) != 1 {
		t.Fatalf("expected 1 partition added (self-heal), got %d", len(addedPartitions))
	}
	if addedPartitions[0].PartitionUUID != "uuid-new" {
		t.Fatalf("expected uuid-new, got %s", addedPartitions[0].PartitionUUID)
	}
}
