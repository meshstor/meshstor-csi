// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package csi

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/samber/lo"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/nvmeof"
	"github.com/meshstor/meshstor-csi/internal/volumeid"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/pkg/csilog"
	"github.com/meshstor/meshstor-csi/pkg/goparted"
)

var ErrInvalidNode = errors.New("local node is not found")

// getSelectedBlockDevices gets the selected block devices for the node.
// If no selected block devices are found, we should fallback to remote block devices.
func getSelectedBlockDevices(ctx context.Context, preSelectedBlockDevices []string, capacityBytes uint64) ([]string, error) {
	if len(preSelectedBlockDevices) == 0 {
		// no log entry here, because lack of devices is should be logged on upper level
		return []string{}, nil
	}

	selectedBlockDevices := make([]string, 0)
	if len(preSelectedBlockDevices) == 1 && preSelectedBlockDevices[0] == "any" {
		nvmeDevices, err := volumeid.GetNvmeDevices(ctx)
		if err != nil {
			return []string{}, err
		}
		preSelectedBlockDevices = nvmeDevices
		csilog.LogInfoS(ctx, "found NVME devices", "devices", preSelectedBlockDevices)
	}

	if len(preSelectedBlockDevices) == 0 {
		// no log entry here, because lack of devices is should be logged on upper level
		return []string{}, nil
	}

	cachedDevices, err := devicecache.GetDevices(ctx)
	if err != nil {
		return []string{}, err
	}

	for _, deviceAlias := range preSelectedBlockDevices {
		// try to find the device in /dev directory
		deviceName, found := resolveDeviceAlias(ctx, deviceAlias)
		if !found {
			csilog.LogErrorS(ctx, nil, "failed to access device", "device", deviceAlias)
			continue
		}

		// when found, check if the device type is allowed (use cached device info)
		deviceIndex := slices.IndexFunc(cachedDevices, func(d blkid.DeviceInfo) bool {
			return d.Name == deviceName
		})
		deviceType := ""
		if deviceIndex != -1 {
			deviceType = cachedDevices[deviceIndex].DeviceType
		}
		if !slices.Contains(allowedDeviceTypes, deviceType) {
			csilog.LogErrorS(ctx, nil, "device type is not allowed", "deviceType", deviceType, "device", deviceAlias)
			continue
		}

		// check if it has enough space
		freeSpaceBytes, err := goparted.GetBiggestGap(deviceName)
		if err != nil {
			csilog.LogErrorS(ctx, err, "failed to get free space on device", "devicePath", deviceName)
			continue
		}
		if freeSpaceBytes < capacityBytes {
			csilog.LogWarningS(ctx, "device has not enough space", "device", deviceName, "freeSpaceBytes", freeSpaceBytes, "capacityBytes", capacityBytes)
			continue
		}
		selectedBlockDevices = append(selectedBlockDevices, deviceName)
	}

	return selectedBlockDevices, nil
}

func createLocalPartition(ctx context.Context, volumeCR *meshstorv1.MeshStorVolume, localNode NodeInfo) (*blkid.DeviceInfo, error) {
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

	deviceName := selectedBlockDevices[0].Spec.Device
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
	csilog.LogInfoS(ctx, "created new partition", "partitionName", partition.Name, "partitionUUID", partition.PartitionUUID)

	return partition, nil
}

func cleanupLocalVolumeCR(
	ctx context.Context,
	k8sClient *k8s.Client,
	volumeID string,
	nodeID string,
	volumeCR *meshstorv1.MeshStorVolume,
	partition *blkid.DeviceInfo,
) (bool, error) {
	if volumeCR == nil {
		return true, nil
	}

	if partition != nil {
		volumeCR.Status.Partitions = slices.DeleteFunc(volumeCR.Status.Partitions, func(partitionCR meshstorv1.MeshStorVolumePartition) bool {
			return partitionCR.PartitionUUID == partition.PartitionUUID
		})
	} else {
		// partition is already deleted or never existed, remove it from the list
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
	err := k8sClient.RequestVolumePartitionDeletion(ctx, volumeCR)
	if err != nil {
		return false, err
	}

	err = k8sClient.UpdateVolumeNodeLabels(ctx, volumeCR)
	if err != nil {
		return false, err
	}

	return false, nil
}

func removeLocalPartition(ctx context.Context, volumeID string, nodeID string, volumeCR *meshstorv1.MeshStorVolume) (*blkid.DeviceInfo, error) {
	// get correct local partition UUID from volume CR
	var localCRPartitionUUID string
	if nodeID != "" && volumeCR != nil {
		localCRPartitionUUID, _ = k8s.GetPartitionsFromVolumeCR(volumeCR.Status.Partitions, volumeCR.Spec.NVMEoFNamespaceID, nodeID)
	}

	// find local partition by volume ID
	partition, err := volumeid.FindPartitionByVolumeID(ctx, volumeID)
	if err != nil {
		return nil, err
	}
	if partition == nil {
		if localCRPartitionUUID != "" {
			csilog.LogErrorS(ctx, nil, "no local partition found while CR has partition", "localCRPartitionUUID", localCRPartitionUUID)
		} else {
			csilog.LogInfoS(ctx, "no local partition found")
		}

		return nil, nil //nolint:nilnil // it is ok if nothing to remove
	}

	// check if local partition UUID matches the one from volume CR
	if localCRPartitionUUID != "" && localCRPartitionUUID != partition.PartitionUUID {
		csilog.LogErrorS(ctx, nil, "local partition does not match CR partition", "localPartitionUUID", partition.PartitionUUID, "localCRPartitionUUID", localCRPartitionUUID)

		return nil, nil //nolint:nilnil // it is ok if nothing to remove
	}

	// remove local partition only if it matches the one from volume CR
	err = goparted.RemovePartition(ctx, partition)
	if err != nil {
		return nil, err
	}
	devicecache.Invalidate(ctx)
	csilog.LogInfoS(ctx, "local partition deleted", "partitionUUID", partition.PartitionUUID)

	return partition, nil
}

func zeroSuperblocks(ctx context.Context, localNodeID string, emptyPartitions, nonEmptyPartitions []blkid.DeviceInfo, volumeID string) ([]blkid.DeviceInfo, []blkid.DeviceInfo, error) {
	mdDeviceUUID := volumeid.GetMDDeviceUUID(volumeID)
	zeroedPartitions := []blkid.DeviceInfo{}
	for _, partition := range nonEmptyPartitions {
		if strings.HasPrefix(partition.MDUUID, volumeid.MDPrefix) && partition.MDUUID != mdDeviceUUID {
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
