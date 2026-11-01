// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume //nolint:testpackage // tests unexported functions

import (
	"context"
	"errors"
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

// errMDADMLastCopyRefusal is what mdadm answers to a --fail that would leave a
// mirror column without an in_sync copy (Manage.c is_remove_safe).
var errMDADMLastCopyRefusal = errors.New("mdadm fail failed: mdadm: Cannot remove a1 from md0, array will be failed.: exit status 1")

// lastCopyFixture is a replicaCount=1, stripeWidth=2 array in which a1 (column
// 1) was marked Replacing while column 1 still had b1 — but b1 has since failed
// and been removed. The array is still "excess" (3 > 2) and "synced" (3 in_sync
// >= 2), yet a1 is now the LAST in_sync copy of column 1: mdadm refuses to
// `--fail` it ("array will be failed"), so on column-blind code the completion
// step errors on every Probe and the replacement never cancels (total excess
// remains) — a wedge.
func lastCopyFixture() (*meshstorv1.MeshStorVolume, blkid.DeviceInfo, map[string]blkid.DeviceInfo) {
	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Spec.ReplicaCount = 1
	volumeCR.Spec.StripeWidth = 2
	volumeCR.Status.Phase = k8s.PhaseReplacing
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{PartitionUUID: testColumn1AUUID, NodeID: testNodeA, State: k8s.StateReplacing},
		{PartitionUUID: testColumn2AUUID, NodeID: testNodeA, State: k8s.StateSynced},
		{PartitionUUID: testColumn2BUUID, NodeID: testNodeB, State: k8s.StateSynced},
	}
	mdDevice := blkid.DeviceInfo{
		Name: testMDName, MDState: "clean", MDAction: "idle",
		MDRaidDisks: 4, MDCopies: 2,
		MDMembers:     map[string]string{"a1": mdraid.MemberStateInSync, "a2": mdraid.MemberStateInSync, "b2": mdraid.MemberStateInSync},
		MDMemberSlots: map[string]int{"a1": 0, "a2": 2, "b2": 3},
	}
	deviceByName := map[string]blkid.DeviceInfo{
		"a1": {Name: "a1", PartitionUUID: testColumn1AUUID, Holders: []string{testMDName}, Slot: 0, Column: 1, MDState: mdraid.MemberStateInSync},
		"a2": {Name: "a2", PartitionUUID: testColumn2AUUID, Holders: []string{testMDName}, Slot: 2, Column: 2, MDState: mdraid.MemberStateInSync},
		"b2": {Name: "b2", PartitionUUID: testColumn2BUUID, Holders: []string{testMDName}, Slot: 3, Column: 2, MDState: mdraid.MemberStateInSync},
	}

	return volumeCR, mdDevice, deviceByName
}

// mdopsRecorder patches the mdadm member operations and the CR state update so
// a test can assert which of them a step issued. FailMember answers with
// mdadm's last-copy refusal: every candidate in this file is one.
type mdopsRecorder struct {
	failed  []string
	removed []string
	bumped  []string
	states  map[string]string
}

func recordMDOps(t *testing.T) *mdopsRecorder {
	t.Helper()
	recorder := &mdopsRecorder{states: make(map[string]string)}
	patches := gomonkey.ApplyFunc(mdraid.FailMember, func(_ context.Context, _ string, memberName string) error {
		recorder.failed = append(recorder.failed, memberName)

		return errMDADMLastCopyRefusal
	})
	t.Cleanup(patches.Reset)
	patches.ApplyFunc(mdraid.RemoveMember, func(_ context.Context, _ string, memberName string) error {
		recorder.removed = append(recorder.removed, memberName)

		return nil
	})
	patches.ApplyMethodFunc(&k8s.Client{}, "BumpObservedGenerations",
		func(_ context.Context, _ string, _ string, mdDeviceName string, _ bool) error {
			recorder.bumped = append(recorder.bumped, mdDeviceName)

			return nil
		})
	patches.ApplyMethodFunc(&k8s.Client{}, "RequestVolumePartitionStateUpdate",
		func(_ context.Context, _ *meshstorv1.MeshStorVolume, partitionUUID string, state string) error {
			recorder.states[partitionUUID] = state

			return nil
		})
	patches.ApplyMethodFunc(&k8s.Client{}, "UpdateVolumePhase",
		func(_ context.Context, _ string, _ string) error { return nil })

	return recorder
}

