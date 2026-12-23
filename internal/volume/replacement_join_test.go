// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume //nolint:testpackage // tests unexported functions

import (
	"context"
	"errors"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/mdraid"
	"github.com/meshstor/meshstor-csi/internal/nodeinfo"
	"github.com/meshstor/meshstor-csi/internal/nvmeof"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/pkg/goparted"
)

// Fresh copies of the join tests besides d1: node-e's column-1 copy and the
// column-2 copies of node-c and node-d.
const (
	testNodeE            = "node-e"
	testJoinColumn1EUUID = "77777701-e1e1-44a4-9b2a-07d927c803a7"
	testJoinColumn2CUUID = "77777702-c2c2-44a4-9b2a-07d927c803a7"
	testJoinColumn2DUUID = "77777702-d2d2-44a4-9b2a-07d927c803a7"
	testLocalFresh       = "nvme0n1p2"
)

// testColumnSize is the size in bytes of every fresh copy in the join
// fixtures and of each mirror column of their md arrays.
const testColumnSize uint64 = 1 << 30

// patchJoinMedia stubs the join's media reads: no device has a live holder,
// and each device's superblock reads as readings[name], an absent reading
// meaning blank.
func patchJoinMedia(t *testing.T, readings map[string]blkid.MDSuperblock) {
	t.Helper()
	patches := gomonkey.ApplyFunc(blkid.GetDeviceHolders, func(_ string, _ bool) []string { return nil })
	t.Cleanup(patches.Reset)
	patches.ApplyMethod(reflect.TypeFor[*blkid.DeviceInfo](), "ExamineMDSuperblock",
		func(device *blkid.DeviceInfo, _ context.Context) (blkid.MDSuperblock, error) {
			return readings[device.Name], nil
		})
}

// joinArray is a full replicaCount=2, stripeWidth=1 array of node-b's b1
// (slot 0) and node-c's c1 (slot 1), with node-d's fresh column-1 copy d1
// outside it, as big as the array. b1's entry is WantReplacement, so the
// ranking picks it without a latency probe. d1's entry is Partitions[2].
func joinArray() (*meshstorv1.MeshStorVolume, blkid.DeviceInfo, map[string]blkid.DeviceInfo) {
	freshD1 := remoteMember("d1", testNodeD, testJoinColumn1DUUID, -1, blkid.ColumnNone, "")
	freshD1.Holders = nil // a non-member: FindFaultyOrSlowestPartition reads membership from Holders
	freshD1.Size = testColumnSize
	deviceByName := deviceMap(
		remoteMember("b1", testNodeB, testColumn1BUUID, 0, 1, mdraid.MemberStateInSync),
		remoteMember("c1", testNodeC, testColumn1CUUID, 1, 1, mdraid.MemberStateInSync),
		freshD1,
	)
	mdDevice := blkid.DeviceInfo{
		Name: testMDName, MDAction: "idle", MDState: "active", MDRaidDisks: 2, MDCopies: 2, Size: testColumnSize,
		MDMembers:     map[string]string{"b1": mdraid.MemberStateInSync, "c1": mdraid.MemberStateInSync},
		MDMemberSlots: map[string]int{"b1": 0, "c1": 1},
	}
	volumeCR := replaceVolumeCR()
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: testNodeB, PartitionUUID: testColumn1BUUID, State: k8s.StateWantReplacement},
		{NodeID: testNodeC, PartitionUUID: testColumn1CUUID, State: k8s.StateSynced},
		{NodeID: testNodeD, PartitionUUID: testJoinColumn1DUUID, State: k8s.StateCreated},
	}

	return volumeCR, mdDevice, deviceByName
}

// A fresh copy joins only from an entry that names a copy which never joined
// (Created), or whose membership was removed (Missing, Spare). A Deleting,
// Requested or Synced entry is never a NEW.
//
//nolint:paralleltest // gomonkey patches global functions
func TestInitiateReplaceMember_JoinsAFreshCopyOnlyFromAUsableEntry(t *testing.T) {
	testCases := []struct {
		state    string
		wantJoin bool
	}{
		{state: k8s.StateCreated, wantJoin: true},
		{state: k8s.StateMissing, wantJoin: true},
		{state: k8s.StateIdleSpare, wantJoin: true},
		{state: k8s.StateDeleting},
		{state: k8s.StateRequested},
		{state: k8s.StateSynced},
	}
	for _, testCase := range testCases {
		t.Run(testCase.state, func(t *testing.T) {
			volumeCR, mdDevice, deviceByName := joinArray()
			volumeCR.Status.Partitions[2].State = testCase.state
			recorder := recordReplaceMember(t, deviceByName)
			patchJoinMedia(t, nil)

			acted, err := initiateReplaceMember(context.Background(), &k8s.Client{}, volumeCR, mdDevice, deviceByName, testNodeA, nil)
			if err != nil {
				t.Fatalf("initiateReplaceMember() err = %v", err)
			}
			if !testCase.wantJoin {
				if acted || recorder.oldMember != "" || len(recorder.states) != 0 {
					t.Fatalf("acted=%v, --replace %q --with %q, states %v; a %s entry names no copy to join", acted, recorder.oldMember, recorder.newMember, recorder.states, testCase.state)
				}

				return
			}
			if !acted || recorder.oldMember != "b1" || recorder.newMember != "d1" {
				t.Fatalf("acted=%v, --replace %q --with %q; want --replace b1 --with d1 from a %s entry", acted, recorder.oldMember, recorder.newMember, testCase.state)
			}
			if recorder.states[testColumn1BUUID] != k8s.StateReplacing || volumeCR.Status.Phase != k8s.PhaseReplacing {
				t.Fatalf("states %v, phase %q; want b1 Replacing and the volume in phase %s", recorder.states, volumeCR.Status.Phase, k8s.PhaseReplacing)
			}
		})
	}
}

// A partition whose superblock holds this array's data, or cannot be read,
// is never a NEW: --replace --with would overwrite it. A spare-role
// superblock (a NEW the fork removed after a refused slot write) holds no
// data and joins.
//
//nolint:paralleltest // gomonkey patches global functions
func TestInitiateReplaceMember_NeverJoinsADataBearingOrUnreadablePartition(t *testing.T) {
	testCases := []struct {
		name     string
		reading  blkid.MDSuperblock
		wantJoin bool
	}{
		{name: "data-bearing superblock", reading: blkid.MDSuperblock{Events: 42, Role: "Active device 0", RaidDisks: 2, Copies: 2}},
		{name: "unreadable superblock", reading: blkid.MDSuperblock{Events: blkid.EventsUnknown}},
		{name: "spare-role superblock", reading: blkid.MDSuperblock{Events: 22, Role: "spare"}, wantJoin: true},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			volumeCR, mdDevice, deviceByName := joinArray()
			recorder := recordReplaceMember(t, deviceByName)
			patchJoinMedia(t, map[string]blkid.MDSuperblock{"d1": testCase.reading})

			acted, err := initiateReplaceMember(context.Background(), &k8s.Client{}, volumeCR, mdDevice, deviceByName, testNodeA, nil)
			if err != nil {
				t.Fatalf("initiateReplaceMember() err = %v", err)
			}
			if testCase.wantJoin {
				if !acted || recorder.oldMember != "b1" || recorder.newMember != "d1" {
					t.Fatalf("acted=%v, --replace %q --with %q; want --replace b1 --with d1 for a %s", acted, recorder.oldMember, recorder.newMember, testCase.name)
				}

				return
			}
			if acted || recorder.oldMember != "" || len(recorder.states) != 0 {
				t.Fatalf("acted=%v, --replace %q --with %q, states %v; a %s must never join", acted, recorder.oldMember, recorder.newMember, recorder.states, testCase.name)
			}
		})
	}
}

// A local copy whose media reads CREATING is not zeroed yet and never a NEW,
// whatever its entry says: a type read that failed when the entry was
// recorded can leave such a partition with a Created entry. Only a positive
// CREATING reading holds it; an unknown type is not CREATING, as a remote
// copy's never reads.
//
//nolint:paralleltest // gomonkey patches global functions
func TestInitiateReplaceMember_NeverJoinsAPartitionStillBeingZeroed(t *testing.T) {
	testCases := []struct {
		name          string
		partitionType string
		wantJoin      bool
	}{
		{name: "media reads CREATING", partitionType: blkid.CreatingPartitionType},
		{name: "media reads ready", partitionType: zeroingLinuxRAIDType, wantJoin: true},
		{name: "type unknown", partitionType: "", wantJoin: true},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			volumeCR, mdDevice, deviceByName := joinArray()
			// The local node's own fresh column-1 copy, with a Created entry, in place of node-d's.
			delete(deviceByName, "d1")
			deviceByName[testLocalFresh] = blkid.DeviceInfo{
				Name: testLocalFresh, DeviceType: blkid.TypePartition, DeviceTransport: blkid.TransportNVME,
				PartitionUUID: testColumn1AUUID, PartitionType: testCase.partitionType, Slot: -1, Column: blkid.ColumnNone,
			}
			volumeCR.Status.Partitions[2] = meshstorv1.MeshStorVolumePartition{NodeID: testNodeA, PartitionUUID: testColumn1AUUID, State: k8s.StateCreated}
			recorder := recordReplaceMember(t, deviceByName)
			patchJoinMedia(t, nil)

			acted, err := initiateReplaceMember(context.Background(), &k8s.Client{}, volumeCR, mdDevice, deviceByName, testNodeA, nil)
			if err != nil {
				t.Fatalf("initiateReplaceMember() err = %v", err)
			}
			if testCase.wantJoin {
				if !acted || recorder.oldMember != "b1" || recorder.newMember != testLocalFresh {
					t.Fatalf("acted=%v, --replace %q --with %q; want --replace b1 --with %s when the %s", acted, recorder.oldMember, recorder.newMember, testLocalFresh, testCase.name)
				}

				return
			}
			if acted || recorder.oldMember != "" || len(recorder.states) != 0 {
				t.Fatalf("acted=%v, --replace %q --with %q, states %v; a partition whose %s must never join", acted, recorder.oldMember, recorder.newMember, recorder.states, testCase.name)
			}
		})
	}
}

