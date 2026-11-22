// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package reconciler //nolint:testpackage // tests unexported ensureLocalPartitions

import (
	"context"
	"slices"
	"testing"

	"github.com/agiledragon/gomonkey/v2"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/nodeinfo"
	"github.com/meshstor/meshstor-csi/internal/volume"
	"github.com/meshstor/meshstor-csi/internal/volumeid"
	"github.com/meshstor/meshstor-csi/internal/volumelock"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

// TestEnsureLocalPartitions_ReturnsSurvivorBelowStripeWidth regresses the relocation-cleanup
// stuck-replacement bug. Before: ensureLocalPartitions returned nil whenever
// !HasAllLocalPartitions, even when CreateLocalPartitions ran cleanly — that nil made
// CollectPartitionsForExporting drop the volume, ExportPartitions then unexported the surviving
// member, and the new owner's mdadm --fail hit ENOENT. Now: any non-nil partition slice from
// CreateLocalPartitions flows through to the caller so the survivor stays exported.
//
//nolint:paralleltest // gomonkey patches package-level functions
func TestEnsureLocalPartitions_ReturnsSurvivorBelowStripeWidth(t *testing.T) {
	ctx := context.Background()

	const exporterNode = "mf-01-03"
	const ownerNode = "mf-01-02"

	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Name = "vol-relocating"
	volumeCR.Spec.StripeWidth = 2
	volumeCR.Spec.ReplicaCount = 1
	volumeCR.Status.NodeName = ownerNode
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: ownerNode, PartitionUUID: "uuid-owner-1", State: k8s.StateSynced},
		{NodeID: ownerNode, PartitionUUID: "uuid-owner-2", State: k8s.StateSynced},
		// One sibling on the exporter has already been deleted; this is the survivor mid-replacement.
		{NodeID: exporterNode, PartitionUUID: "uuid-exp-survivor", State: k8s.StateReplacing},
	}
	survivor := blkid.DeviceInfo{Name: "nvme1n1p4", PartitionUUID: "uuid-exp-survivor"}

	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)

	patches.ApplyFunc(volumeid.FindPartitionsByVolumeID,
		func(_ context.Context, _ string) ([]blkid.DeviceInfo, error) {
			return []blkid.DeviceInfo{survivor}, nil
		})
	// Stand in for the real CreateLocalPartitions, which returns the input unchanged when its
	// internal gate (consumer + no StateRequested-with-empty-UUID slots) fires.
	patches.ApplyFunc(volume.CreateLocalPartitions,
		func(_ context.Context, _ *meshstorv1.MeshStorVolume, _ nodeinfo.NodeInfo, parts []blkid.DeviceInfo) ([]blkid.DeviceInfo, error) {
			return parts, nil
		})

	got, _ := ensureLocalPartitions(ctx, volumeCR, exporterNode, &volumelock.Map{}, map[string]nodeinfo.NodeInfo{exporterNode: {NodeID: exporterNode}})

	if len(got) != 1 || got[0].PartitionUUID != "uuid-exp-survivor" {
		t.Fatalf("expected the surviving partition returned for export, got %+v", got)
	}
}

