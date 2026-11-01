// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume //nolint:testpackage // tests unexported functions

import (
	"context"
	"testing"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

const (
	testNodeD         = "node-d"
	testColumn1DUUID  = "77777701-d1d1-44a4-9b2a-07d927c803a7"
	testWantReplacing = "in_sync,want_replacement"
)

func columnEntry(nodeID string, namespaceID uint32, partitionUUID, state string, slot int) meshstorv1.MeshStorVolumePartition {
	return meshstorv1.MeshStorVolumePartition{
		NodeID: nodeID, NVMEoFNamespaceID: namespaceID, PartitionUUID: partitionUUID, State: state, Slot: intPtr(slot), Column: intPtr(1),
	}
}

// stalledReplacementArray is b1 carrying want_replacement with no replacement
// member in the array: the NEW member dropped and left want_replacement set.
func stalledReplacementArray() ([]blkid.DeviceInfo, blkid.DeviceInfo) {
	devices := []blkid.DeviceInfo{
		remoteMember("b1", testNodeB, testColumn1BUUID, 0, 1, testWantReplacing),
		remoteMember("c1", testNodeC, testColumn1CUUID, 1, 1, "in_sync"),
	}
	mdDevice := blkid.DeviceInfo{
		Name:          testMDName,
		MDMembers:     map[string]string{"b1": testWantReplacing, "c1": "in_sync"},
		MDMemberSlots: map[string]int{"b1": 0, "c1": 1},
	}

	return devices, mdDevice
}

// liveReplacementArray is the stalled array plus d1, a spare,replacement member
// positioned at b1's slot.
func liveReplacementArray() ([]blkid.DeviceInfo, blkid.DeviceInfo) {
	devices, mdDevice := stalledReplacementArray()
	devices = append(devices, remoteMember("d1", testNodeD, testColumn1DUUID, 0, 1, "spare,replacement"))
	mdDevice.MDMembers["d1"] = "spare,replacement"
	mdDevice.MDMemberSlots["d1"] = 0

	return devices, mdDevice
}

// A replacement whose NEW member dropped leaves want_replacement set forever;
// the entry must be released rather than held as a kernel operation in progress.
//
//nolint:paralleltest // gomonkey patches global functions
func TestCancelReplacementIfObsolete_ReleasesAStalledReplacement(t *testing.T) {
	devices, mdDevice := stalledReplacementArray()
	volumeCR := replaceVolumeCR()
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		columnEntry(testNodeB, 1, testColumn1BUUID, k8s.StateReplacing, 0),
		columnEntry(testNodeC, 2, testColumn1CUUID, k8s.StateSynced, 1),
	}
	transitions := stubReplacementCalls(t, devices)
	replacing := &volumeCR.Status.Partitions[0]

	cancelled, err := cancelReplacementIfObsolete(context.Background(), &k8s.Client{}, volumeCR, mdDevice, deviceMap(devices...), replacing)
	if err != nil {
		t.Fatalf("cancelReplacementIfObsolete() err = %v", err)
	}
	if !cancelled || transitions[testColumn1BUUID] != k8s.StateSynced {
		t.Fatalf("cancelled=%v transitions=%v; want the stalled Replacing entry released to Synced", cancelled, transitions)
	}
}

// With three members and replicaCount=3 there is no excess, so only the
// in-progress predicate keeps the entry.
//
//nolint:paralleltest // gomonkey patches global functions
func TestCancelReplacementIfObsolete_KeepsALiveReplacement(t *testing.T) {
	devices, mdDevice := liveReplacementArray()
	volumeCR := replaceVolumeCR()
	volumeCR.Spec.ReplicaCount = 3
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		columnEntry(testNodeB, 1, testColumn1BUUID, k8s.StateReplacing, 0),
		columnEntry(testNodeC, 2, testColumn1CUUID, k8s.StateSynced, 1),
	}
	transitions := stubReplacementCalls(t, devices)
	replacing := &volumeCR.Status.Partitions[0]

	cancelled, err := cancelReplacementIfObsolete(context.Background(), &k8s.Client{}, volumeCR, mdDevice, deviceMap(devices...), replacing)
	if err != nil {
		t.Fatalf("cancelReplacementIfObsolete() err = %v", err)
	}
	if cancelled || len(transitions) != 0 {
		t.Fatalf("cancelled=%v transitions=%v; want a live replacement kept", cancelled, transitions)
	}
}

// A stalled want_replacement is not a replacement to mark: re-marking it
// Replacing would be undone by the cancel on the next tick, forever.
//
//nolint:paralleltest // gomonkey patches global functions
func TestRecoverMissedCRUpdate_DoesNotReMarkAStalledReplacement(t *testing.T) {
	devices, mdDevice := stalledReplacementArray()
	volumeCR := replaceVolumeCR()
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		columnEntry(testNodeB, 1, testColumn1BUUID, k8s.StateSynced, 0),
		columnEntry(testNodeC, 2, testColumn1CUUID, k8s.StateSynced, 1),
	}
	transitions := stubReplacementCalls(t, devices)

	recovered, err := recoverMissedCRUpdate(context.Background(), nil, volumeCR, mdDevice, deviceMap(devices...), testNodeA)
	if err != nil {
		t.Fatalf("recoverMissedCRUpdate() err = %v", err)
	}
	if recovered || len(transitions) != 0 {
		t.Fatalf("recovered=%v transitions=%v; want a stalled replacement left alone", recovered, transitions)
	}
}

//nolint:paralleltest // gomonkey patches global functions
func TestRecoverMissedCRUpdate_RecoversALiveReplacementMark(t *testing.T) {
	devices, mdDevice := liveReplacementArray()
	volumeCR := replaceVolumeCR()
	volumeCR.Spec.ReplicaCount = 3
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		columnEntry(testNodeB, 1, testColumn1BUUID, k8s.StateSynced, 0),
		columnEntry(testNodeC, 2, testColumn1CUUID, k8s.StateSynced, 1),
		columnEntry(testNodeD, 3, testColumn1DUUID, k8s.StateCreated, 0),
	}
	transitions := stubReplacementCalls(t, devices)

	recovered, err := recoverMissedCRUpdate(context.Background(), nil, volumeCR, mdDevice, deviceMap(devices...), testNodeA)
	if err != nil {
		t.Fatalf("recoverMissedCRUpdate() err = %v", err)
	}
	if !recovered || transitions[testColumn1BUUID] != k8s.StateReplacing {
		t.Fatalf("recovered=%v transitions=%v; want the live replacement's old member marked Replacing", recovered, transitions)
	}
}

// p1 and p2 both carry want_replacement; only p2 has a live replacement (r2),
// so p1 is an ordinary undersized member that still needs replacing.
func TestFilterUndersizedNotReplacing_IncludesAMemberWhoseReplacementDied(t *testing.T) {
	t.Parallel()

	members := []blkid.DeviceInfo{
		{Name: "p1", Size: 1 << 30, MDState: testWantReplacing},
		{Name: "p2", Size: 1 << 30, MDState: testWantReplacing},
	}
	mdDevice := blkid.DeviceInfo{
		MDMembers:     map[string]string{"p1": testWantReplacing, "p2": testWantReplacing, "r2": "spare,replacement"},
		MDMemberSlots: map[string]int{"p1": 0, "p2": 1, "r2": 1},
	}

	got := filterUndersizedNotReplacing(mdDevice, members, 2<<30)
	if len(got) != 1 || got[0].Name != "p1" {
		t.Fatalf("filterUndersizedNotReplacing() = %v, want exactly [p1]", got)
	}
}
