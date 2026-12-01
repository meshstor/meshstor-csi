// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package csidriver //nolint:testpackage // it tests internal functions

import (
	"context"
	"math/rand/v2"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/nodeinfo"
	"github.com/meshstor/meshstor-csi/internal/volume"
	"github.com/meshstor/meshstor-csi/internal/volumeid"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/pkg/goparted"
)

const stageNewLocalUUID = "77777701-cccc-44a4-9b2a-07d927c803a7"

// stageSplitBrainCR is a formatted rc=2 sw=1 volume this node owns: its local
// copy u1 beside the remote copy the md array is assembled from.
func stageSplitBrainCR() *meshstorv1.MeshStorVolume {
	volumeCR := stageZeroingCR(stageLocalSlot(stagePartUUID, 1, k8s.StateSynced), stageRemoteSlot(2, k8s.StateSynced, time.Hour))
	volumeCR.Spec.FormattedAt = &metav1.Time{Time: time.Now().Add(-time.Hour)}

	return volumeCR
}

// stageCarve is one CreateLocalPartitions call: the local partitions it was
// handed and the msvol its avoid set is drawn from.
type stageCarve struct {
	partitions []blkid.DeviceInfo
	volumeCR   *meshstorv1.MeshStorVolume
}

// stageSplitBrainCalls is what the Stages handed the split-brain check (the
// partition per call), the carve, RequestVolumePartitions and AddPartitionsToMDDevice.
type stageSplitBrainCalls struct {
	judged      []string
	carves      []stageCarve
	requestedCR *meshstorv1.MeshStorVolume
	added       *[][]blkid.DeviceInfo
}

// patchStageSplitBrain stages stageSplitBrainCR with local u1 outside the md
// array the remote copy assembles into. The first split-brain check holds u1,
// and every msvol read after it returns afterHold; a later check lets u1 through.
//
//nolint:funlen // one linear fixture: the hold, the reads and the carve, in call order
func patchStageSplitBrain(t *testing.T, afterHold *meshstorv1.MeshStorVolume) *stageSplitBrainCalls {
	t.Helper()
	volumeCR := stageSplitBrainCR()
	local := stageLocalPartition("nvme0n1p1", stagePartUUID, stageLinuxRAIDType)
	carved := stageLocalPartition("nvme1n1p1", stageNewLocalUUID, blkid.CreatingPartitionType)
	_, zeroingCalls := patchStageZeroing(t, []*meshstorv1.MeshStorVolume{volumeCR}, []blkid.DeviceInfo{local})
	_, added := patchStageRemoteCopies(t, zeroingCalls, volumeCR)
	calls := &stageSplitBrainCalls{added: added}

	patches := gomonkey.ApplyFunc(volume.HoldSplitBrainCopy,
		func(_ context.Context, _ volume.SplitBrainClient, _ string, _ string, partition *blkid.DeviceInfo) bool {
			calls.judged = append(calls.judged, partition.PartitionUUID)
			if len(calls.judged) > 1 {
				return false
			}
			*volumeCR = *afterHold.DeepCopy()

			return true
		})
	patches.ApplyFunc(volume.CreateLocalPartitions,
		func(_ context.Context, carveCR *meshstorv1.MeshStorVolume, _ nodeinfo.NodeInfo, partitions []blkid.DeviceInfo) ([]blkid.DeviceInfo, error) {
			calls.carves = append(calls.carves, stageCarve{partitions: slices.Clone(partitions), volumeCR: carveCR})

			return append(slices.Clone(partitions), carved), nil
		})
	patches.ApplyMethodFunc(&k8s.Client{}, "RequestVolumePartitions",
		func(_ context.Context, requestCR *meshstorv1.MeshStorVolume, _ string, _ []string, _ []blkid.DeviceInfo, _ int, _ int) (int, error) {
			calls.requestedCR = requestCR

			return 0, nil
		})
	t.Cleanup(patches.Reset)

	return calls
}

// assertDeferred checks that a Stage the split-brain check held answered
// Unavailable before anything was carved, requested or added.
func assertDeferred(t *testing.T, calls *stageSplitBrainCalls, err error) {
	t.Helper()
	if status.Code(err) != codes.Unavailable {
		t.Fatalf("stage err = %v, want Unavailable while the check holds u1", err)
	}
	if len(calls.carves) != 0 || calls.requestedCR != nil || len(*calls.added) != 0 {
		t.Fatalf("carves = %+v, requested = %t, adds = %v, want none from the held Stage", calls.carves, calls.requestedCR != nil, *calls.added)
	}
}

