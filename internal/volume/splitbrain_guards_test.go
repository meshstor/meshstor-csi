// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume //nolint:testpackage // patches the split-brain hold behind unexported sites

import (
	"context"
	"errors"
	"testing"

	"github.com/agiledragon/gomonkey/v2"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/nodeinfo"
	"github.com/meshstor/meshstor-csi/internal/volumeid"
	"github.com/meshstor/meshstor-csi/internal/volumelock"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/pkg/goparted"
)

// splitBrainHoldCall is one patched split-brain hold: the partition judged
// and whether the volume lock was held.
type splitBrainHoldCall struct {
	partitionUUID string
	locked        bool
}

// patchSplitBrainHold answers every split-brain hold with hold and records each
// call; volumeLock, when given, is read for the lock state at the call.
func patchSplitBrainHold(t *testing.T, volumeLock *volumelock.Map, hold bool) *[]splitBrainHoldCall {
	t.Helper()
	calls := &[]splitBrainHoldCall{}
	patches := gomonkey.ApplyFunc(HoldSplitBrainCopy,
		func(_ context.Context, _ SplitBrainClient, volumeName string, _ string, partition *blkid.DeviceInfo) bool {
			call := splitBrainHoldCall{partitionUUID: partition.PartitionUUID}
			if volumeLock != nil {
				call.locked = volumeLock.IsLocked(volumeName)
			}
			*calls = append(*calls, call)

			return hold
		})
	t.Cleanup(patches.Reset)

	return calls
}

// assertHeldUnderLock checks the single hold of the reconnected remote: under the volume lock.
func assertHeldUnderLock(t *testing.T, holds []splitBrainHoldCall) {
	t.Helper()
	if len(holds) != 1 {
		t.Fatalf("holds = %+v, want one for the reconnected remote", holds)
	}
	if holds[0].partitionUUID != uuidB || !holds[0].locked {
		t.Fatalf("hold = %+v, want the reconnected remote %s judged under the volume lock", holds[0], uuidB)
	}
}

// A copy the split-brain check holds is not re-added, and the re-add releases
// the volume lock it took: the try-lock has no timeout, so a lock left behind
// blocks the volume until a restart.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestIntegrateNonEmptyPartitions_SplitBrainIsNotReAdded(t *testing.T) {
	volumeCR := mirrorVolumeCR()
	added := patchIntegration(t)
	patchExamine(t, map[string]blkid.MDSuperblock{uuidA: memberWithEvents(100), uuidB: memberWithEvents(100)})
	volumeLock := &volumelock.Map{}
	holds := patchSplitBrainHold(t, volumeLock, true)

	assemble := integrateReconnectedRemote(volumeLock, volumeCR)
	assertHeldUnderLock(t, *holds)
	if len(*added) != 0 || len(assemble) != 0 {
		t.Fatalf("added = %+v, assemble = %v, want neither for a held copy", *added, assemble)
	}
	if volumeLock.IsLocked(volumeCR.Name) {
		t.Fatal("the volume lock is still held after the hold")
	}
}

// An unmounted md array took no writes since its stale start, so a returning
// copy that is top-ranked in its column (ties included, also at 0) goes to the
// gated reassembly, where mdadm takes the fresher copy. It is not judged.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestIntegrateNonEmptyPartitions_AheadOfUnmountedArrayIsReassembled(t *testing.T) {
	cases := map[string]struct{ localGeneration, remoteGeneration int64 }{
		"generation 5 is the column's highest": {localGeneration: 3, remoteGeneration: 5},
		"tie at 0":                             {localGeneration: 0, remoteGeneration: 0},
	}
	for name, testCase := range cases {
		t.Run(name, func(t *testing.T) {
			volumeCR := gateVolumeCR(testCase.localGeneration, testCase.remoteGeneration)
			volumeCR.Spec.ReplicaCount = 2
			added := patchIntegration(t)
			patchExamine(t, map[string]blkid.MDSuperblock{uuidA: memberWithEvents(100), uuidB: memberWithEvents(105)})
			volumeLock := &volumelock.Map{}
			holds := patchSplitBrainHold(t, volumeLock, true)

			assemble := integrateReconnectedRemote(volumeLock, volumeCR)
			if len(*holds) != 0 {
				t.Fatalf("holds = %+v, want none for a top-ranked copy of an unmounted md array", *holds)
			}
			queued := assemble[volumeCR.Name]
			if len(queued) != 1 || queued[0].PartitionUUID != uuidB {
				t.Fatalf("assemble[%s] = %+v, want the returning copy queued for the gated reassembly", volumeCR.Name, queued)
			}
			if len(*added) != 0 {
				t.Fatalf("added = %+v, want no re-add into the stale md array", *added)
			}
		})
	}
}

