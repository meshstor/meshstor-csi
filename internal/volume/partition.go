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
// matches the volume's DrivesPerCopy spec (at least 1).
func HasAllLocalPartitions(volumeCR *meshstorv1.MeshStorVolume, localPartitions []blkid.DeviceInfo) bool {
	return len(localPartitions) >= max(volumeCR.Spec.DrivesPerCopy, 1)
}

func IsLocalPartitionsMDEventsCounterEmpty(ctx context.Context, volumeCR *meshstorv1.MeshStorVolume, localPartitions []blkid.DeviceInfo) (bool, error) {
	if !HasAllLocalPartitions(volumeCR, localPartitions) {
		return true, nil
	}
	for _, partition := range localPartitions {
		eventsCounter, err := partition.GetMDEventsCounter(ctx)
		if err != nil {
			return true, err
		}
		if eventsCounter == blkid.MDEventsCounterEmpty {
			return true, nil
		}
	}

	return false, nil
}

// selectAvailableDevices returns block devices suitable for partition creation.
// When excludeOccupied is true, drives that already hold a partition listed in
// existingPartitions are filtered out.
//
//nolint:revive // yes, excludeOccupied is control flag
func selectAvailableDevices(
	ctx context.Context,
	localNode nodeinfo.NodeInfo,
	partitionSize uint64,
	existingPartitions []blkid.DeviceInfo,
	excludeOccupied bool,
) ([]meshstorv1.MeshStorNodeDevice, error) {
	selectedBlockDevices, err := localNode.GetSelectedDevices(ctx, partitionSize)
	if err != nil {
		return nil, err
	}

	if !excludeOccupied {
		return selectedBlockDevices, nil
	}

	occupiedDrives := make(map[string]bool, len(existingPartitions))
	for _, p := range existingPartitions {
		occupiedDrives[p.ParentName] = true
	}

	return lo.Filter(selectedBlockDevices, func(device meshstorv1.MeshStorNodeDevice, _ int) bool {
		return !occupiedDrives[device.Spec.Device]
	}), nil
}