// A local partition the split-brain check holds without a record (unreadable,
// undecidable, a refused move) defers the Stage, so it is never added to the md
// array while held. The retry judges it again and adds it once it is let through.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestNodeStage_HeldLocalPartitionDefersTheStage(t *testing.T) {
	pinStageUUIDPrefixes(t)
	calls := patchStageSplitBrain(t, stageSplitBrainCR())
	server := &nodeServer{k8sClient: &k8s.Client{}, nodeID: stageNodeID}

	_, err := server.NodeStageVolume(context.Background(), stageZeroingRequest(t, "1"))
	assertDeferred(t, calls, err)
	_, err = server.NodeStageVolume(context.Background(), stageZeroingRequest(t, "1"))
	if err != nil {
		t.Fatalf("retry failed: %v", err)
	}
	if !slices.Equal(calls.judged, []string{stagePartUUID, stagePartUUID}) {
		t.Fatalf("checks judged %v, want u1 judged by each Stage", calls.judged)
	}
	if len(calls.carves) != 0 || len(*calls.added) != 1 || !slices.Equal(partitionUUIDs((*calls.added)[0]), []string{stagePartUUID}) {
		t.Fatalf("carves = %+v, adds = %v, want no carve and u1 added by the retry", calls.carves, *calls.added)
	}
}

// The owner's own copy quarantined after the assembly defers the Stage. The
// retry's scan leaves u1 out, and its carve and request read the msvol after
// the move: u1 is in the carve's avoid set and its entry is not requested back.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestNodeStage_QuarantinedOwnCopyIsReplacedOnTheRetry(t *testing.T) {
	pinStageUUIDPrefixes(t)
	moved := stageSplitBrainCR()
	moved.Status.Partitions = slices.DeleteFunc(moved.Status.Partitions, func(entry meshstorv1.MeshStorVolumePartition) bool {
		return entry.PartitionUUID == stagePartUUID
	})
	moved.Status.QuarantinedPartitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: stageNodeID, PartitionUUID: stagePartUUID, State: k8s.StateSplitBrain},
	}
	calls := patchStageSplitBrain(t, moved)
	server := &nodeServer{k8sClient: &k8s.Client{}, nodeID: stageNodeID}

	_, err := server.NodeStageVolume(context.Background(), stageZeroingRequest(t, "1"))
	assertDeferred(t, calls, err)
	_, err = server.NodeStageVolume(context.Background(), stageZeroingRequest(t, "1"))
	if err != nil {
		t.Fatalf("retry failed: %v", err)
	}
	if !slices.Equal(calls.judged, []string{stagePartUUID}) {
		t.Fatalf("checks judged %v, want u1 judged once: the retry's scan leaves it out", calls.judged)
	}
	if len(calls.carves) != 1 {
		t.Fatalf("carves = %+v, want one for the quarantined copy's column", calls.carves)
	}
	carve := calls.carves[0]
	if slices.Contains(partitionUUIDs(carve.partitions), stagePartUUID) {
		t.Fatalf("the carve was handed %v, want u1 left out", partitionUUIDs(carve.partitions))
	}
	quarantinedUUIDs, _ := k8s.GetPartitionsFromVolumeCR(carve.volumeCR.Status.QuarantinedPartitions, stageNodeID)
	if !slices.Contains(quarantinedUUIDs, stagePartUUID) {
		t.Fatalf("the carve read records %+v, want u1's record in its avoid set", carve.volumeCR.Status.QuarantinedPartitions)
	}
	entryUUIDs, _ := k8s.GetPartitionsFromVolumeCR(calls.requestedCR.Status.Partitions, stageNodeID)
	if slices.Contains(entryUUIDs, stagePartUUID) {
		t.Fatalf("RequestVolumePartitions read entries %v, want u1's entry gone", entryUUIDs)
	}
	if len(*calls.added) != 1 || slices.Contains(partitionUUIDs((*calls.added)[0]), stagePartUUID) {
		t.Fatalf("adds = %v, want one add by the retry, without u1", *calls.added)
	}
}