// A faulty candidate is never the OLD of a --replace: its slot frees soon,
// and the pinned path fills it.
//
//nolint:paralleltest // gomonkey patches global functions
func TestInitiateReplaceMember_SkipsAFaultyCandidate(t *testing.T) {
	volumeCR, mdDevice, deviceByName := joinArray()
	mdDevice.MDMembers["b1"] = mdraid.MemberStateFaulty
	faultyB1 := deviceByName["b1"]
	faultyB1.MDState = mdraid.MemberStateFaulty
	deviceByName["b1"] = faultyB1
	recorder := recordReplaceMember(t, deviceByName)
	patchJoinMedia(t, nil)

	acted, err := initiateReplaceMember(context.Background(), &k8s.Client{}, volumeCR, mdDevice, deviceByName, testNodeA, nil)
	if err != nil {
		t.Fatalf("initiateReplaceMember() err = %v", err)
	}
	if acted || recorder.oldMember != "" || len(recorder.states) != 0 {
		t.Fatalf("acted=%v, --replace %q --with %q, states %v; a faulty candidate must not be replaced", acted, recorder.oldMember, recorder.newMember, recorder.states)
	}
}

// mdadm replaces only a member that holds a slot. An idle spare on a
// drain-source node is never OLD; the slowest positioned member of the column
// is.
//
//nolint:paralleltest // gomonkey patches global functions
func TestInitiateReplaceMember_NeverPicksAMemberWithoutASlot(t *testing.T) {
	volumeCR, mdDevice, deviceByName := joinArray()
	volumeCR.Status.Partitions[0].State = k8s.StateSynced // no WantReplacement: the ranking falls through to latency
	deviceByName["s1"] = remoteMember("s1", "node-s", testColumn1SpareBUUID, -1, blkid.ColumnNone, blkid.MDMemberStateIdleSpare)
	mdDevice.MDMembers["s1"] = blkid.MDMemberStateIdleSpare
	volumeCR.Status.Partitions = append(volumeCR.Status.Partitions,
		meshstorv1.MeshStorVolumePartition{NodeID: "node-s", PartitionUUID: testColumn1SpareBUUID, State: k8s.StateIdleSpare})
	nodes := nodesWithSlowest(testNodeB, testNodeC)
	nodes["node-s"] = nodeinfo.NodeInfo{Ready: true, Unschedulable: true}
	recorder := recordReplaceMember(t, deviceByName)
	patchJoinMedia(t, nil)
	patchControllersAnswer(t)

	acted, err := initiateReplaceMember(context.Background(), &k8s.Client{}, volumeCR, mdDevice, deviceByName, testNodeA, nodes)
	if err != nil {
		t.Fatalf("initiateReplaceMember() err = %v", err)
	}
	if !acted || recorder.oldMember != "b1" || recorder.newMember != "d1" || recorder.states[testColumn1BUUID] != k8s.StateReplacing {
		t.Fatalf("acted=%v, --replace %q --with %q, states %v; want --replace b1 --with d1: s1 holds no slot, b1 is the slowest member",
			acted, recorder.oldMember, recorder.newMember, recorder.states)
	}
}

// nodesWithSlowest makes slowNodeID the slowest node for the ranking's latency tier.
func nodesWithSlowest(slowNodeID, otherNodeID string) map[string]nodeinfo.NodeInfo {
	return map[string]nodeinfo.NodeInfo{
		slowNodeID:  {Ready: true, NetworkLatency: 50 * time.Millisecond},
		otherNodeID: {Ready: true, NetworkLatency: 10 * time.Millisecond},
	}
}

func patchControllersAnswer(t *testing.T) {
	t.Helper()
	patches := gomonkey.ApplyFunc(nvmeof.MeasureControllerLatency, func(_ context.Context, _ string) (time.Duration, error) { return time.Millisecond, nil })
	t.Cleanup(patches.Reset)
}

// --replace pins NEW into OLD's slot, so OLD must hold a slot in NEW's column.
// A member whose scan row carries no column reads by its UUID, here one that
// names column 2 while the member sits in slot 1, column 1: its WantReplacement
// entry does not make it OLD, the slowest member seated in column 2 is.
//
//nolint:paralleltest // gomonkey patches global functions
func TestInitiateReplaceMember_NeverPicksAMemberSeatedOutsideTheColumn(t *testing.T) {
	const misreadC1UUID = "77777702-c1c1-44a4-9b2a-07d927c803a7"
	freshD2 := remoteMember("d2", testNodeD, testJoinColumn2DUUID, -1, blkid.ColumnNone, "")
	freshD2.Holders = nil // a non-member
	deviceByName := deviceMap(
		remoteMember("b1", testNodeB, testColumn1BUUID, 0, 1, mdraid.MemberStateInSync),
		remoteMember("c1", testNodeC, misreadC1UUID, 1, blkid.ColumnNone, mdraid.MemberStateInSync),
		remoteMember("b2", testNodeB, testColumn2BUUID, 2, 2, mdraid.MemberStateInSync),
		remoteMember("c2", testNodeC, testJoinColumn2CUUID, 3, 2, mdraid.MemberStateInSync),
		freshD2,
	)
	mdDevice := blkid.DeviceInfo{
		Name: testMDName, MDAction: "idle", MDState: "active", MDRaidDisks: 4, MDCopies: 2,
		MDMembers: map[string]string{
			"b1": mdraid.MemberStateInSync, "c1": mdraid.MemberStateInSync, "b2": mdraid.MemberStateInSync, "c2": mdraid.MemberStateInSync,
		},
		MDMemberSlots: map[string]int{"b1": 0, "c1": 1, "b2": 2, "c2": 3},
	}
	volumeCR := replaceVolumeCR()
	volumeCR.Spec.StripeWidth = 2
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: testNodeB, PartitionUUID: testColumn1BUUID, State: k8s.StateSynced},
		{NodeID: testNodeC, PartitionUUID: misreadC1UUID, State: k8s.StateWantReplacement},
		{NodeID: testNodeB, PartitionUUID: testColumn2BUUID, State: k8s.StateSynced},
		{NodeID: testNodeC, PartitionUUID: testJoinColumn2CUUID, State: k8s.StateSynced},
		{NodeID: testNodeD, PartitionUUID: testJoinColumn2DUUID, State: k8s.StateCreated},
		{NodeID: testNodeD, PartitionUUID: testJoinColumn1DUUID, State: k8s.StateCreating},
	}
	recorder := recordReplaceMember(t, deviceByName)
	patchJoinMedia(t, nil)
	patchControllersAnswer(t)

	acted, err := initiateReplaceMember(context.Background(), &k8s.Client{}, volumeCR, mdDevice, deviceByName, testNodeA, nodesWithSlowest(testNodeB, testNodeC))
	if err != nil {
		t.Fatalf("initiateReplaceMember() err = %v", err)
	}
	if !acted || recorder.oldMember != "b2" || recorder.newMember != "d2" || recorder.states[testColumn2BUUID] != k8s.StateReplacing {
		t.Fatalf("acted=%v, --replace %q --with %q, states %v; want --replace b2 --with d2: c1 holds slot 1 in column 1, so d2 must not be pinned there",
			acted, recorder.oldMember, recorder.newMember, recorder.states)
	}
}

// A positioned member is placed by the array's own slot map: a scan row that
// carries neither a column nor a UUID does not hold the join.
//
//nolint:paralleltest // gomonkey patches global functions
func TestInitiateReplaceMember_PlacesAPositionedMemberByItsSlot(t *testing.T) {
	volumeCR, mdDevice, deviceByName := partialNodeArray()
	blankC1 := deviceByName["c1"]
	blankC1.PartitionUUID, blankC1.Column = "", blkid.ColumnNone
	deviceByName["c1"] = blankC1
	recorder := recordReplaceMember(t, deviceByName)
	patchJoinMedia(t, nil)

	acted, err := initiateReplaceMember(context.Background(), &k8s.Client{}, volumeCR, mdDevice, deviceByName, testNodeA, nil)
	if err != nil {
		t.Fatalf("initiateReplaceMember() err = %v", err)
	}
	if !acted || recorder.oldMember != "b2" || recorder.newMember != "d2" || recorder.states[testColumn2BUUID] != k8s.StateReplacing {
		t.Fatalf("acted=%v, --replace %q --with %q, states %v; want --replace b2 --with d2: c1 holds slot 1, so it is column 1 and node-c is whole",
			acted, recorder.oldMember, recorder.newMember, recorder.states)
	}
}

// d1 belongs to node-c, which already holds c1 in column 1: joining would put
// both copies of the column on node-c.
//
//nolint:paralleltest // gomonkey patches global functions
func TestInitiateReplaceMember_SkipsWhenTheNewCopysNodeHoldsTheColumn(t *testing.T) {
	volumeCR, mdDevice, deviceByName := joinArray()
	nodeCD1 := deviceByName["d1"]
	nodeCD1.NVMEoFQualifiedName = remoteNQNFrom(testNodeC)
	deviceByName["d1"] = nodeCD1
	volumeCR.Status.Partitions[2].NodeID = testNodeC
	recorder := recordReplaceMember(t, deviceByName)
	patchJoinMedia(t, nil)

	acted, err := initiateReplaceMember(context.Background(), &k8s.Client{}, volumeCR, mdDevice, deviceByName, testNodeA, nil)
	if err != nil {
		t.Fatalf("initiateReplaceMember() err = %v", err)
	}
	if acted || recorder.oldMember != "" || len(recorder.states) != 0 {
		t.Fatalf("acted=%v, --replace %q --with %q, states %v; node-c must not take a column it already holds", acted, recorder.oldMember, recorder.newMember, recorder.states)
	}
}

