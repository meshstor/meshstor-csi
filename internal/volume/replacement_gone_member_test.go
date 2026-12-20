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
	"github.com/meshstor/meshstor-csi/internal/volumelock"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

const goneMemberVolumeID = "pvc-71717171-7171-4171-8171-717171717171"

var (
	errRankWriteRefused   = errors.New("the API server refused the rank write")
	errRemoveOfLiveMember = errors.New("mdadm remove failed: mdadm: hot remove failed for a1: Device or resource busy")
)

// A single-copy volume with two columns moved from node-a to this node,
// node-b. a1's entry is Replacing and a1 has already left the md array, a2 was
// retired before it. a1's entry is retired only when no in_sync member can be
// a1 itself and a1's column holds an in_sync member; when the md array holds
// exactly its members, it must be proven alive as well.
//
//nolint:paralleltest,funlen // gomonkey patches process-global symbols; one table of scenarios
func TestCompleteFailRemove_RetiresTheEntryOfAMemberThatAlreadyLeft(t *testing.T) {
	a1WithoutIdentity := blkid.DeviceInfo{
		Name: "a1", DeviceType: blkid.TypeDisk, DeviceTransport: blkid.TransportNVMEoF, PartitionUUID: "",
		Holders: []string{testMDName}, Slot: 0, Column: 1, MDState: mdraid.MemberStateInSync,
	}
	a2Member := blkid.DeviceInfo{
		Name: "a2", DeviceType: blkid.TypePartition, DeviceTransport: blkid.TransportNVMEoF, PartitionUUID: testColumn2AUUID,
		NVMEoFQualifiedName: blkid.NVMEoFSubsystemPrefix + ":tcp:" + testNodeA + ":" + testNodeB,
		Holders:             []string{testMDName}, Slot: 2, Column: 2, MDState: mdraid.MemberStateInSync,
	}
	for _, testCase := range []struct {
		name      string
		change    func(volumeCR *meshstorv1.MeshStorVolume, mdDevice *blkid.DeviceInfo, deviceByName map[string]blkid.DeviceInfo)
		proven    bool
		wantState string
	}{
		{
			name:      "the md array holds exactly its members and is proven alive",
			change:    func(_ *meshstorv1.MeshStorVolume, _ *blkid.DeviceInfo, _ map[string]blkid.DeviceInfo) {},
			proven:    true,
			wantState: k8s.StateDeleting,
		},
		{
			name:      "the md array is not proven alive",
			change:    func(_ *meshstorv1.MeshStorVolume, _ *blkid.DeviceInfo, _ map[string]blkid.DeviceInfo) {},
			proven:    false,
			wantState: "",
		},
		{
			name: "a member's block device is not in the scan",
			change: func(_ *meshstorv1.MeshStorVolume, _ *blkid.DeviceInfo, deviceByName map[string]blkid.DeviceInfo) {
				delete(deviceByName, "b2")
			},
			proven:    true,
			wantState: "",
		},
		{
			name: "b1 has left and a1 is still a member, in the scan without its identity",
			change: func(_ *meshstorv1.MeshStorVolume, mdDevice *blkid.DeviceInfo, deviceByName map[string]blkid.DeviceInfo) {
				delete(mdDevice.MDMembers, "b1")
				delete(mdDevice.MDMemberSlots, "b1")
				delete(deviceByName, "b1")
				mdDevice.MDMembers["a1"] = mdraid.MemberStateInSync
				mdDevice.MDMemberSlots["a1"] = 0
				deviceByName["a1"] = a1WithoutIdentity
			},
			proven:    true,
			wantState: "",
		},
		{
			name: "both members sit in column 2",
			change: func(_ *meshstorv1.MeshStorVolume, mdDevice *blkid.DeviceInfo, deviceByName map[string]blkid.DeviceInfo) {
				mdDevice.MDMemberSlots["b1"] = 2
				misplaced := deviceByName["b1"]
				misplaced.Slot = 2
				misplaced.Column = 2
				deviceByName["b1"] = misplaced
			},
			proven:    true,
			wantState: "",
		},
		{
			name: "a member is still rebuilding",
			change: func(_ *meshstorv1.MeshStorVolume, mdDevice *blkid.DeviceInfo, _ map[string]blkid.DeviceInfo) {
				mdDevice.MDMembers["b2"] = mdraid.MemberStateSpare
				mdDevice.MDAction = mdraid.MDActionRecover
			},
			proven:    true,
			wantState: "",
		},
		{
			name: "the entry is remote and the identity of b1, the local member of its column, is unreadable",
			change: func(_ *meshstorv1.MeshStorVolume, _ *blkid.DeviceInfo, deviceByName map[string]blkid.DeviceInfo) {
				unreadable := deviceByName["b1"]
				unreadable.PartitionUUID = ""
				unreadable.MediaUnreadable = true
				deviceByName["b1"] = unreadable
			},
			proven:    true,
			wantState: k8s.StateDeleting,
		},
		{
			name: "the entry is local and a local member's identity is unreadable",
			change: func(volumeCR *meshstorv1.MeshStorVolume, _ *blkid.DeviceInfo, deviceByName map[string]blkid.DeviceInfo) {
				volumeCR.Status.Partitions[0].NodeID = testNodeB
				unreadable := deviceByName["b2"]
				unreadable.PartitionUUID = ""
				unreadable.MediaUnreadable = true
				deviceByName["b2"] = unreadable
			},
			proven:    true,
			wantState: "",
		},
		{
			name: "a2 is still a member: the excess member's path does not ask for the proof",
			change: func(volumeCR *meshstorv1.MeshStorVolume, mdDevice *blkid.DeviceInfo, deviceByName map[string]blkid.DeviceInfo) {
				volumeCR.Status.Partitions[1].State = k8s.StateSynced
				mdDevice.MDMembers["a2"] = mdraid.MemberStateInSync
				mdDevice.MDMemberSlots["a2"] = 2
				deviceByName["a2"] = a2Member
			},
			proven:    false,
			wantState: k8s.StateDeleting,
		},
		{
			name: "a2 is still a member, b1 has left and a1 is still a member, in the scan without its identity",
			change: func(volumeCR *meshstorv1.MeshStorVolume, mdDevice *blkid.DeviceInfo, deviceByName map[string]blkid.DeviceInfo) {
				volumeCR.Status.Partitions[1].State = k8s.StateSynced
				mdDevice.MDMembers["a2"] = mdraid.MemberStateInSync
				mdDevice.MDMemberSlots["a2"] = 2
				deviceByName["a2"] = a2Member
				delete(mdDevice.MDMembers, "b1")
				delete(mdDevice.MDMemberSlots, "b1")
				delete(deviceByName, "b1")
				mdDevice.MDMembers["a1"] = mdraid.MemberStateInSync
				mdDevice.MDMemberSlots["a1"] = 0
				deviceByName["a1"] = a1WithoutIdentity
			},
			proven:    true,
			wantState: "",
		},
		{
			name: "b1 is failed and still listed, and a1 is still a member, not in the scan",
			change: func(_ *meshstorv1.MeshStorVolume, mdDevice *blkid.DeviceInfo, deviceByName map[string]blkid.DeviceInfo) {
				mdDevice.MDMembers["b1"] = mdraid.MemberStateFaulty
				delete(mdDevice.MDMemberSlots, "b1")
				failed := deviceByName["b1"]
				failed.Slot = -1
				failed.Column = blkid.ColumnNone
				failed.MDState = mdraid.MemberStateFaulty
				deviceByName["b1"] = failed
				mdDevice.MDMembers["a1"] = mdraid.MemberStateInSync
				mdDevice.MDMemberSlots["a1"] = 0
			},
			proven:    true,
			wantState: "",
		},
		{
			name: "a1 is listed without its block device and b1 serves its column: the rank write was refused",
			change: func(_ *meshstorv1.MeshStorVolume, mdDevice *blkid.DeviceInfo, _ map[string]blkid.DeviceInfo) {
				mdDevice.MDMembers["a1"] = blkid.MDMemberStateMissing
			},
			proven:    false,
			wantState: k8s.StateDeleting,
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			volumeCR := &meshstorv1.MeshStorVolume{}
			volumeCR.Name = goneMemberVolumeID
			volumeCR.Spec.ReplicaCount = 1
			volumeCR.Spec.StripeWidth = 2
			volumeCR.Status.NodeName = testNodeB
			volumeCR.Status.Phase = k8s.PhaseReplacing
			volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
				{PartitionUUID: testColumn1AUUID, NodeID: testNodeA, NVMEoFNamespaceID: 1, State: k8s.StateReplacing},
				{PartitionUUID: testColumn2AUUID, NodeID: testNodeA, NVMEoFNamespaceID: 2, State: k8s.StateDeleting},
				{PartitionUUID: testColumn1BUUID, NodeID: testNodeB, NVMEoFNamespaceID: 1, State: k8s.StateSynced},
				{PartitionUUID: testColumn2BUUID, NodeID: testNodeB, NVMEoFNamespaceID: 2, State: k8s.StateSynced},
			}
			mdDevice := blkid.DeviceInfo{
				Name: testMDName, DeviceType: blkid.TypeMD, MDState: mdraid.MDArrayStateActive, MDAction: mdraid.MDActionIdle, MDRaidDisks: 4, MDCopies: 2,
				MDMembers:     map[string]string{"b1": mdraid.MemberStateInSync, "b2": mdraid.MemberStateInSync},
				MDMemberSlots: map[string]int{"b1": 1, "b2": 3},
			}
			deviceByName := map[string]blkid.DeviceInfo{
				"b1": {
					Name: "b1", DeviceType: blkid.TypePartition, DeviceTransport: blkid.TransportNVME, PartitionUUID: testColumn1BUUID,
					Holders: []string{testMDName}, Slot: 1, Column: 1, MDState: mdraid.MemberStateInSync,
				},
				"b2": {
					Name: "b2", DeviceType: blkid.TypePartition, DeviceTransport: blkid.TransportNVME, PartitionUUID: testColumn2BUUID,
					Holders: []string{testMDName}, Slot: 3, Column: 2, MDState: mdraid.MemberStateInSync,
				},
			}
			testCase.change(volumeCR, &mdDevice, deviceByName)
			patches := gomonkey.ApplyFunc(blkid.IsMDDeviceProvenNotBroken, func(_ context.Context, _ string) bool { return testCase.proven })
			t.Cleanup(patches.Reset)
			transitions := recordStateTransitions(t)

			err := completeFailRemove(context.Background(), nil, volumeCR, mdDevice, deviceByName, testNodeB, &volumeCR.Status.Partitions[0])
			if err != nil {
				t.Fatalf("completeFailRemove() err = %v", err)
			}
			if transitions[testColumn1AUUID] != testCase.wantState {
				t.Fatalf("a1's entry was written %q, want %q (md members %v)", transitions[testColumn1AUUID], testCase.wantState, mdDevice.MDMembers)
			}
		})
	}
}