// A replicaCount 1 restage assembles the md array on its only copy, whose own
// superblock reads "A." (last of its column). The real check sees the md
// array's holder and never judges it: no move, and the copy is offered to the
// add, which skips a member on its holders.
//
//nolint:paralleltest,funlen // gomonkey patches process-global state; one linear fixture of the restage
func TestNodeStage_RestageOfReplicaCount1KeepsItsCopy(t *testing.T) {
	pinStageUUIDPrefixes(t)
	volumeCR := stageZeroingCR(stageLocalSlot(stagePartUUID, 1, k8s.StateSynced))
	volumeCR.Spec.ReplicaCount = 1
	volumeCR.Spec.FormattedAt = &metav1.Time{Time: time.Now().Add(-time.Hour)}
	local := stageLocalPartition("nvme0n1p1", stagePartUUID, stageLinuxRAIDType)
	patchStageZeroing(t, []*meshstorv1.MeshStorVolume{volumeCR}, []blkid.DeviceInfo{local})
	array := blkid.DeviceInfo{
		Name: stageRemoteMDDevice, DeviceType: blkid.TypeMD1, MDUUID: volumeid.GetMDDeviceUUID(stageVolumeID),
		MDMembers: map[string]string{local.Name: "in_sync"}, MDRaidDisks: 2, MDCopies: 2, MDMemberSlots: map[string]int{local.Name: 0},
	}
	assembled := false
	var added [][]blkid.DeviceInfo
	var moves []string
	rereads := 0

	patches := gomonkey.ApplyFunc(volume.IsLocalPartitionsMDEventsCounterEmpty,
		func(_ context.Context, _ *meshstorv1.MeshStorVolume, _ []blkid.DeviceInfo) (bool, error) {
			return false, nil
		})
	patches.ApplyFunc(volume.AssembleMDDevice,
		func(_ context.Context, _ *k8s.Client, _ string, _ string, _ string, _ string, _ []blkid.DeviceInfo, _ []blkid.DeviceInfo) (string, error) {
			assembled = true

			return stageRemoteMDDevice, nil
		})
	patches.ApplyFunc(volume.FindMDDeviceByVolumeID,
		func(_ context.Context, _ string) (*blkid.DeviceInfo, error) {
			if !assembled {
				return nil, errNotAssembled
			}

			return &array, nil
		})
	patches.ApplyFunc(blkid.GetDeviceHolders, func(deviceName string, _ bool) []string {
		if assembled && deviceName == local.Name {
			return []string{stageRemoteMDDevice}
		}

		return nil
	})
	patches.ApplyMethod(reflect.TypeFor[*blkid.DeviceInfo](), "RereadMDSuperblock",
		func(_ *blkid.DeviceInfo, _ context.Context) (blkid.MDSuperblock, error) {
			rereads++

			return blkid.MDSuperblock{Events: 42, Role: "Active device 0", ArrayState: "A.", RaidDisks: 2, Copies: 2}, nil
		})
	patches.ApplyMethodFunc(&k8s.Client{}, "QuarantineVolumePartition",
		func(_ context.Context, _ string, nodeID string, partitionUUID string) (bool, error) {
			moves = append(moves, nodeID+" "+partitionUUID)

			return true, nil
		})
	patches.ApplyMethodFunc(&k8s.Client{}, "RecordVolumeClaimEvent",
		func(_ context.Context, _ string, _ string, _ string, reason string, _ string) {
			moves = append(moves, "event "+reason)
		})
	patches.ApplyFunc(volume.AddPartitionsToMDDevice,
		func(_ context.Context, _ string, _ string, _ string, _ int, localPartitions []blkid.DeviceInfo, _ []blkid.DeviceInfo) error {
			added = append(added, slices.Clone(localPartitions))

			return nil
		})
	patches.ApplyMethodFunc(&k8s.Client{}, "BumpObservedGenerations",
		func(_ context.Context, _ string, _ string, _ string, _ bool) error { return nil })
	t.Cleanup(patches.Reset)

	server := &nodeServer{k8sClient: &k8s.Client{}, nodeID: stageNodeID}
	_, err := server.NodeStageVolume(context.Background(), stageRequest(t))
	if err != nil {
		t.Fatalf("stage failed: %v", err)
	}
	if len(moves) != 0 || rereads != 0 {
		t.Fatalf("moves = %v, rereads = %d, want a member of the md array never judged", moves, rereads)
	}
	if len(added) != 1 || !slices.Equal(partitionUUIDs(added[0]), []string{stagePartUUID}) {
		t.Fatalf("added = %v, want the copy offered to the add", added)
	}
}