// An unreadable geometry maps no column to its slots: the join neither
// replaces nor pins.
//
//nolint:paralleltest // gomonkey patches global functions
func TestInitiateReplaceMember_UnreadableGeometryDoesNothing(t *testing.T) {
	volumeCR, mdDevice, deviceByName := joinArray()
	mdDevice.MDCopies = 0
	recorder := recordReplaceMember(t, deviceByName)
	patchJoinMedia(t, nil)
	addCalls := 0
	patches := gomonkey.ApplyFunc(AddPartitionsToMDDevice, func(context.Context, string, string, string, int, []blkid.DeviceInfo, []blkid.DeviceInfo) error {
		addCalls++

		return nil
	})
	t.Cleanup(patches.Reset)

	acted, err := initiateReplaceMember(context.Background(), &k8s.Client{}, volumeCR, mdDevice, deviceByName, testNodeA, nil)
	if err != nil {
		t.Fatalf("initiateReplaceMember() err = %v", err)
	}
	if acted || recorder.oldMember != "" || addCalls != 0 {
		t.Fatalf("acted=%v, --replace %q --with %q, pinned adds %d; an unreadable geometry must do nothing", acted, recorder.oldMember, recorder.newMember, addCalls)
	}
}

// Two fresh copies and two WantReplacement members: still one --replace per
// Probe.
//
//nolint:paralleltest // gomonkey patches global functions
func TestInitiateReplaceMember_OneReplacePerProbe(t *testing.T) {
	volumeCR, mdDevice, deviceByName := joinArray()
	volumeCR.Status.Partitions[1].State = k8s.StateWantReplacement
	freshE1 := remoteMember("e1", testNodeE, testJoinColumn1EUUID, -1, blkid.ColumnNone, "")
	freshE1.Holders = nil // a non-member
	deviceByName["e1"] = freshE1
	volumeCR.Status.Partitions = append(volumeCR.Status.Partitions,
		meshstorv1.MeshStorVolumePartition{NodeID: testNodeE, PartitionUUID: testJoinColumn1EUUID, State: k8s.StateCreated})
	devices := slices.Collect(maps.Values(deviceByName))
	replaceCalls := 0
	patches := gomonkey.ApplyFunc(devicecache.GetDevices, func(_ context.Context) ([]blkid.DeviceInfo, error) { return devices, nil })
	t.Cleanup(patches.Reset)
	patches.ApplyFunc(mdraid.ReplaceMember, func(context.Context, string, string, string) error {
		replaceCalls++

		return nil
	})
	patches.ApplyMethodFunc(&k8s.Client{}, "RequestVolumePartitionStateUpdate", func(context.Context, *meshstorv1.MeshStorVolume, string, string) error { return nil })
	patchJoinMedia(t, nil)

	acted, err := initiateReplaceMember(context.Background(), &k8s.Client{}, volumeCR, mdDevice, deviceByName, testNodeA, nil)
	if err != nil {
		t.Fatalf("initiateReplaceMember() err = %v", err)
	}
	if !acted || replaceCalls != 1 {
		t.Fatalf("acted=%v, --replace calls %d; want exactly one --replace per Probe", acted, replaceCalls)
	}
}

// pinArray is a replicaCount=2, stripeWidth=2 array with b1 (slot 0) and c1
// (slot 1) in column 1 and b2 (slot 2) in column 2; slot 3, column 2's second
// slot, is a hole. The local fresh copy nvme0n1p2 and node-c's fresh copy c2
// both belong to column 2, each as big as a column; c2's entry comes first.
func pinArray() (*meshstorv1.MeshStorVolume, blkid.DeviceInfo, map[string]blkid.DeviceInfo) {
	freshC2 := remoteMember("c2", testNodeC, testJoinColumn2CUUID, -1, blkid.ColumnNone, "")
	freshC2.Holders = nil // a non-member
	freshC2.Size = testColumnSize
	localFresh := blkid.DeviceInfo{
		Name: testLocalFresh, DeviceType: blkid.TypePartition, DeviceTransport: blkid.TransportNVME,
		PartitionUUID: testColumn2AUUID, Slot: -1, Column: blkid.ColumnNone, Holders: nil, Size: testColumnSize,
	}
	deviceByName := deviceMap(
		remoteMember("b1", testNodeB, testColumn1BUUID, 0, 1, mdraid.MemberStateInSync),
		remoteMember("c1", testNodeC, testColumn1CUUID, 1, 1, mdraid.MemberStateInSync),
		remoteMember("b2", testNodeB, testColumn2BUUID, 2, 2, mdraid.MemberStateInSync),
		freshC2,
		localFresh,
	)
	mdDevice := blkid.DeviceInfo{
		Name: testMDName, MDAction: "idle", MDState: "active", MDRaidDisks: 4, MDCopies: 2, Size: 2 * testColumnSize,
		MDMembers:     map[string]string{"b1": mdraid.MemberStateInSync, "c1": mdraid.MemberStateInSync, "b2": mdraid.MemberStateInSync},
		MDMemberSlots: map[string]int{"b1": 0, "c1": 1, "b2": 2},
	}
	volumeCR := replaceVolumeCR()
	volumeCR.Spec.StripeWidth = 2
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: testNodeB, PartitionUUID: testColumn1BUUID, State: k8s.StateSynced},
		{NodeID: testNodeC, PartitionUUID: testColumn1CUUID, State: k8s.StateSynced},
		{NodeID: testNodeB, PartitionUUID: testColumn2BUUID, State: k8s.StateSynced},
		{NodeID: testNodeC, PartitionUUID: testJoinColumn2CUUID, State: k8s.StateCreated},
		{NodeID: testNodeA, PartitionUUID: testColumn2AUUID, State: k8s.StateCreated},
	}

	return volumeCR, mdDevice, deviceByName
}

// 4a: a local fresh copy whose column gained a hole after NodeStage has no
// other way in (IntegrateEmptyPartitions sees only remote partitions), so the
// join pins it itself. The remote c2 is left to IntegrateEmptyPartitions. The
// join acts only when the pin seated the copy: AddPartitionsToMDDevice also
// returns nil when it skips a partition, as it does for a copy beside the
// local node's own copy of the column.
//
//nolint:paralleltest // gomonkey patches global functions
func TestInitiateReplaceMember_PinsALocalFreshCopyIntoAColumnWithRoom(t *testing.T) {
	testCases := []struct {
		name      string
		seats     bool
		wantActed bool
	}{
		{name: "a pin that seats the copy acts", seats: true, wantActed: true},
		{name: "a pin that adds nothing does not act", seats: false, wantActed: false},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			volumeCR, mdDevice, deviceByName := pinArray()
			recorder := recordReplaceMember(t, deviceByName)
			pinned := false
			var pins []string // per AddPartitionsToMDDevice call: "local names | remote names"
			patches := gomonkey.ApplyFunc(blkid.GetDeviceHolders, func(deviceName string, _ bool) []string {
				if pinned && deviceName == testLocalFresh {
					return []string{testMDName}
				}

				return nil
			})
			t.Cleanup(patches.Reset)
			patches.ApplyMethod(reflect.TypeFor[*blkid.DeviceInfo](), "ExamineMDSuperblock",
				func(*blkid.DeviceInfo, context.Context) (blkid.MDSuperblock, error) { return blkid.MDSuperblock{}, nil })
			patches.ApplyFunc(AddPartitionsToMDDevice, func(_ context.Context, _ string, _ string, _ string, _ int, local []blkid.DeviceInfo, remote []blkid.DeviceInfo) error {
				localNames := make([]string, 0, len(local))
				for _, partition := range local {
					localNames = append(localNames, partition.Name)
				}
				remoteNames := make([]string, 0, len(remote))
				for _, partition := range remote {
					remoteNames = append(remoteNames, partition.Name)
				}
				pins = append(pins, strings.Join(localNames, ",")+" | "+strings.Join(remoteNames, ","))
				pinned = testCase.seats

				return nil
			})

			acted, err := initiateReplaceMember(context.Background(), &k8s.Client{}, volumeCR, mdDevice, deviceByName, testNodeA, nil)
			if err != nil {
				t.Fatalf("initiateReplaceMember() err = %v", err)
			}
			if len(pins) != 1 || pins[0] != testLocalFresh+" | " {
				t.Fatalf("pinned adds %q (local | remote); want one call pinning only the local %s", pins, testLocalFresh)
			}
			if acted != testCase.wantActed || recorder.oldMember != "" {
				t.Fatalf("acted=%v, --replace %q --with %q; want acted=%v and no --replace", acted, recorder.oldMember, recorder.newMember, testCase.wantActed)
			}
		})
	}
}

// A recovery holds only its own column. Column 1's c1 still rebuilds, and the
// local fresh copy of column 2 is pinned into column 2's hole beside it.
//
//nolint:paralleltest // gomonkey patches global functions
func TestInitiateReplaceMember_PinsWhileAnotherColumnRecovers(t *testing.T) {
	volumeCR, mdDevice, deviceByName := pinArray()
	mdDevice.MDAction = mdraid.MDActionRecover
	mdDevice.MDMembers["c1"] = mdraid.MemberStateSpare
	recorder := recordReplaceMember(t, deviceByName)
	pinned := false
	var pins []string
	patches := gomonkey.ApplyFunc(blkid.GetDeviceHolders, func(deviceName string, _ bool) []string {
		if pinned && deviceName == testLocalFresh {
			return []string{testMDName}
		}

		return nil
	})
	t.Cleanup(patches.Reset)
	patches.ApplyMethod(reflect.TypeFor[*blkid.DeviceInfo](), "ExamineMDSuperblock",
		func(*blkid.DeviceInfo, context.Context) (blkid.MDSuperblock, error) { return blkid.MDSuperblock{}, nil })
	patches.ApplyFunc(AddPartitionsToMDDevice, func(_ context.Context, _ string, _ string, _ string, _ int, local []blkid.DeviceInfo, _ []blkid.DeviceInfo) error {
		for _, partition := range local {
			pins = append(pins, partition.Name)
		}
		pinned = true

		return nil
	})

	acted, err := initiateReplaceMember(context.Background(), &k8s.Client{}, volumeCR, mdDevice, deviceByName, testNodeA, nil)
	if err != nil {
		t.Fatalf("initiateReplaceMember() err = %v", err)
	}
	if !acted || !slices.Equal(pins, []string{testLocalFresh}) || recorder.oldMember != "" {
		t.Fatalf("acted=%v, pins %v, --replace %q --with %q; want the local copy pinned into column 2 while column 1 recovers", acted, pins, recorder.oldMember, recorder.newMember)
	}
}

