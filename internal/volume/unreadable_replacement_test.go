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
	otherUnpositionedFaulty := unpositionedFaultyLocalMember()
	otherUnpositionedFaulty.Name = testPartition2n1
	unidentifiedIdleSpare := unidentifiedLocalMember(-1, blkid.MDMemberStateIdleSpare)
	unidentifiedIdleSpare.Column = blkid.ColumnNone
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
			// Two faulty unpositioned unidentified members: either may be the
			// entry's.
			name: "two_unpositioned_faulty_members", entry: ownerEntry(testUnreadableEntryUUID, k8s.StateReplacing, intPtr(0)),
			members: map[string]string{testPartition0n1: "faulty", testPartition2n1: "faulty"},
			devices: []blkid.DeviceInfo{unpositionedFaultyLocalMember(), otherUnpositionedFaulty},
		},
		{
			// A member still at the entry's slot is its member; a faulty
			// unpositioned one beside it is another entry's retired member.
			name: "member_at_slot_wins_over_unpositioned_faulty", entry: ownerEntry(testUnreadableEntryUUID, k8s.StateReplacing, intPtr(0)),
			members:  map[string]string{testPartition0n1: "in_sync,want_replacement", testPartition2n1: "faulty"},
			devices:  []blkid.DeviceInfo{unidentifiedLocalMember(0, "in_sync,want_replacement"), otherUnpositionedFaulty},
			wantName: testPartition0n1, wantState: "in_sync,want_replacement",
		},
		{
			// An idle spare is unpositioned too, but it is not faulty: it holds
			// no data and nothing retired it, so it is no replaced entry's member.
			name: "unpositioned_idle_spare_is_not_the_retired_member", entry: ownerEntry(testUnreadableEntryUUID, k8s.StateReplacing, intPtr(0)),
			members: map[string]string{testPartition0n1: blkid.MDMemberStateIdleSpare},
			devices: []blkid.DeviceInfo{unidentifiedIdleSpare},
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
// fresh same-column copy must still be paired with IT, not with the healthy
// remote copy the latency fallback would pick, and the Replacing mark must
// land on its entry.
//
//nolint:paralleltest // gomonkey patches global functions
func TestInitiateReplaceMember_ReplacesTheUnidentifiedWantReplacementMember(t *testing.T) {
	freshCopy := remoteMember(testDevice2n1, testNodeC, testUnidentifiedSpareUUID, -1, blkid.ColumnNone, "")
	freshCopy.Holders = nil // not a member yet
	devices := []blkid.DeviceInfo{
		unidentifiedLocalMember(0, "in_sync"),
		remoteMember(testRemoteDevice1n1, testNodeB, testUnidentifiedRemoteUUID, 1, 1, "in_sync"),
		freshCopy,
	}
	mdDevice := blkid.DeviceInfo{
		Name: testMDName, MDAction: "idle", MDState: "active", MDRaidDisks: 2, MDCopies: 2,
		MDMembers:     map[string]string{testPartition0n1: "in_sync", testRemoteDevice1n1: "in_sync"},
		MDMemberSlots: map[string]int{testPartition0n1: 0, testRemoteDevice1n1: 1},
	}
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
	patchJoinMedia(t, nil)
	nodes := map[string]nodeinfo.NodeInfo{testNodeA: {Ready: true}, testNodeB: {Ready: true}, testNodeC: {Ready: true}}

	acted, err := initiateReplaceMember(context.Background(), nil, volumeCR, mdDevice, deviceMap(devices...), testNodeA, nodes)
	if err != nil {
		t.Fatalf("initiateReplaceMember() err = %v", err)
	}
	if !acted || replacedOld != testPartition0n1 || replacedWith != testDevice2n1 {
		t.Fatalf("acted=%v, --replace %q --with %q; want the unidentified WantReplacement member %s replaced with the fresh copy %s", acted, replacedOld, replacedWith, testPartition0n1, testDevice2n1)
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
	mdDevice := blkid.DeviceInfo{
		Name: testMDName, MDMembers: map[string]string{testPartition0n1: "in_sync,want_replacement", testDevice2n1: "spare,replacement"},
		MDMemberSlots: map[string]int{testPartition0n1: 0, testDevice2n1: 0},
	}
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

// unpositionedFaultyLocalMember is nvme0n1p1 as md leaves a faulty member: once
// no I/O is pending on it, remove_spares sets its raid_disk to -1, so sysfs
// reads slot "none" (Slot -1, no column) while it is still listed in the
// array until --remove. A --replace ends this way: raid10 marks the old member
// faulty when its replacement goes in_sync, and md unpositions it at once.
func unpositionedFaultyLocalMember() blkid.DeviceInfo {
	member := unidentifiedLocalMember(-1, "faulty")
	member.Column = blkid.ColumnNone

	return member
}

// recordRankAndRemove patches the generation bump and --remove to append to
// one call log, so a test can tell whether the survivors were ranked before
// the member left the array.
func recordRankAndRemove(t *testing.T) *[]string {
	t.Helper()
	var calls []string
	patches := gomonkey.ApplyMethodFunc(&k8s.Client{}, "BumpObservedGenerations", func(_ context.Context, _ string, _ string, _ string, _ bool) error {
		calls = append(calls, "bump")

		return nil
	})
	t.Cleanup(patches.Reset)
	patches.ApplyFunc(mdraid.RemoveMember, func(_ context.Context, _ string, member string) error {
		calls = append(calls, "remove "+member)

		return nil
	})

	return &calls
}

// The Replacing entry's member after its --replace completed is faulty and
// unpositioned; it is the only local member that is unidentified. Completion
// must still rank the survivors above it, then remove it and retire the entry —
// not hold on the missed slot join until ProcessMDDevice's faulty sweep
// removes it unranked.
//
//nolint:paralleltest // gomonkey patches global functions
func TestCompleteReplaceMember_RanksThenRemovesTheUnpositionedUnidentifiedReplacedMember(t *testing.T) {
	devices := []blkid.DeviceInfo{
		unpositionedFaultyLocalMember(),
		remoteMember(testRemoteDevice1n1, testNodeB, testUnidentifiedRemoteUUID, 1, 1, "in_sync"),
		remoteMember(testDevice2n1, testNodeC, testUnidentifiedSpareUUID, 0, 1, "in_sync"),
	}
	mdDevice := blkid.DeviceInfo{Name: testMDName, MDAction: "idle", MDState: "active", MDMembers: map[string]string{
		testPartition0n1: "faulty", testRemoteDevice1n1: "in_sync", testDevice2n1: "in_sync",
	}}
	volumeCR := unidentifiedVolume(2, ownerEntry(testUnreadableEntryUUID, k8s.StateReplacing, intPtr(0)))
	transitions := stubReplacementCalls(t, devices)
	calls := recordRankAndRemove(t)

	err := completeReplaceMember(context.Background(), nil, volumeCR, mdDevice, deviceMap(devices...), testNodeA, &volumeCR.Status.Partitions[0])
	if err != nil {
		t.Fatalf("completeReplaceMember() err = %v", err)
	}
	if !slices.Equal(*calls, []string{"bump", "remove " + testPartition0n1}) || transitions[testUnreadableEntryUUID] != k8s.StateDeleting {
		t.Fatalf("calls=%v transitions=%v; want the survivors ranked, then the unpositioned faulty member %s removed and its entry Deleting", *calls, transitions, testPartition0n1)
	}
}

// At replicaCount=1 a previous Probe failed the Replacing entry's member but
// its --remove (or the bump before it) did not succeed; md has unpositioned
// the faulty member since. The retry must finish the job — rank, remove,
// Deleting — without a second --fail.
//
//nolint:paralleltest // gomonkey patches global functions
func TestCompleteFailRemove_RanksThenRemovesTheAlreadyFailedUnpositionedUnidentifiedMember(t *testing.T) {
	devices := []blkid.DeviceInfo{
		unpositionedFaultyLocalMember(),
		remoteMember(testRemoteDevice1n1, testNodeB, testUnidentifiedRemoteUUID, 1, 1, "in_sync"),
	}
	mdDevice := blkid.DeviceInfo{Name: testMDName, MDAction: "idle", MDState: "clean", MDMembers: map[string]string{testPartition0n1: "faulty", testRemoteDevice1n1: "in_sync"}}
	volumeCR := unidentifiedVolume(1, ownerEntry(testUnreadableEntryUUID, k8s.StateReplacing, intPtr(0)))
	transitions := stubReplacementCalls(t, devices)
	calls := recordRankAndRemove(t)
	failed := ""
	patches := gomonkey.ApplyFunc(mdraid.FailMember, func(_ context.Context, _ string, member string) error {
		failed = member

		return nil
	})
	t.Cleanup(patches.Reset)

	err := completeFailRemove(context.Background(), nil, volumeCR, mdDevice, deviceMap(devices...), testNodeA, &volumeCR.Status.Partitions[0])
	if err != nil {
		t.Fatalf("completeFailRemove() err = %v", err)
	}
	if failed != "" || !slices.Equal(*calls, []string{"bump", "remove " + testPartition0n1}) || transitions[testUnreadableEntryUUID] != k8s.StateDeleting {
		t.Fatalf("failed=%q calls=%v transitions=%v; want no second --fail, the survivors ranked, then %s removed and its entry Deleting", failed, *calls, transitions, testPartition0n1)
	}
}

// A --replace of the unidentified WantReplacement member completed but its
// Replacing mark was lost: the old member is faulty and unpositioned, the
// array synced with an excess member. The recovery must mark the member's
// entry Replacing so completion retires it, not skip a member whose slot no
// longer names its entry.
//
//nolint:paralleltest // gomonkey patches global functions
func TestRecoverMissedCRUpdate_MarksTheEntryOfTheUnpositionedUnidentifiedReplacedMember(t *testing.T) {
	devices := []blkid.DeviceInfo{
		unpositionedFaultyLocalMember(),
		remoteMember(testRemoteDevice1n1, testNodeB, testUnidentifiedRemoteUUID, 1, 1, "in_sync"),
		remoteMember(testDevice2n1, testNodeC, testUnidentifiedSpareUUID, 0, 1, "in_sync"),
	}
	mdDevice := blkid.DeviceInfo{Name: testMDName, MDAction: "idle", MDState: "active", MDMembers: map[string]string{
		testPartition0n1: "faulty", testRemoteDevice1n1: "in_sync", testDevice2n1: "in_sync",
	}}
	volumeCR := unidentifiedVolume(2,
		ownerEntry(testUnreadableEntryUUID, k8s.StateWantReplacement, intPtr(0)),
		meshstorv1.MeshStorVolumePartition{NodeID: testNodeB, NVMEoFNamespaceID: 2, PartitionUUID: testUnidentifiedRemoteUUID, State: k8s.StateSynced, Slot: intPtr(1)},
		meshstorv1.MeshStorVolumePartition{NodeID: testNodeC, NVMEoFNamespaceID: 2, PartitionUUID: testUnidentifiedSpareUUID, State: k8s.StateIdleSpare},
	)
	transitions := stubReplacementCalls(t, devices)

	recovered, err := recoverMissedCRUpdate(context.Background(), nil, volumeCR, mdDevice, deviceMap(devices...), testNodeA)
	if err != nil {
		t.Fatalf("recoverMissedCRUpdate() err = %v", err)
	}
	if !recovered || transitions[testUnreadableEntryUUID] != k8s.StateReplacing {
		t.Fatalf("recovered=%v transitions=%v; want the unpositioned replaced member's entry %s marked Replacing", recovered, transitions, testUnreadableEntryUUID)
	}
}

// A local copy is marked WantReplacement while its member still reads, and an
// unrelated member that failed and lost its identity is unpositioned beside
// it. The entry's member is found by UUID, so the faulty one is not its: marked
// Replacing, the healthy entry would wait for a failure that never comes, and
// the cancel refuses while the faulty member keeps the array in excess.
//
//nolint:paralleltest // gomonkey patches global functions
func TestRecoverMissedCRUpdate_LeavesAnEntryWhoseMemberIsFoundByUUID(t *testing.T) {
	devices := []blkid.DeviceInfo{
		unpositionedFaultyLocalMember(),
		{
			Name: testPartition1n1, DeviceType: blkid.TypePartition, DeviceTransport: blkid.TransportNVME,
			PartitionUUID: testUnidentifiedSiblingUUID, Holders: []string{testMDName}, MDState: "in_sync", Slot: 0, Column: 1,
		},
		remoteMember(testRemoteDevice1n1, testNodeB, testUnidentifiedRemoteUUID, 1, 1, "in_sync"),
	}
	mdDevice := blkid.DeviceInfo{Name: testMDName, MDAction: "idle", MDState: "active", MDMembers: map[string]string{
		testPartition0n1: "faulty", testPartition1n1: "in_sync", testRemoteDevice1n1: "in_sync",
	}}
	volumeCR := unidentifiedVolume(2,
		ownerEntry(testUnidentifiedSiblingUUID, k8s.StateWantReplacement, intPtr(0)),
		meshstorv1.MeshStorVolumePartition{NodeID: testNodeB, NVMEoFNamespaceID: 2, PartitionUUID: testUnidentifiedRemoteUUID, State: k8s.StateSynced, Slot: intPtr(1)},
	)
	transitions := stubReplacementCalls(t, devices)

	recovered, err := recoverMissedCRUpdate(context.Background(), nil, volumeCR, mdDevice, deviceMap(devices...), testNodeA)
	if err != nil {
		t.Fatalf("recoverMissedCRUpdate() err = %v", err)
	}
	if recovered || len(transitions) != 0 {
		t.Fatalf("recovered=%v transitions=%v; want nothing marked: the faulty member is not the found entry's", recovered, transitions)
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

// Two replaced entries of the owner find nothing at their recorded slots, and
// the array holds one faulty unpositioned unidentified member: it may be
// either entry's retired member. Completion of the Replacing entry must not
// take it for its own — removing it and retiring the entry as Deleting past
// the absence branch's redundancy check — but hold until the faulty sweep,
// which names it through no entry (entryUUIDForMember), removes it.
//
//nolint:paralleltest // gomonkey patches global functions
func TestCompleteReplaceMember_HoldsWhenTwoReplacedEntriesClaimTheUnpositionedFaultyMember(t *testing.T) {
	devices := []blkid.DeviceInfo{
		unpositionedFaultyLocalMember(),
		remoteMember(testRemoteDevice1n1, testNodeB, testUnidentifiedRemoteUUID, 1, 1, "in_sync"),
		remoteMember(testDevice2n1, testNodeC, testUnidentifiedSpareUUID, 0, 1, "in_sync"),
	}
	mdDevice := blkid.DeviceInfo{Name: testMDName, MDAction: "idle", MDState: "active", MDMembers: map[string]string{
		testPartition0n1: "faulty", testRemoteDevice1n1: "in_sync", testDevice2n1: "in_sync",
	}}
	volumeCR := unidentifiedVolume(2,
		ownerEntry(testUnreadableEntryUUID, k8s.StateReplacing, intPtr(0)),
		meshstorv1.MeshStorVolumePartition{NodeID: testNodeA, NVMEoFNamespaceID: 2, PartitionUUID: testUnidentifiedSiblingUUID, State: k8s.StateWantReplacement, Slot: intPtr(1), Column: intPtr(1)},
	)
	transitions := stubReplacementCalls(t, devices)
	calls := recordRankAndRemove(t)

	err := completeReplaceMember(context.Background(), nil, volumeCR, mdDevice, deviceMap(devices...), testNodeA, &volumeCR.Status.Partitions[0])
	if err != nil {
		t.Fatalf("completeReplaceMember() err = %v", err)
	}
	if len(*calls) != 0 || len(transitions) != 0 {
		t.Fatalf("calls=%v transitions=%v; want a hold: the unpositioned faulty member is claimed by two replaced entries", *calls, transitions)
	}
}
