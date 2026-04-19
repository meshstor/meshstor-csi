// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/mdraid"
	"github.com/meshstor/meshstor-csi/internal/nodeinfo"
	"github.com/meshstor/meshstor-csi/internal/nvmeof"
	"github.com/meshstor/meshstor-csi/internal/volumeid"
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

// AllMDMembersExpanded returns true when the MD array for this volume has at
// least NumberOfCopies*DrivesPerCopy members that are both in_sync and at or
// above targetSize. Reads devicecache (sysfs) — does not parse /proc/mdstat.
func AllMDMembersExpanded(ctx context.Context, volumeCR *meshstorv1.MeshStorVolume, targetSize uint64) (bool, error) {
	mdDevice, err := FindMDDeviceByVolumeID(ctx, volumeCR.Name)
	if err != nil {
		return false, err
	}
	devices, err := devicecache.GetDevices(ctx)
	if err != nil {
		return false, err
	}

	expected := volumeCR.Spec.NumberOfCopies * max(volumeCR.Spec.DrivesPerCopy, 1)
	members := filterMDMembers(devices, mdDevice)

	return countResizedInSyncMembers(members, targetSize) >= expected, nil
}

// countResizedInSyncMembers returns how many MD members are both at target
// size and in_sync. Spare members awaiting replacement don't count.
func countResizedInSyncMembers(members []blkid.DeviceInfo, targetSize uint64) int {
	count := 0
	for _, m := range members {
		if m.Size >= targetSize && mdraid.HasMemberStateFlag(m.MDState, mdraid.MemberStateInSync) {
			count++
		}
	}

	return count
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

// filterReplacementCandidates returns partitions at target size that can serve
// as replacement candidates. A candidate is either:
//   - A non-member partition (not yet added to the array), or
//   - A spare member not involved in an active replacement (added on a prior
//     call but mdadm --replace was not initiated before the function returned).
func filterReplacementCandidates(partitions []blkid.DeviceInfo, mdDevice *blkid.DeviceInfo, targetSize uint64) []blkid.DeviceInfo {
	var result []blkid.DeviceInfo
	for _, partition := range partitions {
		if partition.Size < targetSize {
			continue
		}

		memberState, isMember := mdDevice.MDMembers[partition.Name]
		if !isMember {
			result = append(result, partition)

			continue
		}

		// Already a member — only usable if it is a spare not in active replacement.
		if !mdraid.HasMemberStateFlag(memberState, mdraid.MemberStateInSync) &&
			!isMemberInReplacementOperation(memberState) {
			result = append(result, partition)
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
	csilog.LogInfoS(ctx, "grew MD device")

	err = goparted.GrowXFS(ctx, mountPath)
	if err != nil {
		return err
	}
	csilog.LogInfoS(ctx, "grew XFS filesystem")

	return nil
}

// growMembersInPlace attempts to grow each undersized MD member partition
// in place up to targetSize. Members already at target or involved in a
// replacement operation are skipped. Failures are logged but not fatal —
// the caller falls through to create replacement partitions instead.
func growMembersInPlace(
	ctx context.Context,
	k8sClient *k8s.Client,
	volumeCR *meshstorv1.MeshStorVolume,
	localNodeID string,
	allLocalPartitions []blkid.DeviceInfo,
	mdDevice *blkid.DeviceInfo,
	targetSize uint64,
	drivesPerCopy int,
) error {
	resizedCount := countResizedPartitions(allLocalPartitions, targetSize)
	mdMembers := filterMDMembers(allLocalPartitions, mdDevice)

	for _, partition := range mdMembers {
		if resizedCount >= drivesPerCopy {
			break
		}
		if partition.Size >= targetSize {
			continue
		}
		if isMemberInReplacementOperation(partition.MDState) {
			continue
		}

		growErr := goparted.GrowPartition(ctx, partition.ParentName, partition.PartitionUUID, targetSize)
		if growErr != nil {
			csilog.LogInfoS(ctx, "in-place grow failed, will create replacement",
				"partition", nvmeof.NicePartitionName(partition, localNodeID), "reason", growErr.Error())

			continue
		}
		devicecache.Invalidate(ctx)

		err := k8sClient.UpdatePartitionSize(ctx, volumeCR, partition.PartitionUUID, int64(targetSize)) //nolint:gosec // capacity is always positive
		if err != nil {
			return fmt.Errorf("failed to update partition size after in-place growth: %w", err)
		}

		csilog.LogInfoS(ctx, "grew local partition in-place",
			"partition", nvmeof.NicePartitionName(partition, localNodeID), "targetSize", targetSize)

		resizedCount++
	}

	return nil
}

// ExpandLocalPartitions is an idempotent function that expands local partitions
// to the new capacity. It can be called repeatedly and will make progress each
// time without duplicating work. The logic follows three sequential steps:
//
//  1. Grow undersized MD members in-place where possible. Members involved in
//     a replacement operation (WantReplacement or unsynced replacement) are
//     skipped. GrowPartition returns nil if already at target size.
//  2. Create replacement partitions for the deficit. Re-reads disk to count
//     partitions at target size. Uses findOrCreateExpansionPartition (from
//     expand.go) which reuses unregistered partitions found on disk.
//  3. Initiate mdadm --replace for each undersized member that is not already
//     being replaced. Pairs each with a non-member replacement partition.
//
//nolint:funlen,cyclop // orchestration function with clear sequential steps
func ExpandLocalPartitions(
	ctx context.Context,
	k8sClient *k8s.Client,
	volumeCR *meshstorv1.MeshStorVolume,
	localNode nodeinfo.NodeInfo,
	targetSize uint64,
) error {
	drivesPerCopy := max(volumeCR.Spec.DrivesPerCopy, 1)

	allLocalPartitions, err := volumeid.FindPartitionsByVolumeID(ctx, volumeCR.Name)
	if err != nil {
		return err
	}

	mdDevice, err := FindMDDeviceByVolumeID(ctx, volumeCR.Name)
	if err != nil {
		return err
	}

	// Step 1: Grow MD members in-place where possible.
	// Count only in_sync members at target size — spare members awaiting
	// replacement don't count as "expanded" even though they're on disk.
	mdMembers := filterMDMembers(allLocalPartitions, mdDevice)
	resizedMembers := countResizedInSyncMembers(mdMembers, targetSize)
	if resizedMembers >= drivesPerCopy {
		csilog.LogInfoS(ctx, "local partitions already expanded",
			"resizedMembers", resizedMembers, "drivesPerCopy", drivesPerCopy)

		return nil
	}

	err = growMembersInPlace(ctx, k8sClient, volumeCR, localNode.NodeID, allLocalPartitions, mdDevice, targetSize, drivesPerCopy)
	if err != nil {
		return err
	}

	// Step 2: Create replacement partitions for the deficit.
	allLocalPartitions, err = volumeid.FindPartitionsByVolumeID(ctx, volumeCR.Name)
	if err != nil {
		return err
	}

	resizedCount := countResizedPartitions(allLocalPartitions, targetSize)
	neededCount := drivesPerCopy - resizedCount

	for range neededCount {
		expansionPartition, createErr := findOrCreateExpansionPartition(ctx, volumeCR, localNode, targetSize)
		if createErr != nil {
			return fmt.Errorf("failed to find or create expansion partition: %w", createErr)
		}

		_, err = k8sClient.UpdateVolumeLocalPartition(
			ctx, volumeCR, localNode.NodeID,
			expansionPartition.PartitionUUID,
			k8s.StateCreated,
			int64(expansionPartition.Size), //nolint:gosec // size is always positive
		)
		if err != nil {
			return fmt.Errorf("failed to register expansion partition in CR: %w", err)
		}
		csilog.LogInfoS(ctx, "registered expansion partition",
			"partition", nvmeof.NicePartitionName(*expansionPartition, localNode.NodeID), "sizeBytes", expansionPartition.Size)
	}

	// Step 3: Initiate mdadm --replace for undersized members.
	// Re-fetch both disk and MD state so that partitions added by a prior
	// partial run are visible as spare members rather than missed entirely.
	allLocalPartitions, err = volumeid.FindPartitionsByVolumeID(ctx, volumeCR.Name)
	if err != nil {
		return err
	}

	mdDevice, err = FindMDDeviceByVolumeID(ctx, volumeCR.Name)
	if err != nil {
		return err
	}

	mdMembers = filterMDMembers(allLocalPartitions, mdDevice)
	undersized := filterUndersizedNotReplacing(mdMembers, targetSize)

	if len(undersized) == 0 {
		return nil
	}

	candidates := filterReplacementCandidates(allLocalPartitions, mdDevice, targetSize)
	if len(candidates) < len(undersized) {
		return fmt.Errorf("%w: have %d but need %d", ErrNotEnoughReplacements, len(candidates), len(undersized))
	}

	for i, member := range undersized {
		replacement := candidates[i]

		// Skip AddMember if already a member (e.g. added on a prior call
		// that failed before ReplaceMember).
		if _, alreadyMember := mdDevice.MDMembers[replacement.Name]; !alreadyMember {
			replacementPath := filepath.Join("/dev", replacement.Name)
			err = mdraid.AddMember(ctx, mdDevice.Name, replacementPath, false)
			if err != nil {
				return fmt.Errorf("failed to add replacement %s to MD device %s: %w", replacement.Name, mdDevice.Name, err)
			}

			err = mdraid.WaitForMember(ctx, mdDevice.Name, replacement.Name)
			if err != nil {
				return fmt.Errorf("timed out waiting for %s in MD device %s: %w", replacement.Name, mdDevice.Name, err)
			}
		}

		err = mdraid.ReplaceMember(ctx, mdDevice.Name, member.Name, replacement.Name)
		if err != nil {
			return fmt.Errorf("failed to replace %s with %s: %w", member.Name, replacement.Name, err)
		}
		csilog.LogInfoS(ctx, "initiated local partition replacement",
			"old", member.Name, "new", replacement.Name)

		err = k8sClient.RequestVolumePartitionStateUpdate(ctx, volumeCR, member.PartitionUUID, k8s.StateReplacing)
		if err != nil {
			return fmt.Errorf("failed to mark partition %s as Replacing: %w", member.PartitionUUID, err)
		}
	}

	return nil
}
