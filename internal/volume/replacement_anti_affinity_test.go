// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume //nolint:testpackage // tests unexported functions

import (
	"context"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"k8s.io/apimachinery/pkg/api/resource"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/mdraid"
	"github.com/meshstor/meshstor-csi/internal/nodeinfo"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

// Column-1 copies used by the --replace pairing tests: the local node (a),
// node-b (b) and node-c (c) each hold one, and each node may contribute a
// fresh column-1 spare (s).
const (
	testColumn1CUUID      = "77777701-c1c1-44a4-9b2a-07d927c803a7"
	testColumn1SpareAUUID = "77777701-a5a5-44a4-9b2a-07d927c803a7"
	testColumn1SpareBUUID = "77777701-b5b5-44a4-9b2a-07d927c803a7"
)

// remoteNQNFrom is the qualified name of a member node imports from ownerNodeID.
func remoteNQNFrom(ownerNodeID string) string {
	return blkid.NVMEoFSubsystemPrefix + ":tcp:" + ownerNodeID + ":" + testNodeA
}

func TestMemberOwnerNode(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		device blkid.DeviceInfo
		want   string
	}{
		{name: "local partition has no qualified name", device: blkid.DeviceInfo{Name: "nvme0n1p1"}, want: testNodeA},
		{name: "meshstor import names its source node", device: blkid.DeviceInfo{Name: "nvme1n1", NVMEoFQualifiedName: remoteNQNFrom(testNodeB)}, want: testNodeB},
		{
			name:   "meshstor import with an unparseable qualified name has no known owner",
			device: blkid.DeviceInfo{Name: "nvme1n1", NVMEoFQualifiedName: blkid.NVMEoFSubsystemPrefix + ":tcp:" + testNodeB},
			want:   "",
		},
		{name: "a foreign NVMe-oF import is not a meshstor member and stays local", device: blkid.DeviceInfo{Name: "nvme1n1", NVMEoFQualifiedName: "nqn.remote.node-b"}, want: testNodeA},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			got := memberOwnerNode(test.device, testNodeA)
			if got != test.want {
				t.Fatalf("memberOwnerNode(%+v, %s) = %q; want %q", test.device, testNodeA, got, test.want)
			}
		})
	}
}

// TestNodeHoldsMemberInColumn_UnknownLocalColumnBlocks: a host-local kernel
// member whose column cannot be determined this tick (unpositioned AND its
// identity unreadable — an idle spare, or a hot-removed faulty member, on a
// dying local drive) may be a member of ANY column, so the anti-affinity guard
// must fail closed and report the column as held.
func TestNodeHoldsMemberInColumn_UnknownLocalColumnBlocks(t *testing.T) {
	t.Parallel()

	mdDevice := blkid.DeviceInfo{
		Name:      testMDName,
		MDMembers: map[string]string{"nvme0n1p1": blkid.MDMemberStateIdleSpare, "nvme1n1": mdraid.MemberStateInSync},
	}
	deviceByName := map[string]blkid.DeviceInfo{
		"nvme0n1p1": {Name: "nvme0n1p1", PartitionUUID: "", Slot: -1, Column: -1, MediaUnreadable: true},
		"nvme1n1":   {Name: "nvme1n1", PartitionUUID: testColumn1AUUID, Slot: 0, Column: 1, NVMEoFQualifiedName: remoteNQNFrom(testNodeB)},
	}

	if !nodeHoldsMemberInColumn(mdDevice, deviceByName, testNodeA, testNodeA, 2, "", "") {
		t.Fatal("nodeHoldsMemberInColumn() = false with a local member of unknown column; must fail closed (true)")
	}
}

