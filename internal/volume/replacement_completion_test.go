// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume //nolint:testpackage // tests unexported functions

import (
	"context"
	"slices"
	"testing"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

// testJoinColumn1DUUID is the NEW member that joined column 1 in place of a
// replaced one.
const testJoinColumn1DUUID = "77777701-d1d1-44a4-9b2a-07d927c803a7"

// OLD died mid-copy and NEW was promoted to a rebuilding spare. With the
// sibling dead too, the column has no in_sync copy: OLD is its last remnant
// and completion must neither rank, remove nor retire it.
//
//nolint:paralleltest // gomonkey patches global functions
func TestCompleteReplaceMember_HoldsTheLastRemnantOfALostColumn(t *testing.T) {
	devices := []blkid.DeviceInfo{
		remoteMember("b1", testNodeB, testColumn1BUUID, -1, blkid.ColumnNone, "faulty"), // OLD, unpositioned
		remoteMember("c1", testNodeC, testColumn1CUUID, 1, 1, "faulty"),                 // sibling, died too
		remoteMember("d1", "node-d", testJoinColumn1DUUID, 0, 1, "spare"),               // NEW, rebuilding at OLD's slot
	}
	mdDevice := blkid.DeviceInfo{
		Name: testMDName, MDAction: "recover", MDState: "active",
		MDMembers: map[string]string{"b1": "faulty", "c1": "faulty", "d1": "spare"}, MDMemberSlots: map[string]int{"c1": 1, "d1": 0},
	}
	volumeCR := replaceVolumeCR()
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: testNodeB, NVMEoFNamespaceID: 1, PartitionUUID: testColumn1BUUID, State: k8s.StateReplacing, Column: intPtr(1)},
	}
	transitions := stubReplacementCalls(t, devices)
	calls := recordRankAndRemove(t)

	err := completeReplaceMember(context.Background(), nil, volumeCR, mdDevice, deviceMap(devices...), testNodeA, &volumeCR.Status.Partitions[0])
	if err != nil || len(*calls) != 0 || len(transitions) != 0 {
		t.Fatalf("err=%v calls=%v transitions=%v; the column has no in_sync copy, OLD is its last remnant and must stay bound and Replacing", err, *calls, transitions)
	}
}

// Same fixture with the sibling in_sync: NEW rebuilds from it, so OLD is
// redundant and completion removes it.
//
//nolint:paralleltest // gomonkey patches global functions
func TestCompleteReplaceMember_RemovesOldWhileNewRebuildsFromAnInSyncSibling(t *testing.T) {
	devices := []blkid.DeviceInfo{
		remoteMember("b1", testNodeB, testColumn1BUUID, -1, blkid.ColumnNone, "faulty"),
		remoteMember("c1", testNodeC, testColumn1CUUID, 1, 1, "in_sync"),
		remoteMember("d1", "node-d", testJoinColumn1DUUID, 0, 1, "spare"),
	}
	mdDevice := blkid.DeviceInfo{
		Name: testMDName, MDAction: "recover", MDState: "active",
		MDMembers: map[string]string{"b1": "faulty", "c1": "in_sync", "d1": "spare"}, MDMemberSlots: map[string]int{"c1": 1, "d1": 0},
	}
	volumeCR := replaceVolumeCR()
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: testNodeB, NVMEoFNamespaceID: 1, PartitionUUID: testColumn1BUUID, State: k8s.StateReplacing, Column: intPtr(1)},
	}
	transitions := stubReplacementCalls(t, devices)
	calls := recordRankAndRemove(t)

	err := completeReplaceMember(context.Background(), nil, volumeCR, mdDevice, deviceMap(devices...), testNodeA, &volumeCR.Status.Partitions[0])
	if err != nil {
		t.Fatalf("completeReplaceMember() err = %v", err)
	}
	if !slices.Equal(*calls, []string{"bump", "remove b1"}) || transitions[testColumn1BUUID] != k8s.StateDeleting {
		t.Fatalf("calls=%v transitions=%v; want the survivors ranked, b1 removed and its entry Deleting", *calls, transitions)
	}
}

// md prints faulty for a positioned member with unacknowledged bad blocks
// while it is still in_sync. Such an OLD is not a sibling of itself: with its
// only real sibling dead, OLD is the column's last remnant and completion
// must hold it.
//
//nolint:paralleltest // gomonkey patches global functions
func TestCompleteReplaceMember_NeverCountsOldAsItsOwnSibling(t *testing.T) {
	devices := []blkid.DeviceInfo{
		remoteMember("b1", testNodeB, testColumn1BUUID, 0, 1, "faulty,in_sync"), // OLD, still positioned
		remoteMember("c1", testNodeC, testColumn1CUUID, 1, 1, "faulty"),         // the only sibling, dead
		remoteMember("d1", "node-d", testJoinColumn1DUUID, 0, 1, "spare"),       // NEW, sharing OLD's slot
	}
	mdDevice := blkid.DeviceInfo{
		Name: testMDName, MDAction: "recover", MDState: "active",
		MDMembers:     map[string]string{"b1": "faulty,in_sync", "c1": "faulty", "d1": "spare"},
		MDMemberSlots: map[string]int{"b1": 0, "c1": 1, "d1": 0},
	}
	volumeCR := replaceVolumeCR()
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: testNodeB, NVMEoFNamespaceID: 1, PartitionUUID: testColumn1BUUID, State: k8s.StateReplacing, Column: intPtr(1)},
	}
	transitions := stubReplacementCalls(t, devices)
	calls := recordRankAndRemove(t)

	err := completeReplaceMember(context.Background(), nil, volumeCR, mdDevice, deviceMap(devices...), testNodeA, &volumeCR.Status.Partitions[0])
	if err != nil || len(*calls) != 0 || len(transitions) != 0 {
		t.Fatalf("err=%v calls=%v transitions=%v; OLD's own in_sync flag is no sibling, the column has no other in_sync copy and OLD must stay bound and Replacing", err, *calls, transitions)
	}
}
