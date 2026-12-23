// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume //nolint:testpackage // tests unexported functions

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	"k8s.io/apimachinery/pkg/api/resource"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/mdraid"
	"github.com/meshstor/meshstor-csi/internal/nodeinfo"
	"github.com/meshstor/meshstor-csi/internal/nvmeof"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

// A stripeWidth=1 volume grown from 1 GiB to 2 GiB while a heal is set up.
const (
	healOwnerUUID = "77777701-1111-44a4-9b2a-07d927c803a7" // the owner's member
	healMovedUUID = "77777701-2222-44a4-9b2a-07d927c803a7" // a remote member marked to move off its node
	healCopyUUID  = "77777701-4444-44a4-9b2a-07d927c803a7" // the heal's new copy on another node
	healOldXUUID  = "77777701-6666-44a4-9b2a-07d927c803a7" // a member waiting for its expansion swap
	healNewXUUID  = "77777701-7777-44a4-9b2a-07d927c803a7" // that member's at-target expansion partition
	expandGiB     = uint64(1 << 30)
)

func expandQuantity(size uint64) resource.Quantity {
	return *resource.NewQuantity(int64(size), resource.BinarySI) //nolint:gosec // test sizes are small
}

// expandingVolume returns a volume in phase whose Spec.Capacity is 2 GiB.
func expandingVolume(phase string, replicaCount int, partitions ...meshstorv1.MeshStorVolumePartition) *meshstorv1.MeshStorVolume {
	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Name = "pvc-expansion-heal"
	volumeCR.Spec.ReplicaCount = replicaCount
	volumeCR.Spec.StripeWidth = 1
	volumeCR.Spec.Capacity = expandQuantity(2 * expandGiB)
	volumeCR.Status.NodeName = testNodeA
	volumeCR.Status.Phase = phase
	volumeCR.Status.Partitions = partitions

	return volumeCR
}

// healRecorder holds what a Probe asked of mdadm and of the CR.
type healRecorder struct {
	replacedOld  string
	replacedWith string
	marked       string // the last entry marked StateReplacing
}

// patchHealProbe stubs the device scan, the latency probe (silentMember does
// not answer) and every write ProcessPartitionReplacement can reach.
func patchHealProbe(t *testing.T, devices []blkid.DeviceInfo, silentMember string) *healRecorder {
	t.Helper()
	recorder := &healRecorder{}
	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	patches.ApplyFunc(devicecache.GetDevices, func(_ context.Context) ([]blkid.DeviceInfo, error) { return devices, nil })
	patches.ApplyFunc(nvmeof.MeasureControllerLatency, func(_ context.Context, deviceName string) (time.Duration, error) {
		if deviceName == silentMember {
			return 0, errors.New("nvme timeout") //nolint:err113
		}

		return time.Millisecond, nil
	})
	patches.ApplyFunc(mdraid.ReplaceMember, func(_ context.Context, _ string, oldMember string, newMember string) error {
		recorder.replacedOld, recorder.replacedWith = oldMember, newMember

		return nil
	})
	patches.ApplyMethodFunc(&k8s.Client{}, "RequestVolumePartitionStateUpdate",
		func(_ context.Context, _ *meshstorv1.MeshStorVolume, partitionUUID string, state string) error {
			if state == k8s.StateReplacing {
				recorder.marked = partitionUUID
			}

			return nil
		})
	patches.ApplyMethodFunc(&k8s.Client{}, "UpdateVolumePhase", func(_ context.Context, _ string, _ string) error { return nil })

	return recorder
}