// TestNodeHoldsMemberInColumn_PositionedBlankUUIDOtherColumnDoesNotBlock: a
// host-local member whose identity is unreadable but which the kernel holds in
// a known slot HAS a column — its physical Column wins over the blank UUID — so
// it blocks only its own column, not every column.
func TestNodeHoldsMemberInColumn_PositionedBlankUUIDOtherColumnDoesNotBlock(t *testing.T) {
	t.Parallel()

	mdDevice := blkid.DeviceInfo{
		Name:      testMDName,
		MDMembers: map[string]string{"nvme0n1p1": mdraid.MemberStateInSync, "nvme1n1": mdraid.MemberStateInSync},
	}
	deviceByName := map[string]blkid.DeviceInfo{
		"nvme0n1p1": {Name: "nvme0n1p1", PartitionUUID: "", Slot: 2, Column: 2, MediaUnreadable: true},
		"nvme1n1":   {Name: "nvme1n1", PartitionUUID: testColumn1AUUID, Slot: 0, Column: 1, NVMEoFQualifiedName: remoteNQNFrom(testNodeB)},
	}

	if nodeHoldsMemberInColumn(mdDevice, deviceByName, testNodeA, testNodeA, 1, "", "") {
		t.Fatal("nodeHoldsMemberInColumn() = true for column 1; the only local member is positioned in column 2 (Column wins over its blank UUID)")
	}
	if !nodeHoldsMemberInColumn(mdDevice, deviceByName, testNodeA, testNodeA, 2, "", "") {
		t.Fatal("nodeHoldsMemberInColumn() = false for column 2; the local member is physically positioned there")
	}
}

// TestNodeHoldsMemberInColumn_RemoteNodeQuery: asked about node-b, the guard
// counts node-b's imports by their physical column and ignores the members of
// every other node, the local node included.
func TestNodeHoldsMemberInColumn_RemoteNodeQuery(t *testing.T) {
	t.Parallel()

	mdDevice := blkid.DeviceInfo{
		Name:      testMDName,
		MDMembers: map[string]string{"a2": mdraid.MemberStateInSync, "b1": mdraid.MemberStateInSync, "c2": mdraid.MemberStateInSync},
	}
	deviceByName := map[string]blkid.DeviceInfo{
		"a2": {Name: "a2", PartitionUUID: testColumn2AUUID, Slot: 2, Column: 2},
		"b1": {Name: "b1", PartitionUUID: testColumn1BUUID, Slot: 0, Column: 1, NVMEoFQualifiedName: remoteNQNFrom(testNodeB)},
		"c2": {Name: "c2", PartitionUUID: testColumn2BUUID, Slot: 3, Column: 2, NVMEoFQualifiedName: remoteNQNFrom(testNodeC)},
	}

	if !nodeHoldsMemberInColumn(mdDevice, deviceByName, testNodeA, testNodeB, 1, "", "") {
		t.Fatal("nodeHoldsMemberInColumn(node-b, column 1) = false; node-b's import b1 is positioned in column 1")
	}
	if nodeHoldsMemberInColumn(mdDevice, deviceByName, testNodeA, testNodeB, 2, "", "") {
		t.Fatal("nodeHoldsMemberInColumn(node-b, column 2) = true; column 2 is held by the local node and node-c, not node-b")
	}
}

// TestNodeHoldsMemberInColumn_UnknownOwnerOnEitherSideCounts: a meshstor import
// whose qualified name does not name its source node cannot be proven to live
// on a different node than the one asked about, so it counts as held for every
// nodeID (fail closed); symmetrically, asked about an unknown node ("") every
// column member counts. Both still only within the member's own column.
func TestNodeHoldsMemberInColumn_UnknownOwnerOnEitherSideCounts(t *testing.T) {
	t.Parallel()

	unknownOwnerNQN := blkid.NVMEoFSubsystemPrefix + ":tcp:" + testNodeB
	tests := []struct {
		name         string
		memberNQN    string
		queriedNodes []string
	}{
		{name: "member of unknown owner", memberNQN: unknownOwnerNQN, queriedNodes: []string{testNodeA, testNodeB, testNodeC}},
		{name: "query for an unknown node", memberNQN: remoteNQNFrom(testNodeB), queriedNodes: []string{""}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			mdDevice := blkid.DeviceInfo{Name: testMDName, MDMembers: map[string]string{"x1": mdraid.MemberStateInSync}}
			deviceByName := map[string]blkid.DeviceInfo{
				"x1": {Name: "x1", PartitionUUID: testColumn1AUUID, Slot: 0, Column: 1, NVMEoFQualifiedName: test.memberNQN},
			}
			for _, nodeID := range test.queriedNodes {
				if !nodeHoldsMemberInColumn(mdDevice, deviceByName, testNodeA, nodeID, 1, "", "") {
					t.Fatalf("nodeHoldsMemberInColumn(%q, column 1) = false; owner unknown on one side must fail closed (true)", nodeID)
				}
				if nodeHoldsMemberInColumn(mdDevice, deviceByName, testNodeA, nodeID, 2, "", "") {
					t.Fatalf("nodeHoldsMemberInColumn(%q, column 2) = true; the member is positioned in column 1", nodeID)
				}
			}
		})
	}
}

