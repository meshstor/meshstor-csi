// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package reconciler_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/stretchr/testify/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/reconciler"
	"github.com/meshstor/meshstor-csi/internal/volume"
	"github.com/meshstor/meshstor-csi/internal/volumeid"
	"github.com/meshstor/meshstor-csi/internal/volumelock"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

var errRemoveFailed = errors.New("remove failed")

// TestProcessDeletingPartitions covers the reachable outcomes for a single
// CR row in StateDeleting on the local node, including the settle-delay
// gate that protects against transient sysfs gaps after a sibling partition
// is created.
//
//nolint:paralleltest,funlen // gomonkey patches package-level functions; table-driven test is inherently long
func TestProcessDeletingPartitions(t *testing.T) {
	const nodeID = "node-a"
	const volName = "vol-delete"

	// Two ages used by the table: "stale" sits well past the 30s settle
	// delay so CR-only cleanup is allowed; "fresh" sits inside the window
	// so cleanup must be deferred to a later tick.
	staleUpdatedAt := &metav1.Time{Time: time.Now().Add(-2 * time.Minute)}
	freshUpdatedAt := &metav1.Time{Time: time.Now()}

	tests := []struct {
		name                    string
		updatedAt               *metav1.Time
		kernelPartitions        []blkid.DeviceInfo
		removeReturns           error
		wantRemoveCalled        bool
		wantCleanupRemovedUUIDs []string
	}{
		{
			name:                    "kernel_present_removes_and_cleans",
			updatedAt:               staleUpdatedAt,
			kernelPartitions:        []blkid.DeviceInfo{{Name: "nvme0n1p5", PartitionUUID: "uuid-A"}},
			removeReturns:           nil,
			wantRemoveCalled:        true,
			wantCleanupRemovedUUIDs: []string{"uuid-A"},
		},
		{
			name:                    "kernel_present_fresh_still_removes",
			updatedAt:               freshUpdatedAt,
			kernelPartitions:        []blkid.DeviceInfo{{Name: "nvme0n1p5", PartitionUUID: "uuid-A"}},
			removeReturns:           nil,
			wantRemoveCalled:        true,
			wantCleanupRemovedUUIDs: []string{"uuid-A"},
		},
		{
			name:                    "kernel_absent_stale_cleans_cr",
			updatedAt:               staleUpdatedAt,
			kernelPartitions:        nil,
			removeReturns:           nil,
			wantRemoveCalled:        false,
			wantCleanupRemovedUUIDs: []string{"uuid-A"},
		},
		{
			name:                    "kernel_absent_fresh_skips_cleanup",
			updatedAt:               freshUpdatedAt,
			kernelPartitions:        nil,
			removeReturns:           nil,
			wantRemoveCalled:        false,
			wantCleanupRemovedUUIDs: []string{},
		},
		{
			name:                    "kernel_absent_no_timestamp_cleans_cr",
			updatedAt:               nil,
			kernelPartitions:        nil,
			removeReturns:           nil,
			wantRemoveCalled:        false,
			wantCleanupRemovedUUIDs: []string{"uuid-A"},
		},
		{
			name:                    "removal_failure_keeps_cr",
			updatedAt:               staleUpdatedAt,
			kernelPartitions:        []blkid.DeviceInfo{{Name: "nvme0n1p5", PartitionUUID: "uuid-A"}},
			removeReturns:           errRemoveFailed,
			wantRemoveCalled:        true,
			wantCleanupRemovedUUIDs: []string{},
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			deletingRow := meshstorv1.MeshStorVolumePartition{
				NodeID:        nodeID,
				PartitionUUID: "uuid-A",
				State:         k8s.StateDeleting,
				UpdatedAt:     testCase.updatedAt,
			}
			vol := meshstorv1.MeshStorVolume{
				Status: meshstorv1.MeshStorVolumeStatus{
					Partitions: []meshstorv1.MeshStorVolumePartition{deletingRow},
				},
			}
			vol.Name = volName

			patches := gomonkey.NewPatches()
			t.Cleanup(patches.Reset)

			patches.ApplyFunc(volumeid.FindPartitionsByVolumeID,
				func(_ context.Context, _ string) ([]blkid.DeviceInfo, error) {
					return testCase.kernelPartitions, nil
				})

			removeCalls := 0
			patches.ApplyFunc(volume.RemoveLocalPartition,
				func(_ context.Context, _ *blkid.DeviceInfo, _ string, _ *meshstorv1.MeshStorVolume) error {
					removeCalls++
					return testCase.removeReturns
				})

			cleanupCalls := 0
			var capturedRemoved []blkid.DeviceInfo
			patches.ApplyFunc(volume.CleanupLocalVolumeCR,
				func(_ context.Context, _ *k8s.Client, _ string, _ string, _ *meshstorv1.MeshStorVolume, removed []blkid.DeviceInfo) (bool, error) {
					cleanupCalls++
					capturedRemoved = append([]blkid.DeviceInfo(nil), removed...)

					return false, nil
				})

			volumeCRs := []meshstorv1.MeshStorVolume{vol}
			reconciler.ProcessDeletingPartitions(context.Background(), nil, nodeID, &volumelock.Map{}, volumeCRs)

			if testCase.wantRemoveCalled {
				assert.Equal(t, 1, removeCalls, "RemoveLocalPartition call count")
			} else {
				assert.Equal(t, 0, removeCalls, "RemoveLocalPartition must not be called")
			}

			assert.Equal(t, 1, cleanupCalls, "CleanupLocalVolumeCR must be invoked once per volume regardless of per-UUID outcome")

			gotUUIDs := make([]string, 0, len(capturedRemoved))
			for _, p := range capturedRemoved {
				gotUUIDs = append(gotUUIDs, p.PartitionUUID)
			}
			assert.ElementsMatch(t, testCase.wantCleanupRemovedUUIDs, gotUUIDs,
				"UUIDs handed to CleanupLocalVolumeCR")
		})
	}
}

