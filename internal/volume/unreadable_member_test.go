// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume //nolint:testpackage // tests unexported functions

import (
	"context"
	"errors"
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

// unreadableHolder is a local partition that is a holder of testMDName at slot
// but whose identity could not be read this scan.
func unreadableHolder(name string, slot int, mdState string) blkid.DeviceInfo {
	return blkid.DeviceInfo{
		Name: name, DeviceType: blkid.TypePartition, DeviceTransport: blkid.TransportNVME,
		PartitionUUID: "", MediaUnreadable: true, Holders: []string{testMDName}, MDState: mdState, Slot: slot, Column: 1,
	}
}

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
// While the array runs, the one unreadable local holder at the entry's
// recorded slot IS its member and the entry moves to WantReplacement instead,
// so the data is copied off the unidentifiable partition before anything is
// deleted; any unreadable holder of the array that cannot be attributed holds
// the entry (Missing). An entry never observed positioned has no slot to
// attribute by, so any unreadable holder may be its member and holds it; with
// every holder identified it is Deleting. Remote entries carry their sysfs
// nguid and never hide behind an unreadable local partition.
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
		siblings  []meshstorv1.MeshStorVolumePartition
		assembled bool
		devices   []blkid.DeviceInfo
		want      string
	}{
		{
			name: "unique_unreadable_holder_at_slot_is_replaced", entry: localEntry, assembled: true,
			devices: []blkid.DeviceInfo{unreadableHolder(testPartition0n1, 0, "in_sync"), readableSibling},
			want:    k8s.StateWantReplacement,
		},
		{
			// A stale sibling entry still records the slot (its own partition is
			// gone, its entry not yet reaped): the holder may be either entry's
			// member, the same ambiguity entryForMember refuses — hold.
			name: "second_owner_entry_at_slot_holds", entry: localEntry, assembled: true,
			siblings: []meshstorv1.MeshStorVolumePartition{{NodeID: testNodeA, NVMEoFNamespaceID: 2, PartitionUUID: testUnidentifiedSiblingUUID, State: k8s.StateMissing, Slot: intPtr(0)}},
			devices:  []blkid.DeviceInfo{unreadableHolder(testPartition0n1, 0, "in_sync")},
			want:     k8s.StateMissing,
		},
		{
			// A Deleting entry at the slot is retired and claims nothing.
			name: "retired_entry_at_slot_does_not_block", entry: localEntry, assembled: true,
			siblings: []meshstorv1.MeshStorVolumePartition{{NodeID: testNodeA, NVMEoFNamespaceID: 2, PartitionUUID: testUnidentifiedSiblingUUID, State: k8s.StateDeleting, Slot: intPtr(0)}},
			devices:  []blkid.DeviceInfo{unreadableHolder(testPartition0n1, 0, "in_sync")},
			want:     k8s.StateWantReplacement,
		},
		{
			// A sibling entry whose member the array carries by UUID is found,
			// whatever slot it last recorded: it claims nothing at the slot.
			name: "found_entry_at_slot_does_not_block", entry: localEntry, assembled: true,
			siblings: []meshstorv1.MeshStorVolumePartition{{NodeID: testNodeA, NVMEoFNamespaceID: 2, PartitionUUID: testUnidentifiedSiblingUUID, State: k8s.StateSynced, Slot: intPtr(0)}},
			devices:  []blkid.DeviceInfo{unreadableHolder(testPartition0n1, 0, "in_sync"), readableSibling},
			want:     k8s.StateWantReplacement,
		},
		{
			name: "two_unreadable_holders_at_slot_hold", entry: localEntry, assembled: true,
			devices: []blkid.DeviceInfo{unreadableHolder(testPartition0n1, 0, "in_sync,want_replacement"), unreadableHolder(testPartition2n1, 0, "spare,replacement")},
			want:    k8s.StateMissing,
		},
		{
			// A slot is recorded only by an observed snapshot that pairs the member
			// while it is positioned (NodeGetVolumeStats, or a generation bump at
			// stage, assemble or completion; the reconciler tick writes none). A
			// spare observed while idle records no slot; a --replace then
			// positions it, and if its identity goes unreadable before the next
			// snapshot, the completion's bump cannot pair it, the old member
			// leaves, and its entry is Missing with no slot while it is an
			// in_sync copy of its column. The holder may be this entry's member,
			// and without a slot nothing can show otherwise: hold.
			name: "entry_never_positioned_beside_unreadable_holder_holds", assembled: true,
			entry:   meshstorv1.MeshStorVolumePartition{NodeID: testNodeA, NVMEoFNamespaceID: 1, PartitionUUID: testUnreadableEntryUUID, State: k8s.StateMissing},
			devices: []blkid.DeviceInfo{unreadableHolder(testPartition0n1, 0, "in_sync")},
			want:    k8s.StateMissing,
		},
		{
			// With every holder identified, an entry never observed positioned is absent.
			name: "entry_never_positioned_all_readable_is_deleting", assembled: true,
			entry:   meshstorv1.MeshStorVolumePartition{NodeID: testNodeA, NVMEoFNamespaceID: 1, PartitionUUID: testUnreadableEntryUUID, State: k8s.StateMissing},
			devices: []blkid.DeviceInfo{readableSibling},
			want:    k8s.StateDeleting,
		},
		{
			name: "unreadable_holder_at_another_slot_holds", entry: localEntry, assembled: true,
			devices: []blkid.DeviceInfo{unreadableHolder(testPartition0n1, 1, "in_sync")},
			want:    k8s.StateMissing,
		},
		{
			// md unpositions a member that fails. A faulty member serves no data,
			// so there is nothing to copy off it: only a replaced entry, whose
			// completion ranks the survivors before retiring its member, claims a
			// faulty unpositioned one. It may still be this entry's member: hold
			// until the faulty sweep removes it.
			name: "unpositioned_faulty_unreadable_holder_holds", entry: localEntry, assembled: true,
			devices: []blkid.DeviceInfo{unreadableHolder(testPartition0n1, -1, "faulty"), readableSibling},
			want:    k8s.StateMissing,
		},
		{
			name: "unreadable_partition_holding_nothing_is_not_a_member", entry: localEntry, assembled: true,
			devices: []blkid.DeviceInfo{readableSibling, unreadableIdle},
			want:    k8s.StateDeleting,
		},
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
			name: "remote_entry_is_deleting_despite_unreadable_local_holder", assembled: true,
			entry:   meshstorv1.MeshStorVolumePartition{NodeID: testNodeB, NVMEoFNamespaceID: 2, PartitionUUID: testUnidentifiedSiblingUUID, State: k8s.StateMissing, Slot: intPtr(0)},
			devices: []blkid.DeviceInfo{unreadableHolder(testPartition0n1, 0, "in_sync")},
			want:    k8s.StateDeleting,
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
			name: "no_array_with_unidentified_local_partition_holds", entry: localEntry, assembled: false,
			devices: []blkid.DeviceInfo{unreadableIdle},
			want:    k8s.StateMissing,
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
			volumeCR.Status.Partitions = append([]meshstorv1.MeshStorVolumePartition{testCase.entry}, testCase.siblings...)
			// The array is faked from the holders among the devices: an in_sync
			// holder makes it healthy, holders in any other state leave it
			// assembled but not serving.
			mdDevice := blkid.DeviceInfo{
				Name: testMDName, DeviceType: blkid.TypeMD, MDUUID: volumeid.GetMDDeviceUUID(testUnreadableVolume),
				MDRaidDisks: 2, MDCopies: 2, MDMembers: map[string]string{}, MDMemberSlots: map[string]int{},
			}
			for _, device := range testCase.devices {
				if len(device.Holders) == 0 {
					continue
				}
				mdDevice.MDMembers[device.Name] = device.MDState
				if device.Slot >= 0 {
					mdDevice.MDMemberSlots[device.Name] = device.Slot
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

var errMemberScan = errors.New("scan failed")

// A partition is a member while the running md array lists it, failed or not, and
// also when only its slot names it because its identity is unreadable. Without a
// running md array or a device scan nothing is.
//
//nolint:paralleltest // gomonkey patches global functions
func TestIsMDMemberPartition(t *testing.T) {
	localEntry := meshstorv1.MeshStorVolumePartition{NodeID: testNodeA, NVMEoFNamespaceID: 1, PartitionUUID: testUnreadableEntryUUID, State: k8s.StateSynced, Slot: intPtr(0), Column: intPtr(1)}
	readable := func(name, partitionUUID string, slot int, mdState string) blkid.DeviceInfo {
		return blkid.DeviceInfo{
			Name: name, DeviceType: blkid.TypePartition, DeviceTransport: blkid.TransportNVME,
			PartitionUUID: partitionUUID, Holders: []string{testMDName}, MDState: mdState, Slot: slot, Column: 1,
		}
	}
	sibling := readable(testPartition1n1, testUnidentifiedSiblingUUID, 1, "in_sync")

	testCases := []struct {
		name    string
		members []blkid.DeviceInfo
		scanErr error
		want    bool
	}{
		{name: "in-sync member", members: []blkid.DeviceInfo{readable(testPartition0n1, testUnreadableEntryUUID, 0, "in_sync"), sibling}, want: true},
		{name: "failed member still listed", members: []blkid.DeviceInfo{readable(testPartition0n1, testUnreadableEntryUUID, -1, "faulty"), sibling}, want: true},
		{name: "member with an unreadable identity", members: []blkid.DeviceInfo{unreadableHolder(testPartition0n1, 0, "in_sync"), sibling}, want: true},
		{name: "not a member", members: []blkid.DeviceInfo{sibling}},
		{name: "md array without an in-sync member", members: []blkid.DeviceInfo{readable(testPartition0n1, testUnreadableEntryUUID, 0, "spare")}},
		{name: "device scan failed", members: []blkid.DeviceInfo{readable(testPartition0n1, testUnreadableEntryUUID, 0, "in_sync"), sibling}, scanErr: errMemberScan},
	}
	//nolint:paralleltest // gomonkey patches global functions
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			mdDevice := blkid.DeviceInfo{
				Name: testMDName, DeviceType: blkid.TypeMD, MDUUID: volumeid.GetMDDeviceUUID(testUnreadableVolume),
				MDMembers: make(map[string]string), MDMemberSlots: make(map[string]int), MDRaidDisks: 2, MDCopies: 2,
			}
			for _, member := range testCase.members {
				mdDevice.MDMembers[member.Name] = member.MDState
				if member.Slot >= 0 {
					mdDevice.MDMemberSlots[member.Name] = member.Slot
				}
			}
			patches := gomonkey.ApplyFunc(devicecache.GetDevices,
				func(_ context.Context) ([]blkid.DeviceInfo, error) {
					return append(slices.Clone(testCase.members), mdDevice), testCase.scanErr
				})
			t.Cleanup(patches.Reset)
			volumeCR := &meshstorv1.MeshStorVolume{}
			volumeCR.Name = testUnreadableVolume
			volumeCR.Status.NodeName = testNodeA
			volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{localEntry}

			got := IsMDMemberPartition(context.Background(), volumeCR, localEntry)
			if got != testCase.want {
				t.Errorf("IsMDMemberPartition() = %v, want %v", got, testCase.want)
			}
		})
	}
}