//nolint:funlen // table-driven test
func TestInSyncSiblingsInColumn(t *testing.T) {
	t.Parallel()

	_, _, fixtureDevices := lastCopyFixture()

	tests := []struct {
		name          string
		candidate     blkid.DeviceInfo
		wantSiblings  int
		wantKnown     bool
		mutateMembers func(map[string]string, map[string]blkid.DeviceInfo)
	}{
		{name: "last_copy_of_column_1", candidate: fixtureDevices["a1"], wantSiblings: 0, wantKnown: true},
		{name: "column_2_keeps_a_copy", candidate: fixtureDevices["a2"], wantSiblings: 1, wantKnown: true},
		{
			name:         "unpositioned_candidate_falls_back_to_uuid_column",
			candidate:    blkid.DeviceInfo{Name: "b1", PartitionUUID: testColumn1BUUID, Slot: -1, Column: -1},
			wantSiblings: 1, wantKnown: true,
		},
		{
			name:      "column_unknown",
			candidate: blkid.DeviceInfo{Name: "x", PartitionUUID: "not-a-meshstor-uuid", Slot: -1, Column: -1},
			wantKnown: false,
		},
		{
			// The sibling is a kernel member but its block device is not in the
			// scan (NVMe-oF namespace gone): it cannot be placed in a column, so
			// it is not a survivor the candidate may lean on.
			name:      "sibling_absent_from_device_scan_does_not_count",
			candidate: fixtureDevices["a2"], wantSiblings: 0, wantKnown: true,
			mutateMembers: func(_ map[string]string, devices map[string]blkid.DeviceInfo) { delete(devices, "b2") },
		},
		{
			// A rebuilding sibling (kernel spare flag, positioned) holds no
			// complete copy yet.
			name:      "rebuilding_sibling_does_not_count",
			candidate: fixtureDevices["a2"], wantSiblings: 0, wantKnown: true,
			mutateMembers: func(members map[string]string, _ map[string]blkid.DeviceInfo) {
				members["b2"] = mdraid.MemberStateSpare
			},
		},
		{
			// A device-side in_sync flag that the array does not confirm is not
			// trusted: the array's own member state decides.
			name:      "array_side_state_decides",
			candidate: fixtureDevices["a2"], wantSiblings: 0, wantKnown: true,
			mutateMembers: func(members map[string]string, _ map[string]blkid.DeviceInfo) {
				members["b2"] = mdraid.MemberStateFaulty
			},
		},
		{
			// A sibling in a different column is not a survivor of this one.
			name:      "sibling_in_another_column_does_not_count",
			candidate: fixtureDevices["a2"], wantSiblings: 0, wantKnown: true,
			mutateMembers: func(_ map[string]string, devices map[string]blkid.DeviceInfo) {
				b2 := devices["b2"]
				b2.Column = 3
				devices["b2"] = b2
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, mdDevice, deviceByName := lastCopyFixture()
			if tt.mutateMembers != nil {
				tt.mutateMembers(mdDevice.MDMembers, deviceByName)
			}
			siblings, known := inSyncSiblingsInColumn(mdDevice, deviceByName, tt.candidate)
			if known != tt.wantKnown || siblings != tt.wantSiblings {
				t.Fatalf("inSyncSiblingsInColumn() = (%d, %v), want (%d, %v)", siblings, known, tt.wantSiblings, tt.wantKnown)
			}
		})
	}
}

func TestCompleteFailRemove_RefusesToFailLastCopyOfColumn(t *testing.T) { //nolint:paralleltest // gomonkey patches package-level funcs
	volumeCR, mdDevice, deviceByName := lastCopyFixture()
	recorder := recordMDOps(t)

	err := completeFailRemove(context.Background(), &k8s.Client{}, volumeCR, mdDevice, deviceByName, testNodeA, &volumeCR.Status.Partitions[0])
	if err != nil {
		t.Fatalf("completeFailRemove() err = %v", err)
	}
	if len(recorder.failed) != 0 || len(recorder.removed) != 0 || len(recorder.states) != 0 {
		t.Fatalf("completeFailRemove() on the last in_sync copy of its column: failed=%v removed=%v states=%v; want no --fail, no --remove, no CR transition",
			recorder.failed, recorder.removed, recorder.states)
	}
	if len(recorder.bumped) != 0 {
		t.Fatalf("completeFailRemove() ranked the survivors past a member it held unfailed: bumped=%v; want no generation bump", recorder.bumped)
	}
}