// A heal set up before the resize — the new copy on node-c waits as a fresh
// non-member (Created, no holder, blank superblock) to --replace node-b's
// WantReplacement member — starts in PhaseExpanding as it does in
// PhaseSynced. Expansion pairs are same-node only and the provider pass stages
// nothing for a node whose entry is on its way out, so node-b's member can
// leave only through this heal: holding the heal until the expansion ends
// never ends.
func TestProcessPartitionReplacement_HealStartsWhileExpanding(t *testing.T) { //nolint:paralleltest // gomonkey patches package-level funcs
	mdDevice := blkid.DeviceInfo{
		Name: testMDName, MDAction: "idle", MDState: "active", MDRaidDisks: 2, MDCopies: 2,
		MDMembers:     map[string]string{testPartition0n1: "in_sync", testPartition1n1: "in_sync"},
		MDMemberSlots: map[string]int{testPartition0n1: 0, testPartition1n1: 1},
	}
	devices := []blkid.DeviceInfo{
		{Name: testPartition0n1, Holders: []string{testMDName}, MDState: "in_sync", Slot: 0, Column: 1, PartitionUUID: healOwnerUUID, Size: expandGiB},
		{
			Name: testPartition1n1, Holders: []string{testMDName}, MDState: "in_sync", Slot: 1, Column: 1,
			PartitionUUID: healMovedUUID, Size: expandGiB, NVMEoFQualifiedName: remoteNQNFrom(testNodeB),
		},
		{
			Name: testPartition3n1, Slot: -1, Column: -1,
			PartitionUUID: healCopyUUID, Size: 2 * expandGiB, NVMEoFQualifiedName: remoteNQNFrom(testNodeC),
		},
	}
	nodes := map[string]nodeinfo.NodeInfo{testNodeB: {Ready: true}, testNodeC: {Ready: true}}
	// The heal names PhaseReplacing in memory, except over PhaseExpanding.
	phaseAfter := map[string]string{k8s.PhaseSynced: k8s.PhaseReplacing, k8s.PhaseExpanding: k8s.PhaseExpanding}

	for _, phase := range []string{k8s.PhaseSynced, k8s.PhaseExpanding} { //nolint:paralleltest // gomonkey patches package-level funcs
		t.Run(phase, func(t *testing.T) {
			volumeCR := expandingVolume(phase, 2,
				meshstorv1.MeshStorVolumePartition{NodeID: testNodeA, PartitionUUID: healOwnerUUID, State: k8s.StateSynced, Size: expandQuantity(expandGiB)},
				meshstorv1.MeshStorVolumePartition{NodeID: testNodeB, PartitionUUID: healMovedUUID, State: k8s.StateWantReplacement, Size: expandQuantity(expandGiB)},
				meshstorv1.MeshStorVolumePartition{NodeID: testNodeC, PartitionUUID: healCopyUUID, State: k8s.StateCreated, Size: expandQuantity(2 * expandGiB)},
			)
			recorder := patchHealProbe(t, devices, "")
			patchJoinMedia(t, nil)

			err := ProcessPartitionReplacement(context.Background(), &k8s.Client{}, volumeCR, mdDevice, testNodeA, nodes)
			if err != nil {
				t.Fatalf("ProcessPartitionReplacement() err = %v", err)
			}
			if recorder.replacedOld != testPartition1n1 || recorder.replacedWith != testPartition3n1 {
				t.Fatalf("phase %s: --replace %q --with %q, want the heal --replace %s --with %s",
					phase, recorder.replacedOld, recorder.replacedWith, testPartition1n1, testPartition3n1)
			}
			if volumeCR.Status.Phase != phaseAfter[phase] {
				t.Fatalf("phase %s: in-memory phase after the heal = %q, want %q", phase, volumeCR.Status.Phase, phaseAfter[phase])
			}
		})
	}
}