// TestNodeHoldsMemberInColumn_PairingIsExempt: the two members of the --replace
// pairing under evaluation — the spare (which will enter the column) and the
// candidate (which will leave it) — never count as the node's existing copy.
func TestNodeHoldsMemberInColumn_PairingIsExempt(t *testing.T) {
	t.Parallel()

	mdDevice := blkid.DeviceInfo{
		Name:      testMDName,
		MDMembers: map[string]string{"a1": mdraid.MemberStateFaulty, "a1s": blkid.MDMemberStateIdleSpare, "c1": mdraid.MemberStateInSync},
	}
	deviceByName := map[string]blkid.DeviceInfo{
		"a1":  {Name: "a1", PartitionUUID: testColumn1AUUID, Slot: 0, Column: 1},
		"a1s": {Name: "a1s", PartitionUUID: testColumn1SpareAUUID, Slot: -1, Column: -1},
		"c1":  {Name: "c1", PartitionUUID: testColumn1CUUID, Slot: 1, Column: 1, NVMEoFQualifiedName: remoteNQNFrom(testNodeC)},
	}

	if nodeHoldsMemberInColumn(mdDevice, deviceByName, testNodeA, testNodeA, 1, "a1s", "a1") {
		t.Fatal("nodeHoldsMemberInColumn() = true although the local node's only column-1 members are the pairing itself")
	}
	if !nodeHoldsMemberInColumn(mdDevice, deviceByName, testNodeA, testNodeA, 1, "", "") {
		t.Fatal("nodeHoldsMemberInColumn() = false with no exemption; the local node holds a1 in column 1")
	}
}

// replaceRecorder patches the device cache, mdadm --replace and the CR state
// update so a test can assert which pairing initiateReplaceMember issued.
type replaceRecorder struct {
	oldMember string
	newMember string
	states    map[string]string
}

func recordReplaceMember(t *testing.T, deviceByName map[string]blkid.DeviceInfo) *replaceRecorder {
	t.Helper()
	devices := make([]blkid.DeviceInfo, 0, len(deviceByName))
	for _, device := range deviceByName {
		devices = append(devices, device)
	}
	recorder := &replaceRecorder{states: make(map[string]string)}
	patches := gomonkey.ApplyFunc(devicecache.GetDevices, func(_ context.Context) ([]blkid.DeviceInfo, error) {
		return devices, nil
	})
	t.Cleanup(patches.Reset)
	patches.ApplyFunc(mdraid.ReplaceMember, func(_ context.Context, _ string, oldMember string, newMember string) error {
		recorder.oldMember, recorder.newMember = oldMember, newMember

		return nil
	})
	patches.ApplyMethodFunc(&k8s.Client{}, "RequestVolumePartitionStateUpdate",
		func(_ context.Context, _ *meshstorv1.MeshStorVolume, partitionUUID string, state string) error {
			recorder.states[partitionUUID] = state

			return nil
		})

	return recorder
}

// replaceVolumeCR is a replicaCount=2, stripeWidth=1 volume whose single
// mirror column is being healed by a --replace on the local node (testNodeA).
func replaceVolumeCR() *meshstorv1.MeshStorVolume {
	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Spec.ReplicaCount = 2
	volumeCR.Spec.StripeWidth = 1
	volumeCR.Status.NodeName = testNodeA
	volumeCR.Status.Phase = k8s.PhaseSynced

	return volumeCR
}