func TestCompleteFailRemove_StillRemovesFaultyLastCopy(t *testing.T) { //nolint:paralleltest // gomonkey patches package-level funcs
	// A candidate the kernel already marked faulty (or whose device is gone,
	// "missing") is not failed again, only removed: dropping it cannot reduce
	// redundancy, so the column guard must not hold it.
	for _, memberState := range []string{mdraid.MemberStateFaulty, mdraid.MemberStateMissing} {
		volumeCR, mdDevice, deviceByName := lastCopyFixture()
		mdDevice.MDMembers["a1"] = memberState
		recorder := recordMDOps(t)

		err := completeFailRemove(context.Background(), &k8s.Client{}, volumeCR, mdDevice, deviceByName, testNodeA, &volumeCR.Status.Partitions[0])
		if err != nil {
			t.Fatalf("completeFailRemove(%s) err = %v", memberState, err)
		}
		if len(recorder.failed) != 0 || len(recorder.removed) != 1 || recorder.states[testColumn1AUUID] != k8s.StateDeleting {
			t.Fatalf("completeFailRemove(%s): failed=%v removed=%v states=%v; want --remove only and Deleting", memberState, recorder.failed, recorder.removed, recorder.states)
		}
		if len(recorder.bumped) != 1 {
			t.Fatalf("completeFailRemove(%s): bumped=%v; want the survivors ranked once before the --remove", memberState, recorder.bumped)
		}
	}
}

// The last-copy cancel is a replicaCount=1 rule. At replicaCount>=2 the drain
// is the --replace path, whose array-wide cancel the assemble-time refusal in
// AssembleMDDevice relies on: a Replacing member that is its column's only
// in_sync copy stays Replacing while the array is still excess.
func TestCancelReplacementIfObsolete_RC2KeepsLastCopyReplacing(t *testing.T) { //nolint:paralleltest // gomonkey patches package-level funcs
	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Spec.ReplicaCount = 2
	volumeCR.Spec.StripeWidth = 1
	volumeCR.Status.Phase = k8s.PhaseReplacing
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{PartitionUUID: testColumn1AUUID, NodeID: testNodeA, State: k8s.StateReplacing},
		{PartitionUUID: testColumn1BUUID, NodeID: testNodeB, State: k8s.StateSynced},
		{PartitionUUID: testHostOrphanUUID, NodeID: testNodeC, State: k8s.StateSynced},
	}
	// Three members for two slots: excess. a1 is the only in_sync copy; the
	// others are still rebuilding.
	mdDevice := blkid.DeviceInfo{
		Name: testMDName, MDState: "active", MDAction: "idle",
		MDMembers: map[string]string{"a1": mdraid.MemberStateInSync, "b1": mdraid.MemberStateSpare, "c1": mdraid.MemberStateSpare},
	}
	deviceByName := map[string]blkid.DeviceInfo{
		"a1": {Name: "a1", PartitionUUID: testColumn1AUUID, Holders: []string{testMDName}, Slot: 0, Column: 1, MDState: mdraid.MemberStateInSync},
		"b1": {Name: "b1", PartitionUUID: testColumn1BUUID, Holders: []string{testMDName}, Slot: 1, Column: 1, MDState: mdraid.MemberStateSpare},
		"c1": {Name: "c1", PartitionUUID: testHostOrphanUUID, Holders: []string{testMDName}, Slot: -1, Column: -1, MDState: mdraid.MemberStateSpare},
	}
	recorder := recordMDOps(t)

	cancelled, err := cancelReplacementIfObsolete(context.Background(), &k8s.Client{}, volumeCR, mdDevice, deviceByName, &volumeCR.Status.Partitions[0])
	if err != nil {
		t.Fatalf("cancelReplacementIfObsolete() err = %v", err)
	}
	if cancelled || len(recorder.states) != 0 {
		t.Fatalf("cancelReplacementIfObsolete() = (%v, states %v); want the replicaCount=2 replacement kept: the last-copy cancel must not apply to the --replace path", cancelled, recorder.states)
	}
}

