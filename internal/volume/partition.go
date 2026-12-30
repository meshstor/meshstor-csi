// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/samber/lo"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/nodeinfo"
	"github.com/meshstor/meshstor-csi/internal/nvmeof"
	"github.com/meshstor/meshstor-csi/internal/volumeid"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/pkg/csilog"
	"github.com/meshstor/meshstor-csi/pkg/goparted"
)

// HasAllLocalPartitions returns true when the number of local partitions
// matches the volume's StripeWidth spec (at least 1).
func HasAllLocalPartitions(volumeCR *meshstorv1.MeshStorVolume, localPartitions []blkid.DeviceInfo) bool {
	return len(localPartitions) >= max(volumeCR.Spec.StripeWidth, 1)
}

// WithoutQuarantined drops the partitions that nodeID's quarantine records name.
// Such a partition stays on disk beside the new copy of its column, so a scan
// that counts or carves would count or adopt it in place of the new copy.
func WithoutQuarantined(partitions []blkid.DeviceInfo, volumeCR *meshstorv1.MeshStorVolume, nodeID string) []blkid.DeviceInfo {
	if volumeCR == nil || len(volumeCR.Status.QuarantinedPartitions) == 0 {
		return partitions
	}
	quarantinedUUIDs, _ := k8s.GetPartitionsFromVolumeCR(volumeCR.Status.QuarantinedPartitions, nodeID)

	return lo.Filter(partitions, func(partition blkid.DeviceInfo, _ int) bool {
		return !slices.Contains(quarantinedUUIDs, partition.PartitionUUID)
	})
}

// FilterFreshLocalPartitions splits localPartitions into fresh partitions and
// stale ones whose CR entry is StateDeleting. Such partitions still exist on
// disk during the small window between the controller transitioning the
// CR entry (e.g. after a fail+remove on a different node where the
// volume previously relocated) and the local reconciler's next probe
// running its physical-removal pass. Their on-disk data is older than
// the surviving MD members, so a fresh assembly that uses them would
// expose stale data to the next pod — the relocation race exercised by
// test-1c1d-pod-recycle.sh. Emits one warning per call when filtering
// occurs so operators can spot the race in node logs.
//
// The returned stale slice lets NodeStage defer (release the volume lock and
// retry) while any stale partition is still physically present. Proceeding
// would create a fresh local partition that reuses the stale partition's
// (nodeID, nvmeofNamespaceID) CR list-map key — the NSID is the transport
// channel that doubles as the CR list-map key, assigned from the pool by
// column position at request time, so a fresh partition for the same slot
// is assigned the same NSID (the column key itself is YY-from-UUID, not the
// NSID) — and the SSA write would clobber the stale entry's StateDeleting
// bookkeeping, stranding its kernel partition as an orphan on disk (the leak
// detected by the e2e unknown-partition check). Deferring lets the reconciler
// complete physical removal first, so the next attempt records the fresh
// partition without overwriting any live record.
//
// A quarantined partition is dropped first and is never stale: it stays on disk
// until DeleteVolume or the operator removes it, so deferring on it never ends.
func FilterFreshLocalPartitions(
	ctx context.Context,
	localPartitions []blkid.DeviceInfo,
	volumeCR *meshstorv1.MeshStorVolume,
	localNodeID string,
) ([]blkid.DeviceInfo, []blkid.DeviceInfo) {
	localPartitions = WithoutQuarantined(localPartitions, volumeCR, localNodeID)
	if volumeCR == nil {
		return localPartitions, nil
	}
	deletingUUIDs := make(map[string]bool)
	for _, partition := range volumeCR.Status.Partitions {
		if partition.NodeID != localNodeID {
			continue
		}
		if partition.State == k8s.StateDeleting {
			deletingUUIDs[partition.PartitionUUID] = true
		}
	}
	if len(deletingUUIDs) == 0 {
		return localPartitions, nil
	}
	fresh := make([]blkid.DeviceInfo, 0, len(localPartitions))
	stale := make([]blkid.DeviceInfo, 0, len(localPartitions))
	skipped := make([]string, 0, len(localPartitions))
	for _, partition := range localPartitions {
		if deletingUUIDs[partition.PartitionUUID] {
			stale = append(stale, partition)
			skipped = append(skipped, nvmeof.NicePartitionName(partition, localNodeID))

			continue
		}
		fresh = append(fresh, partition)
	}
	if len(skipped) > 0 {
		csilog.LogWarningS(ctx,
			"skipping stale local partition(s) marked for deletion; awaiting reconciler removal",
			"partitions", skipped)
	}

	return fresh, stale
}

