// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume //nolint:testpackage // tests unexported functions

import (
	"context"
	"errors"
	"testing"

	"github.com/agiledragon/gomonkey/v2"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/mdraid"
	"github.com/meshstor/meshstor-csi/internal/nodeinfo"
	"github.com/meshstor/meshstor-csi/internal/volumeid"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/pkg/goparted"
)

// These pin how an expansion meets a replacement today, where the behaviour
// is accepted or a known cost rather than a defect.

const stagedSpareUUID = "77777701-5555-44a4-9b2a-07d927c803a7" // a freshly staged expansion spare

var errNoContiguousSpace = errors.New("no contiguous free space")

// providerExpansion runs volume.ExpandRemotePartitions for a provider whose
// only entry is entry (on disk at its recorded size; in-place grow fails). It
// reports whether a grow was attempted, whether a spare was created, and the
// state the spare was registered with.
func providerExpansion(t *testing.T, entry meshstorv1.MeshStorVolumePartition) (bool, bool, string) {
	t.Helper()
	volumeCR := expandingVolume(k8s.PhaseExpanding, 2,
		meshstorv1.MeshStorVolumePartition{NodeID: testNodeA, PartitionUUID: healOwnerUUID, State: k8s.StateSynced, Size: expandQuantity(expandGiB)},
		entry,
	)

	created := false
	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	patches.ApplyFunc(volumeid.FindPartitionsByVolumeID, func(_ context.Context, _ string) ([]blkid.DeviceInfo, error) {
		disk := []blkid.DeviceInfo{{Name: "nvme0n1p3", ParentName: "nvme0n1", PartitionUUID: entry.PartitionUUID, Size: uint64(entry.Size.Value())}} //nolint:gosec // test sizes are positive
		if created {
			disk = append(disk, blkid.DeviceInfo{Name: "nvme0n1p4", ParentName: "nvme0n1", PartitionUUID: stagedSpareUUID, Size: 2 * expandGiB})
		}

		return disk, nil
	})
	growAttempted := false
	patches.ApplyFunc(goparted.GrowPartition, func(_ context.Context, _ string, _ string, _ uint64) error {
		growAttempted = true

		return errNoContiguousSpace
	})
	patches.ApplyFunc(createExpansionPartition,
		func(_ context.Context, _ *meshstorv1.MeshStorVolume, _ nodeinfo.NodeInfo, _ []blkid.DeviceInfo, _ uint64, _ int) (*blkid.DeviceInfo, error) {
			created = true

			return &blkid.DeviceInfo{Name: "nvme0n1p4", PartitionUUID: stagedSpareUUID, Size: 2 * expandGiB}, nil
		})
	registeredState := ""
	patches.ApplyMethodFunc(&k8s.Client{}, "UpdateVolumeLocalPartition",
		func(_ context.Context, cr *meshstorv1.MeshStorVolume, _ string, partitionUUID string, state string, _ int64) (*meshstorv1.MeshStorVolume, error) {
			if partitionUUID == stagedSpareUUID {
				registeredState = state
			}

			return cr, nil
		})
	patches.ApplyFunc(devicecache.Invalidate, func(_ context.Context) {})

	err := ExpandRemotePartitions(context.Background(), &k8s.Client{}, volumeCR, nodeinfo.NodeInfo{NodeID: entry.NodeID}, nodeinfo.NodeInfo{NodeID: testNodeA})
	if err != nil {
		t.Fatalf("ExpandRemotePartitions() err = %v", err)
	}

	return growAttempted, created, registeredState
}

// Pinned: the provider pass itself stages and registers an at-target spare
// for a node whose only entry is Replacing — the old member of a running heal.
// Once that member is removed nothing can pair the spare, and a resize waits
// behind it until a heal consumes it. The reconciler keeps such a node out of
// the pass (it runs ExpandRemotePartitions only for a node that holds a
// staying entry); this pins that the pass has no gate of its own, so the
// reconciler's stays load-bearing.
func TestExpandRemotePartitions_StagesSpareForReplacingOnlyEntry(t *testing.T) { //nolint:paralleltest // gomonkey patches package-level funcs
	entry := meshstorv1.MeshStorVolumePartition{NodeID: testNodeB, PartitionUUID: healMovedUUID, State: k8s.StateReplacing, Size: expandQuantity(expandGiB)}

	_, created, registered := providerExpansion(t, entry)
	if !created || registered != k8s.StateCreated {
		t.Fatalf("staged=%v registered=%q; want an at-target spare staged and registered %s", created, registered, k8s.StateCreated)
	}
}

