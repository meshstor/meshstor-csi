// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume

import (
	"context"
	"fmt"
	"path/filepath"

	"github.com/meshstor/meshstor-csi/internal/mdraid"
	"github.com/meshstor/meshstor-csi/internal/nvmeof"
	"github.com/meshstor/meshstor-csi/internal/volumeid"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/pkg/csilog"
	"github.com/meshstor/meshstor-csi/pkg/goparted"
)

func CreateMDDevice(ctx context.Context, volumeID string, partition *blkid.DeviceInfo, connectedPartitions []blkid.DeviceInfo) (string, error) {
	mdDeviceName := mdraid.CalculateNextDeviceName()
	mdDeviceUUID := volumeid.GetMDDeviceUUID(volumeID)
	if mdDeviceUUID == "" {
		return "", ErrGetMDUUIDFailed
	}

	allPartitionPaths := make([]string, 0, len(connectedPartitions)+1)
	for _, partition := range connectedPartitions {
		if volumeid.IsMDUUIDMismatch(partition.MDUUID, mdDeviceUUID) {
			csilog.LogErrorS(ctx, nil, "MDUUID mismatch, skipping partition", "partitionMDUUID", partition.MDUUID, "mdDeviceUUID", mdDeviceUUID)
			continue
		}
		allPartitionPaths = append(allPartitionPaths, filepath.Join("/dev", partition.Name))
	}
	if partition != nil {
		if volumeid.IsMDUUIDMismatch(partition.MDUUID, mdDeviceUUID) {
			csilog.LogErrorS(ctx, nil, "MDUUID mismatch, skipping partition", "partitionMDUUID", partition.MDUUID, "mdDeviceUUID", mdDeviceUUID)
		} else {
			allPartitionPaths = append(allPartitionPaths, filepath.Join("/dev", partition.Name))
		}
	}
	if len(allPartitionPaths) == 0 {
		return "", ErrNoPartitionsFound
	} else if len(allPartitionPaths) == 1 {
		allPartitionPaths = append(allPartitionPaths, "missing")
	}

	err := mdraid.Create(ctx, mdDeviceName, mdDeviceUUID, allPartitionPaths)
	if err != nil {
		return "", err
	}

	err = goparted.WaitForMDDevice(ctx, mdDeviceName)
	if err != nil {
		return "", err
	}
	csilog.LogInfoS(ctx, "created MD device", "mdDeviceName", mdDeviceName)

	return mdDeviceName, nil
}

//nolint:revive // empty is not control flag
func AddPartitionsToMDDevice(ctx context.Context, localNodeID string, mdDeviceUUID string, mdDeviceName string, empty bool, partition *blkid.DeviceInfo, partitions []blkid.DeviceInfo) error {
	allPartitionPaths := make([]string, 0, len(partitions)+1)
	allPartitionUUIDs := make([]string, 0, len(partitions)+1)
	if partition != nil {
		switch {
		case volumeid.IsMDUUIDMismatch(partition.MDUUID, mdDeviceUUID):
			csilog.LogErrorS(ctx, nil, "MDUUID mismatch, skipping partition", "partitionMDUUID", partition.MDUUID, "mdDeviceUUID", mdDeviceUUID)
		case len(partition.Holders) > 0:
			csilog.LogErrorS(ctx, nil, "local partition has holders, skipping", "partitionName", partition.Name, "holders", partition.Holders)
		default:
			allPartitionPaths = append(allPartitionPaths, filepath.Join("/dev", partition.Name))
			allPartitionUUIDs = append(allPartitionUUIDs, nvmeof.NicePartitionName(*partition, localNodeID))
		}
	}
	for _, partition := range partitions {
		if len(partition.Holders) > 0 {
			csilog.LogErrorS(ctx, nil, "remote partition has holders, skipping", "partitionName", partition.Name, "holders", partition.Holders)
			continue
		}
		if volumeid.IsMDUUIDMismatch(partition.MDUUID, mdDeviceUUID) {
			csilog.LogErrorS(ctx, nil, "MDUUID mismatch, skipping partition", "partitionMDUUID", partition.MDUUID, "mdDeviceUUID", mdDeviceUUID)
			continue
		}
		allPartitionPaths = append(allPartitionPaths, filepath.Join("/dev", partition.Name))
		allPartitionUUIDs = append(allPartitionUUIDs, nvmeof.NicePartitionName(partition, localNodeID))
	}
	if len(allPartitionPaths) == 0 {
		return nil
	}

	reAdd := !empty
	err := mdraid.AddMembers(ctx, mdDeviceName, allPartitionPaths, reAdd)
	if err != nil {
		return err
	}
	csilog.LogInfoS(ctx, "added partitions to MD device", "mdDeviceName", mdDeviceName, "partitions", allPartitionUUIDs)

	return nil
}

func AssembleMDDevice(ctx context.Context, localNodeID string, volumeID string, partition *blkid.DeviceInfo, nonEmptyPartitions []blkid.DeviceInfo) (string, error) {
	// stop MD device
	mdDevice, err := FindMDDeviceByVolumeID(ctx, volumeID)
	if err == nil && mdDevice != nil {
		err = UnmountMDDevice(ctx, mdDevice.Name)
		if err != nil {
			csilog.LogErrorS(ctx, err, "failed to unmount MD device", "mdDeviceName", mdDevice.Name)
			return "", err
		}

		err = mdraid.Stop(ctx, mdDevice.Name)
		if err != nil {
			return "", err
		}
		csilog.LogInfoS(ctx, "stopped MD device", "mdDeviceName", mdDevice.Name)
	}

	// add non-empty local partition to assemble previously formatted MD device
	allPartitionPaths := make([]string, 0)
	allPartitionUUIDs := make([]string, 0)
	if partition != nil {
		eventsCounter, err := partition.GetMDEventsCounter(ctx)
		if err != nil {
			return "", fmt.Errorf("%w: %w", ErrGetMDEventsCounterFailed, err)
		}
		if eventsCounter != blkid.MDEventsCounterEmpty {
			allPartitionPaths = append(allPartitionPaths, filepath.Join("/dev", partition.Name))
			allPartitionUUIDs = append(allPartitionUUIDs, nvmeof.NicePartitionName(*partition, localNodeID))
		}
	}

	// add remote partitions to assemble
	mdDeviceUUID := volumeid.GetMDDeviceUUID(volumeID)
	for _, partition := range nonEmptyPartitions {
		if volumeid.IsMDUUIDMismatch(partition.MDUUID, mdDeviceUUID) {
			csilog.LogErrorS(ctx, nil, "MDUUID mismatch, skipping partition", "partitionMDUUID", partition.MDUUID, "mdDeviceUUID", mdDeviceUUID)
			continue
		}
		allPartitionPaths = append(allPartitionPaths, filepath.Join("/dev", partition.Name))
		allPartitionUUIDs = append(allPartitionUUIDs, nvmeof.NicePartitionName(partition, localNodeID))
	}
	if len(allPartitionPaths) == 0 {
		return "", fmt.Errorf("%w: no partitions to assemble", volumeid.ErrInvalidVolumeID)
	}

	mdDeviceName := mdraid.CalculateNextDeviceName()
	err = mdraid.Assemble(ctx, mdDeviceName, allPartitionPaths)
	if err != nil {
		return "", err
	}
	csilog.LogInfoS(ctx, "assembled MD device", "mdDeviceName", mdDeviceName, "partitions", allPartitionUUIDs)

	return mdDeviceName, nil
}