// singleCopyMove plays md, the device scan and the msvol of a single-copy
// volume that is moving from node-a to this node, node-b: the old remote member
// a1 sits beside the synced local member b1. md refuses to remove a member it
// has not failed, and the rank write fails rankFailures more times.
type singleCopyMove struct {
	volumeCR          *meshstorv1.MeshStorVolume
	mdDevice          blkid.DeviceInfo
	deviceByName      map[string]blkid.DeviceInfo
	failedByMD        map[string]bool
	rankFailures      int
	failDetachedCalls int
}

//nolint:funlen // one scenario and its fakes
func newSingleCopyMove(t *testing.T, a1EntryState string) *singleCopyMove {
	t.Helper()
	move := &singleCopyMove{failedByMD: map[string]bool{}}
	move.volumeCR = &meshstorv1.MeshStorVolume{}
	move.volumeCR.Name = goneMemberVolumeID
	move.volumeCR.Spec.ReplicaCount = 1
	move.volumeCR.Spec.StripeWidth = 1
	move.volumeCR.Status.NodeName = testNodeB
	move.volumeCR.Status.Phase = k8s.PhaseReplacing
	move.volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{PartitionUUID: testColumn1AUUID, NodeID: testNodeA, NVMEoFNamespaceID: 1, State: a1EntryState},
		{PartitionUUID: testColumn1BUUID, NodeID: testNodeB, NVMEoFNamespaceID: 1, State: k8s.StateSynced},
	}
	move.mdDevice = blkid.DeviceInfo{
		Name: testMDName, DeviceType: blkid.TypeMD, MDUUID: volumeid.GetMDDeviceUUID(goneMemberVolumeID),
		MDState: mdraid.MDArrayStateClean, MDAction: mdraid.MDActionIdle, MDRaidDisks: 2, MDCopies: 2,
		MDMembers:     map[string]string{"a1": mdraid.MemberStateInSync, "b1": mdraid.MemberStateInSync},
		MDMemberSlots: map[string]int{"a1": 0, "b1": 1},
	}
	move.deviceByName = map[string]blkid.DeviceInfo{
		"a1": {
			Name: "a1", DeviceType: blkid.TypePartition, DeviceTransport: blkid.TransportNVMEoF, PartitionUUID: testColumn1AUUID,
			NVMEoFQualifiedName: blkid.NVMEoFSubsystemPrefix + ":tcp:" + testNodeA + ":" + testNodeB,
			Holders:             []string{testMDName}, Slot: 0, Column: 1, MDState: mdraid.MemberStateInSync,
		},
		"b1": {
			Name: "b1", DeviceType: blkid.TypePartition, DeviceTransport: blkid.TransportNVME, PartitionUUID: testColumn1BUUID,
			Holders: []string{testMDName}, Slot: 1, Column: 1, MDState: mdraid.MemberStateInSync,
		},
	}

	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	patches.ApplyFunc(devicecache.GetDevices, func(_ context.Context) ([]blkid.DeviceInfo, error) {
		devices := []blkid.DeviceInfo{move.mdDevice}
		for _, name := range []string{"a1", "b1"} {
			device, present := move.deviceByName[name]
			if present {
				devices = append(devices, device)
			}
		}

		return devices, nil
	})
	patches.ApplyFunc(IsMountedDevice, func(_ string) (string, error) { return "", nil })
	patches.ApplyFunc(PodMountPaths, func(_ string) ([]string, error) { return nil, nil })
	patches.ApplyFunc(blkid.IsMDDeviceProvenNotBroken, func(_ context.Context, _ string) bool { return true })
	patches.ApplyFunc(mdraid.FailMember, func(_ context.Context, _ string, memberName string) error {
		move.failedByMD[memberName] = true
		move.mdDevice.MDMembers[memberName] = mdraid.MemberStateFaulty

		return nil
	})
	// mdadm --fail detached fails every member whose block device no longer opens.
	patches.ApplyFunc(mdraid.FailDetachedMembers, func(_ context.Context, _ string) error {
		move.failDetachedCalls++
		for memberName := range move.mdDevice.MDMembers {
			_, present := move.deviceByName[memberName]
			if !present {
				move.failedByMD[memberName] = true
			}
		}

		return nil
	})
	patches.ApplyFunc(mdraid.RemoveMember, func(_ context.Context, _ string, memberName string) error {
		if !move.failedByMD[memberName] {
			return errRemoveOfLiveMember
		}
		delete(move.mdDevice.MDMembers, memberName)
		delete(move.mdDevice.MDMemberSlots, memberName)

		return nil
	})
	patches.ApplyMethodFunc(&k8s.Client{}, "BumpObservedGenerations",
		func(_ context.Context, _ string, _ string, _ string, _ bool) error {
			if move.rankFailures > 0 {
				move.rankFailures--

				return errRankWriteRefused
			}

			return nil
		})
	patches.ApplyMethodFunc(&k8s.Client{}, "RequestVolumePartitionStateUpdate",
		func(_ context.Context, volumeCR *meshstorv1.MeshStorVolume, partitionUUID string, state string) error {
			for i := range volumeCR.Status.Partitions {
				if volumeCR.Status.Partitions[i].PartitionUUID == partitionUUID {
					volumeCR.Status.Partitions[i].State = state
				}
			}

			return nil
		})

	return move
}