// Known cost: a heal copy carved before the resize is undersized and still
// Created while it rebuilds. tryGrowProviderSlot grows only Synced entries, so
// such a copy gets a second partition staged — a second full rebuild later —
// where a Synced one is grown in place first.
func TestExpandRemotePartitions_RestagesCreatedEntryInsteadOfGrowing(t *testing.T) { //nolint:paralleltest // gomonkey patches package-level funcs
	tests := []struct {
		state     string
		wantGrown bool
	}{
		{state: k8s.StateCreated, wantGrown: false},
		{state: k8s.StateSynced, wantGrown: true},
	}
	for _, tt := range tests { //nolint:paralleltest // gomonkey patches package-level funcs
		t.Run(tt.state, func(t *testing.T) {
			entry := meshstorv1.MeshStorVolumePartition{NodeID: testNodeC, PartitionUUID: healCopyUUID, State: tt.state, Size: expandQuantity(expandGiB)}

			growAttempted, created, _ := providerExpansion(t, entry)
			if growAttempted != tt.wantGrown {
				t.Fatalf("state %s: in-place grow attempted=%v, want %v", tt.state, growAttempted, tt.wantGrown)
			}
			if !created {
				t.Fatalf("state %s: no spare staged although the in-place grow failed", tt.state)
			}
		})
	}
}

// Accepted: while a heal --replace recovers (a remote old member
// in_sync,want_replacement; its successor spare,replacement), the owner's
// NodeExpandVolume stages its own spare and issues a second --replace in the
// same mirror — arrayIsWhole counts the old member as in_sync and nothing
// waits for the recovery. Checked on md and ms_mod RAID1: both replacements
// complete in one recovery pass with intact data, also when either old
// source fails mid-copy.
func TestExpandLocalPartitions_StacksOnRunningHeal(t *testing.T) { //nolint:paralleltest // gomonkey patches package-level funcs
	volumeCR := expandingVolume(k8s.PhaseExpanding, 2)

	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	patches.ApplyFunc(volumeid.FindPartitionsByVolumeID, func(_ context.Context, _ string) ([]blkid.DeviceInfo, error) {
		return []blkid.DeviceInfo{{Name: testPartition0n1, ParentName: "nvme0n1", PartitionUUID: healOwnerUUID, Size: expandGiB, MDState: "in_sync"}}, nil
	})
	patches.ApplyFunc(FindMDDeviceByVolumeID, func(_ context.Context, _ string) (*blkid.DeviceInfo, error) {
		return &blkid.DeviceInfo{
			Name:      "md0",
			MDAction:  "recover",
			MDMembers: map[string]string{testPartition0n1: "in_sync", "nvme1n1": "in_sync,want_replacement", "nvme2n1": "spare,replacement"},
		}, nil
	})
	patches.ApplyFunc(deviceInfoByName, func(_ context.Context) (map[string]blkid.DeviceInfo, error) {
		return map[string]blkid.DeviceInfo{
			testPartition0n1: {Name: testPartition0n1, MDState: "in_sync", Slot: 0, Column: 1},
			"nvme1n1":        {Name: "nvme1n1", MDState: "in_sync,want_replacement", Slot: 1, Column: 1},
			"nvme2n1":        {Name: "nvme2n1", MDState: "spare,replacement", Slot: 1, Column: 1},
		}, nil
	})
	patches.ApplyFunc(goparted.GrowPartition, func(_ context.Context, _ string, _ string, _ uint64) error { return errNoContiguousSpace })
	patches.ApplyFunc(findOrStageExpansionSpare,
		func(_ context.Context, _ SplitBrainClient, _ *meshstorv1.MeshStorVolume, _ nodeinfo.NodeInfo, _ uint64, _ int) (*blkid.DeviceInfo, error) {
			return &blkid.DeviceInfo{Name: "nvme0n1p2", PartitionUUID: stagedSpareUUID, Size: 2 * expandGiB}, nil
		})
	patches.ApplyMethodFunc(&k8s.Client{}, "UpdateVolumeLocalPartition",
		func(_ context.Context, cr *meshstorv1.MeshStorVolume, _ string, _ string, _ string, _ int64) (*meshstorv1.MeshStorVolume, error) {
			return cr, nil
		})
	patches.ApplyFunc(mdraid.AddMember, func(_ context.Context, _ string, _ string, _ bool, _ int) error { return nil })
	patches.ApplyFunc(mdraid.WaitForMember, func(_ context.Context, _ string, _ string) error { return nil })
	var replacedOld, replacedWith string
	patches.ApplyFunc(mdraid.ReplaceMember, func(_ context.Context, _ string, oldMember string, newMember string) error {
		replacedOld, replacedWith = oldMember, newMember

		return nil
	})
	patches.ApplyMethodFunc(&k8s.Client{}, "RequestVolumePartitionStateUpdate",
		func(_ context.Context, _ *meshstorv1.MeshStorVolume, _ string, _ string) error { return nil })
	patches.ApplyFunc(devicecache.Invalidate, func(_ context.Context) {})

	err := ExpandLocalPartitions(context.Background(), &k8s.Client{}, volumeCR, nodeinfo.NodeInfo{NodeID: testNodeA}, 2*expandGiB)
	if err != nil {
		t.Fatalf("ExpandLocalPartitions() err = %v", err)
	}
	if replacedOld != testPartition0n1 || replacedWith != "nvme0n1p2" {
		t.Fatalf("--replace %q --with %q; want the owner's expansion swap nvme0n1p1 -> nvme0n1p2 issued during the heal", replacedOld, replacedWith)
	}
}
