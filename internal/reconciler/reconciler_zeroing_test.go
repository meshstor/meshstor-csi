// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package reconciler //nolint:testpackage // tests unexported syncLocalZeroing and transitionRequestedToCreated

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/agiledragon/gomonkey/v2"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/volume"
	"github.com/meshstor/meshstor-csi/internal/volumeid"
	"github.com/meshstor/meshstor-csi/internal/volumelock"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

const (
	zeroingTestNode     = "node-zeroing"
	zeroingTestOwner    = "node-owner"
	zeroingTestVolume   = "pvc-458809c8-9d47-495f-ba1e-14a844a4b810"
	zeroingTestSize     = 1 << 30
	zeroingTestRAIDType = "a19d880f-05fc-4d3b-a006-743f0f84911e" // GPT type GUID of a zeroed, ready partition, as blkid prints it
)

var errZeroingTestFake = errors.New("fake failure")

func zeroingTestPartition(name string, partitionUUID string, partitionType string) blkid.DeviceInfo {
	return blkid.DeviceInfo{
		Name:          name,
		ParentName:    "nvme0n1",
		DeviceType:    blkid.TypePartition,
		PartitionUUID: partitionUUID,
		PartitionType: partitionType,
		Size:          zeroingTestSize,
	}
}

func zeroingTestCR(name string, slots ...meshstorv1.MeshStorVolumePartition) meshstorv1.MeshStorVolume {
	volumeCR := meshstorv1.MeshStorVolume{}
	volumeCR.Name = name
	volumeCR.Status.NodeName = zeroingTestOwner
	volumeCR.Status.Partitions = slots

	return volumeCR
}

func zeroingTestSlot(partition blkid.DeviceInfo, state string) meshstorv1.MeshStorVolumePartition {
	return meshstorv1.MeshStorVolumePartition{NodeID: zeroingTestNode, PartitionUUID: partition.PartitionUUID, State: state}
}

// zeroingSteps records the zeroing calls syncLocalZeroing makes, as
// "<volume> <partition UUID> locked=<volume lock held during the call>".
type zeroingSteps struct {
	ensured  []string
	promoted []string
}

// patchZeroingSteps serves partitionsByVolume to FindPartitionsByVolumeID and
// records the EnsureZeroing and PromoteZeroedPartition calls, answering with
// ensureErrs and promoteErr.
func patchZeroingSteps(
	t *testing.T,
	volumeLock *volumelock.Map,
	partitionsByVolume map[string][]blkid.DeviceInfo,
	ensureErrs map[string]error,
	promoteErr error,
) *zeroingSteps {
	t.Helper()
	steps := &zeroingSteps{}
	record := func(volumeID string, partition blkid.DeviceInfo) string {
		return fmt.Sprintf("%s %s locked=%v", volumeID, partition.PartitionUUID, volumeLock.IsLocked(volumeID))
	}

	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	patches.ApplyFunc(volumeid.FindPartitionsByVolumeID,
		func(_ context.Context, volumeID string) ([]blkid.DeviceInfo, error) {
			partitions, found := partitionsByVolume[volumeID]
			if !found {
				return nil, errZeroingTestFake
			}

			return partitions, nil
		})
	patches.ApplyFunc(volume.EnsureZeroing,
		func(_ context.Context, _ volume.ZeroingClient, volumeID string, _ string, partition blkid.DeviceInfo) error {
			steps.ensured = append(steps.ensured, record(volumeID, partition))

			return ensureErrs[partition.PartitionUUID]
		})
	patches.ApplyFunc(volume.PromoteZeroedPartition,
		func(_ context.Context, _ volume.ZeroingClient, volumeID string, _ string, partition blkid.DeviceInfo) error {
			steps.promoted = append(steps.promoted, record(volumeID, partition))

			return promoteErr
		})

	return steps
}

//nolint:paralleltest // gomonkey patches package-level functions
func TestSyncLocalZeroing_StartsWorkersForCreating(t *testing.T) {
	creating := zeroingTestPartition("nvme0n1p1", "77777701-0001-437d-a954-8235423f6c49", blkid.CreatingPartitionType)
	ready := zeroingTestPartition("nvme0n1p2", "77777702-0001-437d-a954-8235423f6c49", zeroingTestRAIDType)
	volumeCR := zeroingTestCR(zeroingTestVolume, zeroingTestSlot(creating, k8s.StateCreating), zeroingTestSlot(ready, k8s.StateCreating))
	volumeLock := &volumelock.Map{}
	steps := patchZeroingSteps(t, volumeLock, map[string][]blkid.DeviceInfo{zeroingTestVolume: {creating, ready}}, nil, nil)

	syncLocalZeroing(t.Context(), &k8s.Client{}, zeroingTestNode, volumeLock, []meshstorv1.MeshStorVolume{volumeCR})

	wantEnsured := []string{zeroingTestVolume + " " + creating.PartitionUUID + " locked=true"}
	if !slices.Equal(steps.ensured, wantEnsured) {
		t.Fatalf("EnsureZeroing calls = %v, want %v", steps.ensured, wantEnsured)
	}
	wantPromoted := []string{zeroingTestVolume + " " + ready.PartitionUUID + " locked=false"}
	if !slices.Equal(steps.promoted, wantPromoted) {
		t.Fatalf("PromoteZeroedPartition calls = %v, want %v", steps.promoted, wantPromoted)
	}
	if volumeLock.IsLocked(zeroingTestVolume) {
		t.Fatal("volume lock still held after syncLocalZeroing")
	}
}

