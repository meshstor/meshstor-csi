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
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

var errLostDeletingWrite = errors.New("apply partition intent: context deadline exceeded")

// A replicaCount=1 relocation on host testNodeB: the old copy a1 on testNodeA
// is Replacing beside the synced local copy b1. The first Deleting write of
// the fail+remove is lost. The entry must still reach Deleting: left Replacing
// it pins ProcessPartitionReplacement to this entry and RequestMissingPartitions
// to "replacement in progress" for good. The patches play the kernel: --fail
// marks a1 faulty, --remove drops it from the array.
func TestProcessPartitionReplacement_FailRemoveRetriesLostDeletingWrite(t *testing.T) { //nolint:funlen,paralleltest // one Probe sequence; gomonkey patches methods
	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Spec.ReplicaCount = 1
	volumeCR.Spec.StripeWidth = 1
	volumeCR.Status.NodeName = testNodeB
	volumeCR.Status.Phase = k8s.PhaseReplacing
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{PartitionUUID: testColumn1AUUID, NodeID: testNodeA, NVMEoFNamespaceID: 1, State: k8s.StateReplacing},
		{PartitionUUID: testColumn1BUUID, NodeID: testNodeB, NVMEoFNamespaceID: 1, State: k8s.StateSynced},
	}
	mdDevice := blkid.DeviceInfo{
		Name: testMDName, MDState: "clean", MDAction: "idle",
		MDRaidDisks: 2, MDCopies: 2,
		MDMembers:     map[string]string{"a1": mdraid.MemberStateInSync, "b1": mdraid.MemberStateInSync},
		MDMemberSlots: map[string]int{"a1": 0, "b1": 1},
	}
	deviceByName := map[string]blkid.DeviceInfo{
		"a1": {Name: "a1", DeviceTransport: blkid.TransportNVMEoF, PartitionUUID: testColumn1AUUID, Holders: []string{testMDName}, Slot: 0, Column: 1, MDState: mdraid.MemberStateInSync},
		"b1": {Name: "b1", DeviceTransport: blkid.TransportNVME, PartitionUUID: testColumn1BUUID, Holders: []string{testMDName}, Slot: 1, Column: 1, MDState: mdraid.MemberStateInSync},
	}

	stateWrites := 0
	transitions := make(map[string]string)
	patches := gomonkey.ApplyFunc(mdraid.FailMember, func(_ context.Context, _ string, memberName string) error {
		mdDevice.MDMembers[memberName] = mdraid.MemberStateFaulty

		return nil
	})
	t.Cleanup(patches.Reset)
	patches.ApplyFunc(mdraid.RemoveMember, func(_ context.Context, _ string, memberName string) error {
		delete(mdDevice.MDMembers, memberName)
		delete(mdDevice.MDMemberSlots, memberName)
		deviceByName[memberName] = blkid.DeviceInfo{Name: memberName, DeviceTransport: blkid.TransportNVMEoF, PartitionUUID: testColumn1AUUID, Slot: -1, Column: blkid.ColumnNone}

		return nil
	})
	patches.ApplyMethodFunc(&k8s.Client{}, "BumpObservedGenerations",
		func(_ context.Context, _ string, _ string, _ string, _ bool) error { return nil })
	patches.ApplyMethodFunc(&k8s.Client{}, "RequestVolumePartitionStateUpdate",
		func(_ context.Context, _ *meshstorv1.MeshStorVolume, partitionUUID string, state string) error {
			stateWrites++
			if stateWrites == 1 {
				return errLostDeletingWrite
			}
			transitions[partitionUUID] = state

			return nil
		})
	patches.ApplyFunc(devicecache.GetDevices, func(_ context.Context) ([]blkid.DeviceInfo, error) {
		return []blkid.DeviceInfo{deviceByName["a1"], deviceByName["b1"]}, nil
	})

	err := ProcessPartitionReplacement(context.Background(), &k8s.Client{}, volumeCR, mdDevice, testNodeB, map[string]nodeinfo.NodeInfo{})
	if !errors.Is(err, errLostDeletingWrite) {
		t.Fatalf("tick 1: ProcessPartitionReplacement() err = %v; want the lost Deleting write surfaced", err)
	}
	for tick := 2; tick <= 10 && transitions[testColumn1AUUID] != k8s.StateDeleting; tick++ {
		err = ProcessPartitionReplacement(context.Background(), &k8s.Client{}, volumeCR, mdDevice, testNodeB, map[string]nodeinfo.NodeInfo{})
		if err != nil {
			t.Fatalf("tick %d: ProcessPartitionReplacement() err = %v", tick, err)
		}
	}
	if transitions[testColumn1AUUID] != k8s.StateDeleting {
		t.Fatalf("after 9 more Probes the Replacing entry was never completed: transitions=%v members=%v; want a1's entry moved to Deleting",
			transitions, mdDevice.MDMembers)
	}
	if _, inArray := mdDevice.MDMembers["a1"]; inArray {
		t.Fatalf("a1 is still in the array (%v); want it removed once its entry is Deleting", mdDevice.MDMembers)
	}
}