// recoveringArray is a replicaCount=2, stripeWidth=2 array mid-rebuild: column
// 1 is full with b1 (slot 0) and c1 (slot 1) in_sync, column 2 is full with b2
// (slot 2) in_sync and c2 (slot 3) still rebuilding. node-d's fresh copies d2
// (column 2) and d1 (column 1) wait outside, each as big as a column, d2's
// entry first. b1's entry is WantReplacement, so the ranking picks it without
// a latency probe.
func recoveringArray() (*meshstorv1.MeshStorVolume, blkid.DeviceInfo, map[string]blkid.DeviceInfo) {
	freshD1 := remoteMember("d1", testNodeD, testJoinColumn1DUUID, -1, blkid.ColumnNone, "")
	freshD1.Holders = nil // a non-member
	freshD1.Size = testColumnSize
	freshD2 := remoteMember("d2", testNodeD, testJoinColumn2DUUID, -1, blkid.ColumnNone, "")
	freshD2.Holders = nil // a non-member
	freshD2.Size = testColumnSize
	deviceByName := deviceMap(
		remoteMember("b1", testNodeB, testColumn1BUUID, 0, 1, mdraid.MemberStateInSync),
		remoteMember("c1", testNodeC, testColumn1CUUID, 1, 1, mdraid.MemberStateInSync),
		remoteMember("b2", testNodeB, testColumn2BUUID, 2, 2, mdraid.MemberStateInSync),
		remoteMember("c2", testNodeC, testJoinColumn2CUUID, 3, 2, mdraid.MemberStateSpare),
		freshD1,
		freshD2,
	)
	mdDevice := blkid.DeviceInfo{
		Name: testMDName, MDAction: mdraid.MDActionRecover, MDState: "active", MDRaidDisks: 4, MDCopies: 2, Size: 2 * testColumnSize,
		MDMembers:     map[string]string{"b1": mdraid.MemberStateInSync, "c1": mdraid.MemberStateInSync, "b2": mdraid.MemberStateInSync, "c2": mdraid.MemberStateSpare},
		MDMemberSlots: map[string]int{"b1": 0, "c1": 1, "b2": 2, "c2": 3},
	}
	volumeCR := replaceVolumeCR()
	volumeCR.Spec.StripeWidth = 2
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: testNodeB, PartitionUUID: testColumn1BUUID, State: k8s.StateWantReplacement},
		{NodeID: testNodeC, PartitionUUID: testColumn1CUUID, State: k8s.StateSynced},
		{NodeID: testNodeB, PartitionUUID: testColumn2BUUID, State: k8s.StateSynced},
		{NodeID: testNodeC, PartitionUUID: testJoinColumn2CUUID, State: k8s.StateSyncing},
		{NodeID: testNodeD, PartitionUUID: testJoinColumn2DUUID, State: k8s.StateCreated},
		{NodeID: testNodeD, PartitionUUID: testJoinColumn1DUUID, State: k8s.StateCreated},
	}

	return volumeCR, mdDevice, deviceByName
}

// A column that still syncs a member takes no --replace, and the recovery
// holds only that column: d2 waits for column 2's rebuild, and d1 replaces b1
// in the idle column 1 meanwhile.
//
//nolint:paralleltest // gomonkey patches global functions
func TestInitiateReplaceMember_ReplacesWhileAnotherColumnRecovers(t *testing.T) {
	volumeCR, mdDevice, deviceByName := recoveringArray()
	recorder := recordReplaceMember(t, deviceByName)
	patchJoinMedia(t, nil)

	acted, err := initiateReplaceMember(context.Background(), &k8s.Client{}, volumeCR, mdDevice, deviceByName, testNodeA, nil)
	if err != nil {
		t.Fatalf("initiateReplaceMember() err = %v", err)
	}
	if !acted || recorder.oldMember != "b1" || recorder.newMember != "d1" {
		t.Fatalf("acted=%v, --replace %q --with %q; want --replace b1 --with d1: column 2 still syncs c2, column 1 is idle", acted, recorder.oldMember, recorder.newMember)
	}
	if recorder.states[testColumn1BUUID] != k8s.StateReplacing {
		t.Fatalf("states %v; want b1 Replacing", recorder.states)
	}
}

// Nothing joins while the whole array syncs (a resync, check or repair runs
// over every column), nor into a column that still syncs a member.
//
//nolint:paralleltest // gomonkey patches global functions
func TestInitiateReplaceMember_WaitsForTheArrayOrTheColumnToSync(t *testing.T) {
	testCases := []struct {
		name    string
		action  string
		syncing string // the member of d1's column that still syncs, if any
	}{
		{name: "a resync runs", action: "resync"},
		{name: "a check runs", action: "check"},
		{name: "the copy's own column rebuilds a member", action: mdraid.MDActionRecover, syncing: "c1"},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			volumeCR, mdDevice, deviceByName := joinArray()
			mdDevice.MDAction = testCase.action
			if testCase.syncing != "" {
				mdDevice.MDMembers[testCase.syncing] = mdraid.MemberStateSpare
			}
			recorder := recordReplaceMember(t, deviceByName)
			patchJoinMedia(t, nil)

			acted, err := initiateReplaceMember(context.Background(), &k8s.Client{}, volumeCR, mdDevice, deviceByName, testNodeA, nil)
			if err != nil {
				t.Fatalf("initiateReplaceMember() err = %v", err)
			}
			if acted || recorder.oldMember != "" || len(recorder.states) != 0 {
				t.Fatalf("acted=%v, --replace %q --with %q, states %v; want nothing joined", acted, recorder.oldMember, recorder.newMember, recorder.states)
			}
		})
	}
}

// singleCopyArray is a replicaCount=1, stripeWidth=1 array after a move to
// the local node: the one copy b1 (node-b, slot 0) is imported, the second
// slot of the column is free, and the local node's fresh copy waits outside
// with a Created entry.
func singleCopyArray() (*meshstorv1.MeshStorVolume, blkid.DeviceInfo, map[string]blkid.DeviceInfo) {
	localFresh := blkid.DeviceInfo{
		Name: testLocalFresh, DeviceType: blkid.TypePartition, DeviceTransport: blkid.TransportNVME,
		PartitionUUID: testColumn1AUUID, Slot: -1, Column: blkid.ColumnNone, Holders: nil,
	}
	deviceByName := deviceMap(
		remoteMember("b1", testNodeB, testColumn1BUUID, 0, 1, mdraid.MemberStateInSync),
		localFresh,
	)
	mdDevice := blkid.DeviceInfo{
		Name: testMDName, MDAction: "idle", MDState: "active", MDRaidDisks: 2, MDCopies: 2,
		MDMembers:     map[string]string{"b1": mdraid.MemberStateInSync},
		MDMemberSlots: map[string]int{"b1": 0},
	}
	volumeCR := replaceVolumeCR()
	volumeCR.Name = "pvc-single-copy"
	volumeCR.Spec.ReplicaCount = 1
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: testNodeB, PartitionUUID: testColumn1BUUID, State: k8s.StateSynced},
		{NodeID: testNodeA, PartitionUUID: testColumn1AUUID, State: k8s.StateCreated},
	}

	return volumeCR, mdDevice, deviceByName
}

// patchSingleCopyPin stands in for the pinned add at replicaCount 1: it
// counts the adds, checks each offers the local fresh copy alone at
// replicaCount 1, reads reading as every partition's superblock, and shows
// the copy with seatedHolders once an add ran: the array's name when the pin
// seats it, nil when the add left it out.
func patchSingleCopyPin(t *testing.T, reading blkid.MDSuperblock, seatedHolders []string) *int {
	t.Helper()
	pins := new(int)
	patches := gomonkey.ApplyFunc(blkid.GetDeviceHolders, func(deviceName string, _ bool) []string {
		if *pins > 0 && deviceName == testLocalFresh {
			return seatedHolders
		}

		return nil
	})
	t.Cleanup(patches.Reset)
	patches.ApplyMethod(reflect.TypeFor[*blkid.DeviceInfo](), "ExamineMDSuperblock",
		func(*blkid.DeviceInfo, context.Context) (blkid.MDSuperblock, error) { return reading, nil })
	patches.ApplyFunc(AddPartitionsToMDDevice, func(_ context.Context, _ string, _ string, _ string, replicaCount int, local []blkid.DeviceInfo, remote []blkid.DeviceInfo) error {
		if replicaCount != 1 || len(local) != 1 || local[0].Name != testLocalFresh || len(remote) != 0 {
			t.Errorf("pinned add at replicaCount %d of local %v, remote %v; want the local %s alone at replicaCount 1", replicaCount, local, remote, testLocalFresh)
		}
		*pins++

		return nil
	})

	return pins
}

