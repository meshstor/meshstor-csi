// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package reconciler //nolint:testpackage // tests unexported ensureLocalPartitions

import (
	"context"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"k8s.io/apimachinery/pkg/api/resource"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/nodeinfo"
	"github.com/meshstor/meshstor-csi/internal/volume"
	"github.com/meshstor/meshstor-csi/internal/volumeid"
	"github.com/meshstor/meshstor-csi/internal/volumelock"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/pkg/goparted"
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

// TestCollectPartitionsForExporting_QuarantinedIsNotAdopted: the holding node
// gets a Requested entry for the key its quarantined u1 freed. The tick must
// carve a new copy (same column, the same drive allowed) and record it, never
// adopt u1: the owner would rebuild over the split-brain copy. The first random
// draw rebuilds u1's UUID and the second the UUID of the owner's own record,
// which the freshness gate would match by UUID alone, so the carve takes the third.
//
//nolint:paralleltest,funlen // gomonkey patches package-level functions
func TestCollectPartitionsForExporting_QuarantinedIsNotAdopted(t *testing.T) {
	const holdingNode = "node-a"
	const ownerNode = "node-owner"
	const quarantinedUUID = "77777701-1111-44a4-9b2a-07d927c803a7"
	quarantined := blkid.DeviceInfo{
		Name: "nvme0n1p1", ParentName: "nvme0n1", DeviceType: blkid.TypePartition,
		PartitionUUID: quarantinedUUID, Size: 1 << 30,
	}
	volumeCR := meshstorv1.MeshStorVolume{}
	volumeCR.Name = "pvc-00b37c01-6223-44a4-9b2a-07d927c803a7"
	volumeCR.Spec.Capacity = *resource.NewQuantity(1<<30, resource.BinarySI)
	volumeCR.Spec.StripeWidth = 1
	volumeCR.Spec.ReplicaCount = 2
	volumeCR.Status.NodeName = ownerNode
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: ownerNode, NVMEoFNamespaceID: 2, PartitionUUID: "77777701-aaaa-44a4-9b2a-07d927c803a7", State: k8s.StateSynced},
		{NodeID: holdingNode, NVMEoFNamespaceID: 1, State: k8s.StateRequested},
	}
	volumeCR.Status.QuarantinedPartitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: holdingNode, PartitionUUID: quarantinedUUID, State: k8s.StateSplitBrain},
		{NodeID: ownerNode, PartitionUUID: "77777701-2222-44a4-9b2a-07d927c803a7", State: k8s.StateSplitBrain},
	}

	var created []blkid.DeviceInfo
	var recorded []string
	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	patches.ApplyFunc(volumeid.FindPartitionsByVolumeID,
		func(_ context.Context, _ string) ([]blkid.DeviceInfo, error) {
			return []blkid.DeviceInfo{quarantined}, nil
		})
	draws := []uint32{0x1111, 0x2222, 0x3333}
	patches.ApplyFunc(rand.Uint32, func() uint32 {
		draw := draws[0]
		draws = draws[min(1, len(draws)-1):]

		return draw
	})
	patches.ApplyFunc(goparted.CreatePartition,
		func(_ context.Context, deviceName string, partitionUUID string, _ string, sizeBytes uint64) (*blkid.DeviceInfo, error) {
			partition := blkid.DeviceInfo{
				Name: deviceName + "p2", ParentName: deviceName, DeviceType: blkid.TypePartition,
				PartitionUUID: partitionUUID, Size: sizeBytes,
			}
			created = append(created, partition)

			return &partition, nil
		})
	patches.ApplyFunc((*k8s.Client).UpdateVolumeLocalPartition,
		func(_ *k8s.Client, _ context.Context, current *meshstorv1.MeshStorVolume, _ string, partitionUUID string, _ string, _ int64) (*meshstorv1.MeshStorVolume, error) {
			recorded = append(recorded, partitionUUID)

			return current, nil
		})

	nodes := map[string]nodeinfo.NodeInfo{
		holdingNode: {
			NodeID: holdingNode, TCPAddresses: "10.0.0.3",
			PreSelectedDevices: []meshstorv1.MeshStorNodeDevice{{Spec: meshstorv1.MeshStorNodeDeviceSpec{Device: "nvme0n1"}}},
		},
		ownerNode: {NodeID: ownerNode, TCPAddresses: "10.0.0.2"},
	}
	exported := CollectPartitionsForExporting(context.Background(), &k8s.Client{}, holdingNode, &volumelock.Map{}, []meshstorv1.MeshStorVolume{volumeCR}, nodes)

	if slices.Contains(recorded, quarantinedUUID) {
		t.Fatalf("recorded %v: the quarantined u1 was adopted as the new copy", recorded)
	}
	if len(created) != 1 {
		t.Fatalf("created %d partitions, want one new copy", len(created))
	}
	if created[0].ParentName != "nvme0n1" || created[0].PartitionUUID != "77777701-3333-44a4-9b2a-07d927c803a7" {
		t.Fatalf("created %s on %s, want the third draw in column 01 on nvme0n1", created[0].PartitionUUID, created[0].ParentName)
	}
	if !slices.Equal(recorded, []string{created[0].PartitionUUID}) {
		t.Fatalf("recorded %v, want only the new copy %s, never u1", recorded, created[0].PartitionUUID)
	}
	for _, partition := range exported {
		if partition.PartitionUUID == quarantinedUUID {
			t.Fatal("the quarantined u1 is in the export list")
		}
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