func TestCancelReplacementIfObsolete_CancelsWhenCandidateBecameLastCopy(t *testing.T) { //nolint:paralleltest // gomonkey patches package-level funcs
	volumeCR, mdDevice, deviceByName := lastCopyFixture()
	recorder := recordMDOps(t)

	cancelled, err := cancelReplacementIfObsolete(context.Background(), &k8s.Client{}, volumeCR, mdDevice, deviceByName, &volumeCR.Status.Partitions[0])
	if err != nil {
		t.Fatalf("cancelReplacementIfObsolete() err = %v", err)
	}
	if !cancelled || recorder.states[testColumn1AUUID] != k8s.StateSynced {
		t.Fatalf("cancelReplacementIfObsolete() = (%v, states %v); want the replacement cancelled back to Synced: the candidate is now its column's last copy", cancelled, recorder.states)
	}
}

func TestCancelReplacementIfObsolete_CancelsWhenSiblingLeftTheDeviceScan(t *testing.T) { //nolint:paralleltest // gomonkey patches package-level funcs
	// The sibling is still listed in_sync by the array but its block device is
	// not enumerable this tick: the candidate's column cannot be shown to keep a
	// copy, so fail closed — cancel rather than leave the entry Replacing.
	volumeCR, mdDevice, deviceByName := lastCopyFixture()
	volumeCR.Status.Partitions[0].State = k8s.StateSynced
	volumeCR.Status.Partitions[1].State = k8s.StateReplacing // a2, column 2
	delete(deviceByName, "b2")
	recorder := recordMDOps(t)

	cancelled, err := cancelReplacementIfObsolete(context.Background(), &k8s.Client{}, volumeCR, mdDevice, deviceByName, &volumeCR.Status.Partitions[1])
	if err != nil {
		t.Fatalf("cancelReplacementIfObsolete() err = %v", err)
	}
	if !cancelled || recorder.states[testColumn2AUUID] != k8s.StateSynced {
		t.Fatalf("cancelReplacementIfObsolete() = (%v, states %v); want cancelled to Synced when the only sibling is not in the device scan", cancelled, recorder.states)
	}
}

func TestCancelReplacementIfObsolete_KeepsReplacementWhenColumnKeepsACopy(t *testing.T) { //nolint:paralleltest // gomonkey patches package-level funcs
	// Column 2 has two in_sync copies: a2 stays excess and its replacement
	// stands (the total-excess rule alone would also keep it).
	volumeCR, mdDevice, deviceByName := lastCopyFixture()
	volumeCR.Status.Partitions[0].State = k8s.StateSynced
	volumeCR.Status.Partitions[1].State = k8s.StateReplacing // a2, column 2
	recorder := recordMDOps(t)

	cancelled, err := cancelReplacementIfObsolete(context.Background(), &k8s.Client{}, volumeCR, mdDevice, deviceByName, &volumeCR.Status.Partitions[1])
	if err != nil {
		t.Fatalf("cancelReplacementIfObsolete() err = %v", err)
	}
	if cancelled || len(recorder.states) != 0 {
		t.Fatalf("cancelReplacementIfObsolete() = (%v, states %v); want the replacement kept: column 2 still holds a sibling copy", cancelled, recorder.states)
	}
}

// ProcessPartitionReplacement dispatches cancelReplacementIfObsolete BEFORE
// completeFailRemove on the same snapshot, so a candidate that became its
// column's last copy is released on the Probe that notices — no --fail is ever
// attempted for it, and the phase is not left wedged in Replacing.
func TestProcessPartitionReplacement_CancelsLastCopyBeforeFailing(t *testing.T) { //nolint:paralleltest // gomonkey patches package-level funcs
	volumeCR, mdDevice, deviceByName := lastCopyFixture()
	recorder := recordMDOps(t)
	patches := gomonkey.ApplyFunc(devicecache.GetDevices, func(_ context.Context) ([]blkid.DeviceInfo, error) {
		return []blkid.DeviceInfo{deviceByName["a1"], deviceByName["a2"], deviceByName["b2"]}, nil
	})
	t.Cleanup(patches.Reset)

	err := ProcessPartitionReplacement(context.Background(), &k8s.Client{}, volumeCR, mdDevice, testNodeA, map[string]nodeinfo.NodeInfo{})
	if err != nil {
		t.Fatalf("ProcessPartitionReplacement() err = %v", err)
	}
	if recorder.states[testColumn1AUUID] != k8s.StateSynced {
		t.Fatalf("ProcessPartitionReplacement() states = %v; want a1 cancelled back to Synced", recorder.states)
	}
	if len(recorder.failed) != 0 || len(recorder.removed) != 0 {
		t.Fatalf("ProcessPartitionReplacement() failed=%v removed=%v; want no mdadm member operation on the last in_sync copy of column 1", recorder.failed, recorder.removed)
	}
}

