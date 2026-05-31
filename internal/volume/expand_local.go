// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume

import (
	"context"
	"fmt"
	"path/filepath"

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

// AllMDMembersExpanded returns true only when the MD array for this volume is
// in a steady, fully-expanded state — exactly ReplicaCount*StripeWidth
// members, each at or above targetSize, all in_sync, none faulty, none with
// want_replacement. The strictness is load-bearing: mdadm --grow --size=max
// saturates at the smallest in-array member, and a post-replace faulty (or
// in_sync,want_replacement) slot still occupies one until the reconciler runs
// RemoveMember on the next Probe. Returning true while such a slot remains
// produces a silent no-op grow.
func AllMDMembersExpanded(ctx context.Context, volumeCR *meshstorv1.MeshStorVolume, targetSize uint64) (bool, error) {
	mdDevice, err := FindMDDeviceByVolumeID(ctx, volumeCR.Name)
	if err != nil {
		return false, err
	}
	devices, err := devicecache.GetDevices(ctx)
	if err != nil {
		return false, err
	}

	expected := volumeCR.Spec.ReplicaCount * max(volumeCR.Spec.StripeWidth, 1)
	members := filterMDMembers(devices, mdDevice)
	if len(members) != expected {
		return false, nil
	}

	for _, member := range members {
		if member.Size < targetSize {
			return false, nil
		}
		if !mdraid.HasMemberStateFlag(member.MDState, mdraid.MemberStateInSync) {
			return false, nil
		}
		if mdraid.IsMemberFaulty(member.MDState) {
			return false, nil
		}
		if mdraid.IsMemberBeingReplaced(member.MDState) {
			return false, nil
		}
	}

	return true, nil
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

// FinishExpansion grows the MD array and XFS filesystem after all MD members
// have been expanded to the new capacity. This should only be called when
// AllMDMembersExpanded returns true.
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
	stripeWidth int,
) error {
	resizedCount := countResizedPartitions(allLocalPartitions, targetSize)
	mdMembers := filterMDMembers(allLocalPartitions, mdDevice)

	for _, partition := range mdMembers {
		if resizedCount >= stripeWidth {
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
//nolint:funlen,cyclop,gocognit // orchestration function with clear sequential steps
func ExpandLocalPartitions(
	ctx context.Context,
	k8sClient *k8s.Client,
	volumeCR *meshstorv1.MeshStorVolume,
	localNode nodeinfo.NodeInfo,
	targetSize uint64,
) error {
	stripeWidth := max(volumeCR.Spec.StripeWidth, 1)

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
	if resizedMembers >= stripeWidth {
		csilog.LogInfoS(ctx, "local partitions already expanded",
			"resizedMembers", resizedMembers, "stripeWidth", stripeWidth)

		return nil
	}

	err = growMembersInPlace(ctx, k8sClient, volumeCR, localNode.NodeID, allLocalPartitions, mdDevice, targetSize, stripeWidth)
	if err != nil {
		return err
	}

	// Step 2: Create replacement partitions for the deficit.
	allLocalPartitions, err = volumeid.FindPartitionsByVolumeID(ctx, volumeCR.Name)
	if err != nil {
		return err
	}

	mdMembersForCreate := filterMDMembers(allLocalPartitions, mdDevice)
	undersizedForCreate := filterUndersizedNotReplacing(mdMembersForCreate, targetSize)

	for _, member := range undersizedForCreate {
		oldYY, ok := volumeid.PartitionUUIDSeq(member.PartitionUUID)
		if !ok {
			return fmt.Errorf("%w: %s", volumeid.ErrInvalidVolumeID, member.PartitionUUID)
		}

		expansionPartition, createErr := findOrCreateExpansionPartition(ctx, volumeCR, localNode, targetSize, oldYY)
		if createErr != nil {
			return fmt.Errorf("failed to find or create expansion partition: %w", createErr)
		}

		updatedCR, updateErr := k8sClient.UpdateVolumeLocalPartition(
			ctx, volumeCR, localNode.NodeID,
			expansionPartition.PartitionUUID,
			k8s.StateCreated,
			int64(expansionPartition.Size), //nolint:gosec // size is always positive
		)
		if updateErr != nil {
			return fmt.Errorf("failed to register expansion partition in CR: %w", updateErr)
		}
		volumeCR = updatedCR
		csilog.LogInfoS(ctx, "registered local expansion partition in CR",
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

	for _, member := range undersized {
		memberYY, ok := volumeid.PartitionUUIDSeq(member.PartitionUUID)
		if !ok {
			return fmt.Errorf("%w: %s", volumeid.ErrInvalidVolumeID, member.PartitionUUID)
		}

		replacement := findCandidateBySeq(candidates, memberYY)
		if replacement == nil {
			// Strict: no same-YY spare ready yet — wait for the next reconcile.
			continue
		}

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
		csilog.LogInfoS(ctx, "initiated expansion partition replacement",
			"oldPartition", nvmeof.NicePartitionName(member, localNode.NodeID),
			"newPartition", nvmeof.NicePartitionName(*replacement, localNode.NodeID),
		)

		err = k8sClient.RequestVolumePartitionStateUpdate(ctx, volumeCR, member.PartitionUUID, k8s.StateReplacing)
		if err != nil {
			return fmt.Errorf("failed to mark partition %s as Replacing: %w", member.PartitionUUID, err)
		}
	}

	return nil
}

// findCandidateBySeq returns the replacement candidate whose partition UUID
// carries slot index wantYY, or nil if none is present (strict YY matching).
func findCandidateBySeq(candidates []blkid.DeviceInfo, wantYY int) *blkid.DeviceInfo {
	for i := range candidates {
		seq, ok := volumeid.PartitionUUIDSeq(candidates[i].PartitionUUID)
		if ok && seq == wantYY {
			return &candidates[i]
		}
	}

	return nil
}
