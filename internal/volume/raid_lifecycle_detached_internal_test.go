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

// errRemoveRefused is md's answer to the removal of a member it holds in_sync.
var errRemoveRefused = errors.New("mdadm remove failed: mdadm: hot remove failed for a1: Device or resource busy")

// A single-copy volume is moving from node-a to this node, node-b: the old
// remote member a1 was just marked Replacing and its block device vanished.
// The completion retires a Replacing entry only while md still lists its
// member, so the first pass must leave md untold: the removal is refused and
// the entry becomes Deleting. The second pass tells md and removes the member.
//
//nolint:paralleltest,funlen // gomonkey patches process-global symbols; three passes over one md array
func TestProcessMDDevice_LeavesAReplacingSingleCopyEntryToItsCompletion(t *testing.T) {
	const volumeID = "pvc-62626262-6262-4262-8262-626262626263"
	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Name = volumeID
	volumeCR.Spec.ReplicaCount = 1
	volumeCR.Spec.StripeWidth = 1
	volumeCR.Status.NodeName = testNodeB
	volumeCR.Status.Phase = k8s.PhaseReplacing
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{PartitionUUID: testColumn1AUUID, NodeID: testNodeA, NVMEoFNamespaceID: 1, State: k8s.StateReplacing},
		{PartitionUUID: testColumn1BUUID, NodeID: testNodeB, NVMEoFNamespaceID: 1, State: k8s.StateSynced},
	}
	mdDevice := blkid.DeviceInfo{
		Name: testMDName, DeviceType: blkid.TypeMD, MDUUID: volumeid.GetMDDeviceUUID(volumeID),
		MDState: mdraid.MDArrayStateClean, MDAction: mdraid.MDActionIdle, MDRaidDisks: 2, MDCopies: 2,
		MDMembers:     map[string]string{"a1": mdraid.MemberStateMissing, "b1": mdraid.MemberStateInSync},
		MDMemberSlots: map[string]int{"a1": 0, "b1": 1},
	}
	partitionB1 := blkid.DeviceInfo{
		Name: "b1", DeviceType: blkid.TypePartition, DeviceTransport: blkid.TransportNVME, PartitionUUID: testColumn1BUUID,
		Holders: []string{testMDName}, Slot: 1, Column: 1, MDState: mdraid.MemberStateInSync,
	}

	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	patches.ApplyFunc(devicecache.GetDevices, func(_ context.Context) ([]blkid.DeviceInfo, error) {
		return []blkid.DeviceInfo{mdDevice, partitionB1}, nil
	})
	patches.ApplyFunc(IsMountedDevice, func(_ string) (string, error) { return "", nil })
	patches.ApplyFunc(PodMountPaths, func(_ string) ([]string, error) { return nil, nil })
	failCalls := 0
	patches.ApplyFunc(mdraid.FailDetachedMembers, func(_ context.Context, _ string) error {
		failCalls++

		return nil
	})
	// md refuses to remove a member it still holds in_sync, as it does until it is told.
	patches.ApplyFunc(mdraid.RemoveMember, func(_ context.Context, _ string, memberName string) error {
		if failCalls == 0 {
			return errRemoveRefused
		}
		delete(mdDevice.MDMembers, memberName)
		delete(mdDevice.MDMemberSlots, memberName)

		return nil
	})
	patches.ApplyMethodFunc(&k8s.Client{}, "BumpObservedGenerations",
		func(_ context.Context, _ string, _ string, _ string, _ bool) error { return nil })
	patches.ApplyMethodFunc(&k8s.Client{}, "RequestVolumePartitionStateUpdate",
		func(_ context.Context, volumeCR *meshstorv1.MeshStorVolume, partitionUUID string, state string) error {
			for i := range volumeCR.Status.Partitions {
				if volumeCR.Status.Partitions[i].PartitionUUID == partitionUUID {
					volumeCR.Status.Partitions[i].State = state
				}
			}

			return nil
		})

	ctx := context.Background()
	for pass := 1; pass <= 3; pass++ {
		ProcessMDDevice(ctx, &k8s.Client{}, &volumelock.Map{}, testNodeB, mdDevice,
			map[string]meshstorv1.MeshStorVolume{mdDevice.MDUUID: *volumeCR}, map[string]blkid.DeviceInfo{"b1": partitionB1})
		err := ProcessPartitionReplacement(ctx, &k8s.Client{}, volumeCR, mdDevice, testNodeB, map[string]nodeinfo.NodeInfo{})
		if err != nil {
			t.Fatalf("pass %d: ProcessPartitionReplacement() err = %v", pass, err)
		}
		_, listed := mdDevice.MDMembers["a1"]
		entryState := volumeCR.Status.Partitions[0].State
		switch pass {
		case 1:
			if failCalls != 0 || !listed || entryState != k8s.StateDeleting {
				t.Fatalf("after pass 1: fail calls %d, a1 listed %v, entry %s; want 0, true, %s", failCalls, listed, entryState, k8s.StateDeleting)
			}
		default:
			if failCalls != 1 || listed || entryState != k8s.StateDeleting {
				t.Fatalf("after pass %d: fail calls %d, a1 listed %v, entry %s; want 1, false, %s", pass, failCalls, listed, entryState, k8s.StateDeleting)
			}
		}
	}
}