// At replicaCount 1 the join pins a local fresh copy into its column's free
// slot like at any other replicaCount, a Missing entry's blank partition
// included, but never one whose superblock holds a slot: that partition may
// hold this array's data and stays with the revive. It refuses a copy itself
// when this node already holds a copy of the column, as the add seats such a
// copy on purpose there; a remote copy is the import pass's; and a full
// column is never --replaced at replicaCount 1.
//
//nolint:paralleltest,funlen // gomonkey patches global functions; one case per join rule at replicaCount 1
func TestInitiateReplaceMember_PinsALocalFreshCopyAtReplicaCountOne(t *testing.T) {
	testCases := []struct {
		name      string
		arrange   func(volumeCR *meshstorv1.MeshStorVolume, mdDevice *blkid.DeviceInfo, deviceByName map[string]blkid.DeviceInfo)
		reading   blkid.MDSuperblock
		wantPins  int
		wantActed bool
	}{
		{
			name:      "a column with room takes the copy",
			arrange:   func(*meshstorv1.MeshStorVolume, *blkid.DeviceInfo, map[string]blkid.DeviceInfo) {},
			wantPins:  1,
			wantActed: true,
		},
		{
			name: "a Missing entry's blank partition is pinned too",
			arrange: func(volumeCR *meshstorv1.MeshStorVolume, _ *blkid.DeviceInfo, _ map[string]blkid.DeviceInfo) {
				volumeCR.Status.Partitions[1].State = k8s.StateMissing
			},
			wantPins:  1,
			wantActed: true,
		},
		{
			name: "a Missing entry's partition with a slot in its superblock is left alone",
			arrange: func(volumeCR *meshstorv1.MeshStorVolume, _ *blkid.DeviceInfo, _ map[string]blkid.DeviceInfo) {
				volumeCR.Status.Partitions[1].State = k8s.StateMissing
			},
			reading: blkid.MDSuperblock{Events: 42, Role: "Active device 1", RaidDisks: 2, Copies: 2},
		},
		{
			name: "a remote fresh copy in a column with room is left to the import pass",
			arrange: func(volumeCR *meshstorv1.MeshStorVolume, _ *blkid.DeviceInfo, deviceByName map[string]blkid.DeviceInfo) {
				delete(deviceByName, testLocalFresh)
				freshC1 := remoteMember("c1", testNodeC, testColumn1CUUID, -1, blkid.ColumnNone, "")
				freshC1.Holders = nil
				deviceByName["c1"] = freshC1
				volumeCR.Status.Partitions[1] = meshstorv1.MeshStorVolumePartition{NodeID: testNodeC, PartitionUUID: testColumn1CUUID, State: k8s.StateCreated}
			},
		},
		{
			name: "a remote fresh copy on a full column is not --replaced",
			arrange: func(volumeCR *meshstorv1.MeshStorVolume, mdDevice *blkid.DeviceInfo, deviceByName map[string]blkid.DeviceInfo) {
				deviceByName[testLocalFresh] = blkid.DeviceInfo{
					Name: testLocalFresh, DeviceType: blkid.TypePartition, DeviceTransport: blkid.TransportNVME,
					PartitionUUID: testColumn1AUUID, Slot: 1, Column: 1, Holders: []string{testMDName}, MDState: mdraid.MemberStateInSync,
				}
				mdDevice.MDMembers[testLocalFresh] = mdraid.MemberStateInSync
				mdDevice.MDMemberSlots[testLocalFresh] = 1
				volumeCR.Status.Partitions[1].State = k8s.StateSynced
				freshC1 := remoteMember("c1", testNodeC, testColumn1CUUID, -1, blkid.ColumnNone, "")
				freshC1.Holders = nil
				deviceByName["c1"] = freshC1
				volumeCR.Status.Partitions = append(volumeCR.Status.Partitions,
					meshstorv1.MeshStorVolumePartition{NodeID: testNodeC, PartitionUUID: testColumn1CUUID, State: k8s.StateCreated})
			},
		},
		{
			name: "a copy beside this node's own member is refused",
			arrange: func(volumeCR *meshstorv1.MeshStorVolume, mdDevice *blkid.DeviceInfo, deviceByName map[string]blkid.DeviceInfo) {
				// The local node holds the column; the fresh copy is a second local one.
				delete(deviceByName, "b1")
				deviceByName["nvme0n1p1"] = blkid.DeviceInfo{
					Name: "nvme0n1p1", DeviceType: blkid.TypePartition, DeviceTransport: blkid.TransportNVME,
					PartitionUUID: testColumn1BUUID, Slot: 0, Column: 1, Holders: []string{testMDName}, MDState: mdraid.MemberStateInSync,
				}
				mdDevice.MDMembers = map[string]string{"nvme0n1p1": mdraid.MemberStateInSync}
				mdDevice.MDMemberSlots = map[string]int{"nvme0n1p1": 0}
				volumeCR.Status.Partitions[0].NodeID = testNodeA
			},
		},
		{
			name: "a full column is not --replaced",
			arrange: func(volumeCR *meshstorv1.MeshStorVolume, mdDevice *blkid.DeviceInfo, deviceByName map[string]blkid.DeviceInfo) {
				deviceByName["c1"] = remoteMember("c1", testNodeC, testColumn1CUUID, 1, 1, mdraid.MemberStateInSync)
				mdDevice.MDMembers["c1"] = mdraid.MemberStateInSync
				mdDevice.MDMemberSlots["c1"] = 1
				volumeCR.Status.Partitions = append(volumeCR.Status.Partitions,
					meshstorv1.MeshStorVolumePartition{NodeID: testNodeC, PartitionUUID: testColumn1CUUID, State: k8s.StateSynced})
			},
		},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			volumeCR, mdDevice, deviceByName := singleCopyArray()
			testCase.arrange(volumeCR, &mdDevice, deviceByName)
			recorder := recordReplaceMember(t, deviceByName)
			pins := patchSingleCopyPin(t, testCase.reading, []string{testMDName})

			acted, err := initiateReplaceMember(context.Background(), &k8s.Client{}, volumeCR, mdDevice, deviceByName, testNodeA, nil)
			if err != nil {
				t.Fatalf("initiateReplaceMember() err = %v", err)
			}
			if *pins != testCase.wantPins || acted != testCase.wantActed || recorder.oldMember != "" {
				t.Fatalf("pins=%d acted=%v --replace %q --with %q; want pins=%d acted=%v and no --replace",
					*pins, acted, recorder.oldMember, recorder.newMember, testCase.wantPins, testCase.wantActed)
			}
		})
	}
}

// At replicaCount 1 a fresh local copy, however long it has waited, is pinned
// by the join on an idle Probe: it is neither left to the orphan revival's
// memberMissingTimeout nor retired. A pin that seats nothing does not end the
// Probe: the dispatcher goes on, and a copy younger than memberMissingTimeout
// is touched by nothing else.
//
//nolint:paralleltest // gomonkey patches global functions
func TestProcessPartitionReplacement_PinsALocalFreshCopyAtReplicaCountOne(t *testing.T) {
	testCases := []struct {
		name          string
		age           time.Duration
		seatedHolders []string
	}{
		{name: "a copy past the orphan timeout is pinned before the revival wipes it", age: time.Hour, seatedHolders: []string{testMDName}},
		{name: "a pin that seats nothing lets the Probe go on", age: time.Minute},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			volumeCR, mdDevice, deviceByName := singleCopyArray()
			written := metav1.NewTime(time.Now().Add(-testCase.age))
			volumeCR.Status.Partitions[1].UpdatedAt = &written
			recorder := recordReplaceMember(t, deviceByName)
			pins := patchSingleCopyPin(t, blkid.MDSuperblock{}, testCase.seatedHolders)
			patches := gomonkey.ApplyFunc(goparted.ZeroSuperblock, func(_ context.Context, partitionName string, _ string) error {
				t.Errorf("the orphan revival wiped %s; the join must take the copy first", partitionName)

				return nil
			})
			t.Cleanup(patches.Reset)

			err := ProcessPartitionReplacement(context.Background(), &k8s.Client{}, volumeCR, mdDevice, testNodeA, nil)
			if err != nil {
				t.Fatalf("ProcessPartitionReplacement() err = %v", err)
			}
			if *pins != 1 || recorder.oldMember != "" || len(recorder.states) != 0 {
				t.Fatalf("pins=%d, --replace %q --with %q, states %v; want one pinned add, no --replace and no entry written",
					*pins, recorder.oldMember, recorder.newMember, recorder.states)
			}
		})
	}
}

// partialNodeArray is a replicaCount=2, stripeWidth=2 array mid-move from
// node-b to node-d: d1 (node-d, slot 0) already replaced b1, c1 (node-c,
// slot 1), b2 (node-b, slot 2) and c2 (node-c, slot 3). node-d's fresh
// column-2 copy d2 waits outside. c2's entry is WantReplacement, so the
// ranking alone would pick c2.
func partialNodeArray() (*meshstorv1.MeshStorVolume, blkid.DeviceInfo, map[string]blkid.DeviceInfo) {
	freshD2 := remoteMember("d2", testNodeD, testJoinColumn2DUUID, -1, blkid.ColumnNone, "")
	freshD2.Holders = nil // a non-member
	deviceByName := deviceMap(
		remoteMember("d1", testNodeD, testJoinColumn1DUUID, 0, 1, mdraid.MemberStateInSync),
		remoteMember("c1", testNodeC, testColumn1CUUID, 1, 1, mdraid.MemberStateInSync),
		remoteMember("b2", testNodeB, testColumn2BUUID, 2, 2, mdraid.MemberStateInSync),
		remoteMember("c2", testNodeC, testJoinColumn2CUUID, 3, 2, mdraid.MemberStateInSync),
		freshD2,
	)
	mdDevice := blkid.DeviceInfo{
		Name: testMDName, MDAction: "idle", MDState: "active", MDRaidDisks: 4, MDCopies: 2,
		MDMembers: map[string]string{
			"d1": mdraid.MemberStateInSync, "c1": mdraid.MemberStateInSync, "b2": mdraid.MemberStateInSync, "c2": mdraid.MemberStateInSync,
		},
		MDMemberSlots: map[string]int{"d1": 0, "c1": 1, "b2": 2, "c2": 3},
	}
	volumeCR := replaceVolumeCR()
	volumeCR.Spec.StripeWidth = 2
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: testNodeD, PartitionUUID: testJoinColumn1DUUID, State: k8s.StateSynced},
		{NodeID: testNodeC, PartitionUUID: testColumn1CUUID, State: k8s.StateSynced},
		{NodeID: testNodeB, PartitionUUID: testColumn2BUUID, State: k8s.StateSynced},
		{NodeID: testNodeC, PartitionUUID: testJoinColumn2CUUID, State: k8s.StateWantReplacement},
		{NodeID: testNodeD, PartitionUUID: testJoinColumn2DUUID, State: k8s.StateCreated},
	}

	return volumeCR, mdDevice, deviceByName
}