// failMember is md failing a member on a write error.
func (m *singleCopyMove) failMember(memberName string) {
	m.failedByMD[memberName] = true
	m.mdDevice.MDMembers[memberName] = mdraid.MemberStateFaulty
	device := m.deviceByName[memberName]
	device.MDState = mdraid.MemberStateFaulty
	m.deviceByName[memberName] = device
}

// loseDevice takes a member's block device away: the scan reads the member missing.
func (m *singleCopyMove) loseDevice(memberName string) {
	delete(m.deviceByName, memberName)
	m.mdDevice.MDMembers[memberName] = mdraid.MemberStateMissing
}

// pass runs the node's steps on the md array in their order: the removal of
// failed members, then the replacement step.
func (m *singleCopyMove) pass(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	ProcessMDDevice(ctx, &k8s.Client{}, &volumelock.Map{}, testNodeB, m.mdDevice,
		map[string]meshstorv1.MeshStorVolume{m.mdDevice.MDUUID: *m.volumeCR}, m.deviceByName)
	err := ProcessPartitionReplacement(ctx, &k8s.Client{}, m.volumeCR, m.mdDevice, testNodeB, map[string]nodeinfo.NodeInfo{})
	if err != nil {
		t.Fatalf("ProcessPartitionReplacement() err = %v", err)
	}
}