// plannedPartitionCount returns how many local partitions CreateLocalPartitions should create for
// localNodeID, capped at gap (= stripeWidth - len(localPartitions)). Zero means "skip".
//
// The owner fills the gap. A consumer/exporter creates one partition per StateRequested-with-empty-UUID
// slot, but only when its staying entries (k8s.IsStayingPartition) plus those slots reach stripeWidth:
// a node must hold a whole copy, and a late partial carve would split a healthy copy (a request left
// over after an eviction, or an interrupted request). The count comes from CR entries, not from disk:
// a partition on disk whose entry is in ReplacedPartitionStates is being evicted and must not count
// toward the copy. See CreateLocalPartitions for the full owner-vs-consumer rationale.
func plannedPartitionCount(volumeCR *meshstorv1.MeshStorVolume, localNodeID string, gap int) int {
	if volumeCR.Status.NodeName == "" || volumeCR.Status.NodeName == localNodeID {
		return gap
	}
	pendingRequests := 0
	stayingPartitions := 0
	for _, p := range volumeCR.Status.Partitions {
		if k8s.IsPendingRequest(p, localNodeID) {
			pendingRequests++
		}
		if k8s.IsStayingPartition(p, localNodeID) {
			stayingPartitions++
		}
	}
	if stayingPartitions+pendingRequests < max(volumeCR.Spec.StripeWidth, 1) {
		return 0
	}

	return min(gap, pendingRequests)
}

// IsLocalPartitionsMDEventsCounterEmpty reports whether a mirror column has no
// local partition with data. A blank partition beside one with data does not
// count: a resize makes it before the md array takes it in.
func IsLocalPartitionsMDEventsCounterEmpty(ctx context.Context, volumeCR *meshstorv1.MeshStorVolume, localPartitions []blkid.DeviceInfo) (bool, error) {
	if !HasAllLocalPartitions(volumeCR, localPartitions) {
		return true, nil
	}
	columnsWithData := make(map[int]bool, len(localPartitions))
	for _, partition := range localPartitions {
		superblock, err := partition.ExamineMDSuperblock(ctx)
		if err != nil {
			return true, err
		}
		column, decoded := volumeid.PartitionUUIDSeq(partition.PartitionUUID)
		if decoded && !superblock.IsEmpty() {
			columnsWithData[column] = true
		}
	}

	return len(columnsWithData) < max(volumeCR.Spec.StripeWidth, 1), nil
}

// sortDevicesByFreeSpace sorts the slice in place by Status.BiggestUsableFreeSpace
// descending. Stable sort means equal-free drives keep their input order, which
// makes selection deterministic given the same MSND snapshot. Drives with a
// zero/unset free-space value sort last (treated as 0 free).
func sortDevicesByFreeSpace(devices []meshstorv1.MeshStorNodeDevice) {
	slices.SortStableFunc(devices, func(a, b meshstorv1.MeshStorNodeDevice) int {
		// Descending by free space. Quantity.Cmp returns -1 when the receiver
		// is smaller, so b.Cmp(a) puts the larger-free drive first — matching
		// the previous cmp.Compare(freeB, freeA).
		return b.Status.BiggestUsableFreeSpace.Cmp(a.Status.BiggestUsableFreeSpace)
	})
}

// filterDevicesBySectorSize keeps only devices whose SectorSize matches the
// volume's (see blkid.SectorSizeMatches: a 0 sectorSize — unconstrained — or a
// 0 device SectorSize — unknown/legacy — both match; a known mismatch is
// dropped).
func filterDevicesBySectorSize(devices []meshstorv1.MeshStorNodeDevice, sectorSize uint16) []meshstorv1.MeshStorNodeDevice {
	return lo.Filter(devices, func(device meshstorv1.MeshStorNodeDevice, _ int) bool {
		return blkid.SectorSizeMatches(sectorSize, device.Spec.SectorSize)
	})
}