// 2b: node-b is partial (one member of two) and node-d is the joining node,
// so d2 must evict node-b's b2, not the ranking's c2: otherwise node-b and
// node-c end with half a copy each. An owner or a member the join cannot
// place defers it, and so does a faulty member still positioned in the
// column.
//
//nolint:paralleltest // gomonkey patches global functions
func TestInitiateReplaceMember_EvictsFromThePartialNodeFirst(t *testing.T) {
	testCases := []struct {
		name    string
		mutate  func(mdDevice *blkid.DeviceInfo, deviceByName map[string]blkid.DeviceInfo)
		wantOld string
	}{
		{name: "evicts the partial node's member", mutate: func(*blkid.DeviceInfo, map[string]blkid.DeviceInfo) {}, wantOld: "b2"},
		{
			name: "unknown owner defers",
			mutate: func(_ *blkid.DeviceInfo, deviceByName map[string]blkid.DeviceInfo) {
				unknownOwnerB2 := deviceByName["b2"]
				unknownOwnerB2.NVMEoFQualifiedName = blkid.NVMEoFSubsystemPrefix + ":tcp:" + testNodeB
				deviceByName["b2"] = unknownOwnerB2
			},
		},
		{
			name:   "member missing from the scan defers",
			mutate: func(_ *blkid.DeviceInfo, deviceByName map[string]blkid.DeviceInfo) { delete(deviceByName, "c1") },
		},
		{
			name: "a faulty member in the column waits",
			mutate: func(mdDevice *blkid.DeviceInfo, deviceByName map[string]blkid.DeviceInfo) {
				mdDevice.MDMembers["c2"] = mdraid.MemberStateFaulty
				faultyC2 := deviceByName["c2"]
				faultyC2.MDState = mdraid.MemberStateFaulty
				deviceByName["c2"] = faultyC2
			},
		},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			volumeCR, mdDevice, deviceByName := partialNodeArray()
			testCase.mutate(&mdDevice, deviceByName)
			recorder := recordReplaceMember(t, deviceByName)
			patchJoinMedia(t, nil)

			acted, err := initiateReplaceMember(context.Background(), &k8s.Client{}, volumeCR, mdDevice, deviceByName, testNodeA, nil)
			if err != nil {
				t.Fatalf("initiateReplaceMember() err = %v", err)
			}
			if testCase.wantOld == "" {
				if acted || recorder.oldMember != "" || len(recorder.states) != 0 {
					t.Fatalf("acted=%v, --replace %q --with %q, states %v; want the join deferred", acted, recorder.oldMember, recorder.newMember, recorder.states)
				}

				return
			}
			if !acted || recorder.oldMember != testCase.wantOld || recorder.newMember != "d2" || recorder.states[testColumn2BUUID] != k8s.StateReplacing {
				t.Fatalf("acted=%v, --replace %q --with %q, states %v; want --replace %s --with d2 and b2 Replacing",
					acted, recorder.oldMember, recorder.newMember, recorder.states, testCase.wantOld)
			}
		})
	}
}

// A --replace takes a fresh partition only from a node that holds a partition
// of every column, a credited request or a partition still being zeroed
// counting for one: from any other node it would evict a member of a node
// holding every column and leave two nodes with part of the volume each.
// node-d's d1 joins column 1 only while node-d's column 2 is on its way.
//
//nolint:funlen,paralleltest // table of join cases; gomonkey patches global functions
func TestInitiateReplaceMember_JoinsOnlyFromANodeHoldingEveryColumn(t *testing.T) {
	now := &metav1.Time{Time: time.Now()}
	hourAgo := &metav1.Time{Time: time.Now().Add(-time.Hour)}
	testCases := []struct {
		name     string
		column2  []meshstorv1.MeshStorVolumePartition
		wantJoin bool
	}{
		{name: "created", column2: []meshstorv1.MeshStorVolumePartition{{NodeID: testNodeD, PartitionUUID: testJoinColumn2DUUID, State: k8s.StateCreated}}, wantJoin: true},
		{name: "creating", column2: []meshstorv1.MeshStorVolumePartition{{NodeID: testNodeD, PartitionUUID: testJoinColumn2DUUID, State: k8s.StateCreating, UpdatedAt: now}}, wantJoin: true},
		{name: "credited request", column2: []meshstorv1.MeshStorVolumePartition{{NodeID: testNodeD, State: k8s.StateRequested, UpdatedAt: now}}, wantJoin: true},
		{name: "deleting", column2: []meshstorv1.MeshStorVolumePartition{{NodeID: testNodeD, PartitionUUID: testJoinColumn2DUUID, State: k8s.StateDeleting}}},
		{name: "want replacement", column2: []meshstorv1.MeshStorVolumePartition{{NodeID: testNodeD, PartitionUUID: testJoinColumn2DUUID, State: k8s.StateWantReplacement}}},
		{name: "expired request", column2: []meshstorv1.MeshStorVolumePartition{{NodeID: testNodeD, State: k8s.StateRequested, UpdatedAt: hourAgo}}},
		{name: "none"},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			freshD1 := remoteMember("d1", testNodeD, testJoinColumn1DUUID, -1, blkid.ColumnNone, "")
			freshD1.Holders = nil // a non-member
			freshD1.Size = testColumnSize
			deviceByName := deviceMap(
				remoteMember("b1", testNodeB, testColumn1BUUID, 0, 1, mdraid.MemberStateInSync),
				remoteMember("c1", testNodeC, testColumn1CUUID, 1, 1, mdraid.MemberStateInSync),
				remoteMember("b2", testNodeB, testColumn2BUUID, 2, 2, mdraid.MemberStateInSync),
				remoteMember("c2", testNodeC, testJoinColumn2CUUID, 3, 2, mdraid.MemberStateInSync),
				freshD1,
			)
			mdDevice := blkid.DeviceInfo{
				Name: testMDName, MDAction: "idle", MDState: "active", MDRaidDisks: 4, MDCopies: 2, Size: 2 * testColumnSize,
				MDMembers: map[string]string{
					"b1": mdraid.MemberStateInSync, "c1": mdraid.MemberStateInSync, "b2": mdraid.MemberStateInSync, "c2": mdraid.MemberStateInSync,
				},
				MDMemberSlots: map[string]int{"b1": 0, "c1": 1, "b2": 2, "c2": 3},
			}
			volumeCR := replaceVolumeCR()
			volumeCR.Spec.StripeWidth = 2
			volumeCR.Status.Partitions = append([]meshstorv1.MeshStorVolumePartition{
				{NodeID: testNodeB, PartitionUUID: testColumn1BUUID, State: k8s.StateWantReplacement},
				{NodeID: testNodeC, PartitionUUID: testColumn1CUUID, State: k8s.StateSynced},
				{NodeID: testNodeB, PartitionUUID: testColumn2BUUID, State: k8s.StateSynced},
				{NodeID: testNodeC, PartitionUUID: testJoinColumn2CUUID, State: k8s.StateSynced},
				{NodeID: testNodeD, PartitionUUID: testJoinColumn1DUUID, State: k8s.StateCreated},
			}, testCase.column2...)
			recorder := recordReplaceMember(t, deviceByName)
			patchJoinMedia(t, nil)

			acted, err := initiateReplaceMember(context.Background(), &k8s.Client{}, volumeCR, mdDevice, deviceByName, testNodeA, nil)
			if err != nil {
				t.Fatalf("initiateReplaceMember() err = %v", err)
			}
			if !testCase.wantJoin {
				if acted || recorder.oldMember != "" || len(recorder.states) != 0 {
					t.Fatalf("acted=%v, --replace %q --with %q, states %v; want no --replace: node-d holds no partition of column 2", acted, recorder.oldMember, recorder.newMember, recorder.states)
				}

				return
			}
			if !acted || recorder.oldMember != "b1" || recorder.newMember != "d1" || recorder.states[testColumn1BUUID] != k8s.StateReplacing {
				t.Fatalf("acted=%v, --replace %q --with %q, states %v; want --replace b1 --with d1 and b1 Replacing", acted, recorder.oldMember, recorder.newMember, recorder.states)
			}
		})
	}
}

// doubledColumnArray is a replicaCount=2, stripeWidth=2 array staged on
// localNodeID whose node-a holds both members of column 1: a1 (slot 0) and
// a2 (slot 1, its UUID names column 2). node-c's c2 (slot 2) and node-b's b2
// (slot 3) hold column 2, and node-c's fresh column-1 copy c1 waits outside.
func doubledColumnArray(localNodeID string) (*meshstorv1.MeshStorVolume, blkid.DeviceInfo, map[string]blkid.DeviceInfo) {
	member := func(name, nodeID, partitionUUID string, slot, column int) blkid.DeviceInfo {
		if nodeID == localNodeID {
			return blkid.DeviceInfo{Name: name, PartitionUUID: partitionUUID, Holders: []string{testMDName}, MDState: mdraid.MemberStateInSync, Slot: slot, Column: column}
		}

		return remoteMember(name, nodeID, partitionUUID, slot, column, mdraid.MemberStateInSync)
	}
	freshC1 := remoteMember("c1", testNodeC, testColumn1CUUID, -1, blkid.ColumnNone, "")
	freshC1.Holders = nil // a non-member
	deviceByName := deviceMap(
		member("a1", testNodeA, testColumn1AUUID, 0, 1),
		member("a2", testNodeA, testColumn2AUUID, 1, 1),
		member("c2", testNodeC, testJoinColumn2CUUID, 2, 2),
		member("b2", testNodeB, testColumn2BUUID, 3, 2),
		freshC1,
	)
	mdDevice := blkid.DeviceInfo{
		Name: testMDName, MDAction: "idle", MDState: "active", MDRaidDisks: 4, MDCopies: 2,
		MDMembers: map[string]string{
			"a1": mdraid.MemberStateInSync, "a2": mdraid.MemberStateInSync, "c2": mdraid.MemberStateInSync, "b2": mdraid.MemberStateInSync,
		},
		MDMemberSlots: map[string]int{"a1": 0, "a2": 1, "c2": 2, "b2": 3},
	}
	volumeCR := replaceVolumeCR()
	volumeCR.Spec.StripeWidth = 2
	volumeCR.Status.NodeName = localNodeID
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: testNodeA, PartitionUUID: testColumn1AUUID, State: k8s.StateSynced},
		{NodeID: testNodeA, PartitionUUID: testColumn2AUUID, State: k8s.StateSynced},
		{NodeID: testNodeC, PartitionUUID: testJoinColumn2CUUID, State: k8s.StateSynced},
		{NodeID: testNodeB, PartitionUUID: testColumn2BUUID, State: k8s.StateWantReplacement},
		{NodeID: testNodeC, PartitionUUID: testColumn1CUUID, State: k8s.StateCreated},
	}

	return volumeCR, mdDevice, deviceByName
}

