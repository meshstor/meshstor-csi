// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package reconciler_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/stretchr/testify/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/reconciler"
	"github.com/meshstor/meshstor-csi/internal/volume"
	"github.com/meshstor/meshstor-csi/internal/volumeid"
	"github.com/meshstor/meshstor-csi/internal/volumelock"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/pkg/goparted"
)

var errRemoveFailed = errors.New("remove failed")

var errListFailed = errors.New("list node devices failed")

// patchNoSplitBrain lets every erase through the split-brain hold, for the
// tests whose nil client the real hold cannot read.
func patchNoSplitBrain(patches *gomonkey.Patches) {
	patches.ApplyFunc(volume.HoldSplitBrainCopy,
		func(_ context.Context, _ volume.SplitBrainClient, _ string, _ string, _ *blkid.DeviceInfo) bool {
			return false
		})
}

// TestProcessDeletingPartitions covers the reachable outcomes for a single
// CR row in StateDeleting on the local node, including the settle-delay
// gate that protects against transient sysfs gaps after a sibling partition
// is created, and the unreadable-identity gate that keeps a CR-only cleanup
// from erasing an entry whose partition may still be on disk, unidentified.
//
//nolint:paralleltest,funlen,maintidx // gomonkey patches package-level functions; table-driven test is inherently long
func TestProcessDeletingPartitions(t *testing.T) {
	const nodeID = "node-a"
	const volName = "vol-delete"

	// Two ages used by the table: "stale" sits well past the 30s settle
	// delay so CR-only cleanup is allowed; "fresh" sits inside the window
	// so cleanup must be deferred to a later tick.
	staleUpdatedAt := &metav1.Time{Time: time.Now().Add(-2 * time.Minute)}
	freshUpdatedAt := &metav1.Time{Time: time.Now()}
	// Deleting for longer than a Missing member is held (the default
	// memberMissingTimeout, 15 minutes).
	expiredUpdatedAt := &metav1.Time{Time: time.Now().Add(-20 * time.Minute)}

	// The Deleting entry's partition as FindPartitionsByVolumeID returns it
	// when its identity is readable.
	identifiedPartition := blkid.DeviceInfo{Name: "nvme0n1p5", ParentName: "nvme0n1", DeviceType: blkid.TypePartition, DeviceTransport: blkid.TransportNVME, PartitionUUID: "uuid-A"}
	// A local partition whose identity could not be read this scan: blank
	// PartitionUUID, so FindPartitionsByVolumeID cannot attribute it. It may
	// be the Deleting entry's partition or an unrelated one.
	unreadableLocalPartition := blkid.DeviceInfo{Name: "nvme1n1p3", ParentName: "nvme1n1", DeviceType: blkid.TypePartition, DeviceTransport: blkid.TransportNVME, MediaUnreadable: true}
	// Unreadable devices that can never be a local Deleting entry's partition.
	unreadableLocalDisk := blkid.DeviceInfo{Name: "sdb", DeviceType: blkid.TypeDisk, MediaUnreadable: true}
	unreadableMDArray := blkid.DeviceInfo{Name: "md127", DeviceType: blkid.TypeMD, MediaUnreadable: true}
	unreadableRemoteNamespace := blkid.DeviceInfo{Name: "nvme3n1", DeviceType: blkid.TypeDisk, DeviceTransport: blkid.TransportNVMEoF, PartitionUUID: "uuid-R", MediaUnreadable: true}
	unreadableRemotePartition := blkid.DeviceInfo{Name: "nvme3n1p1", ParentName: "nvme3n1", DeviceType: blkid.TypePartition, DeviceTransport: blkid.TransportNVMEoF, MediaUnreadable: true}

	tests := []struct {
		name                    string
		updatedAt               *metav1.Time
		kernelPartitions        []blkid.DeviceInfo
		devices                 []blkid.DeviceInfo
		removeReturns           error
		hold                    bool
		wantRemoveCalled        bool
		wantCleanupRemovedUUIDs []string
	}{
		{
			name:                    "kernel_present_removes_and_cleans",
			updatedAt:               staleUpdatedAt,
			kernelPartitions:        []blkid.DeviceInfo{identifiedPartition},
			devices:                 []blkid.DeviceInfo{identifiedPartition},
			removeReturns:           nil,
			wantRemoveCalled:        true,
			wantCleanupRemovedUUIDs: []string{"uuid-A"},
		},
		{
			name:                    "kernel_present_fresh_still_removes",
			updatedAt:               freshUpdatedAt,
			kernelPartitions:        []blkid.DeviceInfo{identifiedPartition},
			devices:                 []blkid.DeviceInfo{identifiedPartition},
			removeReturns:           nil,
			wantRemoveCalled:        true,
			wantCleanupRemovedUUIDs: []string{"uuid-A"},
		},
		{
			name:                    "kernel_absent_stale_cleans_cr",
			updatedAt:               staleUpdatedAt,
			kernelPartitions:        nil,
			devices:                 nil,
			removeReturns:           nil,
			wantRemoveCalled:        false,
			wantCleanupRemovedUUIDs: []string{"uuid-A"},
		},
		{
			name:                    "kernel_absent_fresh_skips_cleanup",
			updatedAt:               freshUpdatedAt,
			kernelPartitions:        nil,
			devices:                 nil,
			removeReturns:           nil,
			wantRemoveCalled:        false,
			wantCleanupRemovedUUIDs: []string{},
		},
		{
			name:                    "kernel_absent_no_timestamp_cleans_cr",
			updatedAt:               nil,
			kernelPartitions:        nil,
			devices:                 nil,
			removeReturns:           nil,
			wantRemoveCalled:        false,
			wantCleanupRemovedUUIDs: []string{"uuid-A"},
		},
		{
			name:                    "removal_failure_keeps_cr",
			updatedAt:               staleUpdatedAt,
			kernelPartitions:        []blkid.DeviceInfo{identifiedPartition},
			devices:                 []blkid.DeviceInfo{identifiedPartition},
			removeReturns:           errRemoveFailed,
			wantRemoveCalled:        true,
			wantCleanupRemovedUUIDs: []string{},
		},
		{
			// The split-brain hold keeps the partition on disk, so its entry
			// stays for the next pass to judge again.
			name:                    "split_brain_hold_skips_erase_and_cleanup",
			updatedAt:               staleUpdatedAt,
			kernelPartitions:        []blkid.DeviceInfo{identifiedPartition},
			devices:                 []blkid.DeviceInfo{identifiedPartition},
			hold:                    true,
			wantRemoveCalled:        false,
			wantCleanupRemovedUUIDs: []string{},
		},
		{
			// The entry is absent from the UUID map, but a local partition
			// went unidentified this scan: it may be that very partition, and
			// a CR-only cleanup would leak it on disk for good, so cleanup
			// waits for a readable scan while the entry is younger than the
			// member-missing timeout.
			name:                    "kernel_absent_stale_unreadable_local_partition_skips_cleanup",
			updatedAt:               staleUpdatedAt,
			kernelPartitions:        nil,
			devices:                 []blkid.DeviceInfo{unreadableLocalPartition},
			removeReturns:           nil,
			wantRemoveCalled:        false,
			wantCleanupRemovedUUIDs: []string{},
		},
		{
			// Deleting for longer than a Missing member is held, the entry
			// is erased all the same: a hold with no end keeps DeleteVolume
			// and the volume's repair waiting for as long as the drive fails
			// to read, and a partition left behind is meshstor-cleanup's.
			name:                    "kernel_absent_expired_unreadable_local_partition_cleans_cr",
			updatedAt:               expiredUpdatedAt,
			kernelPartitions:        nil,
			devices:                 []blkid.DeviceInfo{unreadableLocalPartition},
			removeReturns:           nil,
			wantRemoveCalled:        false,
			wantCleanupRemovedUUIDs: []string{"uuid-A"},
		},
		{
			// An entry without a timestamp is treated as stale; the
			// unreadable gate still applies to it.
			name:                    "kernel_absent_no_timestamp_unreadable_local_partition_skips_cleanup",
			updatedAt:               nil,
			kernelPartitions:        nil,
			devices:                 []blkid.DeviceInfo{unreadableLocalPartition},
			removeReturns:           nil,
			wantRemoveCalled:        false,
			wantCleanupRemovedUUIDs: []string{},
		},
		{
			// The gate only guards the CR-only path: an entry whose partition
			// IS identified is removed physically as usual, whatever else
			// went unreadable on the node.
			name:                    "kernel_present_unreadable_local_partition_still_removes",
			updatedAt:               staleUpdatedAt,
			kernelPartitions:        []blkid.DeviceInfo{identifiedPartition},
			devices:                 []blkid.DeviceInfo{identifiedPartition, unreadableLocalPartition},
			removeReturns:           nil,
			wantRemoveCalled:        true,
			wantCleanupRemovedUUIDs: []string{"uuid-A"},
		},
		{
			// A whole disk cannot be the Deleting entry's partition, so its
			// unreadable media must not block CR-only cleanup node-wide.
			name:                    "kernel_absent_stale_unreadable_disk_cleans_cr",
			updatedAt:               staleUpdatedAt,
			kernelPartitions:        nil,
			devices:                 []blkid.DeviceInfo{unreadableLocalDisk},
			removeReturns:           nil,
			wantRemoveCalled:        false,
			wantCleanupRemovedUUIDs: []string{"uuid-A"},
		},
		{
			name:                    "kernel_absent_stale_unreadable_md_array_cleans_cr",
			updatedAt:               staleUpdatedAt,
			kernelPartitions:        nil,
			devices:                 []blkid.DeviceInfo{unreadableMDArray},
			removeReturns:           nil,
			wantRemoveCalled:        false,
			wantCleanupRemovedUUIDs: []string{"uuid-A"},
		},
		{
			// A remote NVMe-oF import belongs to another node's entry and
			// keeps its sysfs nguid; its unreadable media cannot hide a local
			// Deleting entry.
			name:                    "kernel_absent_stale_unreadable_remote_namespace_cleans_cr",
			updatedAt:               staleUpdatedAt,
			kernelPartitions:        nil,
			devices:                 []blkid.DeviceInfo{unreadableRemoteNamespace},
			removeReturns:           nil,
			wantRemoveCalled:        false,
			wantCleanupRemovedUUIDs: []string{"uuid-A"},
		},
		{
			// Even a partition-typed device is out of scope when it sits on
			// the NVMe-oF transport: the gate is local partitions only.
			name:                    "kernel_absent_stale_unreadable_remote_partition_cleans_cr",
			updatedAt:               staleUpdatedAt,
			kernelPartitions:        nil,
			devices:                 []blkid.DeviceInfo{unreadableRemotePartition},
			removeReturns:           nil,
			wantRemoveCalled:        false,
			wantCleanupRemovedUUIDs: []string{"uuid-A"},
		},
		{
			// A readable local partition of some other volume proves nothing
			// about the Deleting entry: it does not block cleanup.
			name:                    "kernel_absent_stale_readable_other_partition_cleans_cr",
			updatedAt:               staleUpdatedAt,
			kernelPartitions:        nil,
			devices:                 []blkid.DeviceInfo{{Name: "nvme1n1p3", ParentName: "nvme1n1", DeviceType: blkid.TypePartition, DeviceTransport: blkid.TransportNVME, PartitionUUID: "uuid-Z"}},
			removeReturns:           nil,
			wantRemoveCalled:        false,
			wantCleanupRemovedUUIDs: []string{"uuid-A"},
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
			patches.ApplyFunc(devicecache.GetDevices,
				func(_ context.Context) ([]blkid.DeviceInfo, error) {
					return testCase.devices, nil
				})
			patches.ApplyFunc(volume.HoldSplitBrainCopy,
				func(_ context.Context, _ volume.SplitBrainClient, _ string, _ string, _ *blkid.DeviceInfo) bool {
					return testCase.hold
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
			patchNoSplitBrain(patches)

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

// TestProcessDeletingPartitionsGPTGone covers the reap gate for a Deleting
// partition whose parent disk has lost its GPT. The entry is reaped only when
// RemoveLocalPartition returns ErrDiskNotGPT AND the parent disk's
// MeshStorNodeDevice CR is absent (the device scan prunes it for a GPT-less
// disk). A transient torn read (msnd still present), a non-GPT error, or a
// failed device list must keep the CR entry — fail closed.
//
//nolint:paralleltest,funlen // gomonkey patches package-level functions; table-driven test is inherently long
func TestProcessDeletingPartitionsGPTGone(t *testing.T) {
	const nodeID = "node-a"
	const volName = "vol-gpt-gone"
	staleUpdatedAt := &metav1.Time{Time: time.Now().Add(-2 * time.Minute)}

	tests := []struct {
		name                string
		removeReturns       error
		nodeDevices         map[string]meshstorv1.MeshStorNodeDevice
		nodeDevicesErr      error
		wantReaped          bool
		wantInvalidateCalls int
	}{
		{
			name:                "gpt_gone_and_msnd_absent_reaps",
			removeReturns:       goparted.ErrDiskNotGPT,
			nodeDevices:         map[string]meshstorv1.MeshStorNodeDevice{},
			wantReaped:          true,
			wantInvalidateCalls: 1,
		},
		{
			name:                "gpt_gone_but_msnd_present_keeps_cr",
			removeReturns:       goparted.ErrDiskNotGPT,
			nodeDevices:         map[string]meshstorv1.MeshStorNodeDevice{"node-a-nvme0n1": {}},
			wantReaped:          false,
			wantInvalidateCalls: 0,
		},
		{
			name:                "in_use_with_msnd_absent_keeps_cr",
			removeReturns:       goparted.ErrPartitionInUse,
			nodeDevices:         map[string]meshstorv1.MeshStorNodeDevice{},
			wantReaped:          false,
			wantInvalidateCalls: 0,
		},
		{
			name:                "gpt_gone_but_list_error_keeps_cr",
			removeReturns:       goparted.ErrDiskNotGPT,
			nodeDevices:         nil,
			nodeDevicesErr:      errListFailed,
			wantReaped:          false,
			wantInvalidateCalls: 0,
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			deletingRow := meshstorv1.MeshStorVolumePartition{
				NodeID:        nodeID,
				PartitionUUID: "uuid-A",
				State:         k8s.StateDeleting,
				UpdatedAt:     staleUpdatedAt,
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
					return []blkid.DeviceInfo{{Name: "nvme0n1p5", ParentName: "nvme0n1", PartitionUUID: "uuid-A"}}, nil
				})
			patchNoSplitBrain(patches)

			patches.ApplyFunc(volume.RemoveLocalPartition,
				func(_ context.Context, _ *blkid.DeviceInfo, _ string, _ *meshstorv1.MeshStorVolume) error {
					return testCase.removeReturns
				})

			patches.ApplyMethodFunc(&k8s.Client{}, "ListNodeDevices",
				func(_ context.Context) (map[string]meshstorv1.MeshStorNodeDevice, error) {
					return testCase.nodeDevices, testCase.nodeDevicesErr
				})

			invalidateCalls := 0
			patches.ApplyFunc(devicecache.Invalidate, func(_ context.Context) {
				invalidateCalls++
			})

			var capturedRemoved []blkid.DeviceInfo
			patches.ApplyFunc(volume.CleanupLocalVolumeCR,
				func(_ context.Context, _ *k8s.Client, _ string, _ string, _ *meshstorv1.MeshStorVolume, removed []blkid.DeviceInfo) (bool, error) {
					capturedRemoved = append([]blkid.DeviceInfo(nil), removed...)

					return false, nil
				})

			volumeCRs := []meshstorv1.MeshStorVolume{vol}
			reconciler.ProcessDeletingPartitions(context.Background(), &k8s.Client{}, nodeID, &volumelock.Map{}, volumeCRs)

			gotUUIDs := make([]string, 0, len(capturedRemoved))
			for _, p := range capturedRemoved {
				gotUUIDs = append(gotUUIDs, p.PartitionUUID)
			}
			if testCase.wantReaped {
				assert.ElementsMatch(t, []string{"uuid-A"}, gotUUIDs, "reaped partition handed to CleanupLocalVolumeCR")
			} else {
				assert.Empty(t, gotUUIDs, "partition must not be reaped")
			}
			assert.Equal(t, testCase.wantInvalidateCalls, invalidateCalls, "devicecache.Invalidate call count")
		})
	}
}

// TestProcessDeletingPartitionsUnreadableTicks drives one Deleting entry
// through consecutive reconciler ticks whose device scans differ in
// readability. The unreadable gate is a per-tick decision: a skipped tick
// leaves the CR entry untouched, so a later readable tick removes the partition
// physically (or, if it truly is gone, cleans the CR) exactly as if the hiccup
// had never happened. While the identity stays unreadable the entry is never
// CR-cleaned: that leaves the PV Terminating rather than leaking the partition,
// which nothing automatic reclaims once its CR entry is gone.
//
//nolint:paralleltest,funlen // gomonkey patches package-level functions; table-driven test is inherently long
func TestProcessDeletingPartitionsUnreadableTicks(t *testing.T) {
	const nodeID = "node-a"
	const volName = "vol-delete-ticks"
	staleUpdatedAt := &metav1.Time{Time: time.Now().Add(-2 * time.Minute)}

	identifiedPartition := blkid.DeviceInfo{Name: "nvme0n1p5", ParentName: "nvme0n1", DeviceType: blkid.TypePartition, DeviceTransport: blkid.TransportNVME, PartitionUUID: "uuid-A"}
	// The same partition as the scan sees it while its identity is unreadable:
	// blank PartitionUUID, so FindPartitionsByVolumeID drops it.
	unidentifiedPartition := blkid.DeviceInfo{Name: "nvme0n1p5", ParentName: "nvme0n1", DeviceType: blkid.TypePartition, DeviceTransport: blkid.TransportNVME, MediaUnreadable: true}
	// An unrelated local partition, unidentified on one tick and readable on
	// the next.
	otherUnidentifiedPartition := blkid.DeviceInfo{Name: "nvme1n1p3", ParentName: "nvme1n1", DeviceType: blkid.TypePartition, DeviceTransport: blkid.TransportNVME, MediaUnreadable: true}
	otherIdentifiedPartition := blkid.DeviceInfo{Name: "nvme1n1p3", ParentName: "nvme1n1", DeviceType: blkid.TypePartition, DeviceTransport: blkid.TransportNVME, PartitionUUID: "uuid-Z"}

	type tick struct {
		kernelPartitions []blkid.DeviceInfo
		devices          []blkid.DeviceInfo
	}
	tests := []struct {
		name                    string
		ticks                   []tick
		wantRemoveCalls         int
		wantCleanupRemovedUUIDs [][]string
	}{
		{
			// Tick 1: the partition is on disk but unidentified — skip. Tick 2:
			// readable again — removed physically and CR-cleaned.
			name: "unreadable_then_readable_removes_on_second_tick",
			ticks: []tick{
				{kernelPartitions: nil, devices: []blkid.DeviceInfo{unidentifiedPartition}},
				{kernelPartitions: []blkid.DeviceInfo{identifiedPartition}, devices: []blkid.DeviceInfo{identifiedPartition}},
			},
			wantRemoveCalls:         1,
			wantCleanupRemovedUUIDs: [][]string{{}, {"uuid-A"}},
		},
		{
			// Tick 1: an unrelated local partition is unidentified — skip
			// (it might have been ours). Tick 2: everything readable and the
			// entry's partition really is gone — CR-only cleanup proceeds.
			name: "unreadable_then_readable_absent_cleans_cr_on_second_tick",
			ticks: []tick{
				{kernelPartitions: nil, devices: []blkid.DeviceInfo{otherUnidentifiedPartition}},
				{kernelPartitions: nil, devices: []blkid.DeviceInfo{otherIdentifiedPartition}},
			},
			wantRemoveCalls:         0,
			wantCleanupRemovedUUIDs: [][]string{{}, {"uuid-A"}},
		},
		{
			// A persistently unreadable local partition holds the entry on
			// every tick: fail closed until the media reads back or the
			// operator intervenes.
			name: "persistently_unreadable_never_cleans_cr",
			ticks: []tick{
				{kernelPartitions: nil, devices: []blkid.DeviceInfo{unidentifiedPartition}},
				{kernelPartitions: nil, devices: []blkid.DeviceInfo{unidentifiedPartition}},
				{kernelPartitions: nil, devices: []blkid.DeviceInfo{unidentifiedPartition}},
			},
			wantRemoveCalls:         0,
			wantCleanupRemovedUUIDs: [][]string{{}, {}, {}},
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			deletingRow := meshstorv1.MeshStorVolumePartition{
				NodeID:        nodeID,
				PartitionUUID: "uuid-A",
				State:         k8s.StateDeleting,
				UpdatedAt:     staleUpdatedAt,
			}
			vol := meshstorv1.MeshStorVolume{
				Status: meshstorv1.MeshStorVolumeStatus{
					Partitions: []meshstorv1.MeshStorVolumePartition{deletingRow},
				},
			}
			vol.Name = volName

			patches := gomonkey.NewPatches()
			t.Cleanup(patches.Reset)

			var current tick
			patches.ApplyFunc(volumeid.FindPartitionsByVolumeID,
				func(_ context.Context, _ string) ([]blkid.DeviceInfo, error) {
					return current.kernelPartitions, nil
				})
			patches.ApplyFunc(devicecache.GetDevices,
				func(_ context.Context) ([]blkid.DeviceInfo, error) {
					return current.devices, nil
				})
			patchNoSplitBrain(patches)

			removeCalls := 0
			patches.ApplyFunc(volume.RemoveLocalPartition,
				func(_ context.Context, _ *blkid.DeviceInfo, _ string, _ *meshstorv1.MeshStorVolume) error {
					removeCalls++
					return nil
				})

			var capturedRemoved [][]string
			patches.ApplyFunc(volume.CleanupLocalVolumeCR,
				func(_ context.Context, _ *k8s.Client, _ string, _ string, _ *meshstorv1.MeshStorVolume, removed []blkid.DeviceInfo) (bool, error) {
					uuids := make([]string, 0, len(removed))
					for _, p := range removed {
						uuids = append(uuids, p.PartitionUUID)
					}
					capturedRemoved = append(capturedRemoved, uuids)

					return false, nil
				})

			for _, current = range testCase.ticks {
				// The CR entry survives a skipped tick untouched, so every tick
				// starts from the same Deleting row.
				volumeCRs := []meshstorv1.MeshStorVolume{vol}
				reconciler.ProcessDeletingPartitions(context.Background(), nil, nodeID, &volumelock.Map{}, volumeCRs)
			}

			assert.Equal(t, testCase.wantRemoveCalls, removeCalls, "RemoveLocalPartition call count across ticks")
			assert.Equal(t, testCase.wantCleanupRemovedUUIDs, capturedRemoved, "UUIDs handed to CleanupLocalVolumeCR per tick")
		})
	}
}

// TestProcessDeletingPartitionsUnreadableScan runs the real
// FindPartitionsByVolumeID over a preloaded device cache — the same scan the
// unreadable gate reads — instead of patching it: a meshstor-shaped Deleting
// entry whose on-disk partition carries a blank identity this scan is invisible
// to the UUID lookup, and the gate must keep the entry rather than erase it.
// The control case makes the same partition readable and expects the physical
// removal.
//
//nolint:paralleltest,funlen // gomonkey patches package-level functions; table-driven test is inherently long
func TestProcessDeletingPartitionsUnreadableScan(t *testing.T) {
	const nodeID = "node-a"
	const volName = "pvc-00b37c01-6223-44a4-9b2a-07d927c803a7"
	const partitionUUID = "77777701-aaaa-44a4-9b2a-07d927c803a7"
	staleUpdatedAt := &metav1.Time{Time: time.Now().Add(-2 * time.Minute)}

	tests := []struct {
		name                    string
		devices                 []blkid.DeviceInfo
		wantRemoveCalled        bool
		wantCleanupRemovedUUIDs []string
	}{
		{
			name: "unreadable_partition_holds_entry",
			devices: []blkid.DeviceInfo{
				{Name: "nvme0n1", DeviceType: blkid.TypeDisk, DeviceTransport: blkid.TransportNVME},
				{Name: "nvme0n1p1", ParentName: "nvme0n1", DeviceType: blkid.TypePartition, DeviceTransport: blkid.TransportNVME, MediaUnreadable: true},
			},
			wantRemoveCalled:        false,
			wantCleanupRemovedUUIDs: []string{},
		},
		{
			name: "readable_partition_is_removed",
			devices: []blkid.DeviceInfo{
				{Name: "nvme0n1", DeviceType: blkid.TypeDisk, DeviceTransport: blkid.TransportNVME},
				{Name: "nvme0n1p1", ParentName: "nvme0n1", DeviceType: blkid.TypePartition, DeviceTransport: blkid.TransportNVME, PartitionUUID: partitionUUID},
			},
			wantRemoveCalled:        true,
			wantCleanupRemovedUUIDs: []string{partitionUUID},
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			deletingRow := meshstorv1.MeshStorVolumePartition{
				NodeID:        nodeID,
				PartitionUUID: partitionUUID,
				State:         k8s.StateDeleting,
				UpdatedAt:     staleUpdatedAt,
			}
			vol := meshstorv1.MeshStorVolume{
				Status: meshstorv1.MeshStorVolumeStatus{
					Partitions: []meshstorv1.MeshStorVolumePartition{deletingRow},
				},
			}
			vol.Name = volName

			patches := gomonkey.NewPatches()
			t.Cleanup(patches.Reset)
			patchNoSplitBrain(patches)

			removeCalls := 0
			patches.ApplyFunc(volume.RemoveLocalPartition,
				func(_ context.Context, _ *blkid.DeviceInfo, _ string, _ *meshstorv1.MeshStorVolume) error {
					removeCalls++
					return nil
				})

			var capturedRemoved []blkid.DeviceInfo
			patches.ApplyFunc(volume.CleanupLocalVolumeCR,
				func(_ context.Context, _ *k8s.Client, _ string, _ string, _ *meshstorv1.MeshStorVolume, removed []blkid.DeviceInfo) (bool, error) {
					capturedRemoved = append([]blkid.DeviceInfo(nil), removed...)

					return false, nil
				})

			ctx := devicecache.NewContext(context.Background())
			devicecache.Preload(ctx, testCase.devices)

			volumeCRs := []meshstorv1.MeshStorVolume{vol}
			reconciler.ProcessDeletingPartitions(ctx, nil, nodeID, &volumelock.Map{}, volumeCRs)

			if testCase.wantRemoveCalled {
				assert.Equal(t, 1, removeCalls, "RemoveLocalPartition call count")
			} else {
				assert.Equal(t, 0, removeCalls, "RemoveLocalPartition must not be called")
			}
			gotUUIDs := make([]string, 0, len(capturedRemoved))
			for _, p := range capturedRemoved {
				gotUUIDs = append(gotUUIDs, p.PartitionUUID)
			}
			assert.ElementsMatch(t, testCase.wantCleanupRemovedUUIDs, gotUUIDs, "UUIDs handed to CleanupLocalVolumeCR")
		})
	}
}

// The partitions of the quarantine tests: u1 (quarantinedUUID) is the one a
// record names, the other two are ordinary copies on node-a and node-b.
const (
	quarantineNodeA      = "node-a"
	quarantineNodeB      = "node-b"
	quarantineVolumeName = "pvc-0000dddd-dddd-4dd4-9dd2-07d927c803a7"
	quarantinedUUID      = "77777701-a1a1-4dd4-9dd2-07d927c803a7"
	siblingUUID          = "77777702-b2b2-4dd4-9dd2-07d927c803a7"
	otherNodeUUID        = "77777701-c3c3-4dd4-9dd2-07d927c803a7"
)

// localPartition is a readable partition on one of node-a's disks.
func localPartition(deviceName string, partitionUUID string) blkid.DeviceInfo {
	return blkid.DeviceInfo{Name: deviceName + "p1", ParentName: deviceName, DeviceType: blkid.TypePartition, DeviceTransport: blkid.TransportNVME, PartitionUUID: partitionUUID}
}

// quarantineVolume builds the volume of the quarantine tests.
func quarantineVolume(phase string, entries []meshstorv1.MeshStorVolumePartition, records ...meshstorv1.MeshStorVolumePartition) meshstorv1.MeshStorVolume {
	volumeCR := meshstorv1.MeshStorVolume{
		Status: meshstorv1.MeshStorVolumeStatus{Phase: phase, Partitions: entries, QuarantinedPartitions: records},
	}
	volumeCR.Name = quarantineVolumeName

	return volumeCR
}

func deletingEntry(nodeID string, partitionUUID string, age time.Duration) meshstorv1.MeshStorVolumePartition {
	return meshstorv1.MeshStorVolumePartition{NodeID: nodeID, PartitionUUID: partitionUUID, State: k8s.StateDeleting, UpdatedAt: &metav1.Time{Time: time.Now().Add(-age)}}
}

// quarantineRecord is nodeID's record of u1, quarantined an hour ago.
func quarantineRecord(nodeID string) meshstorv1.MeshStorVolumePartition {
	return meshstorv1.MeshStorVolumePartition{
		NodeID: nodeID, PartitionUUID: quarantinedUUID, State: k8s.StateSplitBrain, UpdatedAt: &metav1.Time{Time: time.Now().Add(-time.Hour)},
	}
}

// quarantineCalls records what ProcessDeletingPartitions erased and handed the reap.
type quarantineCalls struct {
	erased         []string
	cleanupRemoved [][]string
}

// stubQuarantineErase patches the scan, the physical erase and the reap. The
// erase runs the real RemoveLocalPartition down to goparted.RemovePartition, so
// its CR match is part of what is tested.
func stubQuarantineErase(t *testing.T, patches *gomonkey.Patches, kernelPartitions []blkid.DeviceInfo, devices []blkid.DeviceInfo) *quarantineCalls {
	t.Helper()
	calls := &quarantineCalls{}
	patches.ApplyFunc(volumeid.FindPartitionsByVolumeID,
		func(_ context.Context, _ string) ([]blkid.DeviceInfo, error) { return kernelPartitions, nil })
	patches.ApplyFunc(devicecache.GetDevices,
		func(_ context.Context) ([]blkid.DeviceInfo, error) { return devices, nil })
	patches.ApplyFunc(goparted.RemovePartition, func(_ context.Context, partition *blkid.DeviceInfo) error {
		calls.erased = append(calls.erased, partition.PartitionUUID)

		return nil
	})
	patches.ApplyFunc(volume.CleanupLocalVolumeCR,
		func(_ context.Context, _ *k8s.Client, _ string, _ string, _ *meshstorv1.MeshStorVolume, removed []blkid.DeviceInfo) (bool, error) {
			partitionUUIDs := make([]string, 0, len(removed))
			for _, partition := range removed {
				partitionUUIDs = append(partitionUUIDs, partition.PartitionUUID)
			}
			calls.cleanupRemoved = append(calls.cleanupRemoved, partitionUUIDs)

			return false, nil
		})

	return calls
}

// patchFreshVolume makes the real HoldSplitBrainCopy read volumeCR as the
// fresh msvol and records each quarantine move it asks for.
func patchFreshVolume(patches *gomonkey.Patches, volumeCR meshstorv1.MeshStorVolume) *[]string {
	moves := &[]string{}
	patches.ApplyMethodFunc(&k8s.Client{}, "GetVolume", func(_ context.Context, _ string) (*meshstorv1.MeshStorVolume, error) {
		return volumeCR.DeepCopy(), nil
	})
	patches.ApplyMethodFunc(&k8s.Client{}, "QuarantineVolumePartition",
		func(_ context.Context, _ string, nodeID string, partitionUUID string) (bool, error) {
			*moves = append(*moves, nodeID+"/"+partitionUUID)

			return false, nil
		})

	return moves
}

// A held partition keeps only its own entry: the pass still erases the
// volume's other Deleting partitions.
//
//nolint:paralleltest // gomonkey patches package-level functions
func TestProcessDeletingPartitions_HeldPartitionDoesNotBlockSiblings(t *testing.T) {
	volumeCR := quarantineVolume(k8s.PhaseSynced, []meshstorv1.MeshStorVolumePartition{
		deletingEntry(quarantineNodeA, quarantinedUUID, 2*time.Minute),
		deletingEntry(quarantineNodeA, siblingUUID, 2*time.Minute),
	})
	held := localPartition("nvme0n1", quarantinedUUID)
	sibling := localPartition("nvme1n1", siblingUUID)

	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	calls := stubQuarantineErase(t, patches, []blkid.DeviceInfo{held, sibling}, []blkid.DeviceInfo{held, sibling})
	patches.ApplyFunc(volume.HoldSplitBrainCopy,
		func(_ context.Context, _ volume.SplitBrainClient, _ string, _ string, partition *blkid.DeviceInfo) bool {
			return partition.PartitionUUID == quarantinedUUID
		})

	reconciler.ProcessDeletingPartitions(context.Background(), &k8s.Client{}, quarantineNodeA, &volumelock.Map{}, []meshstorv1.MeshStorVolume{volumeCR})

	assert.Equal(t, []string{siblingUUID}, calls.erased, "only the partition the hold let through is erased")
	assert.Equal(t, [][]string{{siblingUUID}}, calls.cleanupRemoved, "only the erased partition's entry is reaped")
}

// A Deleting entry in the pass's snapshot whose partition was quarantined
// since (the fresh msvol holds its record instead) is never erased while the
// PVC lives: the real hold reads the record.
//
//nolint:paralleltest // gomonkey patches package-level functions
func TestProcessDeletingPartitions_StaleDeletingOfQuarantinedIsNotErased(t *testing.T) {
	otherEntry := meshstorv1.MeshStorVolumePartition{NodeID: quarantineNodeB, PartitionUUID: otherNodeUUID, State: k8s.StateSynced}
	snapshotCR := quarantineVolume(k8s.PhaseSynced, []meshstorv1.MeshStorVolumePartition{deletingEntry(quarantineNodeA, quarantinedUUID, 2*time.Minute), otherEntry})
	freshCR := quarantineVolume(k8s.PhaseSynced, []meshstorv1.MeshStorVolumePartition{otherEntry}, quarantineRecord(quarantineNodeA))
	partition := localPartition("nvme0n1", quarantinedUUID)

	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	calls := stubQuarantineErase(t, patches, []blkid.DeviceInfo{partition}, []blkid.DeviceInfo{partition})
	moves := patchFreshVolume(patches, freshCR)

	reconciler.ProcessDeletingPartitions(context.Background(), &k8s.Client{}, quarantineNodeA, &volumelock.Map{}, []meshstorv1.MeshStorVolume{snapshotCR})

	assert.Empty(t, calls.erased, "goparted.RemovePartition must never run on a quarantined partition")
	assert.Empty(t, *moves, "a quarantined partition is held without a move")
	assert.Equal(t, [][]string{{}}, calls.cleanupRemoved, "the held entry is not reaped as erased")
}

// DeleteVolume erases this node's quarantined partition, unchecked, and hands
// its UUID to the reap, which drops the record with the entries.
//
//nolint:paralleltest // gomonkey patches package-level functions
func TestProcessDeletingPartitions_VolumeDeletingErasesQuarantined(t *testing.T) {
	volumeCR := quarantineVolume(k8s.PhaseDeleting,
		[]meshstorv1.MeshStorVolumePartition{deletingEntry(quarantineNodeB, otherNodeUUID, 2*time.Minute)},
		quarantineRecord(quarantineNodeA),
	)
	partition := localPartition("nvme0n1", quarantinedUUID)

	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	calls := stubQuarantineErase(t, patches, []blkid.DeviceInfo{partition}, []blkid.DeviceInfo{partition})
	moves := patchFreshVolume(patches, volumeCR)

	reconciler.ProcessDeletingPartitions(context.Background(), &k8s.Client{}, quarantineNodeA, &volumelock.Map{}, []meshstorv1.MeshStorVolume{volumeCR})

	assert.Equal(t, []string{quarantinedUUID}, calls.erased, "the quarantined partition is erased under DeleteVolume")
	assert.Empty(t, *moves, "nothing is quarantined under DeleteVolume")
	assert.Equal(t, [][]string{{quarantinedUUID}}, calls.cleanupRemoved, "the reap gets the erased UUID")
}

// A record whose partition is gone from the disk is aged by the volume's
// newest Deleting stamp (DeleteVolume's), like a Deleting entry: it waits out
// the settle delay, and an unidentified local partition holds it up to
// memberMissingTimeout.
//
//nolint:paralleltest,funlen // gomonkey patches package-level functions; table-driven test is inherently long
func TestProcessDeletingPartitions_VolumeDeletingDropsAbsentRecord(t *testing.T) {
	unidentified := blkid.DeviceInfo{Name: "nvme1n1p3", ParentName: "nvme1n1", DeviceType: blkid.TypePartition, DeviceTransport: blkid.TransportNVME, MediaUnreadable: true}
	tests := []struct {
		name         string
		deletingAges []time.Duration
		devices      []blkid.DeviceInfo
		wantRemoved  bool
	}{
		{name: "stale_stamp_removes_the_record", deletingAges: []time.Duration{2 * time.Minute}, wantRemoved: true},
		{name: "fresh_stamp_keeps_the_record", deletingAges: []time.Duration{10 * time.Second}, wantRemoved: false},
		// An entry Deleting long before DeleteVolume keeps its old stamp; the
		// settle delay still runs from DeleteVolume's stamp.
		{name: "newest_stamp_ages_the_record", deletingAges: []time.Duration{2 * time.Hour, 10 * time.Second}, wantRemoved: false},
		{name: "unidentified_partition_holds_a_young_record", deletingAges: []time.Duration{2 * time.Minute}, devices: []blkid.DeviceInfo{unidentified}, wantRemoved: false},
		{name: "unidentified_partition_hold_ends_at_member_missing_timeout", deletingAges: []time.Duration{20 * time.Minute}, devices: []blkid.DeviceInfo{unidentified}, wantRemoved: true},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			entries := make([]meshstorv1.MeshStorVolumePartition, 0, len(testCase.deletingAges))
			for index, age := range testCase.deletingAges {
				entries = append(entries, deletingEntry(quarantineNodeB, fmt.Sprintf("7777770%d-c3c3-4dd4-9dd2-07d927c803a7", index+1), age))
			}
			volumeCR := quarantineVolume(k8s.PhaseDeleting, entries, quarantineRecord(quarantineNodeA))

			patches := gomonkey.NewPatches()
			t.Cleanup(patches.Reset)
			calls := stubQuarantineErase(t, patches, nil, testCase.devices)
			patchNoSplitBrain(patches)

			reconciler.ProcessDeletingPartitions(context.Background(), &k8s.Client{}, quarantineNodeA, &volumelock.Map{}, []meshstorv1.MeshStorVolume{volumeCR})

			assert.Empty(t, calls.erased, "nothing is on the disk to erase")
			if testCase.wantRemoved {
				assert.Equal(t, [][]string{{quarantinedUUID}}, calls.cleanupRemoved, "the reap gets the absent partition's UUID")
			} else {
				assert.Equal(t, [][]string{{}}, calls.cleanupRemoved, "the record is kept this pass")
			}
		})
	}
}