// initiateFailRemove must not mark a candidate whose column would keep no
// in_sync copy besides it: overProvisionedColumns counts every member of the
// column (a rebuilding spare included), so such a candidate looks excess, but
// completion could never --fail it and cancel would release it on the next
// Probe — a mark/cancel ping-pong with one CR write per tick.
func TestInitiateFailRemove_RefusesCandidateWithoutInSyncSibling(t *testing.T) { //nolint:paralleltest // gomonkey patches package-level funcs
	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Spec.ReplicaCount = 1
	volumeCR.Spec.StripeWidth = 1
	volumeCR.Status.Phase = k8s.PhaseSynced
	// Column 1: a1 in_sync (the only complete copy) + b1 a positioned spare
	// still rebuilding, with sync_action momentarily idle.
	mdDevice := blkid.DeviceInfo{
		Name: testMDName, MDState: "active", MDAction: "idle",
		MDMembers:     map[string]string{"a1": mdraid.MemberStateInSync, "b1": mdraid.MemberStateSpare},
		MDMemberSlots: map[string]int{"a1": 0, "b1": 1},
	}
	deviceByName := map[string]blkid.DeviceInfo{
		"a1": {Name: "a1", PartitionUUID: testColumn1AUUID, Holders: []string{testMDName}, Slot: 0, Column: 1, MDState: mdraid.MemberStateInSync},
		"b1": {Name: "b1", PartitionUUID: testColumn1BUUID, Holders: []string{testMDName}, Slot: 1, Column: 1, MDState: mdraid.MemberStateSpare},
	}
	recorder := recordMDOps(t)
	candidate := deviceByName["a1"]
	patches := gomonkey.ApplyFunc(FindFaultyOrSlowestPartition,
		func(_ context.Context, _ string, _ blkid.DeviceInfo, _ map[string]nodeinfo.NodeInfo, _ *meshstorv1.MeshStorVolume, _ string, _ map[int]bool) (*blkid.DeviceInfo, error) {
			return &candidate, nil
		})
	t.Cleanup(patches.Reset)

	err := initiateFailRemove(context.Background(), &k8s.Client{}, volumeCR, mdDevice, deviceByName, testNodeA, nil)
	if err != nil {
		t.Fatalf("initiateFailRemove() err = %v", err)
	}
	if len(recorder.states) != 0 || volumeCR.Status.Phase != k8s.PhaseSynced {
		t.Fatalf("initiateFailRemove() states=%v phase=%q; want nothing marked: the candidate is the only in_sync copy of its column", recorder.states, volumeCR.Status.Phase)
	}
}