// node-a holds both members of column 1, so c1 must replace one of them,
// wherever the pod runs: a2, whose UUID names column 2 or does not read,
// since replacing a1 would leave a2 in the wrong column for good. A fresh
// copy on node-a itself never joins column 1.
//
//nolint:funlen,paralleltest // table of join cases; gomonkey patches global functions
func TestInitiateReplaceMember_EvictsTheWrongNameMemberOfADoubledColumn(t *testing.T) {
	testCases := []struct {
		name        string
		localNodeID string
		mutate      func(volumeCR *meshstorv1.MeshStorVolume, deviceByName map[string]blkid.DeviceInfo)
		wantOld     string
		wantUUID    string
	}{
		{name: "pod on the doubled node", localNodeID: testNodeA, wantOld: "a2", wantUUID: testColumn2AUUID},
		{name: "pod on another node", localNodeID: testNodeB, wantOld: "a2", wantUUID: testColumn2AUUID},
		{
			name: "a member whose UUID does not read goes first", localNodeID: testNodeA, wantOld: "a2", wantUUID: testColumn2AUUID,
			mutate: func(volumeCR *meshstorv1.MeshStorVolume, deviceByName map[string]blkid.DeviceInfo) {
				unreadableA2 := deviceByName["a2"]
				unreadableA2.PartitionUUID, unreadableA2.DeviceType = "", blkid.TypePartition
				deviceByName["a2"] = unreadableA2
				volumeCR.Status.Partitions[1].Slot, volumeCR.Status.Partitions[1].State = intPtr(1), k8s.StateWantReplacement
			},
		},
		{
			name: "a fresh copy on the doubled node waits", localNodeID: testNodeA,
			mutate: func(volumeCR *meshstorv1.MeshStorVolume, deviceByName map[string]blkid.DeviceInfo) {
				localC1 := deviceByName["c1"]
				localC1.NVMEoFQualifiedName, localC1.DeviceTransport = "", blkid.TransportNVME
				deviceByName["c1"] = localC1
				volumeCR.Status.Partitions[4].NodeID = testNodeA
			},
		},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			volumeCR, mdDevice, deviceByName := doubledColumnArray(testCase.localNodeID)
			if testCase.mutate != nil {
				testCase.mutate(volumeCR, deviceByName)
			}
			recorder := recordReplaceMember(t, deviceByName)
			patchJoinMedia(t, nil)
			// a1 does not answer, so the latency tier alone would pick it.
			patches := gomonkey.ApplyFunc(nvmeof.MeasureControllerLatency, func(_ context.Context, deviceName string) (time.Duration, error) {
				if deviceName == "a1" {
					return 0, errors.New("nvme timeout") //nolint:err113
				}

				return time.Millisecond, nil
			})
			t.Cleanup(patches.Reset)

			acted, err := initiateReplaceMember(context.Background(), &k8s.Client{}, volumeCR, mdDevice, deviceByName, testCase.localNodeID, nil)
			if err != nil {
				t.Fatalf("initiateReplaceMember() err = %v", err)
			}
			if testCase.wantOld == "" {
				if acted || recorder.oldMember != "" || len(recorder.states) != 0 {
					t.Fatalf("acted=%v, --replace %q --with %q, states %v; want no join", acted, recorder.oldMember, recorder.newMember, recorder.states)
				}

				return
			}
			if !acted || recorder.oldMember != testCase.wantOld || recorder.newMember != "c1" || recorder.states[testCase.wantUUID] != k8s.StateReplacing {
				t.Fatalf("acted=%v, --replace %q --with %q, states %v; want --replace %s --with c1 and its entry Replacing",
					acted, recorder.oldMember, recorder.newMember, recorder.states, testCase.wantOld)
			}
		})
	}
}

// 3: a fresh copy that waited past memberMissingTimeout while another rebuild
// ran is joined as soon as the array is idle, not retired to Deleting.
//
//nolint:paralleltest // gomonkey patches global functions
func TestProcessPartitionReplacement_JoinsAStaleCreatedCopyInsteadOfRetiringIt(t *testing.T) {
	volumeCR, mdDevice, deviceByName := joinArray()
	stale := metav1.NewTime(time.Now().Add(-time.Hour))
	volumeCR.Status.Partitions[2].UpdatedAt = &stale
	recorder := recordReplaceMember(t, deviceByName)
	patchJoinMedia(t, nil)

	err := ProcessPartitionReplacement(context.Background(), &k8s.Client{}, volumeCR, mdDevice, testNodeA, nil)
	if err != nil {
		t.Fatalf("ProcessPartitionReplacement() err = %v", err)
	}
	if recorder.oldMember != "b1" || recorder.newMember != "d1" || recorder.states[testColumn1BUUID] != k8s.StateReplacing {
		t.Fatalf("--replace %q --with %q, states %v; want --replace b1 --with d1 and b1 Replacing", recorder.oldMember, recorder.newMember, recorder.states)
	}
	state, written := recorder.states[testJoinColumn1DUUID]
	if written {
		t.Fatalf("d1's entry was moved to %s; the joined copy must not be retired", state)
	}
}

// A stale fresh copy the join cannot use (here md refuses it) is still
// retired by the same Probe.
//
//nolint:paralleltest // gomonkey patches global functions
func TestProcessPartitionReplacement_RetiresAStaleCopyTheJoinCannotUse(t *testing.T) {
	volumeCR, mdDevice, deviceByName := joinArray()
	stale := metav1.NewTime(time.Now().Add(-time.Hour))
	volumeCR.Status.Partitions[2].UpdatedAt = &stale
	devices := slices.Collect(maps.Values(deviceByName))
	states := make(map[string]string)
	patches := gomonkey.ApplyFunc(devicecache.GetDevices, func(_ context.Context) ([]blkid.DeviceInfo, error) { return devices, nil })
	t.Cleanup(patches.Reset)
	patches.ApplyFunc(mdraid.ReplaceMember, func(context.Context, string, string, string) error {
		return errors.New("mdadm replace failed: device too small") //nolint:err113 // test-only error
	})
	patches.ApplyMethodFunc(&k8s.Client{}, "RequestVolumePartitionStateUpdate",
		func(_ context.Context, _ *meshstorv1.MeshStorVolume, partitionUUID string, state string) error {
			states[partitionUUID] = state

			return nil
		})
	patchJoinMedia(t, nil)

	err := ProcessPartitionReplacement(context.Background(), &k8s.Client{}, volumeCR, mdDevice, testNodeA, nil)
	if err != nil {
		t.Fatalf("ProcessPartitionReplacement() err = %v", err)
	}
	if states[testJoinColumn1DUUID] != k8s.StateDeleting || states[testColumn1BUUID] != "" {
		t.Fatalf("states %v; want d1 retired to Deleting and b1 not marked after the refused --replace", states)
	}
}

// --replace --with writes a superblock onto whatever NEW's name resolves to
// now and marks whatever OLD's name resolves to. The reconciler connects and
// disconnects imports earlier in the same tick, so a name the tick's scan saw
// may name another partition by the time the join runs: the join re-reads the
// devices and refuses a pairing whose identity changed.
//
//nolint:paralleltest // gomonkey patches global functions
func TestInitiateReplaceMember_RefusesANameReassignedSinceTheScan(t *testing.T) {
	testCases := []struct {
		name       string
		reassigned string
	}{
		{name: "an unchanged pairing joins"},
		{name: "NEW's name now carries another partition", reassigned: "d1"},
		{name: "OLD's name now carries another partition", reassigned: "b1"},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			volumeCR, mdDevice, deviceByName := joinArray()
			recorder := recordReplaceMember(t, deviceByName)
			patchJoinMedia(t, nil)
			liveByName := maps.Clone(deviceByName)
			if testCase.reassigned != "" {
				reassigned := liveByName[testCase.reassigned]
				reassigned.PartitionUUID = testJoinColumn1EUUID
				liveByName[testCase.reassigned] = reassigned
			}
			patches := gomonkey.ApplyFunc(deviceInfoByName, func(context.Context) (map[string]blkid.DeviceInfo, error) { return liveByName, nil })
			t.Cleanup(patches.Reset)

			acted, err := initiateReplaceMember(context.Background(), &k8s.Client{}, volumeCR, mdDevice, deviceByName, testNodeA, nil)
			if err != nil {
				t.Fatalf("initiateReplaceMember() err = %v", err)
			}
			if testCase.reassigned == "" {
				if !acted || recorder.oldMember != "b1" || recorder.newMember != "d1" {
					t.Fatalf("acted=%v, --replace %q --with %q; want --replace b1 --with d1", acted, recorder.oldMember, recorder.newMember)
				}

				return
			}
			if acted || recorder.oldMember != "" || len(recorder.states) != 0 {
				t.Fatalf("acted=%v, --replace %q --with %q, states %v; %s must not be paired", acted, recorder.oldMember, recorder.newMember, recorder.states, testCase.reassigned)
			}
		})
	}
}