// createPartitionsOnDevices creates up to maxCount partitions of the given size
// on the provided devices. When tolerateErrors is true, individual CreatePartition
// failures are logged and the next device is tried; when false, the first error
// is fatal. Returns only the newly created partitions.
//
//nolint:revive // yes, tolerateErrors is control flag
func createPartitionsOnDevices(
	ctx context.Context,
	volumeName string,
	devices []meshstorv1.MeshStorNodeDevice,
	partitionSize uint64,
	existingPartitions []blkid.DeviceInfo,
	maxCount int,
	tolerateErrors bool,
) ([]blkid.DeviceInfo, error) {
	existingLabels := make([]string, 0, len(existingPartitions))
	for _, p := range existingPartitions {
		if p.PartitionLabel != "" {
			existingLabels = append(existingLabels, p.PartitionLabel)
		}
	}

	created := make([]blkid.DeviceInfo, 0, maxCount)
	for deviceIndex, device := range devices {
		if len(created) >= maxCount {
			break
		}

		partitionUUID := volumeid.GetPartitionUUID(volumeName)
		partitionLabel := volumeid.GetPartitionLabel(volumeName, existingLabels)
		if partitionUUID == "" || partitionLabel == "" {
			return nil, fmt.Errorf("%w: %s", volumeid.ErrInvalidVolumeID, volumeName)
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
		existingLabels = append(existingLabels, partitionLabel)
		devicecache.Invalidate(ctx)
		csilog.LogInfoS(ctx, "created new partition",
			"partitionName", partition.Name, "partitionUUID", partition.PartitionUUID, "driveIndex", deviceIndex)
		created = append(created, *partition)
	}

	return created, nil
}

// CreateLocalPartitions creates partitions for the volume on local drives that don't already have one.
// It skips drives that already hold a partition from localPartitions, creating only the remaining
// partitions needed to reach drivesPerCopy. Returns all local partitions (existing + newly created).
// Returns nil slice when no drives with sufficient capacity are available (the volume will use remote-only storage).
func CreateLocalPartitions(ctx context.Context, volumeCR *meshstorv1.MeshStorVolume, localNode nodeinfo.NodeInfo, localPartitions []blkid.DeviceInfo) ([]blkid.DeviceInfo, error) {
	if localNode.NodeID == "" {
		return nil, fmt.Errorf("%w: %s", ErrInvalidNode, localNode.NodeID)
	}

	drivesPerCopy := max(volumeCR.Spec.DrivesPerCopy, 1)
	if len(localPartitions) >= drivesPerCopy {
		return localPartitions, nil
	}

	capacityBytes, err := k8s.GetVolumeCapacityBytes(volumeCR)
	if err != nil {
		return nil, err
	}
	partitionSize := uint64(k8s.PartitionSizeBytes(int64(capacityBytes), drivesPerCopy)) //nolint:gosec // capacityBytes is checked above

	availableDevices, err := selectAvailableDevices(ctx, localNode, partitionSize, localPartitions, true)
	if err != nil {
		return nil, err
	}

	if len(availableDevices) == 0 {
		csilog.LogWarningS(ctx, "no selected block devices found, using remote block devices")
		return nil, nil //nolint:nilnil // it is ok if no free space is found
	}

	deviceNames := lo.Map(availableDevices, func(device meshstorv1.MeshStorNodeDevice, _ int) string { return device.Spec.Device })
	csilog.LogInfoS(ctx, "selected block devices", "devices", deviceNames)

	remainingCount := drivesPerCopy - len(localPartitions)
	if remainingCount > len(availableDevices) {
		csilog.LogWarningS(ctx, "not enough local drives for drivesPerCopy",
			"drivesPerCopy", drivesPerCopy, "existingPartitions", len(localPartitions),
			"remainingCount", remainingCount, "availableDrives", len(availableDevices))

		return nil, nil //nolint:nilnil // it is ok if no free space is found
	}

	newPartitions, err := createPartitionsOnDevices(ctx, volumeCR.Name, availableDevices[:remainingCount], partitionSize, localPartitions, remainingCount, false)
	if err != nil {
		return nil, err
	}

	partitions := make([]blkid.DeviceInfo, 0, drivesPerCopy)
	partitions = append(partitions, localPartitions...)
	partitions = append(partitions, newPartitions...)

	slices.SortFunc(partitions, func(a, b blkid.DeviceInfo) int {
		return strings.Compare(a.PartitionUUID, b.PartitionUUID)
	})

	return partitions, nil
}

// CleanupLocalVolumeCR removes local partition entries from the volume CR and deletes
// the CR if no partitions remain. With DrivesPerCopy > 1, multiple partitions may
// need to be removed for the same node.
func CleanupLocalVolumeCR(
	ctx context.Context,
	k8sClient *k8s.Client,
	volumeID string,
	nodeID string,
	volumeCR *meshstorv1.MeshStorVolume,
	removedPartitions []blkid.DeviceInfo,
) (bool, error) {
	if volumeCR == nil {
		return true, nil
	}

	// Re-fetch the CR to get the latest ResourceVersion. The passed-in volumeCR
	// was read at the start of the reconcile loop and may be stale by now because
	// other operations (e.g. NodeUnstageVolume) could have updated it concurrently.
	volumeCR, err := k8sClient.GetVolume(ctx, volumeID)
	if err != nil {
		return false, fmt.Errorf("failed to get fresh volume CR: %w", err)
	}

	if len(removedPartitions) > 0 {
		removedUUIDs := make(map[string]bool, len(removedPartitions))
		for _, p := range removedPartitions {
			removedUUIDs[p.PartitionUUID] = true
		}
		volumeCR.Status.Partitions = slices.DeleteFunc(volumeCR.Status.Partitions, func(partitionCR meshstorv1.MeshStorVolumePartition) bool {
			return removedUUIDs[partitionCR.PartitionUUID]
		})
	} else {
		// partitions are already deleted or never existed, remove all entries for this node
		volumeCR.Status.Partitions = slices.DeleteFunc(volumeCR.Status.Partitions, func(partitionCR meshstorv1.MeshStorVolumePartition) bool {
			return partitionCR.NodeID == nodeID
		})
	}

	if len(volumeCR.Status.Partitions) == 0 {
		err = k8sClient.DeleteVolume(ctx, volumeID)
		if err != nil {
			return false, err
		}
		csilog.LogInfoS(ctx, "CR deleted successfully")

		return true, nil
	}

	remoteNodeNames := lo.Map(volumeCR.Status.Partitions, func(p meshstorv1.MeshStorVolumePartition, _ int) string { return p.NodeID })
	csilog.LogInfoS(ctx, "partitions to be deleted on remote nodes", "nodes", remoteNodeNames)
	err = k8sClient.RequestVolumeAllPartitionsDeletion(ctx, volumeCR)
	if err != nil {
		return false, err
	}

	err = k8sClient.UpdateVolumeNodeLabels(ctx, volumeCR)
	if err != nil {
		return false, err
	}

	return false, nil
}

func RemoveLocalPartition(ctx context.Context, partition *blkid.DeviceInfo, nodeID string, volumeCR *meshstorv1.MeshStorVolume) error {
	// get correct local partition UUIDs from volume CR
	var localCRPartitionUUIDs []string
	if nodeID != "" && volumeCR != nil {
		localCRPartitionUUIDs, _ = k8s.GetPartitionsFromVolumeCR(volumeCR.Status.Partitions, nodeID)
	}

	// find local partition by volume ID
	if partition == nil {
		if len(localCRPartitionUUIDs) > 0 {
			csilog.LogErrorS(ctx, nil, "no local partition found while CR has partitions", "localCRPartitionUUIDs", localCRPartitionUUIDs)
		} else {
			csilog.LogInfoS(ctx, "no local partition found")
		}

		return nil // it is ok if nothing to remove
	}

	// check if local partition UUID matches one of the UUIDs from volume CR
	if len(localCRPartitionUUIDs) > 0 && !slices.Contains(localCRPartitionUUIDs, partition.PartitionUUID) {
		csilog.LogErrorS(ctx, nil, "local partition does not match any CR partition", "localPartitionUUID", partition.PartitionUUID, "localCRPartitionUUIDs", localCRPartitionUUIDs)

		return nil // skip removal when UUID doesn't match any CR partition
	}

	// remove local partition only if it matches the one from volume CR
	err := goparted.RemovePartition(ctx, partition)
	if err != nil {
		return err
	}
	devicecache.Invalidate(ctx)
	csilog.LogInfoS(ctx, "local partition deleted", "partitionUUID", partition.PartitionUUID)

	return nil
}

func ZeroSuperblocks(ctx context.Context, localNodeID string, emptyPartitions, nonEmptyPartitions []blkid.DeviceInfo, volumeID string) ([]blkid.DeviceInfo, []blkid.DeviceInfo, error) {
	mdDeviceUUID := volumeid.GetMDDeviceUUID(volumeID)
	zeroedPartitions := []blkid.DeviceInfo{}
	for _, partition := range nonEmptyPartitions {
		if volumeid.IsMDUUIDMismatch(partition.MDUUID, mdDeviceUUID) {
			err := goparted.ZeroSuperblock(ctx, partition.Name, partition.ParentName)
			if err != nil {
				csilog.LogErrorS(ctx, err, "failed to zero superblock", "partition", nvmeof.NicePartitionName(partition, localNodeID))
				return nil, nil, status.Errorf(codes.Unavailable, "Failed to zero superblock: %v", err)
			}
			devicecache.Invalidate(ctx)
			zeroedPartitions = append(zeroedPartitions, partition)
			csilog.LogInfoS(ctx, "zeroed superblock", "partition", nvmeof.NicePartitionName(partition, localNodeID))
		}
	}

	emptyPartitions = append(emptyPartitions, zeroedPartitions...)
	nonEmptyPartitions = slices.DeleteFunc(nonEmptyPartitions, func(nonEmptyPartition blkid.DeviceInfo) bool {
		return slices.ContainsFunc(zeroedPartitions, func(zeroedPartition blkid.DeviceInfo) bool {
			return zeroedPartition.Name == nonEmptyPartition.Name
		})
	})

	return emptyPartitions, nonEmptyPartitions, nil
}