// The replicaCount=1 twin: the column is over-provisioned (the new copy is
// in_sync, the WantReplacement copy not yet failed out), and the fail+remove
// mark lands in PhaseExpanding as it does in PhaseSynced.
func TestProcessPartitionReplacement_FailRemoveStartsWhileExpanding(t *testing.T) { //nolint:paralleltest // gomonkey patches package-level funcs
	mdDevice := blkid.DeviceInfo{
		Name: testMDName, MDAction: "idle", MDState: "active",
		MDMembers: map[string]string{testPartition1n1: "in_sync", testPartition2n1: "in_sync"},
	}
	devices := []blkid.DeviceInfo{
		{
			Name: testPartition1n1, Holders: []string{testMDName}, MDState: "in_sync", Slot: 0, Column: 1,
			PartitionUUID: healMovedUUID, Size: expandGiB, NVMEoFQualifiedName: remoteNQNFrom(testNodeB),
		},
		{
			Name: testPartition2n1, Holders: []string{testMDName}, MDState: "in_sync", Slot: 1, Column: 1,
			PartitionUUID: healCopyUUID, Size: expandGiB, NVMEoFQualifiedName: remoteNQNFrom(testNodeC),
		},
	}
	nodes := map[string]nodeinfo.NodeInfo{testNodeB: {Ready: true}, testNodeC: {Ready: true}}

	for _, phase := range []string{k8s.PhaseSynced, k8s.PhaseExpanding} { //nolint:paralleltest // gomonkey patches package-level funcs
		t.Run(phase, func(t *testing.T) {
			volumeCR := expandingVolume(phase, 1,
				meshstorv1.MeshStorVolumePartition{NodeID: testNodeB, PartitionUUID: healMovedUUID, State: k8s.StateWantReplacement, Size: expandQuantity(expandGiB)},
				meshstorv1.MeshStorVolumePartition{NodeID: testNodeC, PartitionUUID: healCopyUUID, State: k8s.StateSynced, Size: expandQuantity(expandGiB)},
			)
			recorder := patchHealProbe(t, devices, "")

			err := ProcessPartitionReplacement(context.Background(), &k8s.Client{}, volumeCR, mdDevice, testNodeA, nodes)
			if err != nil {
				t.Fatalf("ProcessPartitionReplacement() err = %v", err)
			}
			if recorder.marked != healMovedUUID {
				t.Fatalf("phase %s: marked %q Replacing, want the WantReplacement copy %s", phase, recorder.marked, healMovedUUID)
			}
		})
	}
}

// replicaCount=1: an expansion pair exists but waits — node-b's at-target
// partition is in_sync yet not seen positioned in the column, so
// initiateExpansionReplacement holds. The heal starters must not run then:
// fail+remove would see an over-provisioned column and could pick the new
// at-target partition (here the one that does not answer) as the excess copy.
func TestProcessPartitionReplacement_WaitingExpansionPairHoldsHeals(t *testing.T) { //nolint:paralleltest // gomonkey patches package-level funcs
	mdDevice := blkid.DeviceInfo{
		Name: testMDName, MDAction: "idle", MDState: "active",
		MDMembers: map[string]string{testPartition1n1: "in_sync", testPartition2n1: "in_sync"},
	}
	devices := []blkid.DeviceInfo{
		{
			Name: testPartition1n1, Holders: []string{testMDName}, MDState: "in_sync", Slot: 0, Column: 1,
			PartitionUUID: healOldXUUID, Size: expandGiB, NVMEoFQualifiedName: remoteNQNFrom(testNodeB),
		},
		{
			Name: testPartition2n1, Holders: []string{testMDName}, MDState: "in_sync", Slot: 1, Column: -1,
			PartitionUUID: healNewXUUID, Size: 2 * expandGiB, NVMEoFQualifiedName: remoteNQNFrom(testNodeB),
		},
	}
	volumeCR := expandingVolume(k8s.PhaseExpanding, 1,
		meshstorv1.MeshStorVolumePartition{NodeID: testNodeB, PartitionUUID: healOldXUUID, State: k8s.StateSynced, Size: expandQuantity(expandGiB)},
		meshstorv1.MeshStorVolumePartition{NodeID: testNodeB, PartitionUUID: healNewXUUID, State: k8s.StateCreated, Size: expandQuantity(2 * expandGiB)},
	)
	recorder := patchHealProbe(t, devices, testPartition2n1)

	nodes := map[string]nodeinfo.NodeInfo{testNodeB: {Ready: true}}
	err := ProcessPartitionReplacement(context.Background(), &k8s.Client{}, volumeCR, mdDevice, testNodeA, nodes)
	if err != nil {
		t.Fatalf("ProcessPartitionReplacement() err = %v", err)
	}
	if recorder.marked != "" {
		t.Fatalf("marked %q Replacing; a waiting expansion pair must hold the heal starters", recorder.marked)
	}
}
