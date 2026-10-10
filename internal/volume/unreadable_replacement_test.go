// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume //nolint:testpackage // tests unexported functions

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/mdraid"
	"github.com/meshstor/meshstor-csi/internal/nodeinfo"
	"github.com/meshstor/meshstor-csi/internal/nvmeof"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

// Remote members of the unidentified-member replacement scenarios (all
// column 1).
const (
	testUnidentifiedRemoteUUID = "77777701-eeee-44a4-9b2a-07d927c803a7"
	testUnidentifiedSpareUUID  = "77777701-ffff-44a4-9b2a-07d927c803a7"
	testRemoteDevice1n1        = "nvme1n1"
)

// unidentifiedLocalMember is the owner's local member nvme0n1p1: a holder of
// testMDName at slot whose identity could not be read this scan.
func unidentifiedLocalMember(slot int, mdState string) blkid.DeviceInfo {
	return blkid.DeviceInfo{
		Name: testPartition0n1, DeviceType: blkid.TypePartition, DeviceTransport: blkid.TransportNVME,
		PartitionUUID: "", MediaUnreadable: true, Holders: []string{testMDName}, MDState: mdState, Slot: slot, Column: 1,
	}
}

// remoteMember is an NVMe-oF namespace imported from nodeID, a holder of
// testMDName; an unpositioned spare passes slot -1 and column 0.
func remoteMember(name, nodeID, partitionUUID string, slot, column int, mdState string) blkid.DeviceInfo {
	return blkid.DeviceInfo{
		Name: name, DeviceType: blkid.TypeDisk, DeviceTransport: blkid.TransportNVMEoF, PartitionUUID: partitionUUID,
		NVMEoFQualifiedName: blkid.NVMEoFSubsystemPrefix + ":tcp:" + nodeID + ":" + testNodeA,
		Holders:             []string{testMDName}, MDState: mdState, Slot: slot, Column: column,
	}
}

func deviceMap(devices ...blkid.DeviceInfo) map[string]blkid.DeviceInfo {
	byName := make(map[string]blkid.DeviceInfo, len(devices))
	for _, device := range devices {
		byName[device.Name] = device
	}

	return byName
}

func ownerEntry(partitionUUID, state string, slot *int) meshstorv1.MeshStorVolumePartition {
	return meshstorv1.MeshStorVolumePartition{NodeID: testNodeA, NVMEoFNamespaceID: 1, PartitionUUID: partitionUUID, State: state, Slot: slot, Column: intPtr(1)}
}

// unidentifiedVolume is staged on testNodeA with the given entries.
func unidentifiedVolume(replicaCount int, entries ...meshstorv1.MeshStorVolumePartition) *meshstorv1.MeshStorVolume {
	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Name = testUnreadableVolume
	volumeCR.Spec.ReplicaCount = replicaCount
	volumeCR.Spec.StripeWidth = 1
	volumeCR.Status.NodeName = testNodeA
	volumeCR.Status.Phase = k8s.PhaseSynced
	volumeCR.Status.Partitions = entries

	return volumeCR
}

// stubReplacementCalls patches the device scan, the latency probe and the CR
// state update, recording the requested transitions per partition UUID.
func stubReplacementCalls(t *testing.T, devices []blkid.DeviceInfo) map[string]string {
	t.Helper()
	transitions := make(map[string]string)
	patches := gomonkey.ApplyFunc(devicecache.GetDevices, func(_ context.Context) ([]blkid.DeviceInfo, error) { return devices, nil })
	t.Cleanup(patches.Reset)
	patches.ApplyFunc(nvmeof.MeasureControllerLatency, func(_ context.Context, _ string) (time.Duration, error) { return 10 * time.Millisecond, nil })
	patches.ApplyMethodFunc(&k8s.Client{}, "RequestVolumePartitionStateUpdate",
		func(_ context.Context, _ *meshstorv1.MeshStorVolume, partitionUUID string, state string) error {
			transitions[partitionUUID] = state

			return nil
		})
	patches.ApplyMethodFunc(&k8s.Client{}, "UpdateVolumePhase", func(_ context.Context, _ string, _ string) error { return nil })
	patches.ApplyMethodFunc(&k8s.Client{}, "BumpObservedGenerations",
		func(_ context.Context, _ string, _ string, _ string, _ bool) error { return nil })

	return transitions
}

