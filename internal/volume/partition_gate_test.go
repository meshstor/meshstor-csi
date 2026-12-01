// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume //nolint:testpackage // tests unexported helpers (selectAvailableDevices, createPartitionsOnDevices)

import (
	"context"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"k8s.io/apimachinery/pkg/api/resource"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/nodeinfo"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

const (
	gateOwnerNode    = "owner-node"
	gateExporterNode = "exporter-node"
)

// TestCreateLocalPartitions_ConsumerNoStateRequestedSkipsCreation regresses the relocation-cleanup
// orphan: on a consumer node mid-teardown (a sibling member is still StateReplacing, the owner has
// moved to another node), there is no StateRequested-with-empty-UUID slot in the CR for this node,
// so CreateLocalPartitions must not enter the device-selection / partition-creation path.
//
//nolint:paralleltest // gomonkey patches package-level functions
func TestCreateLocalPartitions_ConsumerNoStateRequestedSkipsCreation(t *testing.T) {
	ctx := context.Background()

	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Name = "vol-relocating"
	volumeCR.Spec.StripeWidth = 2
	volumeCR.Spec.ReplicaCount = 1
	volumeCR.Spec.Capacity = *resource.NewQuantity(2<<30, resource.BinarySI)
	volumeCR.Spec.NVMEoFNamespaceIDs = []uint32{1, 2}
	volumeCR.Status.NodeName = gateOwnerNode
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: gateOwnerNode, PartitionUUID: "uuid-owner-1", State: k8s.StateSynced},
		{NodeID: gateOwnerNode, PartitionUUID: "uuid-owner-2", State: k8s.StateSynced},
		// Last surviving exporter member, mid-teardown. One sibling on this node
		// has already been removed from disk and from the CR.
		{NodeID: gateExporterNode, PartitionUUID: "uuid-exp-survivor", State: k8s.StateReplacing},
	}
	existing := []blkid.DeviceInfo{{Name: "nvme1n1p4", PartitionUUID: "uuid-exp-survivor"}}

	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)

	selectCalls := 0
	patches.ApplyFunc(selectAvailableDevices,
		func(_ context.Context, _ nodeinfo.NodeInfo, _ uint64, _ []blkid.DeviceInfo, _ bool, _ uint16) ([]meshstorv1.MeshStorNodeDevice, error) {
			selectCalls++

			return nil, nil
		})
	createCalls := 0
	patches.ApplyFunc(createPartitionsOnDevices,
		func(
			_ context.Context, _, _ string, _ []meshstorv1.MeshStorNodeDevice, _ uint64, _ []blkid.DeviceInfo, _ int, _ bool, _ int, _ []meshstorv1.MeshStorVolumePartition,
		) ([]blkid.DeviceInfo, error) {
			createCalls++

			return nil, nil
		})

	got, err := CreateLocalPartitions(ctx, volumeCR, nodeinfo.NodeInfo{NodeID: gateExporterNode}, existing)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if selectCalls != 0 {
		t.Fatalf("selectAvailableDevices must not run during teardown, got %d call(s)", selectCalls)
	}
	if createCalls != 0 {
		t.Fatalf("createPartitionsOnDevices must not run during teardown, got %d call(s)", createCalls)
	}
	if len(got) != 1 || got[0].PartitionUUID != "uuid-exp-survivor" {
		t.Fatalf("expected the surviving partition returned untouched, got %+v", got)
	}
}

// TestCreateLocalPartitions_ConsumerStateRequestedTriggersCreation confirms the ordinary
// export-bring-up path still runs: when the owner has written StateRequested-with-empty-UUID
// slots for this node, CreateLocalPartitions creates exactly one partition per slot.
//
//nolint:paralleltest // gomonkey patches package-level functions
func TestCreateLocalPartitions_ConsumerStateRequestedTriggersCreation(t *testing.T) {
	ctx := context.Background()

	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Name = "vol-fresh"
	volumeCR.Spec.StripeWidth = 2
	volumeCR.Spec.ReplicaCount = 1
	volumeCR.Spec.Capacity = *resource.NewQuantity(2<<30, resource.BinarySI)
	volumeCR.Spec.NVMEoFNamespaceIDs = []uint32{1, 2}
	volumeCR.Status.NodeName = gateOwnerNode
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: gateOwnerNode, PartitionUUID: "uuid-owner-1", State: k8s.StateSynced},
		{NodeID: gateOwnerNode, PartitionUUID: "uuid-owner-2", State: k8s.StateSynced},
		{NodeID: gateExporterNode, PartitionUUID: "", State: k8s.StateRequested},
		{NodeID: gateExporterNode, PartitionUUID: "", State: k8s.StateRequested},
	}

	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)

	patches.ApplyFunc(selectAvailableDevices,
		func(_ context.Context, _ nodeinfo.NodeInfo, _ uint64, _ []blkid.DeviceInfo, _ bool, _ uint16) ([]meshstorv1.MeshStorNodeDevice, error) {
			return []meshstorv1.MeshStorNodeDevice{
				{Spec: meshstorv1.MeshStorNodeDeviceSpec{Device: "nvme0n1"}},
				{Spec: meshstorv1.MeshStorNodeDeviceSpec{Device: "nvme1n1"}},
			}, nil
		})
	var sawCount int
	patches.ApplyFunc(createPartitionsOnDevices,
		func(
			_ context.Context, _, _ string, devices []meshstorv1.MeshStorNodeDevice, _ uint64, _ []blkid.DeviceInfo, count int, _ bool, _ int, _ []meshstorv1.MeshStorVolumePartition,
		) ([]blkid.DeviceInfo, error) {
			sawCount = count

			created := make([]blkid.DeviceInfo, 0, len(devices))
			for i, d := range devices {
				created = append(created, blkid.DeviceInfo{
					Name:          d.Spec.Device + "p3",
					PartitionUUID: []string{"uuid-new-1", "uuid-new-2"}[i],
				})
			}

			return created, nil
		})

	got, err := CreateLocalPartitions(ctx, volumeCR, nodeinfo.NodeInfo{NodeID: gateExporterNode}, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if sawCount != 2 {
		t.Fatalf("expected createPartitionsOnDevices count=2 (one per StateRequested slot), got %d", sawCount)
	}
	if len(got) != 2 {
		t.Fatalf("expected 2 partitions returned, got %d", len(got))
	}
}