// TestSyncLocalZeroing_LockedAndDeletingVolumes pins that a partition of a
// volume locked elsewhere is not zeroed, since the registry check and
// registration of EnsureZeroing are one step only under the lock, while its
// zeroed partition is still promoted: the promote takes no lock. A deleting
// volume is neither zeroed nor promoted.
//
//nolint:paralleltest // gomonkey patches package-level functions
func TestSyncLocalZeroing_LockedAndDeletingVolumes(t *testing.T) {
	const lockedVolume = "pvc-11111111-9d47-495f-ba1e-14a844a4b810"
	const deletingVolume = "pvc-22222222-9d47-495f-ba1e-14a844a4b810"
	creating := zeroingTestPartition("nvme0n1p1", "77777701-0001-437d-a954-14a844a4b810", blkid.CreatingPartitionType)
	ready := zeroingTestPartition("nvme0n1p2", "77777702-0001-437d-a954-14a844a4b810", zeroingTestRAIDType)
	slots := []meshstorv1.MeshStorVolumePartition{zeroingTestSlot(creating, k8s.StateCreating), zeroingTestSlot(ready, k8s.StateCreating)}
	lockedCR := zeroingTestCR(lockedVolume, slots...)
	deletingCR := zeroingTestCR(deletingVolume, slots...)
	deletingCR.Status.Phase = k8s.PhaseDeleting
	volumeLock := &volumelock.Map{}
	err := volumeLock.Lock(lockedVolume)
	if err != nil {
		t.Fatalf("Lock() error = %v", err)
	}
	partitions := []blkid.DeviceInfo{creating, ready}
	steps := patchZeroingSteps(t, volumeLock, map[string][]blkid.DeviceInfo{lockedVolume: partitions, deletingVolume: partitions}, nil, nil)

	syncLocalZeroing(t.Context(), &k8s.Client{}, zeroingTestNode, volumeLock, []meshstorv1.MeshStorVolume{lockedCR, deletingCR})

	if len(steps.ensured) != 0 {
		t.Fatalf("EnsureZeroing called on a locked or deleting volume: %v", steps.ensured)
	}
	wantPromoted := []string{lockedVolume + " " + ready.PartitionUUID + " locked=true"}
	if !slices.Equal(steps.promoted, wantPromoted) {
		t.Fatalf("PromoteZeroedPartition calls = %v, want %v", steps.promoted, wantPromoted)
	}
	if !volumeLock.IsLocked(lockedVolume) {
		t.Fatal("syncLocalZeroing released a volume lock it did not take")
	}
	if volumeLock.IsLocked(deletingVolume) {
		t.Fatal("volume lock of the deleting volume held after syncLocalZeroing")
	}
}

// TestSyncLocalZeroing_PromotesOnlyReadyPartitionsWithCreatingSlot pins
// that promote costs one API read, so only a partition that positively
// reads ready and still has a Creating slot of this node gets one, without
// the volume lock. An unknown type is neither zeroed nor promoted.
//
//nolint:paralleltest // gomonkey patches package-level functions
func TestSyncLocalZeroing_PromotesOnlyReadyPartitionsWithCreatingSlot(t *testing.T) {
	readyCreatingSlot := zeroingTestPartition("nvme0n1p1", "77777701-0002-437d-a954-8235423f6c49", zeroingTestRAIDType)
	readyCreatedSlot := zeroingTestPartition("nvme0n1p2", "77777702-0002-437d-a954-8235423f6c49", zeroingTestRAIDType)
	readyNoSlot := zeroingTestPartition("nvme0n1p3", "77777703-0002-437d-a954-8235423f6c49", zeroingTestRAIDType)
	readyOtherNodeSlot := zeroingTestPartition("nvme0n1p4", "77777704-0002-437d-a954-8235423f6c49", zeroingTestRAIDType)
	unknownCreatingSlot := zeroingTestPartition("nvme0n1p5", "77777705-0002-437d-a954-8235423f6c49", "")
	otherNodeSlot := zeroingTestSlot(readyOtherNodeSlot, k8s.StateCreating)
	otherNodeSlot.NodeID = zeroingTestOwner
	volumeCR := zeroingTestCR(zeroingTestVolume,
		zeroingTestSlot(readyCreatingSlot, k8s.StateCreating),
		zeroingTestSlot(readyCreatedSlot, k8s.StateCreated),
		otherNodeSlot,
		zeroingTestSlot(unknownCreatingSlot, k8s.StateCreating),
	)
	volumeLock := &volumelock.Map{}
	partitions := []blkid.DeviceInfo{readyCreatingSlot, readyCreatedSlot, readyNoSlot, readyOtherNodeSlot, unknownCreatingSlot}
	steps := patchZeroingSteps(t, volumeLock, map[string][]blkid.DeviceInfo{zeroingTestVolume: partitions}, nil, nil)

	syncLocalZeroing(t.Context(), &k8s.Client{}, zeroingTestNode, volumeLock, []meshstorv1.MeshStorVolume{volumeCR})

	if len(steps.ensured) != 0 {
		t.Fatalf("EnsureZeroing called for a partition that does not read CREATING: %v", steps.ensured)
	}
	wantPromoted := []string{zeroingTestVolume + " " + readyCreatingSlot.PartitionUUID + " locked=false"}
	if !slices.Equal(steps.promoted, wantPromoted) {
		t.Fatalf("PromoteZeroedPartition calls = %v, want %v", steps.promoted, wantPromoted)
	}
}