// An entry's member is found by UUID, or — when its identity is unreadable —
// as the one unidentified local member at the entry's recorded slot.
//
//nolint:funlen // table of scenarios
func TestFindMDMemberForEntry(t *testing.T) {
	t.Parallel()

	identified := blkid.DeviceInfo{Name: testPartition1n1, DeviceType: blkid.TypePartition, DeviceTransport: blkid.TransportNVME, PartitionUUID: testUnidentifiedSiblingUUID, Slot: 1, Column: 1}
	testCases := []struct {
		name      string
		entry     meshstorv1.MeshStorVolumePartition
		members   map[string]string
		devices   []blkid.DeviceInfo
		wantName  string
		wantState string
	}{
		{
			name: "by_uuid", entry: ownerEntry(testUnidentifiedSiblingUUID, k8s.StateReplacing, intPtr(1)),
			members: map[string]string{testPartition1n1: "in_sync"}, devices: []blkid.DeviceInfo{identified},
			wantName: testPartition1n1, wantState: "in_sync",
		},
		{
			name: "unidentified_member_at_entry_slot", entry: ownerEntry(testUnreadableEntryUUID, k8s.StateReplacing, intPtr(0)),
			members:  map[string]string{testPartition0n1: "in_sync,want_replacement", testPartition1n1: "in_sync"},
			devices:  []blkid.DeviceInfo{unidentifiedLocalMember(0, "in_sync,want_replacement"), identified},
			wantName: testPartition0n1, wantState: "in_sync,want_replacement",
		},
		{
			name: "two_unidentified_members_at_slot", entry: ownerEntry(testUnreadableEntryUUID, k8s.StateReplacing, intPtr(0)),
			members: map[string]string{testPartition0n1: "in_sync,want_replacement", testPartition2n1: "spare,replacement"},
			devices: []blkid.DeviceInfo{unidentifiedLocalMember(0, "in_sync,want_replacement"), {
				Name: testPartition2n1, DeviceType: blkid.TypePartition, DeviceTransport: blkid.TransportNVME, PartitionUUID: "", MediaUnreadable: true, Holders: []string{testMDName}, Slot: 0,
			}},
		},
		{
			name: "unidentified_member_at_another_slot", entry: ownerEntry(testUnreadableEntryUUID, k8s.StateReplacing, intPtr(1)),
			members: map[string]string{testPartition0n1: "in_sync"}, devices: []blkid.DeviceInfo{unidentifiedLocalMember(0, "in_sync")},
		},
		{
			name: "entry_never_positioned", entry: ownerEntry(testUnreadableEntryUUID, k8s.StateReplacing, nil),
			members: map[string]string{testPartition0n1: "in_sync"}, devices: []blkid.DeviceInfo{unidentifiedLocalMember(0, "in_sync")},
		},
		{
			name: "unidentified_partition_that_is_not_a_member", entry: ownerEntry(testUnreadableEntryUUID, k8s.StateReplacing, intPtr(0)),
			members: map[string]string{testPartition1n1: "in_sync"}, devices: []blkid.DeviceInfo{unidentifiedLocalMember(0, ""), identified},
		},
		{
			// A remote entry carries its nguid; a local member at its recorded
			// slot (its replacement, or a fresh local pinned into its old slot
			// after it was kicked) is never its member.
			name:    "remote_entry_never_pairs_by_slot",
			entry:   meshstorv1.MeshStorVolumePartition{NodeID: testNodeB, NVMEoFNamespaceID: 2, PartitionUUID: testUnidentifiedRemoteUUID, State: k8s.StateReplacing, Slot: intPtr(0)},
			members: map[string]string{testPartition0n1: "faulty"}, devices: []blkid.DeviceInfo{unidentifiedLocalMember(0, "faulty")},
		},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			mdDevice := blkid.DeviceInfo{Name: testMDName, MDMembers: testCase.members}
			member, state := findMDMemberForEntry(unidentifiedVolume(2, testCase.entry), mdDevice, deviceMap(testCase.devices...), testCase.entry)
			if testCase.wantName == "" {
				if member != nil {
					t.Fatalf("findMDMemberForEntry() = %q, want nil", member.Name)
				}

				return
			}
			if member == nil || member.Name != testCase.wantName || state != testCase.wantState {
				t.Fatalf("findMDMemberForEntry() = %+v/%q, want %q/%q", member, state, testCase.wantName, testCase.wantState)
			}
		})
	}
}

