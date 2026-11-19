// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume_test

import (
	"context"
	"slices"
	"testing"

	"github.com/agiledragon/gomonkey/v2"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/mdraid"
	"github.com/meshstor/meshstor-csi/internal/volume"
	"github.com/meshstor/meshstor-csi/internal/volumeid"
	"github.com/meshstor/meshstor-csi/internal/volumelock"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

// A faulty local member whose identity is unreadable is still the member of
// the replaced-state entry recorded at its slot. ProcessMDDevice must leave it
// to the replacement flow's completion, which ranks the survivors above it
// before removing it, exactly as it leaves an identified replaced member; a
// faulty member whose entry is not being replaced is removed as before.
//
//nolint:paralleltest // gomonkey patches process-global symbols
func TestProcessMDDevice_LeavesAFaultyUnidentifiedReplacedMemberForCompletion(t *testing.T) {
	const nodeID = "ms-01-03"
	const volumeID = "pvc-458809c8-9d47-495f-ba1e-14a844a4b810"
	const entryUUID = "77777701-dddd-44a4-9b2a-07d927c803a7"
	mdUUID := volumeid.GetMDDeviceUUID(volumeID)
	slot := 0

	device := blkid.DeviceInfo{
		Name: testMDDeviceName, MDUUID: mdUUID, MDState: mdraid.MDArrayStateClean, MDAction: "idle",
		MDMembers:   map[string]string{"nvme0n1p1": "faulty", "nvme1n1": "in_sync"},
		MDRaidDisks: 2, MDCopies: 2, MDMemberSlots: map[string]int{"nvme0n1p1": 0, "nvme1n1": 1},
	}
	unidentified := blkid.DeviceInfo{
		Name: "nvme0n1p1", DeviceType: blkid.TypePartition, DeviceTransport: blkid.TransportNVME, PartitionUUID: "", MediaUnreadable: true,
		Holders: []string{testMDDeviceName}, MDState: "faulty", Slot: 0, Column: 1,
	}
	deviceByName := map[string]blkid.DeviceInfo{unidentified.Name: unidentified}

	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	patches.ApplyFunc(volume.IsMountedDevice, func(_ string) (string, error) { return "", nil })
	patches.ApplyFunc(volume.PodMountPaths, func(_ string) ([]string, error) { return nil, nil })
	patches.ApplyFunc(devicecache.GetDevices, func(_ context.Context) ([]blkid.DeviceInfo, error) {
		return []blkid.DeviceInfo{unidentified, device}, nil
	})
	var removed []string
	// The plain faulty member of the control is ranked before its --remove.
	patches.ApplyMethodFunc(&k8s.Client{}, "BumpObservedGenerations", func(_ context.Context, _ string, _ string, _ string, _ bool) error { return nil })
	patches.ApplyFunc(mdraid.RemoveMember, func(_ context.Context, _ string, member string) error {
		removed = append(removed, member)

		return nil
	})

	for _, state := range []string{k8s.StateReplacing, k8s.StateWantReplacement} {
		cr := meshstorv1.MeshStorVolume{}
		cr.Name = volumeID
		cr.Status.NodeName = nodeID
		cr.Status.Partitions = []meshstorv1.MeshStorVolumePartition{{NodeID: nodeID, NVMEoFNamespaceID: 1, PartitionUUID: entryUUID, State: state, Slot: &slot}}
		removed = nil
		volume.ProcessMDDevice(context.Background(), &k8s.Client{}, &volumelock.Map{}, nodeID, device, map[string]meshstorv1.MeshStorVolume{mdUUID: cr}, deviceByName)
		if len(removed) != 0 {
			t.Fatalf("entry %s: RemoveMember called for %v; want the unidentified faulty member at its slot left for the replacement flow's completion", state, removed)
		}
	}

	// Control: the same member with its entry Synced is a plain faulty member and is removed.
	cr := meshstorv1.MeshStorVolume{}
	cr.Name = volumeID
	cr.Status.NodeName = nodeID
	cr.Status.Partitions = []meshstorv1.MeshStorVolumePartition{{NodeID: nodeID, NVMEoFNamespaceID: 1, PartitionUUID: entryUUID, State: k8s.StateSynced, Slot: &slot}}
	removed = nil
	volume.ProcessMDDevice(context.Background(), &k8s.Client{}, &volumelock.Map{}, nodeID, device, map[string]meshstorv1.MeshStorVolume{mdUUID: cr}, deviceByName)
	if len(removed) != 1 || removed[0] != "nvme0n1p1" {
		t.Fatalf("entry Synced: removed = %v; want the faulty member removed as before", removed)
	}
}

// md unpositions a faulty member as soon as no I/O is pending on it
// (remove_spares sets raid_disk to -1, sysfs slot "none"); a --replace leaves
// its old member exactly so. The unidentified member no longer sits at its
// entry's recorded slot, but it is still the replaced-state entry's member and
// must still be left for completion's rank-then-remove; with its entry Synced
// it is a plain faulty member and is removed as before.
//
//nolint:paralleltest // gomonkey patches process-global symbols
func TestProcessMDDevice_LeavesAnUnpositionedFaultyUnidentifiedReplacedMemberForCompletion(t *testing.T) {
	const nodeID = "ms-01-03"
	const volumeID = "pvc-458809c8-9d47-495f-ba1e-14a844a4b810"
	const entryUUID = "77777701-dddd-44a4-9b2a-07d927c803a7"
	mdUUID := volumeid.GetMDDeviceUUID(volumeID)
	recordedSlot := 0

	device := blkid.DeviceInfo{
		Name: testMDDeviceName, MDUUID: mdUUID, MDState: mdraid.MDArrayStateClean, MDAction: "idle",
		MDMembers:   map[string]string{"nvme0n1p1": "faulty", "nvme1n1": "in_sync"},
		MDRaidDisks: 2, MDCopies: 2, MDMemberSlots: map[string]int{"nvme1n1": 1},
	}
	unidentified := blkid.DeviceInfo{
		Name: "nvme0n1p1", DeviceType: blkid.TypePartition, DeviceTransport: blkid.TransportNVME, PartitionUUID: "", MediaUnreadable: true,
		Holders: []string{testMDDeviceName}, MDState: "faulty", Slot: -1, Column: blkid.ColumnNone,
	}
	deviceByName := map[string]blkid.DeviceInfo{unidentified.Name: unidentified}

	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	patches.ApplyFunc(volume.IsMountedDevice, func(_ string) (string, error) { return "", nil })
	patches.ApplyFunc(volume.PodMountPaths, func(_ string) ([]string, error) { return nil, nil })
	patches.ApplyFunc(devicecache.GetDevices, func(_ context.Context) ([]blkid.DeviceInfo, error) {
		return []blkid.DeviceInfo{unidentified, device}, nil
	})
	var removed []string
	// The plain faulty member of the control is ranked before its --remove.
	patches.ApplyMethodFunc(&k8s.Client{}, "BumpObservedGenerations", func(_ context.Context, _ string, _ string, _ string, _ bool) error { return nil })
	patches.ApplyFunc(mdraid.RemoveMember, func(_ context.Context, _ string, member string) error {
		removed = append(removed, member)

		return nil
	})

	for _, state := range []string{k8s.StateReplacing, k8s.StateWantReplacement, k8s.StateSynced} {
		cr := meshstorv1.MeshStorVolume{}
		cr.Name = volumeID
		cr.Status.NodeName = nodeID
		cr.Status.Partitions = []meshstorv1.MeshStorVolumePartition{{NodeID: nodeID, NVMEoFNamespaceID: 1, PartitionUUID: entryUUID, State: state, Slot: &recordedSlot}}
		removed = nil
		volume.ProcessMDDevice(context.Background(), &k8s.Client{}, &volumelock.Map{}, nodeID, device, map[string]meshstorv1.MeshStorVolume{mdUUID: cr}, deviceByName)
		var wantRemoved []string
		if state == k8s.StateSynced {
			wantRemoved = []string{"nvme0n1p1"}
		}
		if !slices.Equal(removed, wantRemoved) {
			t.Errorf("entry %s: removed = %v, want %v (a replaced-state entry's member is left for completion)", state, removed, wantRemoved)
		}
	}
}