// TestInitiateReplaceMember_RefusesSameNodeCoLocation: the local fresh copy's
// node already holds a positioned copy of the copy's column (not the
// candidate); pairing the copy against a doomed REMOTE candidate would leave
// both copies of that column on the local node. The pairing must be refused.
func TestInitiateReplaceMember_RefusesSameNodeCoLocation(t *testing.T) { //nolint:paralleltest // gomonkey patches package-level funcs
	mdDevice := blkid.DeviceInfo{
		Name: testMDName, MDAction: "idle", MDState: "active", MDRaidDisks: 2, MDCopies: 2,
		MDMembers:     map[string]string{"a1": mdraid.MemberStateInSync, "b1": mdraid.MemberStateInSync},
		MDMemberSlots: map[string]int{"a1": 0, "b1": 1},
	}
	deviceByName := map[string]blkid.DeviceInfo{
		"a1":  {Name: "a1", PartitionUUID: testColumn1AUUID, Slot: 0, Column: 1, MDState: mdraid.MemberStateInSync, Holders: []string{testMDName}},
		"b1":  {Name: "b1", PartitionUUID: testColumn1BUUID, Slot: 1, Column: 1, MDState: mdraid.MemberStateInSync, Holders: []string{testMDName}, NVMEoFQualifiedName: remoteNQNFrom(testNodeB)},
		"a1s": {Name: "a1s", PartitionUUID: testColumn1SpareAUUID, Slot: -1, Column: -1},
	}
	volumeCR := replaceVolumeCR()
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: testNodeA, PartitionUUID: testColumn1AUUID, State: k8s.StateSynced},
		{NodeID: testNodeB, PartitionUUID: testColumn1BUUID, State: k8s.StateWantReplacement},
		{NodeID: testNodeA, PartitionUUID: testColumn1SpareAUUID, State: k8s.StateCreated},
	}
	recorder := recordReplaceMember(t, deviceByName)
	patchJoinMedia(t, nil)

	acted, err := initiateReplaceMember(context.Background(), &k8s.Client{}, volumeCR, mdDevice, deviceByName, testNodeA, nil)
	if err != nil {
		t.Fatalf("initiateReplaceMember() err = %v", err)
	}
	if acted || recorder.oldMember != "" || len(recorder.states) != 0 {
		t.Fatalf("initiateReplaceMember() acted=%v, issued --replace %s --with %s (states %v); a local fresh copy must not take a column the local node already holds",
			acted, recorder.oldMember, recorder.newMember, recorder.states)
	}
}

// TestInitiateReplaceMember_RefusesRemoteSpareOwnerCoLocation: the fresh copy
// is node-b's import and node-b already holds a positioned copy of the copy's
// column; the doomed candidate is elsewhere (node-c). After the --replace node-b
// would hold both copies of the column, so the pairing must be refused — the
// guard is about the fresh copy's node, not the local node.
func TestInitiateReplaceMember_RefusesRemoteSpareOwnerCoLocation(t *testing.T) { //nolint:paralleltest // gomonkey patches package-level funcs
	mdDevice := blkid.DeviceInfo{
		Name: testMDName, MDAction: "idle", MDState: "active", MDRaidDisks: 2, MDCopies: 2,
		MDMembers:     map[string]string{"b1": mdraid.MemberStateInSync, "c1": mdraid.MemberStateInSync},
		MDMemberSlots: map[string]int{"b1": 0, "c1": 1},
	}
	deviceByName := map[string]blkid.DeviceInfo{
		"b1":  {Name: "b1", PartitionUUID: testColumn1BUUID, Slot: 0, Column: 1, MDState: mdraid.MemberStateInSync, Holders: []string{testMDName}, NVMEoFQualifiedName: remoteNQNFrom(testNodeB)},
		"c1":  {Name: "c1", PartitionUUID: testColumn1CUUID, Slot: 1, Column: 1, MDState: mdraid.MemberStateInSync, Holders: []string{testMDName}, NVMEoFQualifiedName: remoteNQNFrom(testNodeC)},
		"b1s": {Name: "b1s", PartitionUUID: testColumn1SpareBUUID, Slot: -1, Column: -1, NVMEoFQualifiedName: remoteNQNFrom(testNodeB)},
	}
	volumeCR := replaceVolumeCR()
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: testNodeB, PartitionUUID: testColumn1BUUID, State: k8s.StateSynced},
		{NodeID: testNodeC, PartitionUUID: testColumn1CUUID, State: k8s.StateWantReplacement},
		{NodeID: testNodeB, PartitionUUID: testColumn1SpareBUUID, State: k8s.StateCreated},
	}
	recorder := recordReplaceMember(t, deviceByName)
	patchJoinMedia(t, nil)

	acted, err := initiateReplaceMember(context.Background(), &k8s.Client{}, volumeCR, mdDevice, deviceByName, testNodeA, nil)
	if err != nil {
		t.Fatalf("initiateReplaceMember() err = %v", err)
	}
	if acted || recorder.oldMember != "" || len(recorder.states) != 0 {
		t.Fatalf("initiateReplaceMember() acted=%v, issued --replace %s --with %s (states %v); node-b's fresh copy must not take a column node-b already holds",
			acted, recorder.oldMember, recorder.newMember, recorder.states)
	}
}