// TestCreateLocalPartitions_OwnerGapFill confirms the owner-Stage path (Status.NodeName ==
// localNode.NodeID) still gap-fills to stripeWidth without needing any StateRequested slots
// for itself in the CR — owner inserts its own StateCreated entries via UpdateVolumeLocalPartition.
//
//nolint:paralleltest // gomonkey patches package-level functions
func TestCreateLocalPartitions_OwnerGapFill(t *testing.T) {
	ctx := context.Background()

	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Name = "vol-fresh-owner"
	volumeCR.Spec.StripeWidth = 2
	volumeCR.Spec.ReplicaCount = 1
	volumeCR.Spec.Capacity = *resource.NewQuantity(2<<30, resource.BinarySI)
	volumeCR.Spec.NVMEoFNamespaceIDs = []uint32{1, 2}
	volumeCR.Status.NodeName = gateOwnerNode

	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)

	patches.ApplyFunc(selectAvailableDevices,
		func(_ context.Context, _ nodeinfo.NodeInfo, _ uint64, _ []blkid.DeviceInfo, _ bool, _ uint16) ([]meshstorv1.MeshStorNodeDevice, error) {
			return []meshstorv1.MeshStorNodeDevice{
				{Spec: meshstorv1.MeshStorNodeDeviceSpec{Device: "nvme0n1"}},
				{Spec: meshstorv1.MeshStorNodeDeviceSpec{Device: "nvme1n1"}},
			}, nil
		})
	var sawCount int
	patches.ApplyFunc(createPartitionsOnDevices,
		func(
			_ context.Context, _, _ string, devices []meshstorv1.MeshStorNodeDevice, _ uint64, _ []blkid.DeviceInfo, count int, _ bool, _ int, _ []meshstorv1.MeshStorVolumePartition,
		) ([]blkid.DeviceInfo, error) {
			sawCount = count

			created := make([]blkid.DeviceInfo, 0, len(devices))
			for i, d := range devices {
				created = append(created, blkid.DeviceInfo{
					Name:          d.Spec.Device + "p3",
					PartitionUUID: []string{"uuid-owner-1", "uuid-owner-2"}[i],
				})
			}

			return created, nil
		})

	got, err := CreateLocalPartitions(ctx, volumeCR, nodeinfo.NodeInfo{NodeID: gateOwnerNode}, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if sawCount != 2 {
		t.Fatalf("expected owner gap-fill count=stripeWidth=2, got %d", sawCount)
	}
	if len(got) != 2 {
		t.Fatalf("expected 2 partitions returned, got %d", len(got))
	}
}