// TestProcessDeletingPartitionsEmptyCR covers garbage-collection of a CR that
// reached Phase=Deleting with no partition entries on any node (e.g.
// provisioned but never staged). Such a CR is never reached by the
// partition-driven cleanup, so without an explicit GC path its CR — and the
// PV whose DeleteVolume RPC polls for the CR to vanish — lingers forever.
//
//nolint:paralleltest,funlen // gomonkey patches package-level functions; table-driven test is inherently long
func TestProcessDeletingPartitionsEmptyCR(t *testing.T) {
	const nodeID = "node-a"
	const volName = "vol-empty"

	tests := []struct {
		name            string
		phase           string
		partitions      []meshstorv1.MeshStorVolumePartition
		wantCleanupCall bool
	}{
		{
			name:            "deleting_empty_cr_is_garbage_collected",
			phase:           k8s.PhaseDeleting,
			partitions:      nil,
			wantCleanupCall: true,
		},
		{
			name:            "non_deleting_empty_cr_is_left_alone",
			phase:           "",
			partitions:      nil,
			wantCleanupCall: false,
		},
		{
			name:  "deleting_with_remote_partition_is_left_to_owning_node",
			phase: k8s.PhaseDeleting,
			partitions: []meshstorv1.MeshStorVolumePartition{
				{NodeID: "node-b", PartitionUUID: "uuid-B", State: k8s.StateDeleting},
			},
			wantCleanupCall: false,
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			vol := meshstorv1.MeshStorVolume{
				Status: meshstorv1.MeshStorVolumeStatus{
					Phase:      testCase.phase,
					Partitions: testCase.partitions,
				},
			}
			vol.Name = volName

			patches := gomonkey.NewPatches()
			t.Cleanup(patches.Reset)

			patches.ApplyFunc(volumeid.FindPartitionsByVolumeID,
				func(_ context.Context, _ string) ([]blkid.DeviceInfo, error) {
					return nil, nil
				})

			cleanupCalls := 0
			var capturedRemoved []blkid.DeviceInfo
			patches.ApplyFunc(volume.CleanupLocalVolumeCR,
				func(_ context.Context, _ *k8s.Client, _ string, _ string, _ *meshstorv1.MeshStorVolume, removed []blkid.DeviceInfo) (bool, error) {
					cleanupCalls++
					capturedRemoved = append([]blkid.DeviceInfo(nil), removed...)

					return true, nil
				})

			volumeCRs := []meshstorv1.MeshStorVolume{vol}
			reconciler.ProcessDeletingPartitions(context.Background(), nil, nodeID, &volumelock.Map{}, volumeCRs)

			if testCase.wantCleanupCall {
				assert.Equal(t, 1, cleanupCalls, "CleanupLocalVolumeCR must garbage-collect the empty Deleting CR")
				assert.Empty(t, capturedRemoved, "no partitions to remove when the CR is already empty")
			} else {
				assert.Equal(t, 0, cleanupCalls, "CleanupLocalVolumeCR must not touch this CR")
			}
		})
	}
}