// A kernel member's entry is found by its UUID, or — for an unidentified
// local member — as the owner node's one entry recorded at the member's slot.
func TestEntryForMember(t *testing.T) {
	t.Parallel()

	remoteEntry := meshstorv1.MeshStorVolumePartition{NodeID: testNodeB, NVMEoFNamespaceID: 2, PartitionUUID: testUnidentifiedRemoteUUID, State: k8s.StateSynced, Slot: intPtr(0)}
	testCases := []struct {
		name     string
		entries  []meshstorv1.MeshStorVolumePartition
		member   blkid.DeviceInfo
		wantUUID string
	}{
		{
			name: "by_uuid", entries: []meshstorv1.MeshStorVolumePartition{ownerEntry(testUnreadableEntryUUID, k8s.StateSynced, intPtr(0)), remoteEntry},
			member:   remoteMember(testRemoteDevice1n1, testNodeB, testUnidentifiedRemoteUUID, 1, 1, "in_sync"),
			wantUUID: testUnidentifiedRemoteUUID,
		},
		{
			name: "unidentified_member_to_owner_entry_at_slot", entries: []meshstorv1.MeshStorVolumePartition{ownerEntry(testUnreadableEntryUUID, k8s.StateWantReplacement, intPtr(0)), remoteEntry},
			member:   unidentifiedLocalMember(0, "in_sync,want_replacement"),
			wantUUID: testUnreadableEntryUUID,
		},
		{
			name: "two_owner_entries_at_slot", entries: []meshstorv1.MeshStorVolumePartition{
				ownerEntry(testUnreadableEntryUUID, k8s.StateWantReplacement, intPtr(0)),
				{NodeID: testNodeA, NVMEoFNamespaceID: 2, PartitionUUID: testUnidentifiedSiblingUUID, State: k8s.StateMissing, Slot: intPtr(0)},
			},
			member: unidentifiedLocalMember(0, "in_sync"),
		},
		{
			name: "unpositioned_unidentified_member", entries: []meshstorv1.MeshStorVolumePartition{ownerEntry(testUnidentifiedSiblingUUID, k8s.StateWantReplacement, nil)},
			member: unidentifiedLocalMember(-1, blkid.MDMemberStateIdleSpare),
		},
		{
			name: "only_a_remote_entry_at_slot", entries: []meshstorv1.MeshStorVolumePartition{remoteEntry},
			member: unidentifiedLocalMember(0, "in_sync"),
		},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			mdDevice := blkid.DeviceInfo{Name: testMDName, MDMembers: map[string]string{testCase.member.Name: testCase.member.MDState}}
			entry, found := entryForMember(unidentifiedVolume(2, testCase.entries...), mdDevice, deviceMap(testCase.member), testCase.member)
			if found != (testCase.wantUUID != "") || entry.PartitionUUID != testCase.wantUUID {
				t.Fatalf("entryForMember() = %q/%v, want %q", entry.PartitionUUID, found, testCase.wantUUID)
			}
		})
	}
}