// node-a is lost with writes in flight after a1 was marked Replacing: md failed
// a1 itself and a1's block device is gone. The pass removes a1, which leaves the
// md array without an excess member, and retires a1's entry.
//
//nolint:paralleltest // gomonkey patches process-global symbols
func TestSingleCopyMove_RetiresTheOldEntryAfterItsFailedMemberLeft(t *testing.T) {
	move := newSingleCopyMove(t, k8s.StateReplacing)
	move.failMember("a1")
	move.loseDevice("a1")

	move.pass(t)

	_, listed := move.mdDevice.MDMembers["a1"]
	entryState := move.volumeCR.Status.Partitions[0].State
	if listed || entryState != k8s.StateDeleting {
		t.Fatalf("a1 listed %v, entry %s; want false, %s", listed, entryState, k8s.StateDeleting)
	}
}

// md failed a1 on a write error and the rank write that precedes its removal is
// refused, so a1 stays listed and the recovery marks its entry Replacing. Then
// node-a is lost and a1's block device goes. The next pass removes a1 and
// retires its entry.
//
//nolint:paralleltest // gomonkey patches process-global symbols
func TestSingleCopyMove_RetiresTheOldEntryMarkedByTheRecovery(t *testing.T) {
	move := newSingleCopyMove(t, k8s.StateSynced)
	move.failMember("a1")
	move.rankFailures = 1

	move.pass(t)

	entryState := move.volumeCR.Status.Partitions[0].State
	if entryState != k8s.StateReplacing {
		t.Fatalf("after the refused rank write a1's entry is %s, want %s from the recovery", entryState, k8s.StateReplacing)
	}

	move.loseDevice("a1")
	move.pass(t)

	_, listed := move.mdDevice.MDMembers["a1"]
	entryState = move.volumeCR.Status.Partitions[0].State
	if listed || entryState != k8s.StateDeleting {
		t.Fatalf("a1 listed %v, entry %s; want false, %s", listed, entryState, k8s.StateDeleting)
	}
}