// runConsumerCarve builds a 2x1 volume owned by gateOwnerNode, patches the carve path, and
// reports how often it ran and with which count.
func runConsumerCarve(
	t *testing.T,
	exporterEntries []meshstorv1.MeshStorVolumePartition,
	existing []blkid.DeviceInfo,
) (int, int) {
	t.Helper()

	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Name = "vol-whole-copy"
	volumeCR.Spec.StripeWidth = 2
	volumeCR.Spec.ReplicaCount = 1
	volumeCR.Spec.Capacity = *resource.NewQuantity(2<<30, resource.BinarySI)
	volumeCR.Spec.NVMEoFNamespaceIDs = []uint32{1, 2}
	volumeCR.Status.NodeName = gateOwnerNode
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: gateOwnerNode, PartitionUUID: "uuid-owner-1", State: k8s.StateSynced},
		{NodeID: gateOwnerNode, PartitionUUID: "uuid-owner-2", State: k8s.StateSynced},
	}
	volumeCR.Status.Partitions = append(volumeCR.Status.Partitions, exporterEntries...)

	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)

	patches.ApplyFunc(selectAvailableDevices,
		func(_ context.Context, _ nodeinfo.NodeInfo, _ uint64, _ []blkid.DeviceInfo, _ bool, _ uint16) ([]meshstorv1.MeshStorNodeDevice, error) {
			return []meshstorv1.MeshStorNodeDevice{
				{Spec: meshstorv1.MeshStorNodeDeviceSpec{Device: "nvme0n1"}},
				{Spec: meshstorv1.MeshStorNodeDeviceSpec{Device: "nvme1n1"}},
			}, nil
		})
	createCalls, sawCount := 0, 0
	patches.ApplyFunc(createPartitionsOnDevices,
		func(
			_ context.Context, _, _ string, devices []meshstorv1.MeshStorNodeDevice, _ uint64, _ []blkid.DeviceInfo, count int, _ bool, _ int, _ []meshstorv1.MeshStorVolumePartition,
		) ([]blkid.DeviceInfo, error) {
			createCalls++
			sawCount = count

			created := make([]blkid.DeviceInfo, 0, len(devices))
			for _, device := range devices {
				created = append(created, blkid.DeviceInfo{Name: device.Spec.Device + "p3", PartitionUUID: "uuid-new-" + device.Spec.Device})
			}

			return created, nil
		})

	_, err := CreateLocalPartitions(context.Background(), volumeCR, nodeinfo.NodeInfo{NodeID: gateExporterNode}, existing)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	return createCalls, sawCount
}

// A replaced (evicted) partial copy plus a leftover Requested slot must not be topped up: the
// staying entries plus the request would not make a whole copy.
//
//nolint:paralleltest // gomonkey patches package-level functions
func TestCreateLocalPartitions_ConsumerEvictedPartialSkipsLeftoverRequest(t *testing.T) {
	for _, state := range []string{k8s.StateWantReplacement, k8s.StateReplacing, k8s.StateDeleting} {
		t.Run(state, func(t *testing.T) {
			createCalls, _ := runConsumerCarve(t,
				[]meshstorv1.MeshStorVolumePartition{
					{NodeID: gateExporterNode, PartitionUUID: "uuid-exp-1", State: state},
					{NodeID: gateExporterNode, PartitionUUID: "", State: k8s.StateRequested},
				},
				[]blkid.DeviceInfo{{Name: "nvme0n1p3", PartitionUUID: "uuid-exp-1"}})
			if createCalls != 0 {
				t.Fatalf("expected no carve, got %d call(s)", createCalls)
			}
		})
	}
}

// A single Requested slot at stripeWidth 2 is an interrupted request, not a whole copy.
//
//nolint:paralleltest // gomonkey patches package-level functions
func TestCreateLocalPartitions_ConsumerInterruptedRequestSkipsCreation(t *testing.T) {
	createCalls, _ := runConsumerCarve(t,
		[]meshstorv1.MeshStorVolumePartition{{NodeID: gateExporterNode, PartitionUUID: "", State: k8s.StateRequested}},
		nil)
	if createCalls != 0 {
		t.Fatalf("expected no carve, got %d call(s)", createCalls)
	}
}

// A carve in progress (one staying entry already recorded) is finished by filling the gap.
//
//nolint:paralleltest // gomonkey patches package-level functions
func TestCreateLocalPartitions_ConsumerCarveInProgressFillsTheGap(t *testing.T) {
	for _, state := range []string{k8s.StateCreated, k8s.StateMissing, k8s.StateIdleSpare} {
		t.Run(state, func(t *testing.T) {
			createCalls, sawCount := runConsumerCarve(t,
				[]meshstorv1.MeshStorVolumePartition{
					{NodeID: gateExporterNode, PartitionUUID: "uuid-exp-1", State: state},
					{NodeID: gateExporterNode, PartitionUUID: "", State: k8s.StateRequested},
				},
				[]blkid.DeviceInfo{{Name: "nvme0n1p3", PartitionUUID: "uuid-exp-1"}})
			if createCalls != 1 || sawCount != 1 {
				t.Fatalf("expected one carve of count 1, got calls=%d count=%d", createCalls, sawCount)
			}
		})
	}
}

// Crash mid-carve: the partition exists on disk but its UUID never reached the CR, so both
// entries are still Requested. Only the gap (one) is created.
//
//nolint:paralleltest // gomonkey patches package-level functions
func TestCreateLocalPartitions_ConsumerCrashMidCarveFillsOnlyTheGap(t *testing.T) {
	createCalls, sawCount := runConsumerCarve(t,
		[]meshstorv1.MeshStorVolumePartition{
			{NodeID: gateExporterNode, PartitionUUID: "", State: k8s.StateRequested},
			{NodeID: gateExporterNode, PartitionUUID: "", State: k8s.StateRequested},
		},
		[]blkid.DeviceInfo{{Name: "nvme0n1p3", PartitionUUID: "uuid-exp-1"}})
	if createCalls != 1 || sawCount != 1 {
		t.Fatalf("expected one carve of count 1, got calls=%d count=%d", createCalls, sawCount)
	}
}