// The owner's WantReplacement member cannot be matched by UUID this tick; the
// fresh same-column spare must still be paired with IT, not with the healthy
// remote copy the latency fallback would pick, and the Replacing mark must
// land on its entry.
//
//nolint:paralleltest // gomonkey patches global functions
func TestInitiateReplaceMember_ReplacesTheUnidentifiedWantReplacementMember(t *testing.T) {
	devices := []blkid.DeviceInfo{
		unidentifiedLocalMember(0, "in_sync"),
		remoteMember(testRemoteDevice1n1, testNodeB, testUnidentifiedRemoteUUID, 1, 1, "in_sync"),
		remoteMember(testDevice2n1, testNodeC, testUnidentifiedSpareUUID, -1, 0, blkid.MDMemberStateIdleSpare),
	}
	mdDevice := blkid.DeviceInfo{Name: testMDName, MDAction: "idle", MDState: "active", MDMembers: map[string]string{
		testPartition0n1: "in_sync", testRemoteDevice1n1: "in_sync", testDevice2n1: blkid.MDMemberStateIdleSpare,
	}}
	volumeCR := unidentifiedVolume(2,
		ownerEntry(testUnreadableEntryUUID, k8s.StateWantReplacement, intPtr(0)),
		meshstorv1.MeshStorVolumePartition{NodeID: testNodeB, NVMEoFNamespaceID: 2, PartitionUUID: testUnidentifiedRemoteUUID, State: k8s.StateSynced, Slot: intPtr(1)},
		meshstorv1.MeshStorVolumePartition{NodeID: testNodeC, NVMEoFNamespaceID: 2, PartitionUUID: testUnidentifiedSpareUUID, State: k8s.StateIdleSpare},
	)
	transitions := stubReplacementCalls(t, append(slices.Clone(devices), mdDevice))
	var replacedOld, replacedWith string
	patches := gomonkey.ApplyFunc(mdraid.ReplaceMember, func(_ context.Context, _ string, old string, with string) error {
		replacedOld, replacedWith = old, with

		return nil
	})
	t.Cleanup(patches.Reset)
	nodes := map[string]nodeinfo.NodeInfo{testNodeA: {Ready: true}, testNodeB: {Ready: true}, testNodeC: {Ready: true}}

	err := initiateReplaceMember(context.Background(), nil, volumeCR, mdDevice, deviceMap(devices...), testNodeA, nodes)
	if err != nil {
		t.Fatalf("initiateReplaceMember() err = %v", err)
	}
	if replacedOld != testPartition0n1 || replacedWith != testDevice2n1 {
		t.Fatalf("--replace %q --with %q; want the unidentified WantReplacement member %s replaced with the spare %s", replacedOld, replacedWith, testPartition0n1, testDevice2n1)
	}
	if transitions[testUnreadableEntryUUID] != k8s.StateReplacing {
		t.Fatalf("transitions = %v; want the member's own entry %s marked Replacing", transitions, testUnreadableEntryUUID)
	}
}

// At replicaCount=1 the rebuilt spare makes the column over-provisioned; the
// member to mark for fail+remove is the owner's unidentified WantReplacement
// member, not the remote copy that just rebuilt from it.
//
//nolint:paralleltest // gomonkey patches global functions
func TestInitiateFailRemove_MarksTheUnidentifiedWantReplacementMember(t *testing.T) {
	devices := []blkid.DeviceInfo{
		unidentifiedLocalMember(0, "in_sync"),
		remoteMember(testRemoteDevice1n1, testNodeB, testUnidentifiedRemoteUUID, 1, 1, "in_sync"),
	}
	mdDevice := blkid.DeviceInfo{Name: testMDName, MDAction: "idle", MDState: "clean", MDMembers: map[string]string{testPartition0n1: "in_sync", testRemoteDevice1n1: "in_sync"}}
	volumeCR := unidentifiedVolume(1,
		ownerEntry(testUnreadableEntryUUID, k8s.StateWantReplacement, intPtr(0)),
		meshstorv1.MeshStorVolumePartition{NodeID: testNodeB, NVMEoFNamespaceID: 2, PartitionUUID: testUnidentifiedRemoteUUID, State: k8s.StateSynced, Slot: intPtr(1)},
	)
	transitions := stubReplacementCalls(t, append(slices.Clone(devices), mdDevice))
	nodes := map[string]nodeinfo.NodeInfo{testNodeA: {Ready: true}, testNodeB: {Ready: true}}

	err := initiateFailRemove(context.Background(), nil, volumeCR, mdDevice, deviceMap(devices...), testNodeA, nodes)
	if err != nil {
		t.Fatalf("initiateFailRemove() err = %v", err)
	}
	if transitions[testUnreadableEntryUUID] != k8s.StateReplacing || len(transitions) != 1 {
		t.Fatalf("transitions = %v; want only the unidentified WantReplacement member's entry %s marked Replacing", transitions, testUnreadableEntryUUID)
	}
}