// A record whose disk lost its GPT and its msnd is reaped like a Deleting
// entry, so a dead drive cannot keep the msvol forever.
//
//nolint:paralleltest // gomonkey patches package-level functions
func TestProcessDeletingPartitions_RecordOnGoneGPTIsReaped(t *testing.T) {
	volumeCR := quarantineVolume(k8s.PhaseDeleting,
		[]meshstorv1.MeshStorVolumePartition{deletingEntry(quarantineNodeB, otherNodeUUID, 2*time.Minute)},
		quarantineRecord(quarantineNodeA),
	)
	partition := localPartition("nvme0n1", quarantinedUUID)

	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	calls := stubQuarantineErase(t, patches, []blkid.DeviceInfo{partition}, []blkid.DeviceInfo{partition})
	patchNoSplitBrain(patches)
	patches.ApplyFunc(volume.RemoveLocalPartition, func(_ context.Context, _ *blkid.DeviceInfo, _ string, _ *meshstorv1.MeshStorVolume) error {
		return goparted.ErrDiskNotGPT
	})
	patches.ApplyMethodFunc(&k8s.Client{}, "ListNodeDevices", func(_ context.Context) (map[string]meshstorv1.MeshStorNodeDevice, error) {
		return map[string]meshstorv1.MeshStorNodeDevice{}, nil
	})

	reconciler.ProcessDeletingPartitions(context.Background(), &k8s.Client{}, quarantineNodeA, &volumelock.Map{}, []meshstorv1.MeshStorVolume{volumeCR})

	assert.Equal(t, [][]string{{quarantinedUUID}}, calls.cleanupRemoved, "the record on a disk without GPT and msnd is reaped")
}