// TestSyncLocalZeroing_ErrorsReleaseTheLockAndContinue: a refusal, another
// zeroing error or a promote error must not stop the volume's other
// partitions or the next volume, and every path must release the lock.
//
//nolint:paralleltest // gomonkey patches package-level functions
func TestSyncLocalZeroing_ErrorsReleaseTheLockAndContinue(t *testing.T) {
	const unscannableVolume = "pvc-33333333-9d47-495f-ba1e-14a844a4b810"
	refused := zeroingTestPartition("nvme0n1p1", "77777701-0003-437d-a954-8235423f6c49", blkid.CreatingPartitionType)
	failed := zeroingTestPartition("nvme0n1p2", "77777702-0003-437d-a954-8235423f6c49", blkid.CreatingPartitionType)
	ready := zeroingTestPartition("nvme0n1p3", "77777703-0003-437d-a954-8235423f6c49", zeroingTestRAIDType)
	unscannableCR := zeroingTestCR(unscannableVolume)
	volumeCR := zeroingTestCR(zeroingTestVolume,
		zeroingTestSlot(refused, k8s.StateCreating),
		zeroingTestSlot(failed, k8s.StateCreating),
		zeroingTestSlot(ready, k8s.StateCreating),
	)
	volumeLock := &volumelock.Map{}
	ensureErrs := map[string]error{
		refused.PartitionUUID: fmt.Errorf("%w: test refusal", volume.ErrZeroingRefused),
		failed.PartitionUUID:  errZeroingTestFake,
	}
	steps := patchZeroingSteps(t, volumeLock, map[string][]blkid.DeviceInfo{zeroingTestVolume: {refused, failed, ready}}, ensureErrs, errZeroingTestFake)

	syncLocalZeroing(t.Context(), &k8s.Client{}, zeroingTestNode, volumeLock, []meshstorv1.MeshStorVolume{unscannableCR, volumeCR})

	if len(steps.ensured) != 2 || len(steps.promoted) != 1 {
		t.Fatalf("an error stopped the pass: EnsureZeroing %v, PromoteZeroedPartition %v", steps.ensured, steps.promoted)
	}
	if volumeLock.IsLocked(unscannableVolume) || volumeLock.IsLocked(zeroingTestVolume) {
		t.Fatalf("volume lock held after an error: %v", volumeLock.LockedIDs())
	}
}

//nolint:paralleltest // gomonkey patches a k8s.Client method
func TestTransitionRequestedToCreated_RecordsCreating(t *testing.T) {
	creating := zeroingTestPartition("nvme0n1p1", "77777701-0004-437d-a954-8235423f6c49", blkid.CreatingPartitionType)
	ready := zeroingTestPartition("nvme1n1p1", "77777702-0004-437d-a954-8235423f6c49", zeroingTestRAIDType)
	volumeCR := zeroingTestCR(zeroingTestVolume,
		meshstorv1.MeshStorVolumePartition{NodeID: zeroingTestNode, NVMEoFNamespaceID: 1, State: k8s.StateRequested},
		meshstorv1.MeshStorVolumePartition{NodeID: zeroingTestNode, NVMEoFNamespaceID: 2, State: k8s.StateRequested},
	)
	k8sClient := &k8s.Client{}
	recorded := make([]string, 0)

	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	patches.ApplyMethodFunc(k8sClient, "UpdateVolumeLocalPartition",
		func(_ context.Context, latest *meshstorv1.MeshStorVolume, nodeID string, partitionUUID string, state string, sizeBytes int64) (*meshstorv1.MeshStorVolume, error) {
			recorded = append(recorded, fmt.Sprintf("%s %s %s %d", nodeID, partitionUUID, state, sizeBytes))

			return latest, nil
		})

	transitionRequestedToCreated(t.Context(), k8sClient, &volumeCR, zeroingTestNode, []blkid.DeviceInfo{creating, ready})

	want := []string{
		fmt.Sprintf("%s %s %s %d", zeroingTestNode, creating.PartitionUUID, k8s.StateCreating, zeroingTestSize),
		fmt.Sprintf("%s %s %s %d", zeroingTestNode, ready.PartitionUUID, k8s.StateCreated, zeroingTestSize),
	}
	if !slices.Equal(recorded, want) {
		t.Fatalf("UpdateVolumeLocalPartition calls = %v, want %v", recorded, want)
	}
}