// The Replacing entry's member is the unidentified local member at its slot:
// completion fails and removes THAT member once the column keeps another
// in_sync copy, instead of holding forever on the missed UUID join.
//
//nolint:paralleltest // gomonkey patches global functions
func TestCompleteFailRemove_FailsTheUnidentifiedMemberAtTheEntrySlot(t *testing.T) {
	devices := []blkid.DeviceInfo{
		unidentifiedLocalMember(0, "in_sync"),
		remoteMember(testRemoteDevice1n1, testNodeB, testUnidentifiedRemoteUUID, 1, 1, "in_sync"),
	}
	mdDevice := blkid.DeviceInfo{Name: testMDName, MDAction: "idle", MDState: "clean", MDMembers: map[string]string{testPartition0n1: "in_sync", testRemoteDevice1n1: "in_sync"}}
	volumeCR := unidentifiedVolume(1, ownerEntry(testUnreadableEntryUUID, k8s.StateReplacing, intPtr(0)))
	transitions := stubReplacementCalls(t, devices)
	var failed, removed string
	patches := gomonkey.ApplyFunc(mdraid.FailMember, func(_ context.Context, _ string, member string) error {
		failed = member

		return nil
	})
	t.Cleanup(patches.Reset)
	patches.ApplyFunc(mdraid.RemoveMember, func(_ context.Context, _ string, member string) error {
		removed = member

		return nil
	})

	err := completeFailRemove(context.Background(), nil, volumeCR, mdDevice, deviceMap(devices...), testNodeA, &volumeCR.Status.Partitions[0])
	if err != nil {
		t.Fatalf("completeFailRemove() err = %v", err)
	}
	if failed != testPartition0n1 || removed != testPartition0n1 || transitions[testUnreadableEntryUUID] != k8s.StateDeleting {
		t.Fatalf("failed=%q removed=%q transitions=%v; want the unidentified member %s failed, removed and its entry Deleting", failed, removed, transitions, testPartition0n1)
	}
}

// After a --replace the kernel marks the old member faulty; it is the
// unidentified local member at the Replacing entry's slot, so completion
// removes it and retires the entry instead of holding.
//
//nolint:paralleltest // gomonkey patches global functions
func TestCompleteReplaceMember_RemovesTheUnidentifiedFaultyMemberAtTheEntrySlot(t *testing.T) {
	devices := []blkid.DeviceInfo{
		unidentifiedLocalMember(0, "faulty"),
		remoteMember(testRemoteDevice1n1, testNodeB, testUnidentifiedRemoteUUID, 1, 1, "in_sync"),
		remoteMember(testDevice2n1, testNodeC, testUnidentifiedSpareUUID, 0, 1, "in_sync"),
	}
	mdDevice := blkid.DeviceInfo{Name: testMDName, MDAction: "idle", MDState: "active", MDMembers: map[string]string{
		testPartition0n1: "faulty", testRemoteDevice1n1: "in_sync", testDevice2n1: "in_sync",
	}}
	volumeCR := unidentifiedVolume(2, ownerEntry(testUnreadableEntryUUID, k8s.StateReplacing, intPtr(0)))
	transitions := stubReplacementCalls(t, devices)
	removed := ""
	patches := gomonkey.ApplyFunc(mdraid.RemoveMember, func(_ context.Context, _ string, member string) error {
		removed = member

		return nil
	})
	t.Cleanup(patches.Reset)

	err := completeReplaceMember(context.Background(), nil, volumeCR, mdDevice, deviceMap(devices...), testNodeA, &volumeCR.Status.Partitions[0])
	if err != nil {
		t.Fatalf("completeReplaceMember() err = %v", err)
	}
	if removed != testPartition0n1 || transitions[testUnreadableEntryUUID] != k8s.StateDeleting {
		t.Fatalf("removed=%q transitions=%v; want the unidentified faulty member %s removed and its entry Deleting", removed, transitions, testPartition0n1)
	}
}