// TestCollectPartitionsForExporting_SkipsCreatingWhileSlotIsNew: nvmet's open
// is not exclusive, so the zeroing claim does not keep a remote reader off a
// CREATING partition; only the exporter's media check does. It holds while
// the slot is new (absent, Requested, Creating, Created). A later slot state
// may be a live member, an older driver's adoption, and stays exported: a
// Replacing source unexported mid-sync can fail its column.
//
//nolint:paralleltest // gomonkey patches package-level functions
func TestCollectPartitionsForExporting_SkipsCreatingWhileSlotIsNew(t *testing.T) {
	const exporterNode = "mf-01-03"
	const ownerNode = "mf-01-02"
	const linuxRAIDType = "a19d880f-05fc-4d3b-a006-743f0f84911e"

	creatingCreated := blkid.DeviceInfo{Name: "nvme0n1p1", PartitionUUID: "uuid-creating-created", PartitionType: blkid.CreatingPartitionType}
	creatingCreating := blkid.DeviceInfo{Name: "nvme0n1p2", PartitionUUID: "uuid-creating-creating", PartitionType: blkid.CreatingPartitionType}
	creatingReplacing := blkid.DeviceInfo{Name: "nvme1n1p1", PartitionUUID: "uuid-creating-replacing", PartitionType: blkid.CreatingPartitionType}
	creatingSynced := blkid.DeviceInfo{Name: "nvme1n1p2", PartitionUUID: "uuid-creating-synced", PartitionType: blkid.CreatingPartitionType}
	readyCreated := blkid.DeviceInfo{Name: "nvme2n1p1", PartitionUUID: "uuid-ready-created", PartitionType: linuxRAIDType}
	volumeCR := meshstorv1.MeshStorVolume{}
	volumeCR.Name = "vol-exporting"
	volumeCR.Spec.StripeWidth = 2
	volumeCR.Spec.ReplicaCount = 2
	volumeCR.Status.NodeName = ownerNode
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: exporterNode, PartitionUUID: creatingCreated.PartitionUUID, NVMEoFNamespaceID: 11, State: k8s.StateCreated},
		{NodeID: exporterNode, PartitionUUID: creatingCreating.PartitionUUID, NVMEoFNamespaceID: 12, State: k8s.StateCreating},
		{NodeID: exporterNode, PartitionUUID: creatingReplacing.PartitionUUID, NVMEoFNamespaceID: 13, State: k8s.StateReplacing},
		{NodeID: exporterNode, PartitionUUID: creatingSynced.PartitionUUID, NVMEoFNamespaceID: 14, State: k8s.StateSynced},
		{NodeID: exporterNode, PartitionUUID: readyCreated.PartitionUUID, NVMEoFNamespaceID: 15, State: k8s.StateCreated},
	}

	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	patches.ApplyFunc(volumeid.FindPartitionsByVolumeID,
		func(_ context.Context, _ string) ([]blkid.DeviceInfo, error) {
			return []blkid.DeviceInfo{creatingCreated, creatingCreating, creatingReplacing, creatingSynced, readyCreated}, nil
		})

	nodes := map[string]nodeinfo.NodeInfo{
		exporterNode: {NodeID: exporterNode, TCPAddresses: "10.0.0.3"},
		ownerNode:    {NodeID: ownerNode, TCPAddresses: "10.0.0.2"},
	}
	got := CollectPartitionsForExporting(context.Background(), &k8s.Client{}, exporterNode, &volumelock.Map{}, []meshstorv1.MeshStorVolume{volumeCR}, nodes)

	gotUUIDs := make([]string, 0, len(got))
	for _, partition := range got {
		gotUUIDs = append(gotUUIDs, partition.PartitionUUID)
	}
	want := []string{creatingReplacing.PartitionUUID, creatingSynced.PartitionUUID, readyCreated.PartitionUUID}
	if !slices.Equal(gotUUIDs, want) {
		t.Fatalf("exported partitions = %v, want %v", gotUUIDs, want)
	}
}

func TestIsUnexportableCreating(t *testing.T) {
	t.Parallel()

	const linuxRAIDType = "a19d880f-05fc-4d3b-a006-743f0f84911e"
	creating := blkid.DeviceInfo{Name: "nvme0n1p1", PartitionUUID: "uuid-partition", PartitionType: blkid.CreatingPartitionType}
	ready := creating
	ready.PartitionType = linuxRAIDType
	unknown := creating
	unknown.PartitionType = ""
	slotIn := func(state string) []meshstorv1.MeshStorVolumePartition {
		return []meshstorv1.MeshStorVolumePartition{{NodeID: "mf-01-03", PartitionUUID: creating.PartitionUUID, State: state}}
	}
	tests := []struct {
		name         string
		partition    blkid.DeviceInfo
		crPartitions []meshstorv1.MeshStorVolumePartition
		want         bool
	}{
		{name: "no slot yet", partition: creating, want: true},
		{name: "only an empty Requested slot", partition: creating, crPartitions: []meshstorv1.MeshStorVolumePartition{{NodeID: "mf-01-03", State: k8s.StateRequested}}, want: true},
		{name: "creating slot", partition: creating, crPartitions: slotIn(k8s.StateCreating), want: true},
		{name: "created slot", partition: creating, crPartitions: slotIn(k8s.StateCreated), want: true},
		{name: "replacing slot", partition: creating, crPartitions: slotIn(k8s.StateReplacing)},
		{name: "missing slot", partition: creating, crPartitions: slotIn(k8s.StateMissing)},
		{name: "synced slot", partition: creating, crPartitions: slotIn(k8s.StateSynced)},
		{name: "want-replacement slot", partition: creating, crPartitions: slotIn(k8s.StateWantReplacement)},
		{name: "ready media, created slot", partition: ready, crPartitions: slotIn(k8s.StateCreated)},
		{name: "unknown media type, no slot", partition: unknown},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got := isUnexportableCreating(tt.partition, tt.crPartitions)
			if got != tt.want {
				t.Fatalf("isUnexportableCreating() = %v, want %v", got, tt.want)
			}
		})
	}
}