// selectAvailableDevices returns block devices suitable for partition creation.
// When excludeOccupied is true, drives that already hold a partition listed in
// existingPartitions are filtered out. Only devices whose SectorSize equals
// sectorSize are considered (sectorSize == 0 is unconstrained).
//
//nolint:revive // yes, excludeOccupied is control flag
func selectAvailableDevices(
	ctx context.Context,
	localNode nodeinfo.NodeInfo,
	partitionSize uint64,
	existingPartitions []blkid.DeviceInfo,
	excludeOccupied bool,
	sectorSize uint16,
) ([]meshstorv1.MeshStorNodeDevice, error) {
	selectedBlockDevices, err := localNode.GetSelectedDevices(ctx, partitionSize)
	if err != nil {
		return nil, err
	}
	selectedBlockDevices = filterDevicesBySectorSize(selectedBlockDevices, sectorSize)

	if !excludeOccupied {
		sortDevicesByFreeSpace(selectedBlockDevices)

		return selectedBlockDevices, nil
	}

	occupiedDrives := make(map[string]bool, len(existingPartitions))
	for _, p := range existingPartitions {
		occupiedDrives[p.ParentName] = true
	}

	available := lo.Filter(selectedBlockDevices, func(device meshstorv1.MeshStorNodeDevice, _ int) bool {
		return !occupiedDrives[device.Spec.Device]
	})
	sortDevicesByFreeSpace(available)

	return available, nil
}

// createPartitionsOnDevices creates up to maxCount partitions of the given size
// on the provided devices. When tolerateErrors is true, individual CreatePartition
// failures are logged and the next device is tried; when false, the first error
// is fatal. No new UUID equals a quarantined partition's, on any node.
// Returns only the newly created partitions.
//
//nolint:revive // yes, tolerateErrors is control flag
func createPartitionsOnDevices(
	ctx context.Context,
	volumeName string,
	localNodeID string,
	devices []meshstorv1.MeshStorNodeDevice,
	partitionSize uint64,
	existingPartitions []blkid.DeviceInfo,
	maxCount int,
	tolerateErrors bool,
	pinnedYY int,
	quarantined []meshstorv1.MeshStorVolumePartition,
) ([]blkid.DeviceInfo, error) {
	working := slices.Clone(existingPartitions)
	avoidUUIDs := lo.SliceToMap(quarantined, func(record meshstorv1.MeshStorVolumePartition) (string, bool) { return record.PartitionUUID, true })

	created := make([]blkid.DeviceInfo, 0, maxCount)
	for _, device := range devices {
		if len(created) >= maxCount {
			break
		}

		var partitionUUID, partitionLabel string
		var err error
		if pinnedYY > 0 {
			partitionUUID, partitionLabel, err = volumeid.NewReplacementPartitionIdentity(volumeName, pinnedYY, avoidUUIDs)
		} else {
			partitionUUID, partitionLabel, err = volumeid.NewPartitionIdentity(volumeName, working, avoidUUIDs)
		}
		if err != nil {
			return nil, err
		}

		partition, err := goparted.CreatePartition(ctx, device.Spec.Device, partitionUUID, partitionLabel, partitionSize)
		if err != nil {
			if tolerateErrors {
				csilog.LogWarningS(ctx, "failed to create partition on device, trying next",
					"device", device.Spec.Device, "error", err.Error())

				continue
			}

			return nil, err
		}
		working = append(working, *partition)
		devicecache.Invalidate(ctx)
		csilog.LogInfoS(ctx, "created new partition", "partition", nvmeof.NicePartitionName(*partition, localNodeID))
		created = append(created, *partition)
	}

	return created, nil
}