// This node holds only the quarantined u2 (stagePartUUID, YY 01) on disk, and the
// msvol has no entry for this node. The scan drops u2 without calling it stale, so
// the Stage does not defer: it assembles on the remote copy and carves the column's
// new copy, on the same drive and with a UUID other than u2's (the first draw rebuilds u2's).
//
//nolint:paralleltest,funlen // gomonkey patches process-global state; one linear fixture of the Stage
func TestNodeStage_CarvesBesideQuarantined(t *testing.T) {
	pinStageUUIDPrefixes(t)
	volumeCR := stageZeroingCR(stageRemoteSlot(2, k8s.StateSynced, time.Hour))
	volumeCR.Spec.FormattedAt = &metav1.Time{Time: time.Now().Add(-time.Hour)}
	volumeCR.Spec.Capacity = *resource.NewQuantity(1<<30, resource.BinarySI)
	volumeCR.Status.QuarantinedPartitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: stageNodeID, PartitionUUID: stagePartUUID, State: k8s.StateSplitBrain},
	}
	quarantined := stageLocalPartition("nvme0n1p1", stagePartUUID, stageLinuxRAIDType)
	quarantined.ParentName = "nvme0n1"
	_, zeroingCalls := patchStageZeroing(t, []*meshstorv1.MeshStorVolume{volumeCR}, []blkid.DeviceInfo{quarantined})
	assembled, added := patchStageRemoteCopies(t, zeroingCalls, volumeCR)
	var created []blkid.DeviceInfo

	patches := gomonkey.ApplyFunc(nodeinfo.ListNodes,
		func(_ context.Context, _ *k8s.Client, _ string) (map[string]nodeinfo.NodeInfo, error) {
			return map[string]nodeinfo.NodeInfo{
				stageNodeID: {
					NodeID: stageNodeID, Ready: true,
					PreSelectedDevices: []meshstorv1.MeshStorNodeDevice{{Spec: meshstorv1.MeshStorNodeDeviceSpec{Device: "nvme0n1"}}},
				},
				stageRemoteNodeID: {NodeID: stageRemoteNodeID, Ready: true},
			}, nil
		})
	draws := []uint32{0xaaaa, 0xcccc}
	patches.ApplyFunc(rand.Uint32, func() uint32 {
		draw := draws[0]
		draws = draws[min(1, len(draws)-1):]

		return draw
	})
	patches.ApplyFunc(goparted.CreatePartition,
		func(_ context.Context, deviceName string, partitionUUID string, _ string, sizeBytes uint64) (*blkid.DeviceInfo, error) {
			partition := blkid.DeviceInfo{
				Name: deviceName + "p2", ParentName: deviceName, DeviceType: blkid.TypePartition,
				PartitionUUID: partitionUUID, PartitionType: blkid.CreatingPartitionType, Size: sizeBytes,
			}
			created = append(created, partition)

			return &partition, nil
		})
	t.Cleanup(patches.Reset)

	server := &nodeServer{k8sClient: &k8s.Client{}, nodeID: stageNodeID}
	_, err := server.NodeStageVolume(context.Background(), stageZeroingRequest(t, "1"))
	if err != nil {
		t.Fatalf("stage failed: %v, want no deferral on the quarantined u2", err)
	}
	if len(*assembled) != 1 || len((*assembled)[0]) != 0 {
		t.Fatalf("assembled with local partitions %v, want the md array assembled on the remote copy alone", *assembled)
	}
	yy, decoded := volumeid.PartitionUUIDSeq(stageNewLocalUUID)
	if len(created) != 1 || created[0].PartitionUUID != stageNewLocalUUID || !decoded || yy != 1 || created[0].ParentName != "nvme0n1" {
		t.Fatalf("created %+v, want one partition %s in column 01 on nvme0n1", created, stageNewLocalUUID)
	}
	for _, handed := range slices.Concat(zeroingCalls.zeroed, zeroingCalls.recorded, *added) {
		if slices.Contains(partitionUUIDs(handed), stagePartUUID) {
			t.Fatalf("a later step was handed %v, want u2 left out", partitionUUIDs(handed))
		}
	}
	if len(zeroingCalls.recorded) != 1 || !slices.Equal(partitionUUIDs(zeroingCalls.recorded[0]), []string{stageNewLocalUUID}) {
		t.Fatalf("RequestVolumePartitions got %v, want only the new copy %s", zeroingCalls.recorded, stageNewLocalUUID)
	}
}

// pinStageUUIDPrefixes sets the default UUID families these tests hard-code;
// the root-only sanity test leaves its own prefixes set.
func pinStageUUIDPrefixes(t *testing.T) {
	t.Helper()
	previous := [3]string{volumeid.PartitionPrefix, volumeid.MDPrefix, volumeid.FSPrefix}
	t.Cleanup(func() {
		volumeid.PartitionPrefix, volumeid.MDPrefix, volumeid.FSPrefix = previous[0], previous[1], previous[2]
	})
	volumeid.PartitionPrefix, volumeid.MDPrefix, volumeid.FSPrefix = "777777", "77777801-", "77777901-"
}
