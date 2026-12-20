// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume //nolint:testpackage // tests unexported functions

import (
	"context"
	"testing"

	"github.com/agiledragon/gomonkey/v2"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/mdraid"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

// Partition UUIDs of the Replacing CR entry and of its readable sibling in the
// unidentified-member scenarios below.
const (
	testUnidentifiedReplacingUUID = "77777701-aaaa-44a4-9b2a-07d927c803a7"
	testUnidentifiedSiblingUUID   = "77777701-bbbb-44a4-9b2a-07d927c803a7"
)

// unidentifiedMemberScenario builds a two-member array on host testNodeA whose
// only Replacing CR entry belongs to entryNodeID, and whose local member
// nvme0n1p1 has no readable identity this tick (blank PartitionUUID,
// MediaUnreadable): a UUID join for the entry cannot find it. The second
// member nvme1n1p1 is a readable local in_sync sibling. ReplicaCount 1 with two
// members satisfies completeFailRemove's excess+synced preconditions, and the
// same fixture serves completeReplaceMember, which has none.
func unidentifiedMemberScenario(entryNodeID string) (*meshstorv1.MeshStorVolume, blkid.DeviceInfo, map[string]blkid.DeviceInfo) {
	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Spec.ReplicaCount = 1
	volumeCR.Spec.StripeWidth = 1
	volumeCR.Status.NodeName = testNodeA
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: entryNodeID, NVMEoFNamespaceID: 1, PartitionUUID: testUnidentifiedReplacingUUID, State: k8s.StateReplacing},
	}
	mdDevice := blkid.DeviceInfo{
		Name:      testMDName,
		MDState:   "clean",
		MDAction:  "idle",
		MDMembers: map[string]string{testPartition0n1: "in_sync", testPartition1n1: "in_sync"},
	}
	deviceByName := map[string]blkid.DeviceInfo{
		testPartition0n1: {Name: testPartition0n1, DeviceType: blkid.TypePartition, DeviceTransport: blkid.TransportNVME, PartitionUUID: "", MediaUnreadable: true},
		testPartition1n1: {Name: testPartition1n1, DeviceType: blkid.TypePartition, DeviceTransport: blkid.TransportNVME, PartitionUUID: testUnidentifiedSiblingUUID, Column: 1},
	}

	return volumeCR, mdDevice, deviceByName
}

// recordStateTransitions patches RequestVolumePartitionStateUpdate to record
// the requested state per partition UUID instead of touching the API server.
func recordStateTransitions(t *testing.T) map[string]string {
	t.Helper()
	transitions := make(map[string]string)
	patches := gomonkey.ApplyMethodFunc(&k8s.Client{}, "RequestVolumePartitionStateUpdate",
		func(_ context.Context, _ *meshstorv1.MeshStorVolume, partitionUUID string, state string) error {
			transitions[partitionUUID] = state

			return nil
		})
	t.Cleanup(patches.Reset)

	return transitions
}

func TestCompleteReplaceMember_HostLocalEntryWaitsOnUnidentifiedMember(t *testing.T) { //nolint:paralleltest // gomonkey patches methods
	volumeCR, mdDevice, deviceByName := unidentifiedMemberScenario(testNodeA)
	replacing := &volumeCR.Status.Partitions[0]
	transitions := recordStateTransitions(t)

	err := completeReplaceMember(context.Background(), nil, volumeCR, mdDevice, deviceByName, testNodeA, replacing)
	if err != nil {
		t.Fatalf("completeReplaceMember() err = %v", err)
	}
	if len(transitions) != 0 {
		t.Fatalf("completeReplaceMember() transitioned %v while a host-local member's identity was unreadable; want no transition (wait for a readable scan)", transitions)
	}
}

func TestCompleteFailRemove_HostLocalEntryWaitsOnUnidentifiedMember(t *testing.T) { //nolint:paralleltest // gomonkey patches methods
	volumeCR, mdDevice, deviceByName := unidentifiedMemberScenario(testNodeA)
	replacing := &volumeCR.Status.Partitions[0]
	transitions := recordStateTransitions(t)

	err := completeFailRemove(context.Background(), nil, volumeCR, mdDevice, deviceByName, testNodeA, replacing)
	if err != nil {
		t.Fatalf("completeFailRemove() err = %v", err)
	}
	if len(transitions) != 0 {
		t.Fatalf("completeFailRemove() transitioned %v while a host-local member's identity was unreadable; want no transition (wait for a readable scan)", transitions)
	}
}

// A Replacing entry that lives on a remote node cannot be the unidentified
// local member (remotes are identified by their sysfs nguid), so an unreadable
// local sibling must not hold its completion: the join miss is conclusive.
func TestCompleteReplaceMember_RemoteEntryTransitionsDespiteUnidentifiedLocalSibling(t *testing.T) { //nolint:paralleltest // gomonkey patches methods
	volumeCR, mdDevice, deviceByName := unidentifiedMemberScenario(testNodeB)
	replacing := &volumeCR.Status.Partitions[0]
	transitions := recordStateTransitions(t)

	err := completeReplaceMember(context.Background(), nil, volumeCR, mdDevice, deviceByName, testNodeA, replacing)
	if err != nil {
		t.Fatalf("completeReplaceMember() err = %v", err)
	}
	if transitions[testUnidentifiedReplacingUUID] != k8s.StateDeleting {
		t.Fatalf("completeReplaceMember() transitions = %v; want the remote entry moved to Deleting despite an unidentified local sibling", transitions)
	}
}