// TestInitiateReplaceMember_SameNodeCandidateIsNotACoLocation: the local node's
// own column copy is doomed and its local fresh copy replaces it. The
// candidate is the copy the fresh copy replaces, so it never counts as
// "another" copy on the fresh copy's node: the pairing proceeds.
func TestInitiateReplaceMember_SameNodeCandidateIsNotACoLocation(t *testing.T) { //nolint:paralleltest // gomonkey patches package-level funcs
	mdDevice := blkid.DeviceInfo{
		Name: testMDName, MDAction: "idle", MDState: "active", MDRaidDisks: 2, MDCopies: 2,
		MDMembers:     map[string]string{"a1": mdraid.MemberStateInSync, "c1": mdraid.MemberStateInSync},
		MDMemberSlots: map[string]int{"a1": 0, "c1": 1},
	}
	deviceByName := map[string]blkid.DeviceInfo{
		"a1":  {Name: "a1", PartitionUUID: testColumn1AUUID, Slot: 0, Column: 1, MDState: mdraid.MemberStateInSync, Holders: []string{testMDName}},
		"c1":  {Name: "c1", PartitionUUID: testColumn1CUUID, Slot: 1, Column: 1, MDState: mdraid.MemberStateInSync, Holders: []string{testMDName}, NVMEoFQualifiedName: remoteNQNFrom(testNodeC)},
		"a1s": {Name: "a1s", PartitionUUID: testColumn1SpareAUUID, Slot: -1, Column: -1},
	}
	volumeCR := replaceVolumeCR()
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: testNodeA, PartitionUUID: testColumn1AUUID, State: k8s.StateWantReplacement},
		{NodeID: testNodeC, PartitionUUID: testColumn1CUUID, State: k8s.StateSynced},
		{NodeID: testNodeA, PartitionUUID: testColumn1SpareAUUID, State: k8s.StateCreated},
	}
	recorder := recordReplaceMember(t, deviceByName)
	patchJoinMedia(t, nil)

	acted, err := initiateReplaceMember(context.Background(), &k8s.Client{}, volumeCR, mdDevice, deviceByName, testNodeA, nil)
	if err != nil {
		t.Fatalf("initiateReplaceMember() err = %v", err)
	}
	if !acted || recorder.oldMember != "a1" || recorder.newMember != "a1s" || recorder.states[testColumn1AUUID] != k8s.StateReplacing {
		t.Fatalf("initiateReplaceMember() acted=%v, --replace %q --with %q, states %v; want --replace a1 --with a1s and a1 Replacing: the doomed local copy is the one being replaced",
			acted, recorder.oldMember, recorder.newMember, recorder.states)
	}
}