// node-a is lost while the volume is idle after a1 was marked Replacing: a1's
// block device is gone and md still holds a1 in_sync. The pass tells md, removes
// a1 and retires a1's entry; the pass after it changes nothing.
//
//nolint:paralleltest // gomonkey patches process-global symbols
func TestSingleCopyMove_TellsMDAboutTheOldMembersGoneDeviceAndRetiresItsEntry(t *testing.T) {
	move := newSingleCopyMove(t, k8s.StateReplacing)
	move.loseDevice("a1")

	for pass := 1; pass <= 2; pass++ {
		move.pass(t)

		_, listed := move.mdDevice.MDMembers["a1"]
		entryState := move.volumeCR.Status.Partitions[0].State
		if move.failDetachedCalls != 1 || listed || entryState != k8s.StateDeleting {
			t.Fatalf("after pass %d: fail-detached calls %d, a1 listed %v, entry %s; want 1, false, %s",
				pass, move.failDetachedCalls, listed, entryState, k8s.StateDeleting)
		}
	}
}

// The new local member b1 loses its block device after a1 was marked
// Replacing. The pass tells md and removes b1; a1 is the column's last member,
// so its mark is cancelled and its partition is kept.
//
//nolint:paralleltest // gomonkey patches process-global symbols
func TestSingleCopyMove_KeepsTheOldPartitionWhenTheNewMembersDeviceIsGone(t *testing.T) {
	move := newSingleCopyMove(t, k8s.StateReplacing)
	move.loseDevice("b1")

	move.pass(t)

	_, listed := move.mdDevice.MDMembers["a1"]
	entryState := move.volumeCR.Status.Partitions[0].State
	if move.failDetachedCalls != 1 || !listed || entryState != k8s.StateSynced {
		t.Fatalf("fail-detached calls %d, a1 listed %v, entry %s; want 1, true, %s", move.failDetachedCalls, listed, entryState, k8s.StateSynced)
	}
}