func TestInitiateFailRemove_MarksFaultyCandidateWithoutInSyncSibling(t *testing.T) { //nolint:paralleltest // gomonkey patches package-level funcs
	// A candidate the kernel already holds faulty is removed without a --fail,
	// so its column's remaining copies are irrelevant to the guard.
	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Spec.ReplicaCount = 1
	volumeCR.Spec.StripeWidth = 2
	volumeCR.Status.Phase = k8s.PhaseSynced
	mdDevice := blkid.DeviceInfo{
		Name: testMDName, MDState: "active", MDAction: "idle",
		MDMembers: map[string]string{
			"a1": mdraid.MemberStateFaulty, "b1": mdraid.MemberStateSpare,
			"a2": mdraid.MemberStateInSync, "b2": mdraid.MemberStateInSync,
		},
	}
	deviceByName := map[string]blkid.DeviceInfo{
		"a1": {Name: "a1", PartitionUUID: testColumn1AUUID, Holders: []string{testMDName}, Slot: 0, Column: 1, MDState: mdraid.MemberStateFaulty},
		"b1": {Name: "b1", PartitionUUID: testColumn1BUUID, Holders: []string{testMDName}, Slot: 1, Column: 1, MDState: mdraid.MemberStateSpare},
		"a2": {Name: "a2", PartitionUUID: testColumn2AUUID, Holders: []string{testMDName}, Slot: 2, Column: 2, MDState: mdraid.MemberStateInSync},
		"b2": {Name: "b2", PartitionUUID: testColumn2BUUID, Holders: []string{testMDName}, Slot: 3, Column: 2, MDState: mdraid.MemberStateInSync},
	}
	recorder := recordMDOps(t)
	candidate := deviceByName["a1"]
	patches := gomonkey.ApplyFunc(FindFaultyOrSlowestPartition,
		func(_ context.Context, _ string, _ blkid.DeviceInfo, _ map[string]nodeinfo.NodeInfo, _ *meshstorv1.MeshStorVolume, _ string, _ map[int]bool) (*blkid.DeviceInfo, error) {
			return &candidate, nil
		})
	t.Cleanup(patches.Reset)

	err := initiateFailRemove(context.Background(), &k8s.Client{}, volumeCR, mdDevice, deviceByName, testNodeA, nil)
	if err != nil {
		t.Fatalf("initiateFailRemove() err = %v", err)
	}
	if recorder.states[testColumn1AUUID] != k8s.StateReplacing {
		t.Fatalf("initiateFailRemove() states=%v; want the faulty candidate marked Replacing", recorder.states)
	}
}

// The replicaCount=1 expansion mark is the same fail+remove path: the undersized
// member must not be marked while its column holds no other in_sync copy — here
// the expansion member's slot could not be read this scan, so it cannot be
// placed in the old member's column and is not a survivor to lean on.
func TestInitiateExpansionReplacement_RC1HoldsMarkWithoutInSyncSibling(t *testing.T) { //nolint:paralleltest // gomonkey patches package-level funcs
	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Name = "pvc-expand-guard"
	volumeCR.Spec.Capacity = *resource.NewQuantity(2<<30, resource.BinarySI)
	volumeCR.Spec.ReplicaCount = 1
	volumeCR.Spec.StripeWidth = 1
	volumeCR.Status.Phase = k8s.PhaseExpanding
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: testNodeA, PartitionUUID: testColumn1AUUID, State: k8s.StateSynced, Size: *resource.NewQuantity(1<<30, resource.BinarySI)},
		{NodeID: testNodeA, PartitionUUID: testColumn1BUUID, State: k8s.StateCreated, Size: *resource.NewQuantity(2<<30, resource.BinarySI)},
	}
	mdDevice := blkid.DeviceInfo{
		Name: testMDName, MDState: "active", MDAction: "idle",
		MDMembers: map[string]string{"a1": mdraid.MemberStateInSync, "b1": mdraid.MemberStateInSync},
	}
	deviceByName := map[string]blkid.DeviceInfo{
		"a1": {Name: "a1", PartitionUUID: testColumn1AUUID, Slot: 0, Column: 1, MDState: mdraid.MemberStateInSync},
		"b1": {Name: "b1", PartitionUUID: testColumn1BUUID, Slot: -1, Column: -1, MDState: mdraid.MemberStateInSync},
	}
	recorder := recordMDOps(t)

	err := initiateExpansionReplacement(context.Background(), &k8s.Client{}, volumeCR, mdDevice, deviceByName, testNodeA)
	if err != nil {
		t.Fatalf("initiateExpansionReplacement() err = %v", err)
	}
	if len(recorder.states) != 0 {
		t.Fatalf("initiateExpansionReplacement() states=%v; want the undersized member left alone until its column shows another in_sync copy", recorder.states)
	}

	// Control: once the expansion member is seen positioned in the same column
	// the mark proceeds.
	deviceByName["b1"] = blkid.DeviceInfo{Name: "b1", PartitionUUID: testColumn1BUUID, Slot: 1, Column: 1, MDState: mdraid.MemberStateInSync}
	err = initiateExpansionReplacement(context.Background(), &k8s.Client{}, volumeCR, mdDevice, deviceByName, testNodeA)
	if err != nil {
		t.Fatalf("initiateExpansionReplacement() err = %v", err)
	}
	if recorder.states[testColumn1AUUID] != k8s.StateReplacing {
		t.Fatalf("initiateExpansionReplacement() states=%v; want the undersized member marked Replacing once its column keeps a copy", recorder.states)
	}
}