// splitBrainVerdicts names the two answers of the split-brain check. A copy
// ahead of the running md array stays out under both: re-added, it would get
// the md array's older data synced over its newer writes.
func splitBrainVerdicts() map[string]bool {
	return map[string]bool{"check holds": true, "check lets it through": false}
}

// A returning copy ahead of an unmounted md array but below its column's
// highest rank cannot be shown to be the copy to keep: rule E judges it under
// the volume lock and nothing is queued for the reassembly.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestIntegrateNonEmptyPartitions_AheadNotTopRankedIsQuarantined(t *testing.T) {
	for name, hold := range splitBrainVerdicts() {
		t.Run(name, func(t *testing.T) {
			volumeCR := gateVolumeCR(5, 4)
			volumeCR.Spec.ReplicaCount = 2
			added := patchIntegration(t)
			patchExamine(t, map[string]blkid.MDSuperblock{uuidA: memberWithEvents(100), uuidB: memberWithEvents(105)})
			volumeLock := &volumelock.Map{}
			holds := patchSplitBrainHold(t, volumeLock, hold)

			assemble := integrateReconnectedRemote(volumeLock, volumeCR)
			if len(*added) != 0 || len(assemble) != 0 {
				t.Fatalf("added = %+v, assemble = %v, want neither for a copy below its column's highest rank", *added, assemble)
			}
			assertHeldUnderLock(t, *holds)
			if volumeLock.IsLocked(volumeCR.Name) {
				t.Fatal("the volume lock is still held after the check")
			}
		})
	}
}

// An entry with no recorded column cannot be shown top-ranked, so its copy is
// judged like one below the column's highest rank.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestIntegrateNonEmptyPartitions_AheadWithoutColumnIsQuarantined(t *testing.T) {
	for name, hold := range splitBrainVerdicts() {
		t.Run(name, func(t *testing.T) {
			volumeCR := gateVolumeCR(5, 5)
			volumeCR.Spec.ReplicaCount = 2
			volumeCR.Status.Partitions[1].Column = nil
			added := patchIntegration(t)
			patchExamine(t, map[string]blkid.MDSuperblock{uuidA: memberWithEvents(100), uuidB: memberWithEvents(105)})
			volumeLock := &volumelock.Map{}
			holds := patchSplitBrainHold(t, volumeLock, hold)

			assemble := integrateReconnectedRemote(volumeLock, volumeCR)
			if len(*added) != 0 || len(assemble) != 0 {
				t.Fatalf("added = %+v, assemble = %v, want neither for a copy with no recorded column", *added, assemble)
			}
			assertHeldUnderLock(t, *holds)
			if volumeLock.IsLocked(volumeCR.Name) {
				t.Fatal("the volume lock is still held after the check")
			}
		})
	}
}

// Rule E: a mounted md array behind a returning copy serves a pod from data the
// copy lacks, so the copy is judged under the volume lock, even top-ranked, and
// is neither re-added nor reassembled. A volume a lifecycle call has locked is
// skipped this tick.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestIntegrateNonEmptyPartitions_AheadOfMountedArrayIsQuarantined(t *testing.T) {
	for name, hold := range splitBrainVerdicts() {
		t.Run(name, func(t *testing.T) {
			volumeCR := mirrorVolumeCR()
			added := patchIntegration(t)
			stageHealthyMDDevice(t)
			patchExamine(t, map[string]blkid.MDSuperblock{uuidA: memberWithEvents(100), uuidB: memberWithEvents(105)})
			volumeLock := &volumelock.Map{}
			holds := patchSplitBrainHold(t, volumeLock, hold)

			if volumeLock.Lock(volumeCR.Name) != nil {
				t.Fatal("cannot lock the volume")
			}
			assemble := integrateReconnectedRemote(volumeLock, volumeCR)
			if len(*holds) != 0 || len(*added) != 0 || len(assemble) != 0 {
				t.Fatalf("locked volume: holds = %+v, added = %+v, assemble = %v, want nothing this tick", *holds, *added, assemble)
			}
			if !volumeLock.IsLocked(volumeCR.Name) {
				t.Fatal("the skip released a lock it does not hold")
			}
			volumeLock.Unlock(volumeCR.Name)

			assemble = integrateReconnectedRemote(volumeLock, volumeCR)
			if len(*added) != 0 || len(assemble) != 0 {
				t.Fatalf("added = %+v, assemble = %v, want neither behind a mounted md array", *added, assemble)
			}
			assertHeldUnderLock(t, *holds)
			if volumeLock.IsLocked(volumeCR.Name) {
				t.Fatal("the volume lock is still held after the check")
			}
		})
	}
}