// The expansion's --replace --with also runs on the tick's scan: an
// undersized member or an expansion copy whose name now carries another
// partition is not paired.
//
//nolint:paralleltest // gomonkey patches global functions
func TestInitiateExpansionReplacement_RefusesANameReassignedSinceTheScan(t *testing.T) {
	testCases := []struct {
		name       string
		reassigned string
	}{
		{name: "an unchanged pairing replaces"},
		{name: "the expansion copy's name now carries another partition", reassigned: "b1"},
		{name: "the undersized member's name now carries another partition", reassigned: "a1"},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			volumeCR := replaceVolumeCR()
			volumeCR.Spec.Capacity = *resource.NewQuantity(2<<30, resource.BinarySI)
			volumeCR.Status.Phase = k8s.PhaseExpanding
			volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
				{NodeID: testNodeA, PartitionUUID: testColumn1AUUID, State: k8s.StateSynced, Size: *resource.NewQuantity(1<<30, resource.BinarySI)},
				{NodeID: testNodeC, PartitionUUID: testColumn1CUUID, State: k8s.StateSynced, Size: *resource.NewQuantity(2<<30, resource.BinarySI)},
				{NodeID: testNodeA, PartitionUUID: testColumn1BUUID, State: k8s.StateCreated, Size: *resource.NewQuantity(2<<30, resource.BinarySI)},
			}
			mdDevice := blkid.DeviceInfo{
				Name: testMDName, MDAction: "idle", MDState: "active", MDRaidDisks: 2, MDCopies: 2,
				MDMembers:     map[string]string{"a1": mdraid.MemberStateInSync, "c1": mdraid.MemberStateInSync},
				MDMemberSlots: map[string]int{"a1": 0, "c1": 1},
			}
			deviceByName := deviceMap(
				blkid.DeviceInfo{Name: "a1", PartitionUUID: testColumn1AUUID, Slot: 0, Column: 1, MDState: mdraid.MemberStateInSync},
				remoteMember("c1", testNodeC, testColumn1CUUID, 1, 1, mdraid.MemberStateInSync),
				blkid.DeviceInfo{Name: "b1", PartitionUUID: testColumn1BUUID, Slot: -1, Column: blkid.ColumnNone},
			)
			recorder := recordReplaceMember(t, deviceByName)
			patchJoinMedia(t, nil)
			liveByName := maps.Clone(deviceByName)
			if testCase.reassigned != "" {
				reassigned := liveByName[testCase.reassigned]
				reassigned.PartitionUUID = testJoinColumn1EUUID
				liveByName[testCase.reassigned] = reassigned
			}
			patches := gomonkey.ApplyFunc(deviceInfoByName, func(context.Context) (map[string]blkid.DeviceInfo, error) { return liveByName, nil })
			t.Cleanup(patches.Reset)

			err := initiateExpansionReplacement(context.Background(), &k8s.Client{}, volumeCR, mdDevice, deviceByName, testNodeA)
			if err != nil {
				t.Fatalf("initiateExpansionReplacement() err = %v", err)
			}
			if testCase.reassigned == "" {
				if recorder.oldMember != "a1" || recorder.newMember != "b1" || recorder.states[testColumn1AUUID] != k8s.StateReplacing {
					t.Fatalf("--replace %q --with %q, states %v; want --replace a1 --with b1 and a1 Replacing", recorder.oldMember, recorder.newMember, recorder.states)
				}

				return
			}
			if recorder.oldMember != "" || len(recorder.states) != 0 {
				t.Fatalf("--replace %q --with %q, states %v; %s must not be paired", recorder.oldMember, recorder.newMember, recorder.states, testCase.reassigned)
			}
		})
	}
}

// mdadm refuses a NEW smaller than the array's members, and only after it
// has frozen the array and marked OLD for replacement, so such a copy is
// never offered. The bound is one mirror column of the array: a copy as big
// as a column joins, and so does a bigger one, as an at-target copy does
// before md grows the array. A size that did not read decides nothing and
// leaves the judgment to mdadm.
//
//nolint:paralleltest // gomonkey patches global functions
func TestInitiateReplaceMember_NeverOffersACopySmallerThanTheArraysMembers(t *testing.T) {
	testCases := []struct {
		name          string
		fixture       func() (*meshstorv1.MeshStorVolume, blkid.DeviceInfo, map[string]blkid.DeviceInfo)
		mdDeviceSize  uint64
		partitionSize uint64
		wantJoin      bool
	}{
		{name: "one column, one sector short", fixture: joinArray, mdDeviceSize: testColumnSize, partitionSize: testColumnSize - 512},
		{name: "one column, as big as the column", fixture: joinArray, mdDeviceSize: testColumnSize, partitionSize: testColumnSize, wantJoin: true},
		{name: "one column, bigger than an array md has not grown yet", fixture: joinArray, mdDeviceSize: testColumnSize, partitionSize: 2 * testColumnSize, wantJoin: true},
		{name: "two columns, one sector short of a column", fixture: recoveringArray, mdDeviceSize: 2 * testColumnSize, partitionSize: testColumnSize - 512},
		{name: "two columns, as big as a column", fixture: recoveringArray, mdDeviceSize: 2 * testColumnSize, partitionSize: testColumnSize, wantJoin: true},
		{name: "the copy's size did not read", fixture: joinArray, mdDeviceSize: testColumnSize, partitionSize: 0, wantJoin: true},
		{name: "the array's size did not read", fixture: joinArray, mdDeviceSize: 0, partitionSize: testColumnSize - 512, wantJoin: true},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			volumeCR, mdDevice, deviceByName := testCase.fixture()
			mdDevice.Size = testCase.mdDeviceSize
			freshD1 := deviceByName["d1"]
			freshD1.Size = testCase.partitionSize
			deviceByName["d1"] = freshD1
			recorder := recordReplaceMember(t, deviceByName)
			patchJoinMedia(t, nil)

			acted, err := initiateReplaceMember(context.Background(), &k8s.Client{}, volumeCR, mdDevice, deviceByName, testNodeA, nil)
			if err != nil {
				t.Fatalf("initiateReplaceMember() err = %v", err)
			}
			if testCase.wantJoin {
				if !acted || recorder.oldMember != "b1" || recorder.newMember != "d1" {
					t.Fatalf("acted=%v, --replace %q --with %q; want --replace b1 --with d1", acted, recorder.oldMember, recorder.newMember)
				}

				return
			}
			if acted || recorder.oldMember != "" || len(recorder.states) != 0 {
				t.Fatalf("acted=%v, --replace %q --with %q, states %v; want d1 left out", acted, recorder.oldMember, recorder.newMember, recorder.states)
			}
		})
	}
}

// A copy too small for the array does not hold up the fresh copies after
// it: the same Probe offers node-e's e1 in its place.
//
//nolint:paralleltest // gomonkey patches global functions
func TestInitiateReplaceMember_OffersTheNextCopyAfterOneTooSmall(t *testing.T) {
	volumeCR, mdDevice, deviceByName := joinArray()
	shortD1 := deviceByName["d1"]
	shortD1.Size = testColumnSize - 512
	deviceByName["d1"] = shortD1
	freshE1 := remoteMember("e1", testNodeE, testJoinColumn1EUUID, -1, blkid.ColumnNone, "")
	freshE1.Holders = nil // a non-member
	freshE1.Size = testColumnSize
	deviceByName["e1"] = freshE1
	volumeCR.Status.Partitions = append(volumeCR.Status.Partitions,
		meshstorv1.MeshStorVolumePartition{NodeID: testNodeE, PartitionUUID: testJoinColumn1EUUID, State: k8s.StateCreated})
	recorder := recordReplaceMember(t, deviceByName)
	patchJoinMedia(t, nil)

	acted, err := initiateReplaceMember(context.Background(), &k8s.Client{}, volumeCR, mdDevice, deviceByName, testNodeA, nil)
	if err != nil {
		t.Fatalf("initiateReplaceMember() err = %v", err)
	}
	if !acted || recorder.oldMember != "b1" || recorder.newMember != "e1" {
		t.Fatalf("acted=%v, --replace %q --with %q; want --replace b1 --with e1 in the Probe that leaves out the too-small d1", acted, recorder.oldMember, recorder.newMember)
	}
}

// A local fresh copy too small for the array is not pinned into its column's
// hole either: mdadm's add refuses it on the same size test.
//
//nolint:paralleltest // gomonkey patches global functions
func TestInitiateReplaceMember_NeverPinsACopySmallerThanTheArraysMembers(t *testing.T) {
	volumeCR, mdDevice, deviceByName := pinArray()
	shortLocal := deviceByName[testLocalFresh]
	shortLocal.Size = testColumnSize - 512
	deviceByName[testLocalFresh] = shortLocal
	recorder := recordReplaceMember(t, deviceByName)
	patchJoinMedia(t, nil)
	pins := 0
	patches := gomonkey.ApplyFunc(AddPartitionsToMDDevice, func(context.Context, string, string, string, int, []blkid.DeviceInfo, []blkid.DeviceInfo) error {
		pins++

		return nil
	})
	t.Cleanup(patches.Reset)

	acted, err := initiateReplaceMember(context.Background(), &k8s.Client{}, volumeCR, mdDevice, deviceByName, testNodeA, nil)
	if err != nil {
		t.Fatalf("initiateReplaceMember() err = %v", err)
	}
	if acted || pins != 0 || recorder.oldMember != "" {
		t.Fatalf("acted=%v, pinned adds %d, --replace %q --with %q; want nothing for a local copy one sector short of a column", acted, pins, recorder.oldMember, recorder.newMember)
	}
}

// A stale fresh copy too small for the array is retired by the Probe that
// leaves it out of the join, with no --replace tried first.
//
//nolint:paralleltest // gomonkey patches global functions
func TestProcessPartitionReplacement_RetiresAStaleCopyTooSmallForTheArray(t *testing.T) {
	volumeCR, mdDevice, deviceByName := joinArray()
	stale := metav1.NewTime(time.Now().Add(-time.Hour))
	volumeCR.Status.Partitions[2].UpdatedAt = &stale
	shortD1 := deviceByName["d1"]
	shortD1.Size = testColumnSize - 512
	deviceByName["d1"] = shortD1
	recorder := recordReplaceMember(t, deviceByName)
	patchJoinMedia(t, nil)

	err := ProcessPartitionReplacement(context.Background(), &k8s.Client{}, volumeCR, mdDevice, testNodeA, nil)
	if err != nil {
		t.Fatalf("ProcessPartitionReplacement() err = %v", err)
	}
	if recorder.oldMember != "" || recorder.states[testJoinColumn1DUUID] != k8s.StateDeleting || recorder.states[testColumn1BUUID] != "" {
		t.Fatalf("--replace %q --with %q, states %v; want no --replace, d1 retired to Deleting and b1 not marked", recorder.oldMember, recorder.newMember, recorder.states)
	}
}