func TestCompleteFailRemove_RemoteEntryTransitionsDespiteUnidentifiedLocalSibling(t *testing.T) { //nolint:paralleltest // gomonkey patches methods
	volumeCR, mdDevice, deviceByName := unidentifiedMemberScenario(testNodeB)
	replacing := &volumeCR.Status.Partitions[0]
	transitions := recordStateTransitions(t)

	err := completeFailRemove(context.Background(), nil, volumeCR, mdDevice, deviceByName, testNodeA, replacing)
	if err != nil {
		t.Fatalf("completeFailRemove() err = %v", err)
	}
	if transitions[testUnidentifiedReplacingUUID] != k8s.StateDeleting {
		t.Fatalf("completeFailRemove() transitions = %v; want the remote entry moved to Deleting despite an unidentified local sibling", transitions)
	}
}

// An unreadable REMOTE member keeps its sysfs nguid as PartitionUUID, so it
// never makes a join inconclusive: a host-local entry whose member is gone
// still completes to Deleting.
func TestCompleteReplaceMember_UnreadableRemoteMemberDoesNotHold(t *testing.T) { //nolint:paralleltest // gomonkey patches methods
	volumeCR, mdDevice, deviceByName := unidentifiedMemberScenario(testNodeA)
	deviceByName[testPartition0n1] = blkid.DeviceInfo{
		Name:            testPartition0n1,
		DeviceTransport: blkid.TransportNVMEoF,
		PartitionUUID:   "77777701-cccc-44a4-9b2a-07d927c803a7",
		MediaUnreadable: true,
	}
	replacing := &volumeCR.Status.Partitions[0]
	transitions := recordStateTransitions(t)

	err := completeReplaceMember(context.Background(), nil, volumeCR, mdDevice, deviceByName, testNodeA, replacing)
	if err != nil {
		t.Fatalf("completeReplaceMember() err = %v", err)
	}
	if transitions[testUnidentifiedReplacingUUID] != k8s.StateDeleting {
		t.Fatalf("completeReplaceMember() transitions = %v; want Deleting: an unreadable remote member still carries its nguid, the join miss is conclusive", transitions)
	}
}

// When the Replacing member IS found (faulty, replacement synced), an
// unidentified sibling is irrelevant: the removal proceeds and the entry moves
// to Deleting.
func TestCompleteReplaceMember_FoundMemberCompletesDespiteUnidentifiedSibling(t *testing.T) { //nolint:paralleltest // gomonkey patches methods
	volumeCR, mdDevice, deviceByName := unidentifiedMemberScenario(testNodeA)
	mdDevice.MDMembers[testPartition1n1] = "faulty"
	deviceByName[testPartition1n1] = blkid.DeviceInfo{Name: testPartition1n1, DeviceTransport: blkid.TransportNVME, PartitionUUID: testUnidentifiedReplacingUUID}
	volumeCR.Status.Partitions[0].Column = intPtr(1) // column 1 keeps the unidentified sibling's in_sync copy
	unidentifiedSibling := deviceByName[testPartition0n1]
	unidentifiedSibling.Column = 1
	deviceByName[testPartition0n1] = unidentifiedSibling
	replacing := &volumeCR.Status.Partitions[0]
	transitions := recordStateTransitions(t)

	removed := ""
	patches := gomonkey.ApplyFunc(mdraid.RemoveMember, func(_ context.Context, _ string, memberName string) error {
		removed = memberName

		return nil
	})
	patches.ApplyMethodFunc(&k8s.Client{}, "BumpObservedGenerations",
		func(_ context.Context, _ string, _ string, _ string, _ bool) error { return nil })
	t.Cleanup(patches.Reset)

	err := completeReplaceMember(context.Background(), nil, volumeCR, mdDevice, deviceByName, testNodeA, replacing)
	if err != nil {
		t.Fatalf("completeReplaceMember() err = %v", err)
	}
	if removed != testPartition1n1 {
		t.Fatalf("completeReplaceMember() removed %q; want the found faulty member %q", removed, testPartition1n1)
	}
	if transitions[testUnidentifiedReplacingUUID] != k8s.StateDeleting {
		t.Fatalf("completeReplaceMember() transitions = %v; want Deleting after removing the found member", transitions)
	}
}

// With every member readable and the Replacing member absent from the array,
// completeFailRemove concludes it is gone and moves the entry to Deleting.
func TestCompleteFailRemove_GoneAndReadableTransitionsToDeleting(t *testing.T) { //nolint:paralleltest // gomonkey patches methods
	volumeCR, mdDevice, deviceByName := unidentifiedMemberScenario(testNodeA)
	deviceByName[testPartition0n1] = blkid.DeviceInfo{Name: testPartition0n1, DeviceTransport: blkid.TransportNVME, PartitionUUID: "77777701-cccc-44a4-9b2a-07d927c803a7"}
	replacing := &volumeCR.Status.Partitions[0]
	transitions := recordStateTransitions(t)

	err := completeFailRemove(context.Background(), nil, volumeCR, mdDevice, deviceByName, testNodeA, replacing)
	if err != nil {
		t.Fatalf("completeFailRemove() err = %v", err)
	}
	if transitions[testUnidentifiedReplacingUUID] != k8s.StateDeleting {
		t.Fatalf("completeFailRemove() transitions = %v; want Deleting when the member is gone and every member is readable", transitions)
	}
}
