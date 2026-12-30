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

// AllMDMembersExpanded returns true only when the MD array for this volume is
// in a steady, fully-expanded state — exactly ReplicaCount*StripeWidth
// members, each at or above targetSize, all in_sync, none faulty, none with
// want_replacement. The strictness is load-bearing: mdadm --grow --size=max
// saturates at the smallest in-array member, and a post-replace faulty (or
// in_sync,want_replacement) slot still occupies one until the reconciler runs
// RemoveMember on the next Probe. Returning true while such a slot remains
// produces a silent no-op grow.
//
// Only the md array's name comes from the device scan, which can be seconds
// old. The members, their states and sizes are read from sysfs now.
func AllMDMembersExpanded(ctx context.Context, volumeCR *meshstorv1.MeshStorVolume, targetSize uint64) (bool, error) {
	mdDevice, err := FindMDDeviceByVolumeID(ctx, volumeCR.Name)
	if err != nil {
		return false, err
	}
	mdDevice.MDMembers, mdDevice.MDMemberSlots = blkid.MDDeviceMembersFromDir(filepath.Dir(mdraid.MDAttributePath(mdDevice.Name, "component_size")))

	expected := volumeCR.Spec.ReplicaCount * max(volumeCR.Spec.StripeWidth, 1)
	if len(mdDevice.MDMembers) != expected {
		return false, nil
	}

	for memberName, memberState := range mdDevice.MDMembers {
		if blkid.GetDeviceSize(memberName) < targetSize {
			return false, nil
		}
		if !mdraid.HasMemberStateFlag(memberState, mdraid.MemberStateInSync) {
			return false, nil
		}
		if mdraid.IsMemberFaulty(memberState) {
			return false, nil
		}
		if mdraid.IsMemberBeingReplaced(*mdDevice, memberName) {
			return false, nil
		}
	}

	return true, nil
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
func isMemberInReplacementOperation(mdDevice blkid.DeviceInfo, member blkid.DeviceInfo) bool {
	return mdraid.IsMemberBeingReplaced(mdDevice, member.Name) || mdraid.IsUnsyncedReplacementMember(member.MDState)
}

// filterUndersizedNotReplacing returns members whose Size < targetSize and
// that are not currently involved in a replacement operation. These are the
// members that need to be replaced with larger partitions.
func filterUndersizedNotReplacing(mdDevice blkid.DeviceInfo, members []blkid.DeviceInfo, targetSize uint64) []blkid.DeviceInfo {
	var result []blkid.DeviceInfo
	for _, m := range members {
		if m.Size < targetSize && !isMemberInReplacementOperation(mdDevice, m) {
			result = append(result, m)
		}
	}

	return result
}

// unusedMemberTailBytes is more than md leaves unused at the end of a member:
// raid10 rounds the member size down to its 64 KiB chunk.
const unusedMemberTailBytes = 1 << 20

// checkMDDeviceGrown returns ErrMDDeviceNotGrown unless the md array uses its
// members up to targetSize.
func checkMDDeviceGrown(mdDeviceName string, targetSize uint64) error {
	componentSizePath := mdraid.MDAttributePath(mdDeviceName, "component_size")
	componentKiB, err := mdraid.SyncKnobValue(componentSizePath)
	if err != nil {
		return fmt.Errorf("failed to read the size of MD device %s after the grow: %w", mdDeviceName, err)
	}
	largestOffsetSectors := uint64(0)
	members, _ := blkid.MDDeviceMembersFromDir(filepath.Dir(componentSizePath))
	for memberName := range members {
		offsetSectors, err := mdraid.SyncKnobValue(mdraid.MDAttributePath(mdDeviceName, "dev-"+memberName+"/offset"))
		if err != nil {
			return fmt.Errorf("failed to read the data offset of %s in MD device %s: %w", memberName, mdDeviceName, err)
		}
		largestOffsetSectors = max(largestOffsetSectors, offsetSectors)
	}
	usedMemberBytes := componentKiB<<10 + largestOffsetSectors<<9 //nolint:mnd // KiB and 512-byte sectors to bytes
	if usedMemberBytes+unusedMemberTailBytes < targetSize {
		return fmt.Errorf("%w: %s uses %d of %d bytes of each member", ErrMDDeviceNotGrown, mdDeviceName, usedMemberBytes, targetSize)
	}

	return nil
}

// FinishExpansion grows the MD array and XFS filesystem after all MD members
// have been expanded to targetSize. This should only be called when
// AllMDMembersExpanded returns true.
//
// mdadm refuses to grow during a resync, such as the one of the space that an
// earlier grow added; the caller should retry then. It does not refuse during
// a rebuild: it pauses the rebuild and grows.
// xfs_growfs is idempotent — it is a no-op if the filesystem already fills
// the device.
func FinishExpansion(ctx context.Context, volumeCR *meshstorv1.MeshStorVolume, targetSize uint64, mountPath string) error {
	mdDevice, err := FindMDDeviceByVolumeID(ctx, volumeCR.Name)
	if err != nil {
		return err
	}

	// The caller waited without the volume lock, so a partition can have joined or
	// dropped since its check. A grow during a rebuild can copy the partition being
	// rebuilt over the complete one.
	ready, err := AllMDMembersExpanded(ctx, volumeCR, targetSize)
	if err != nil {
		return err
	}
	if !ready {
		return fmt.Errorf("%w: %s", ErrMDMembersNotReady, mdDevice.Name)
	}

	err = mdraid.Grow(ctx, mdDevice.Name)
	if err != nil {
		return err
	}
	// mdadm returns 0 also when the recorded size of a smaller or dropped member
	// kept the md array small. Nothing grows it later once the resize counts as
	// done, so the resize stays open until the md array has the new size.
	err = checkMDDeviceGrown(mdDevice.Name, targetSize)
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

// tryGrowInPlace attempts to grow a single MD member partition in place to
// targetSize. Returns true on success (CR size updated, device cache
// invalidated), false if the in-place grow is not possible (e.g. no contiguous
// free space) so the caller falls through to stage-and-replace. A non-nil error
// is only for a CR update failure after a successful disk grow.
func tryGrowInPlace(
	ctx context.Context,
	k8sClient *k8s.Client,
	volumeCR *meshstorv1.MeshStorVolume,
	localNodeID string,
	member blkid.DeviceInfo,
	targetSize uint64,
) (bool, error) {
	growErr := goparted.GrowPartition(ctx, member.ParentName, member.PartitionUUID, targetSize)
	if growErr != nil {
		csilog.LogInfoS(ctx, "in-place grow failed, will create replacement",
			"partition", nvmeof.NicePartitionName(member, localNodeID), "reason", growErr.Error())

		return false, nil
	}
	devicecache.Invalidate(ctx)

	err := k8sClient.UpdatePartitionSize(ctx, volumeCR, member.PartitionUUID, int64(targetSize)) //nolint:gosec // capacity is always positive
	if err != nil {
		return false, fmt.Errorf("failed to update partition size after in-place growth: %w", err)
	}

	csilog.LogInfoS(ctx, "grew local partition in-place",
		"partition", nvmeof.NicePartitionName(member, localNodeID), "targetSize", targetSize)

	return true, nil
}

// ExpandLocalPartitions is an idempotent function that expands the owner's local
// partitions to the new capacity. It loops once over the actionable set
// (filterUndersizedNotReplacing) — members that are undersized and not already
// in a replacement operation — and per member either grows it in place or stages
// an at-target same-YY spare. A single-copy array only adds the spare: md seats
// it in the column's empty second slot and rebuilds it there, and the Probe
// fail+removes the member once the spare is in_sync. A replicated one never
// adds it, since its whole columns have no free slot: the spare joins through
// --replace --with and the member is marked Replacing. Done = the actionable
// set is empty (no slot needs work); confirming every member is in_sync at target
// is WaitForReplacements / AllMDMembersExpanded's job, not this function's.
//
// Re-entry after a crash at any step converges: the disk is re-read at entry,
// findOrStageExpansionSpare reuses a previously-staged spare, and the
// alreadyMember guard skips a re-add. A slot mid-replace is absent from the
// actionable set (its member carries want_replacement / its spare is
// spare,replacement), so a routine Probe during resync is a no-op for it.
//
//nolint:funlen,gocognit // single sequential loop, still readable; the wholeness guard adds one refusal branch
func ExpandLocalPartitions(
	ctx context.Context,
	k8sClient *k8s.Client,
	volumeCR *meshstorv1.MeshStorVolume,
	localNode nodeinfo.NodeInfo,
	targetSize uint64,
) error {
	allLocalPartitions, err := volumeid.FindPartitionsByVolumeID(ctx, volumeCR.Name)
	if err != nil {
		return err
	}

	mdDevice, err := FindMDDeviceByVolumeID(ctx, volumeCR.Name)
	if err != nil {
		return err
	}

	deviceByName, err := deviceInfoByName(ctx)
	if err != nil {
		return err
	}
	stripeWidth := max(volumeCR.Spec.StripeWidth, 1)
	inSyncByColumn := presentColumnsCount(*mdDevice, deviceByName, stripeWidth)
	arrayIsWhole := true
	for column := 1; column <= stripeWidth; column++ {
		if inSyncByColumn[column] < volumeCR.Spec.ReplicaCount {
			arrayIsWhole = false

			break
		}
	}

	freshLocalPartitions, _ := FilterFreshLocalPartitions(ctx, allLocalPartitions, volumeCR, localNode.NodeID)
	columnsWithoutTargetSize := slotsNeedingExpansion(freshLocalPartitions, targetSize, stripeWidth)

	mdMembers := filterMDMembers(allLocalPartitions, mdDevice)
	for _, member := range filterUndersizedNotReplacing(*mdDevice, mdMembers, targetSize) {
		// Grow-in-place first: it resizes by the member's on-disk ParentName/
		// PartitionUUID, needs no column at all and touches no MD membership, so
		// a degraded array still takes it. But once the column has a partition of
		// the target size, a member that grows too, because room behind it became
		// free, leaves the column with two of them: the resize goes on with that one.
		yy, decoded := volumeid.PartitionUUIDSeq(member.PartitionUUID)
		if !decoded || slices.Contains(columnsWithoutTargetSize, yy) {
			grown, growErr := tryGrowInPlace(ctx, k8sClient, volumeCR, localNode.NodeID, member, targetSize)
			if growErr != nil {
				return growErr
			}
			if grown {
				continue
			}
		}

		if !arrayIsWhole {
			csilog.LogWarningS(ctx, "array is missing in-sync members; refusing stage-and-replace expansion until it heals",
				"mdDevice", mdDevice.Name, "member", member.Name, "replicaCount", volumeCR.Spec.ReplicaCount)

			continue
		}

		// Staging a same-column spare needs the member's intended YY: the
		// provider stages spares by intent (slotsNeedingExpansion), so the
		// owner keys on the same UUID-YY. Members reach this loop through
		// FindPartitionsByVolumeID, which admits only decodable UUIDs, so the
		// skip below is a fail-closed guard no admitted member takes (a member
		// whose UUID no longer decodes is never expanded here); it skips just
		// that member, never the others' expansion.
		if !decoded {
			csilog.LogWarningS(ctx, "skipping expansion of member with undecodable UUID; cannot stage a same-column spare",
				"partition", member.Name, "partitionUUID", member.PartitionUUID)

			continue
		}

		spare, stageErr := findOrStageExpansionSpare(ctx, k8sClient, volumeCR, localNode, targetSize, yy)
		if stageErr != nil {
			return fmt.Errorf("failed to find or stage expansion spare: %w", stageErr)
		}

		// If the staged spare is already an in_sync array member, the replacement
		// for this slot has already completed and the old (now faulty) member is
		// pending removal by the reconciler. Re-issuing --replace against a faulty
		// source errors, so skip — the slot is effectively done. (Restores the
		// in_sync exclusion the deleted filterReplacementCandidates provided.)
		spareState, spareIsMember := mdDevice.MDMembers[spare.Name]
		if spareIsMember && mdraid.HasMemberStateFlag(spareState, mdraid.MemberStateInSync) {
			continue
		}

		// Register the spare in the CR (idempotent: matched by UUID).
		updatedCR, updateErr := k8sClient.UpdateVolumeLocalPartition(
			ctx, volumeCR, localNode.NodeID,
			spare.PartitionUUID,
			k8s.LocalPartitionState(*spare),
			int64(spare.Size), //nolint:gosec // size is always positive
		)
		if updateErr != nil {
			return fmt.Errorf("failed to register expansion partition in CR: %w", updateErr)
		}
		volumeCR = updatedCR

		// A spare not zeroed yet never joins the array: start or resume its
		// zeroing and let the CO retry the expand once it reads ready.
		if spare.IsCreating() {
			err = EnsureZeroing(ctx, k8sClient, volumeCR.Name, localNode.NodeID, *spare)
			if err != nil {
				csilog.LogWarningS(ctx, "expansion spare not zeroed this call", "partition", nvmeof.NicePartitionName(*spare, localNode.NodeID), "error", err)
			}

			return fmt.Errorf("%w: %s", ErrExpansionSpareCreating, spare.Name)
		}

		// A single-copy array is built with a second, empty slot in its column
		// (DetermineRAIDLevel), so the add seats the spare there and md rebuilds
		// it from the member: that rebuild is the copy. The Probe fail+removes
		// the member once the spare is in_sync (initiateExpansionReplacement), so
		// nothing follows the add here: mdadm refuses a --with device that
		// already holds a slot. Skip AddMember if already a member (added on a
		// prior call, still rebuilding). The wholeness guard above makes every
		// column at replicaCount >= 2 full, so there is no free slot to add into:
		// the spare joins through --replace --with only, never as an idle spare.
		if volumeCR.Spec.ReplicaCount == 1 { //nolint:mnd,nestif // replicaCount 1 keeps a single copy of each column; one block picks the slot, adds and waits
			_, alreadyMember := mdDevice.MDMembers[spare.Name]
			if alreadyMember {
				continue
			}
			// md seats an unpinned member in the lowest free slot of the whole
			// array, so on a striped one the spare is pinned into the member's
			// column. A full column holds a relocation: the next call adds the
			// spare once the relocated copy is retired.
			slot := -1
			if stripeWidth > 1 {
				column, _, _ := volumeid.MirrorColumn(member) // the UUID decoded above
				busy := make(map[int]bool, len(mdDevice.MDMemberSlots))
				for _, busySlot := range mdDevice.MDMemberSlots {
					busy[busySlot] = true
				}
				slot = columnFreeSlot(*mdDevice, column, busy)
				if slot < 0 {
					csilog.LogInfoS(ctx, "not adding the expansion partition yet: its mirror column has no free slot",
						"partition", nvmeof.NicePartitionName(*spare, localNode.NodeID), "column", column)

					continue
				}
			}
			sparePath := filepath.Join("/dev", spare.Name)
			err = mdraid.AddMember(ctx, mdDevice.Name, sparePath, false, slot)
			if err != nil {
				return fmt.Errorf("failed to add replacement %s to MD device %s: %w", spare.Name, mdDevice.Name, err)
			}

			err = mdraid.WaitForMember(ctx, mdDevice.Name, spare.Name)
			if err != nil {
				return fmt.Errorf("timed out waiting for %s in MD device %s: %w", spare.Name, mdDevice.Name, err)
			}
			csilog.LogInfoS(ctx, "added expansion partition; the member is retired once it is in sync",
				"oldPartition", nvmeof.NicePartitionName(member, localNode.NodeID),
				"newPartition", nvmeof.NicePartitionName(*spare, localNode.NodeID),
			)

			continue
		}

		err = mdraid.ReplaceMember(ctx, mdDevice.Name, member.Name, spare.Name)
		if err != nil {
			return fmt.Errorf("failed to replace %s with %s: %w", member.Name, spare.Name, err)
		}
		csilog.LogInfoS(ctx, "initiated expansion partition replacement",
			"oldPartition", nvmeof.NicePartitionName(member, localNode.NodeID),
			"newPartition", nvmeof.NicePartitionName(*spare, localNode.NodeID),
		)

		err = k8sClient.RequestVolumePartitionStateUpdate(ctx, volumeCR, member.PartitionUUID, k8s.StateReplacing)
		if err != nil {
			return fmt.Errorf("failed to mark partition %s as Replacing: %w", member.PartitionUUID, err)
		}
	}

	return nil
}