// TestInitiateReplaceMember_DoomedLocalRelocatesOntoRemoteSpare: a doomed local
// copy (StateWantReplacement) is relocated onto node-b's fresh copy while the
// column's other copy lives on node-c. The candidate is exempt from the guard
// and node-b holds nothing else in the column, so the relocation proceeds.
func TestInitiateReplaceMember_DoomedLocalRelocatesOntoRemoteSpare(t *testing.T) { //nolint:paralleltest // gomonkey patches package-level funcs
	mdDevice := blkid.DeviceInfo{
		Name: testMDName, MDAction: "idle", MDState: "active", MDRaidDisks: 2, MDCopies: 2,
		MDMembers:     map[string]string{"a1": mdraid.MemberStateInSync, "c1": mdraid.MemberStateInSync},
		MDMemberSlots: map[string]int{"a1": 0, "c1": 1},
	}
	deviceByName := map[string]blkid.DeviceInfo{
		"a1":  {Name: "a1", PartitionUUID: testColumn1AUUID, Slot: 0, Column: 1, MDState: mdraid.MemberStateInSync, Holders: []string{testMDName}},
		"c1":  {Name: "c1", PartitionUUID: testColumn1CUUID, Slot: 1, Column: 1, MDState: mdraid.MemberStateInSync, Holders: []string{testMDName}, NVMEoFQualifiedName: remoteNQNFrom(testNodeC)},
		"b1s": {Name: "b1s", PartitionUUID: testColumn1SpareBUUID, Slot: -1, Column: -1, NVMEoFQualifiedName: remoteNQNFrom(testNodeB)},
	}
	volumeCR := replaceVolumeCR()
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: testNodeA, PartitionUUID: testColumn1AUUID, State: k8s.StateWantReplacement},
		{NodeID: testNodeC, PartitionUUID: testColumn1CUUID, State: k8s.StateSynced},
		{NodeID: testNodeB, PartitionUUID: testColumn1SpareBUUID, State: k8s.StateIdleSpare},
	}
	recorder := recordReplaceMember(t, deviceByName)
	patchJoinMedia(t, nil)

	acted, err := initiateReplaceMember(context.Background(), &k8s.Client{}, volumeCR, mdDevice, deviceByName, testNodeA, nil)
	if err != nil {
		t.Fatalf("initiateReplaceMember() err = %v", err)
	}
	if !acted || recorder.oldMember != "a1" || recorder.newMember != "b1s" || recorder.states[testColumn1AUUID] != k8s.StateReplacing {
		t.Fatalf("initiateReplaceMember() acted=%v, --replace %q --with %q, states %v; want --replace a1 --with b1s and a1 Replacing: the doomed local copy relocates onto node-b",
			acted, recorder.oldMember, recorder.newMember, recorder.states)
	}
}

