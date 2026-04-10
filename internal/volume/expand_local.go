// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume

import (
	"context"
	"slices"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/mdraid"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/pkg/csilog"
	"github.com/meshstor/meshstor-csi/pkg/goparted"
)

// AllPartitionsExpanded returns true when the volume CR contains at least
// numberOfCopies * drivesPerCopy partitions whose SizeBytes >= the per-partition
// target (CapacityBytes / DrivesPerCopy). Only active partitions are counted —
// those in a mountable state excluding Replacing (being phased out). This
// count-based check tolerates leftover undersized partitions from prior
// expansion cycles.
func AllPartitionsExpanded(volumeCR *meshstorv1.MeshStorVolume) bool {
	partitionSize := k8s.PartitionSizeBytes(volumeCR.Spec.CapacityBytes, volumeCR.Spec.DrivesPerCopy)
	expectedCount := volumeCR.Spec.NumberOfCopies * max(volumeCR.Spec.DrivesPerCopy, 1)
	expandedCount := 0

	for _, partition := range volumeCR.Status.Partitions {
		if !slices.Contains(k8s.MountablePartitionStates, partition.State) || partition.State == k8s.StateReplacing {
			continue
		}
		if partition.SizeBytes >= partitionSize {
			expandedCount++
		}
	}

	return expandedCount >= expectedCount
}

// countResizedPartitions returns how many partitions in the slice have
// Size >= targetSize.
func countResizedPartitions(partitions []blkid.DeviceInfo, targetSize uint64) int {
	count := 0
	for _, p := range partitions {
		if p.Size >= targetSize {
			count++
		}
	}

	return count
}

// filterMDMembers returns the subset of partitions that are members of the
// given MD device (present in mdDevice.MDMembers by name).
func filterMDMembers(partitions []blkid.DeviceInfo, mdDevice *blkid.DeviceInfo) []blkid.DeviceInfo {
	var members []blkid.DeviceInfo
	for _, p := range partitions {
		if _, ok := mdDevice.MDMembers[p.Name]; ok {
			members = append(members, p)
		}
	}

	return members
}

// isMemberInReplacementOperation returns true if the MD member state indicates
// that a replacement operation is in progress — either the member is being
// replaced (want_replacement) or it is a new replacement member syncing in
// (spare,replacement).
func isMemberInReplacementOperation(mdState string) bool {
	return mdraid.IsMemberBeingReplaced(mdState) || mdraid.IsUnsyncedReplacementMember(mdState)
}

// filterUndersizedNotReplacing returns members whose Size < targetSize and
// that are not currently involved in a replacement operation. These are the
// members that need to be replaced with larger partitions.
func filterUndersizedNotReplacing(members []blkid.DeviceInfo, targetSize uint64) []blkid.DeviceInfo {
	var result []blkid.DeviceInfo
	for _, m := range members {
		if m.Size < targetSize && !isMemberInReplacementOperation(m.MDState) {
			result = append(result, m)
		}
	}

	return result
}

// filterNonMemberResized returns partitions that are NOT members of the MD
// device and whose Size >= targetSize. These are candidate replacement
// partitions that have been created but not yet added to the array.
func filterNonMemberResized(partitions []blkid.DeviceInfo, mdDevice *blkid.DeviceInfo, targetSize uint64) []blkid.DeviceInfo {
	var result []blkid.DeviceInfo
	for _, p := range partitions {
		if _, isMember := mdDevice.MDMembers[p.Name]; !isMember && p.Size >= targetSize {
			result = append(result, p)
		}
	}

	return result
}

// FinishExpansion grows the MD array and XFS filesystem after all partition
// members have been expanded to the new capacity. This should only be called
// when AllPartitionsExpanded returns true.
//
// mdadm --grow returns EBUSY if a resync/recovery is still running (e.g. a
// replacement that just completed). The caller should retry in that case.
// xfs_growfs is idempotent — it is a no-op if the filesystem already fills
// the device.
func FinishExpansion(ctx context.Context, volumeID string, mountPath string) error {
	mdDevice, err := FindMDDeviceByVolumeID(ctx, volumeID)
	if err != nil {
		return err
	}

	err = mdraid.Grow(ctx, mdDevice.Name)
	if err != nil {
		return err
	}
	csilog.LogInfoS(ctx, "grew MD device", "mdDeviceName", mdDevice.Name)

	err = goparted.GrowXFS(ctx, mountPath)
	if err != nil {
		return err
	}
	csilog.LogInfoS(ctx, "grew XFS filesystem", "mountPath", mountPath)

	return nil
}