// CreateLocalPartitions creates new partitions of the volume's per-partition size on local drives that
// don't already host a partition for this volume. Returns all local partitions (existing + newly
// created), capped at stripeWidth. Returns nil slice when no drives with sufficient capacity are
// available (the volume will use remote-only storage).
//
// How many partitions to create is decided from the volume CR alone, indexed off Status.NodeName:
//   - Owner path (Status.NodeName == localNode.NodeID, or unset on a brand-new CR): gap-fill to
//     stripeWidth. The owner inserts its own StateCreated entries via UpdateVolumeLocalPartition,
//     so its needs are not visible as StateRequested slots in the CR.
//   - Consumer/exporter path (Status.NodeName != localNode.NodeID): create one partition per
//     StateRequested-with-empty-UUID slot for this node, only when this node's staying entries plus
//     those slots cover stripeWidth (a whole copy; see plannedPartitionCount). That count, written by
//     the owner via RequestVolumePartitions, is the only authoritative signal that an exporter
//     partition is wanted here. Without this gate, a consumer racing teardown — a partition still in
//     StateReplacing keeps this function reachable from the reconciler — would backfill freshly
//     removed exporter slots and leak orphan partitions on disk once Replacing → Deleting completes.
func CreateLocalPartitions(
	ctx context.Context,
	volumeCR *meshstorv1.MeshStorVolume,
	localNode nodeinfo.NodeInfo,
	localPartitions []blkid.DeviceInfo,
) ([]blkid.DeviceInfo, error) {
	if localNode.NodeID == "" {
		return nil, fmt.Errorf("%w: %s", ErrInvalidNode, localNode.NodeID)
	}
	volCtx := csilog.ContextEnrichPVC(ctx, volumeCR.Name)

	stripeWidth := max(volumeCR.Spec.StripeWidth, 1)
	if len(localPartitions) >= stripeWidth {
		return localPartitions, nil
	}

	remainingCount := plannedPartitionCount(volumeCR, localNode.NodeID, stripeWidth-len(localPartitions))
	if remainingCount <= 0 {
		return localPartitions, nil
	}

	partitionSize, err := k8s.GetPartitionCapacityBytes(volumeCR)
	if err != nil {
		return nil, err
	}

	availableDevices, err := selectAvailableDevices(volCtx, localNode, partitionSize, localPartitions, true, volumeCR.Spec.SectorSize)
	if err != nil {
		return nil, err
	}

	if len(availableDevices) == 0 {
		csilog.LogWarningS(volCtx, "no selected block devices found, using remote block devices")
		return nil, nil //nolint:nilnil // it is ok if no free space is found
	}

	deviceNames := lo.Map(availableDevices, func(device meshstorv1.MeshStorNodeDevice, _ int) string { return device.Spec.Device })
	csilog.LogInfoS(volCtx, "selected block devices", "devices", deviceNames)

	if remainingCount > len(availableDevices) {
		csilog.LogWarningS(volCtx, "not enough local drives for requested partition count",
			"stripeWidth", stripeWidth, "existingPartitions", len(localPartitions),
			"remainingCount", remainingCount, "availableDrives", len(availableDevices))

		return nil, nil //nolint:nilnil // it is ok if no free space is found
	}

	newPartitions, err := createPartitionsOnDevices(
		volCtx, volumeCR.Name, localNode.NodeID, availableDevices[:remainingCount], partitionSize, localPartitions, remainingCount, false, 0, volumeCR.Status.QuarantinedPartitions)
	if err != nil {
		return nil, err
	}

	partitions := make([]blkid.DeviceInfo, 0, stripeWidth)
	partitions = append(partitions, localPartitions...)
	partitions = append(partitions, newPartitions...)

	slices.SortFunc(partitions, func(a, b blkid.DeviceInfo) int {
		return strings.Compare(a.PartitionUUID, b.PartitionUUID)
	})

	return partitions, nil
}