// TestInitiateReplaceMember_UnknownColumnOnSpareNodeDefers: the local node
// holds a kernel member whose column cannot be determined this tick (an idle
// spare on unreadable media). It may be a copy of the local fresh copy's
// column, so the pairing is deferred rather than risking two copies of one
// column here.
func TestInitiateReplaceMember_UnknownColumnOnSpareNodeDefers(t *testing.T) { //nolint:paralleltest // gomonkey patches package-level funcs
	mdDevice := blkid.DeviceInfo{
		Name: testMDName, MDAction: "idle", MDState: "active", MDRaidDisks: 2, MDCopies: 2,
		MDMembers: map[string]string{
			"b1": mdraid.MemberStateInSync, "c1": mdraid.MemberStateInSync, "nvme0n1p9": blkid.MDMemberStateIdleSpare,
		},
		MDMemberSlots: map[string]int{"b1": 0, "c1": 1},
	}
	deviceByName := map[string]blkid.DeviceInfo{
		"b1":        {Name: "b1", PartitionUUID: testColumn1BUUID, Slot: 0, Column: 1, MDState: mdraid.MemberStateInSync, Holders: []string{testMDName}, NVMEoFQualifiedName: remoteNQNFrom(testNodeB)},
		"c1":        {Name: "c1", PartitionUUID: testColumn1CUUID, Slot: 1, Column: 1, MDState: mdraid.MemberStateInSync, Holders: []string{testMDName}, NVMEoFQualifiedName: remoteNQNFrom(testNodeC)},
		"a1s":       {Name: "a1s", PartitionUUID: testColumn1SpareAUUID, Slot: -1, Column: -1},
		"nvme0n1p9": {Name: "nvme0n1p9", PartitionUUID: "", Slot: -1, Column: -1, Holders: []string{testMDName}, MediaUnreadable: true},
	}
	volumeCR := replaceVolumeCR()
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: testNodeB, PartitionUUID: testColumn1BUUID, State: k8s.StateSynced},
		{NodeID: testNodeC, PartitionUUID: testColumn1CUUID, State: k8s.StateWantReplacement},
		{NodeID: testNodeA, PartitionUUID: testColumn1SpareAUUID, State: k8s.StateCreated},
		{NodeID: testNodeA, PartitionUUID: testColumn1AUUID, State: k8s.StateIdleSpare}, // nvme0n1p9's, unreadable this tick
	}
	recorder := recordReplaceMember(t, deviceByName)
	patchJoinMedia(t, nil)

	acted, err := initiateReplaceMember(context.Background(), &k8s.Client{}, volumeCR, mdDevice, deviceByName, testNodeA, nil)
	if err != nil {
		t.Fatalf("initiateReplaceMember() err = %v", err)
	}
	if acted || recorder.oldMember != "" || len(recorder.states) != 0 {
		t.Fatalf("initiateReplaceMember() acted=%v, issued --replace %s --with %s (states %v); must defer while a local member's column is unknown",
			acted, recorder.oldMember, recorder.newMember, recorder.states)
	}
}

// TestInitiateReplaceMember_UnknownSpareOwnerDefers: a fresh copy whose
// meshstor qualified name does not name its source node has no known owner, so
// it cannot be proven to be the copy its entry names on node-b, nor to live on
// a different node than the column's remaining copy (a1); it is not paired.
func TestInitiateReplaceMember_UnknownSpareOwnerDefers(t *testing.T) { //nolint:paralleltest // gomonkey patches package-level funcs
	mdDevice := blkid.DeviceInfo{
		Name: testMDName, MDAction: "idle", MDState: "active", MDRaidDisks: 2, MDCopies: 2,
		MDMembers:     map[string]string{"a1": mdraid.MemberStateInSync, "c1": mdraid.MemberStateInSync},
		MDMemberSlots: map[string]int{"a1": 0, "c1": 1},
	}
	deviceByName := map[string]blkid.DeviceInfo{
		"a1":  {Name: "a1", PartitionUUID: testColumn1AUUID, Slot: 0, Column: 1, MDState: mdraid.MemberStateInSync, Holders: []string{testMDName}},
		"c1":  {Name: "c1", PartitionUUID: testColumn1CUUID, Slot: 1, Column: 1, MDState: mdraid.MemberStateInSync, Holders: []string{testMDName}, NVMEoFQualifiedName: remoteNQNFrom(testNodeC)},
		"x1s": {Name: "x1s", PartitionUUID: testColumn1SpareBUUID, Slot: -1, Column: -1, NVMEoFQualifiedName: blkid.NVMEoFSubsystemPrefix + ":tcp:" + testNodeB},
	}
	volumeCR := replaceVolumeCR()
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: testNodeA, PartitionUUID: testColumn1AUUID, State: k8s.StateSynced},
		{NodeID: testNodeC, PartitionUUID: testColumn1CUUID, State: k8s.StateWantReplacement},
		{NodeID: testNodeB, PartitionUUID: testColumn1SpareBUUID, State: k8s.StateCreated},
	}
	recorder := recordReplaceMember(t, deviceByName)
	patchJoinMedia(t, nil)

	acted, err := initiateReplaceMember(context.Background(), &k8s.Client{}, volumeCR, mdDevice, deviceByName, testNodeA, nil)
	if err != nil {
		t.Fatalf("initiateReplaceMember() err = %v", err)
	}
	if acted || recorder.oldMember != "" || len(recorder.states) != 0 {
		t.Fatalf("initiateReplaceMember() acted=%v, issued --replace %s --with %s (states %v); a fresh copy of unknown owner must never be paired",
			acted, recorder.oldMember, recorder.newMember, recorder.states)
	}
}