// A --replace was issued but the Replacing mark was lost: the kernel member
// carrying want_replacement is unidentified, so the recovery must find its
// entry by slot and mark THAT entry, not silently mark nothing.
//
//nolint:paralleltest // gomonkey patches global functions
func TestRecoverMissedCRUpdate_MarksTheUnidentifiedMembersEntryBySlot(t *testing.T) {
	devices := []blkid.DeviceInfo{
		unidentifiedLocalMember(0, "in_sync,want_replacement"),
		remoteMember(testDevice2n1, testNodeC, testUnidentifiedSpareUUID, 0, 1, "spare,replacement"),
	}
	mdDevice := blkid.DeviceInfo{Name: testMDName, MDMembers: map[string]string{testPartition0n1: "in_sync,want_replacement", testDevice2n1: "spare,replacement"}}
	volumeCR := unidentifiedVolume(2,
		ownerEntry(testUnreadableEntryUUID, k8s.StateWantReplacement, intPtr(0)),
		meshstorv1.MeshStorVolumePartition{NodeID: testNodeC, NVMEoFNamespaceID: 2, PartitionUUID: testUnidentifiedSpareUUID, State: k8s.StateIdleSpare},
	)
	transitions := stubReplacementCalls(t, devices)

	recovered, err := recoverMissedCRUpdate(context.Background(), nil, volumeCR, mdDevice, deviceMap(devices...), testNodeA)
	if err != nil {
		t.Fatalf("recoverMissedCRUpdate() err = %v", err)
	}
	if !recovered || transitions[testUnreadableEntryUUID] != k8s.StateReplacing {
		t.Fatalf("recovered=%v transitions=%v; want the unidentified member's entry %s marked Replacing", recovered, transitions, testUnreadableEntryUUID)
	}
}

// A local --replace leaves two owner entries on one slot: the Replacing
// source keeps the slot it was last observed at (a replaced entry is never
// re-observed) and the copy that replaced it is observed at the same slot.
// With the one member there unidentified, the slot cannot tell whose it is —
// here the new copy's, the source's member already removed. The cancel must
// not take it for the source's healthy, no-longer-excess member and revert the
// source to Synced: a member two entries claim is neither's, as entryForMember
// already rules from the member's side.
//
//nolint:paralleltest // gomonkey patches global functions
func TestCancelReplacementIfObsolete_KeepsTheReplacementWhenAnotherOwnerEntryRecordsItsSlot(t *testing.T) {
	devices := []blkid.DeviceInfo{
		unidentifiedLocalMember(0, "in_sync"),
		remoteMember(testRemoteDevice1n1, testNodeB, testUnidentifiedRemoteUUID, 1, 1, "in_sync"),
	}
	mdDevice := blkid.DeviceInfo{Name: testMDName, MDAction: "idle", MDState: "active", MDMembers: map[string]string{testPartition0n1: "in_sync", testRemoteDevice1n1: "in_sync"}}
	volumeCR := unidentifiedVolume(2,
		ownerEntry(testUnreadableEntryUUID, k8s.StateReplacing, intPtr(0)),
		meshstorv1.MeshStorVolumePartition{NodeID: testNodeA, NVMEoFNamespaceID: 2, PartitionUUID: testUnidentifiedSiblingUUID, State: k8s.StateSynced, Slot: intPtr(0), Column: intPtr(1)},
		meshstorv1.MeshStorVolumePartition{NodeID: testNodeB, NVMEoFNamespaceID: 2, PartitionUUID: testUnidentifiedRemoteUUID, State: k8s.StateSynced, Slot: intPtr(1), Column: intPtr(1)},
	)
	transitions := stubReplacementCalls(t, devices)

	cancelled, err := cancelReplacementIfObsolete(context.Background(), nil, volumeCR, mdDevice, deviceMap(devices...), &volumeCR.Status.Partitions[0])
	if err != nil {
		t.Fatalf("cancelReplacementIfObsolete() err = %v", err)
	}
	if cancelled || len(transitions) != 0 {
		t.Fatalf("cancelled=%v transitions=%v; want the replacement kept: the member at slot 0 is claimed by two owner entries", cancelled, transitions)
	}
}