// CleanupLocalVolumeCR removes local partition entries from the volume CR and deletes
// the CR if no partitions remain. With StripeWidth > 1, multiple partitions may
// need to be removed for the same node.
func CleanupLocalVolumeCR(
	ctx context.Context,
	k8sClient *k8s.Client,
	volumeID string,
	nodeID string,
	volumeCR *meshstorv1.MeshStorVolume,
	removedPartitions []blkid.DeviceInfo,
) (bool, error) {
	volCtx := csilog.ContextEnrichPVC(ctx, volumeID)
	if volumeCR == nil {
		csilog.LogInfoS(volCtx, "volume CR already deleted")

		return true, nil
	}

	// The reap reads the CR fresh itself: the passed-in volumeCR was read at
	// the start of the reconcile loop and may be stale by now (a concurrent
	// NodeUnstageVolume, another node's reap).
	removedUUIDs := make(map[string]bool, len(removedPartitions))
	for _, partition := range removedPartitions {
		removedUUIDs[partition.PartitionUUID] = true
	}
	remaining, err := k8sClient.ReapVolumeStatusPartitions(volCtx, volumeID, nodeID, removedUUIDs)
	if status.Code(err) == codes.NotFound {
		// Another node's reconciler already deleted the CR between this node's
		// list snapshot and now. The desired end state — no CR — is reached, so
		// report success rather than churning an error on every concurrent tick.
		csilog.LogInfoS(volCtx, "volume CR already deleted")

		return true, nil
	}
	if err != nil {
		return false, err
	}
	if remaining == 0 {
		err = k8sClient.DeleteVolume(volCtx, volumeID)
		if err != nil {
			return false, err
		}
		csilog.LogInfoS(volCtx, "CR deleted successfully")

		return true, nil
	}

	err = k8sClient.UpdateVolumeNodeLabels(volCtx, volumeCR)
	if err != nil {
		return false, err
	}

	return false, nil
}

func RemoveLocalPartition(ctx context.Context, partition *blkid.DeviceInfo, nodeID string, volumeCR *meshstorv1.MeshStorVolume) error {
	volCtx := ctx
	if volumeCR != nil {
		volCtx = csilog.ContextEnrichPVC(ctx, volumeCR.Name)
	}
	// get correct local partition UUIDs from volume CR; DeleteVolume also
	// erases this node's quarantined partitions, which only a record names
	var localCRPartitionUUIDs []string
	if nodeID != "" && volumeCR != nil {
		localCRPartitionUUIDs, _ = k8s.GetPartitionsFromVolumeCR(slices.Concat(volumeCR.Status.Partitions, volumeCR.Status.QuarantinedPartitions), nodeID)
	}

	// find local partition by volume ID
	if partition == nil {
		if len(localCRPartitionUUIDs) > 0 {
			csilog.LogErrorS(volCtx, nil, "no local partition found while CR has partitions", "localCRPartitionUUIDs", localCRPartitionUUIDs)
		} else {
			csilog.LogInfoS(volCtx, "no local partition found")
		}

		return nil // it is ok if nothing to remove
	}

	// check if local partition UUID matches one of the UUIDs from volume CR
	if len(localCRPartitionUUIDs) > 0 && !slices.Contains(localCRPartitionUUIDs, partition.PartitionUUID) {
		csilog.LogErrorS(volCtx, nil, "local partition does not match any CR partition", "localPartitionUUID", partition.PartitionUUID, "localCRPartitionUUIDs", localCRPartitionUUIDs)

		return nil // skip removal when UUID doesn't match any CR partition
	}

	// nvmet serves a partition without a holders entry, so RemovePartition's
	// holder check cannot see an export: wait until the export pass has
	// removed it, and treat an unreadable nvmet tree as exported.
	exported, err := nvmeof.IsPartitionExported(partition.PartitionUUID)
	if err != nil {
		return fmt.Errorf("%w: %s: %w", ErrPartitionStillExported, nvmeof.NicePartitionName(*partition, nodeID), err)
	}
	if exported {
		return fmt.Errorf("%w: %s", ErrPartitionStillExported, nvmeof.NicePartitionName(*partition, nodeID))
	}

	// remove local partition only if it matches the one from volume CR
	err = goparted.RemovePartition(volCtx, partition)
	if err != nil {
		return err
	}
	devicecache.Invalidate(volCtx)
	csilog.LogInfoS(volCtx, "local partition deleted", "partition", nvmeof.NicePartitionName(*partition, nodeID))

	return nil
}