// TestProcessPartitionReplacement_ExpandingDispatchesToExpansionOnly pins the
// dispatch that keeps the co-location guard out of expansion's reach: while the
// volume is PhaseExpanding, no replacement is in flight and an expansion pair
// exists, the Probe goes to initiateExpansionReplacement (node-paired by
// design, unguarded) and never to initiateReplaceMember — even with a fresh
// copy the latter would act on.
func TestProcessPartitionReplacement_ExpandingDispatchesToExpansionOnly(t *testing.T) { //nolint:paralleltest // gomonkey patches package-level funcs
	mdDevice := blkid.DeviceInfo{
		Name: testMDName, MDAction: "idle", MDState: "active",
		MDMembers: map[string]string{"a1": mdraid.MemberStateInSync, "c1": mdraid.MemberStateInSync},
	}
	deviceByName := map[string]blkid.DeviceInfo{
		"a1":  {Name: "a1", PartitionUUID: testColumn1AUUID, Slot: 0, Column: 1, MDState: mdraid.MemberStateInSync, Holders: []string{testMDName}},
		"c1":  {Name: "c1", PartitionUUID: testColumn1CUUID, Slot: 1, Column: 1, MDState: mdraid.MemberStateInSync, Holders: []string{testMDName}, NVMEoFQualifiedName: remoteNQNFrom(testNodeC)},
		"a1s": {Name: "a1s", PartitionUUID: testColumn1SpareAUUID, Slot: -1, Column: -1},
	}
	volumeCR := replaceVolumeCR()
	volumeCR.Status.Phase = k8s.PhaseExpanding
	// The expansion pair: a1 undersized, a1s an at-target fresh non-member on
	// a1's node (no holder, blank superblock).
	volumeCR.Spec.Capacity = *resource.NewQuantity(2<<30, resource.BinarySI)
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: testNodeA, PartitionUUID: testColumn1AUUID, State: k8s.StateSynced, Size: *resource.NewQuantity(1<<30, resource.BinarySI)},
		{NodeID: testNodeC, PartitionUUID: testColumn1CUUID, State: k8s.StateSynced, Size: *resource.NewQuantity(1<<30, resource.BinarySI)},
		{NodeID: testNodeA, PartitionUUID: testColumn1SpareAUUID, State: k8s.StateCreated, Size: *resource.NewQuantity(2<<30, resource.BinarySI)},
	}
	recorder := recordReplaceMember(t, deviceByName)
	patchJoinMedia(t, nil)

	expansionCalls, replaceCalls := 0, 0
	patches := gomonkey.ApplyFunc(initiateExpansionReplacement,
		func(context.Context, *k8s.Client, *meshstorv1.MeshStorVolume, blkid.DeviceInfo, map[string]blkid.DeviceInfo, string) error {
			expansionCalls++

			return nil
		})
	t.Cleanup(patches.Reset)
	patches.ApplyFunc(initiateReplaceMember,
		func(context.Context, *k8s.Client, *meshstorv1.MeshStorVolume, blkid.DeviceInfo, map[string]blkid.DeviceInfo, string, map[string]nodeinfo.NodeInfo) (bool, error) {
			replaceCalls++

			return false, nil
		})

	err := ProcessPartitionReplacement(context.Background(), &k8s.Client{}, volumeCR, mdDevice, testNodeA, nil)
	if err != nil {
		t.Fatalf("ProcessPartitionReplacement() err = %v", err)
	}
	if expansionCalls != 1 || replaceCalls != 0 || recorder.oldMember != "" {
		t.Fatalf("ProcessPartitionReplacement() in PhaseExpanding: expansion calls %d, replace-member calls %d, --replace %q; want the expansion path only",
			expansionCalls, replaceCalls, recorder.oldMember)
	}
}