// Another node's record is that node's to erase: a record is matched by
// (node, UUID), so even a partition of the same UUID here is left alone.
//
//nolint:paralleltest // gomonkey patches package-level functions
func TestProcessDeletingPartitions_RecordOnOtherNodeIsLeftAlone(t *testing.T) {
	volumeCR := quarantineVolume(k8s.PhaseDeleting,
		[]meshstorv1.MeshStorVolumePartition{deletingEntry(quarantineNodeA, siblingUUID, 2*time.Minute)},
		quarantineRecord(quarantineNodeB),
	)
	sameUUID := localPartition("nvme0n1", quarantinedUUID)

	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	calls := stubQuarantineErase(t, patches, []blkid.DeviceInfo{sameUUID}, []blkid.DeviceInfo{sameUUID})
	patchNoSplitBrain(patches)

	reconciler.ProcessDeletingPartitions(context.Background(), &k8s.Client{}, quarantineNodeA, &volumelock.Map{}, []meshstorv1.MeshStorVolume{volumeCR})

	assert.Empty(t, calls.erased, "another node's quarantined UUID is not erased here")
	for _, removed := range calls.cleanupRemoved {
		assert.NotContains(t, removed, quarantinedUUID, "another node's record is not reaped here")
	}
}

// While the PVC lives a record is never erased or dropped by the delete pass,
// whether its partition is on the disk or not.
//
//nolint:paralleltest // gomonkey patches package-level functions
func TestProcessDeletingPartitions_RecordIgnoredOutsideDeleting(t *testing.T) {
	volumeCR := quarantineVolume(k8s.PhaseSynced,
		[]meshstorv1.MeshStorVolumePartition{
			deletingEntry(quarantineNodeA, siblingUUID, 2*time.Minute),
			{NodeID: quarantineNodeB, PartitionUUID: otherNodeUUID, State: k8s.StateSynced},
		},
		quarantineRecord(quarantineNodeA),
	)
	quarantined := localPartition("nvme0n1", quarantinedUUID)

	for _, kernelPartitions := range [][]blkid.DeviceInfo{{quarantined}, nil} {
		patches := gomonkey.NewPatches()
		calls := stubQuarantineErase(t, patches, kernelPartitions, kernelPartitions)
		patchNoSplitBrain(patches)

		reconciler.ProcessDeletingPartitions(context.Background(), &k8s.Client{}, quarantineNodeA, &volumelock.Map{}, []meshstorv1.MeshStorVolume{volumeCR})
		patches.Reset()

		assert.NotContains(t, calls.erased, quarantinedUUID, "a quarantined partition is not erased while the PVC lives")
		for _, removed := range calls.cleanupRemoved {
			assert.NotContains(t, removed, quarantinedUUID, "a record is not reaped while the PVC lives")
		}
	}
}
