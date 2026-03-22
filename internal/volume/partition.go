// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume

import (
	"context"
	"fmt"
	"slices"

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

// CreateLocalPartitions creates up to drivesPerCopy partitions for the volume on different local drives.
// Returns nil slice when no drives with sufficient capacity are available (the volume will use remote-only storage).
func CreateLocalPartitions(ctx context.Context, volumeCR *meshstorv1.MeshStorVolume, localNode nodeinfo.NodeInfo) ([]blkid.DeviceInfo, error) {
	if localNode.NodeID == "" {
		return nil, fmt.Errorf("%w: %s", ErrInvalidNode, localNode.NodeID)
	}

	capacityBytes, err := k8s.GetVolumeCapacityBytes(volumeCR)
	if err != nil {
		return nil, err
	}

	selectedBlockDevices, err := localNode.GetSelectedDevices(ctx, capacityBytes)
	if err != nil {
		return nil, err
	}

	if len(selectedBlockDevices) == 0 {
		csilog.LogWarningS(ctx, "no selected block devices found, using remote block devices")
		return nil, nil //nolint:nilnil // it is ok if no free space is found
	}
	deviceNames := lo.Map(selectedBlockDevices, func(device meshstorv1.MeshStorNodeDevice, _ int) string { return device.Spec.Device })
	csilog.LogInfoS(ctx, "selected block devices", "devices", deviceNames)

	drivesPerCopy := max(volumeCR.Spec.DrivesPerCopy, 1)
	if drivesPerCopy > len(selectedBlockDevices) {
		csilog.LogWarningS(ctx, "not enough local drives for drivesPerCopy",
			"drivesPerCopy", drivesPerCopy, "availableDrives", len(selectedBlockDevices))

		return nil, nil //nolint:nilnil // it is ok if no free space is found
	}

	partitions := make([]blkid.DeviceInfo, 0, drivesPerCopy)
	for driveIndex := range drivesPerCopy {
		deviceName := selectedBlockDevices[driveIndex].Spec.Device
		partitionUUID := volumeid.GetPartitionUUID(volumeCR.Name)
		partitionLabel := volumeid.GetPartitionLabel(volumeCR.Name)
		if partitionUUID == "" || partitionLabel == "" {
			return nil, fmt.Errorf("%w: %s", volumeid.ErrInvalidVolumeID, volumeCR.Name)
		}

		partition, err := goparted.CreatePartition(ctx, deviceName, partitionUUID, partitionLabel, capacityBytes)
		if err != nil {
			return nil, err
		}
		devicecache.Invalidate(ctx)
		csilog.LogInfoS(ctx, "created new partition", "partitionName", partition.Name, "partitionUUID", partition.PartitionUUID, "driveIndex", driveIndex)
		partitions = append(partitions, *partition)
	}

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
		err := k8sClient.DeleteVolume(ctx, volumeID)
		if err != nil {
			return false, err
		}
		csilog.LogInfoS(ctx, "CR deleted successfully")

		return true, nil
	}

	remoteNodeNames := lo.Map(volumeCR.Status.Partitions, func(p meshstorv1.MeshStorVolumePartition, _ int) string { return p.NodeID })
	csilog.LogInfoS(ctx, "partitions to be deleted on remote nodes", "nodes", remoteNodeNames)
	err := k8sClient.RequestVolumeAllPartitionsDeletion(ctx, volumeCR)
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
