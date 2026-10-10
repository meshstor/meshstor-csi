// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume //nolint:testpackage // tests unexported functions

import (
	"context"
	"slices"
	"testing"

	"github.com/agiledragon/gomonkey/v2"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/volumeid"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

const (
	testUnreadableVolume    = "pvc-0000dddd-dddd-4dd4-9dd2-07d927c803a7"
	testUnreadableEntryUUID = "77777701-dddd-44a4-9b2a-07d927c803a7"
)

func intPtr(value int) *int {
	return &value
}

// An expired Missing entry is Deleting only when something can be shown about
// it: a holder carrying the entry's own UUID holds the entry, whatever the
// entry's node or slot — the member reads again, or a remote namespace
// reconnected and was re-added, and the next observed snapshot re-states it;
// without a serving array on the owner — none, or one with no in_sync member
// — nothing can be shown absent, so every entry holds.
//
//nolint:paralleltest,funlen // gomonkey patches global functions
func TestExpiredMissingState(t *testing.T) {
	readableSibling := blkid.DeviceInfo{
		Name: testPartition1n1, DeviceType: blkid.TypePartition, DeviceTransport: blkid.TransportNVME,
		PartitionUUID: testUnidentifiedSiblingUUID, Holders: []string{testMDName}, MDState: "in_sync", Slot: 1, Column: 1,
	}
	unreadableIdle := blkid.DeviceInfo{
		Name: testPartition2n1, DeviceType: blkid.TypePartition, DeviceTransport: blkid.TransportNVME, PartitionUUID: "", MediaUnreadable: true,
	}
	localEntry := meshstorv1.MeshStorVolumePartition{NodeID: testNodeA, NVMEoFNamespaceID: 1, PartitionUUID: testUnreadableEntryUUID, State: k8s.StateMissing, Slot: intPtr(0), Column: intPtr(1)}

	testCases := []struct {
		name      string
		entry     meshstorv1.MeshStorVolumePartition
		assembled bool
		devices   []blkid.DeviceInfo
		want      string
	}{
		{
			name: "all_readable_and_absent_is_deleting", entry: localEntry, assembled: true,
			devices: []blkid.DeviceInfo{readableSibling},
			want:    k8s.StateDeleting,
		},
		{
			// The member read again after the last observed snapshot: the next
			// snapshot re-states the entry, so the expiry must not retire it.
			name: "recovered_holder_with_entry_uuid_holds", entry: localEntry, assembled: true,
			devices: []blkid.DeviceInfo{{
				Name: testPartition0n1, DeviceType: blkid.TypePartition, DeviceTransport: blkid.TransportNVME,
				PartitionUUID: testUnreadableEntryUUID, Holders: []string{testMDName}, MDState: "in_sync", Slot: 0, Column: 1,
			}},
			want: k8s.StateMissing,
		},
		{
			// Present on disk but holding nothing: a kicked member, retired as before.
			name: "present_partition_holding_nothing_is_deleting", entry: localEntry, assembled: true,
			devices: []blkid.DeviceInfo{{Name: testPartition0n1, DeviceType: blkid.TypePartition, DeviceTransport: blkid.TransportNVME, PartitionUUID: testUnreadableEntryUUID}, readableSibling},
			want:    k8s.StateDeleting,
		},
		{
			// The only member failed: the array is assembled but not serving.
			// Reassembly is the way out, so no entry is retired meanwhile.
			name: "assembled_but_not_serving_array_holds_local_entry", entry: localEntry, assembled: true,
			devices: []blkid.DeviceInfo{{
				Name: testPartition1n1, DeviceType: blkid.TypePartition, DeviceTransport: blkid.TransportNVME,
				PartitionUUID: testUnidentifiedSiblingUUID, Holders: []string{testMDName}, MDState: "faulty", Slot: 1, Column: 1,
			}},
			want: k8s.StateMissing,
		},
		{
			name: "assembled_but_not_serving_array_holds_remote_entry", assembled: true,
			entry: meshstorv1.MeshStorVolumePartition{NodeID: testNodeB, NVMEoFNamespaceID: 2, PartitionUUID: testUnidentifiedSiblingUUID, State: k8s.StateMissing, Slot: intPtr(1)},
			devices: []blkid.DeviceInfo{{
				Name: testPartition0n1, DeviceType: blkid.TypePartition, DeviceTransport: blkid.TransportNVME,
				PartitionUUID: testUnreadableEntryUUID, Holders: []string{testMDName}, MDState: "faulty", Slot: 0, Column: 1,
			}},
			want: k8s.StateMissing,
		},
		{
			// A reconnected remote namespace is re-added with no CR state written:
			// its holder carries the entry's nguid and the next snapshot re-states it.
			name: "remote_entry_recovered_holder_holds", assembled: true,
			entry: meshstorv1.MeshStorVolumePartition{NodeID: testNodeB, NVMEoFNamespaceID: 2, PartitionUUID: testUnidentifiedSiblingUUID, State: k8s.StateMissing, Slot: intPtr(1)},
			devices: []blkid.DeviceInfo{{
				Name: testDevice2n1, DeviceType: blkid.TypeDisk, DeviceTransport: blkid.TransportNVMEoF,
				PartitionUUID: testUnidentifiedSiblingUUID, Holders: []string{testMDName}, MDState: "in_sync", Slot: 1, Column: 1,
			}},
			want: k8s.StateMissing,
		},
		{
			// The member is back before its slot was ever recorded: live, so held.
			name: "entry_never_positioned_recovered_holder_holds", assembled: true,
			entry: meshstorv1.MeshStorVolumePartition{NodeID: testNodeA, NVMEoFNamespaceID: 1, PartitionUUID: testUnreadableEntryUUID, State: k8s.StateMissing},
			devices: []blkid.DeviceInfo{{
				Name: testPartition0n1, DeviceType: blkid.TypePartition, DeviceTransport: blkid.TransportNVME,
				PartitionUUID: testUnreadableEntryUUID, Holders: []string{testMDName}, MDState: "in_sync", Slot: 0, Column: 1,
			}},
			want: k8s.StateMissing,
		},
		{
			name: "no_array_entry_never_positioned_holds", assembled: false,
			entry:   meshstorv1.MeshStorVolumePartition{NodeID: testNodeA, NVMEoFNamespaceID: 1, PartitionUUID: testUnreadableEntryUUID, State: k8s.StateMissing},
			devices: []blkid.DeviceInfo{unreadableIdle},
			want:    k8s.StateMissing,
		},
		{
			name: "no_array_all_readable_holds", entry: localEntry, assembled: false,
			devices: []blkid.DeviceInfo{readableSibling},
			want:    k8s.StateMissing,
		},
		{
			// The reconciler stopped a dead array and the owner is still set
			// until kubelet unstages: the remote copy may be the only intact one.
			name: "stopped_array_owner_still_set_holds_remote_entry", assembled: false,
			entry:   meshstorv1.MeshStorVolumePartition{NodeID: testNodeB, NVMEoFNamespaceID: 2, PartitionUUID: testUnidentifiedSiblingUUID, State: k8s.StateMissing, Slot: intPtr(1)},
			devices: []blkid.DeviceInfo{{Name: testPartition0n1, DeviceType: blkid.TypePartition, DeviceTransport: blkid.TransportNVME, PartitionUUID: testUnreadableEntryUUID}},
			want:    k8s.StateMissing,
		},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			volumeCR := &meshstorv1.MeshStorVolume{}
			volumeCR.Name = testUnreadableVolume
			volumeCR.Status.NodeName = testNodeA
			volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{testCase.entry}
			// The array is faked from the holders among the devices: an in_sync
			// holder makes it healthy, holders in any other state leave it
			// assembled but not serving.
			mdDevice := blkid.DeviceInfo{Name: testMDName, DeviceType: blkid.TypeMD, MDUUID: volumeid.GetMDDeviceUUID(testUnreadableVolume), MDMembers: map[string]string{}}
			for _, device := range testCase.devices {
				if len(device.Holders) > 0 {
					mdDevice.MDMembers[device.Name] = device.MDState
				}
			}
			devices := testCase.devices
			if testCase.assembled {
				devices = append(slices.Clone(devices), mdDevice)
			}
			patches := gomonkey.ApplyFunc(devicecache.GetDevices, func(_ context.Context) ([]blkid.DeviceInfo, error) {
				return devices, nil
			})
			t.Cleanup(patches.Reset)

			got := ExpiredMissingState(context.Background(), volumeCR, testCase.entry)
			if got != testCase.want {
				t.Fatalf("ExpiredMissingState() = %q, want %q", got, testCase.want)
			}
		})
	}
}