// The revive wipe meets the split-brain check first: a held orphan is neither
// wiped nor offered to the md array.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestZeroAndPinPartition_SplitBrainIsNotWiped(t *testing.T) {
	volumeCR := mirrorVolumeCR()
	mdDevice := healthyMDDevice()
	holds := patchSplitBrainHold(t, nil, true)
	zeroed, added := 0, 0
	patches := gomonkey.ApplyFunc(goparted.ZeroSuperblock,
		func(_ context.Context, _ string, _ string) error {
			zeroed++

			return nil
		})
	patches.ApplyFunc(AddPartitionsToMDDevice,
		func(_ context.Context, _ string, _ string, _ string, _ int, _ []blkid.DeviceInfo, _ []blkid.DeviceInfo) error {
			added++

			return nil
		})
	t.Cleanup(patches.Reset)
	orphan := blkid.DeviceInfo{Name: "nvme2n1p3", ParentName: "nvme2n1", DeviceType: blkid.TypePartition, PartitionUUID: uuidA}

	pinned := zeroAndPinPartition(context.Background(), &fakeSplitBrainClient{volumeCR: volumeCR}, volumeCR.Name, "node-this",
		mdDevice.Name, mdDevice.MDUUID, volumeCR.Spec.ReplicaCount, orphan)
	if pinned || zeroed != 0 || added != 0 {
		t.Fatalf("pinned = %v, zeroed = %d, added = %d, want a held orphan left untouched", pinned, zeroed, added)
	}
	if len(*holds) != 1 || (*holds)[0].partitionUUID != uuidA {
		t.Fatalf("holds = %+v, want one for the orphan %s", *holds, uuidA)
	}
}

// A reusable expansion spare should be blank; one the split-brain check holds
// may carry data and stays as it is. Carving a spare beside it would leave one
// more per retry, so the call fails and the next one rescans.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestFindOrStageExpansionSpare_HeldCandidateCarvesNothing(t *testing.T) {
	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Name = quarantineVolume
	volumeCR.Spec.StripeWidth = 1
	candidate := quarantinePartition("nvme0n1p1", quarantineU1)
	holds := patchSplitBrainHold(t, nil, true)
	created := patchExpansionCarve(t, candidate)

	spare, err := findOrStageExpansionSpare(context.Background(), &fakeSplitBrainClient{volumeCR: volumeCR}, volumeCR,
		nodeinfo.NodeInfo{NodeID: quarantineNode}, 2<<30, 1)
	if !errors.Is(err, errExpansionSpareHeld) || spare != nil {
		t.Fatalf("spare = %+v, err = %v, want no spare and errExpansionSpareHeld", spare, err)
	}
	if *created != 0 {
		t.Fatalf("createExpansionPartition called %d times, want none beside the held %s", *created, quarantineU1)
	}
	if len(*holds) != 1 || (*holds)[0].partitionUUID != quarantineU1 {
		t.Fatalf("holds = %+v, want one for %s", *holds, quarantineU1)
	}
}

// The real split-brain check holds a candidate when the msvol read fails; the
// call fails and carves nothing.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestFindOrStageExpansionSpare_MsvolReadFailureCarvesNothing(t *testing.T) {
	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Name = quarantineVolume
	volumeCR.Spec.StripeWidth = 1
	created := patchExpansionCarve(t, quarantinePartition("nvme0n1p1", quarantineU1))

	spare, err := findOrStageExpansionSpare(context.Background(), &fakeSplitBrainClient{volumeCR: volumeCR, getErr: errSplitBrainFake}, volumeCR,
		nodeinfo.NodeInfo{NodeID: quarantineNode}, 2<<30, 1)
	if !errors.Is(err, errExpansionSpareHeld) || spare != nil {
		t.Fatalf("spare = %+v, err = %v, want no spare and errExpansionSpareHeld", spare, err)
	}
	if *created != 0 {
		t.Fatalf("createExpansionPartition called %d times, want none while the msvol is unreadable", *created)
	}
}

// patchExpansionCarve serves candidate as the volume's only partition on disk
// and counts the spares carved beside it.
func patchExpansionCarve(t *testing.T, candidate blkid.DeviceInfo) *int {
	t.Helper()
	created := 0
	patches := gomonkey.ApplyFunc(volumeid.FindPartitionsByVolumeID,
		func(_ context.Context, _ string) ([]blkid.DeviceInfo, error) {
			return []blkid.DeviceInfo{candidate}, nil
		})
	patches.ApplyFunc(createExpansionPartition,
		func(_ context.Context, _ *meshstorv1.MeshStorVolume, _ nodeinfo.NodeInfo, _ []blkid.DeviceInfo, _ uint64, _ int) (*blkid.DeviceInfo, error) {
			created++

			return &blkid.DeviceInfo{Name: "nvme0n1p2", PartitionUUID: quarantineU3, Size: 2 << 30}, nil
		})
	t.Cleanup(patches.Reset)

	return &created
}
