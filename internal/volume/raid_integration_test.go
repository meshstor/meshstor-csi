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
	"github.com/meshstor/meshstor-csi/internal/volumelock"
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

func TestIntegrateEmptyPartitions_BatchesFreshPartitionsForFullArray(t *testing.T) { //nolint:paralleltest,funlen // gomonkey, test setup
	ctx := context.Background()
	localNodeID := testLocalNodeID
	formattedAt := metav1.Time{Time: time.Now()}

	qualifiedName := fmt.Sprintf("%s:%s:%s:%s", blkid.NVMEoFSubsystemPrefix, network.TransportTCP, "remote-node", localNodeID)
	volumeCR := meshstorv1.MeshStorVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "pvc-batch-test"},
		Spec: meshstorv1.MeshStorVolumeSpec{
			Capacity:           *resource.NewQuantity(2<<30, resource.BinarySI),
			ReplicaCount:       2,
			StripeWidth:        1,
			NVMEoFNamespaceIDs: []uint32{1, 2, 3},
			FormattedAt:        &formattedAt,
		},
		Status: meshstorv1.MeshStorVolumeStatus{
			Phase:    k8s.PhaseExpanding,
			NodeName: localNodeID,
			Partitions: []meshstorv1.MeshStorVolumePartition{
				{NodeID: "remote-node", PartitionUUID: "uuid-member", State: k8s.StateSynced, NVMEoFNamespaceID: 1},
				{NodeID: "remote-node", PartitionUUID: "uuid-fresh-a", State: k8s.StateCreated, NVMEoFNamespaceID: 2},
				{NodeID: "remote-node", PartitionUUID: "uuid-fresh-b", State: k8s.StateCreated, NVMEoFNamespaceID: 3},
			},
		},
	}
	volumeCRs := []meshstorv1.MeshStorVolume{volumeCR}

	// Array is full (2 members == replicaCount*stripeWidth), so both fresh
	// partitions route through the direct batch add, not the serialized heal.
	mdDeviceUUID := volumeid.GetMDDeviceUUID("pvc-batch-test")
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

	emptyPartitions := []blkid.DeviceInfo{
		{Name: "nvme2n1", PartitionUUID: "uuid-fresh-a", NVMEoFQualifiedName: qualifiedName, NVMEoFNamespaceID: 2},
		{Name: "nvme3n1", PartitionUUID: "uuid-fresh-b", NVMEoFQualifiedName: qualifiedName, NVMEoFNamespaceID: 3},
	}

	addCalls := 0
	var addedPartitions []blkid.DeviceInfo
	patches := gomonkey.NewPatches()
	patches.ApplyFunc(volume.AddPartitionsToMDDevice,
		func(_ context.Context, _ string, _ string, _ string, _ int, _ []blkid.DeviceInfo, partitions []blkid.DeviceInfo) error {
			addCalls++
			addedPartitions = partitions

			return nil
		})
	t.Cleanup(patches.Reset)

	volume.IntegrateEmptyPartitions(ctx, &volumelock.Map{}, emptyPartitions, localNodeID, volumeCRs, healthyMDDevices)

	// Both fresh partitions for the same MD device collapse into one add call.
	if addCalls != 1 {
		t.Fatalf("expected AddPartitionsToMDDevice called once, got %d", addCalls)
	}
	if len(addedPartitions) != 2 {
		t.Fatalf("expected 2 partitions batched, got %d", len(addedPartitions))
	}
	gotUUIDs := map[string]bool{}
	for _, partition := range addedPartitions {
		gotUUIDs[partition.PartitionUUID] = true
	}
	if !gotUUIDs["uuid-fresh-a"] || !gotUUIDs["uuid-fresh-b"] {
		t.Fatalf("expected both fresh partitions batched, got %+v", addedPartitions)
	}
}

func TestIntegrateEmptyPartitions_SkipsPartitionNotInVolumeCR(t *testing.T) { //nolint:paralleltest,funlen // gomonkey, test setup
	ctx := context.Background()
	localNodeID := testLocalNodeID
	formattedAt := metav1.Time{Time: time.Now()}

	qualifiedName := fmt.Sprintf("%s:%s:%s:%s", blkid.NVMEoFSubsystemPrefix, network.TransportTCP, "remote-node", localNodeID)
	volumeCR := meshstorv1.MeshStorVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "pvc-stray-test"},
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

	mdDeviceUUID := volumeid.GetMDDeviceUUID("pvc-stray-test")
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

	// The fresh partition's UUID resolves to no partition in the CR: a stray
	// that must never be seated into the array (foreign-data safety guard).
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
		func(_ context.Context, _ string, _ string, _ string, _ int, _ []blkid.DeviceInfo, _ []blkid.DeviceInfo) error {
			addCalled = true

			return nil
		})
	t.Cleanup(patches.Reset)

	volume.IntegrateEmptyPartitions(ctx, &volumelock.Map{}, emptyPartitions, localNodeID, volumeCRs, healthyMDDevices)

	if addCalled {
		t.Fatal("expected AddPartitionsToMDDevice to NOT be called for a partition absent from the volume CR")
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
		func(_ context.Context, _ string, _ string, _ string, _ int, _ []blkid.DeviceInfo, partitions []blkid.DeviceInfo) error {
			addedPartitions = partitions

			return nil
		})
	t.Cleanup(patches.Reset)

	volume.IntegrateEmptyPartitions(ctx, &volumelock.Map{}, emptyPartitions, localNodeID, volumeCRs, healthyMDDevices)

	if len(addedPartitions) != 1 {
		t.Fatalf("expected 1 partition added (self-heal), got %d", len(addedPartitions))
	}
	if addedPartitions[0].PartitionUUID != "uuid-new" {
		t.Fatalf("expected uuid-new, got %s", addedPartitions[0].PartitionUUID)
	}
}
