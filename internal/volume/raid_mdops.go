// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"

	"github.com/meshstor/meshstor-csi/internal/mdraid"
	"github.com/meshstor/meshstor-csi/internal/nvmeof"
	"github.com/meshstor/meshstor-csi/internal/volumeid"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/pkg/csilog"
	"github.com/meshstor/meshstor-csi/pkg/goparted"
)

func CreateMDDevice(ctx context.Context, volumeID string, numberOfCopies int, drivesPerCopy int, localPartitions []blkid.DeviceInfo, connectedPartitions []blkid.DeviceInfo) (string, error) {
	mdDeviceName := mdraid.CalculateNextDeviceName()
	mdDeviceUUID := volumeid.GetMDDeviceUUID(volumeID)
	if mdDeviceUUID == "" {
		return "", ErrGetMDUUIDFailed
	}

	allPartitionPaths := InterleaveMDPartitions(ctx, numberOfCopies, drivesPerCopy, localPartitions, connectedPartitions, mdDeviceUUID)
	if len(allPartitionPaths) == 0 {
		return "", ErrNoPartitionsFound
	}

	err := mdraid.Create(ctx, mdDeviceName, mdDeviceUUID, numberOfCopies, drivesPerCopy, allPartitionPaths)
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

// InterleaveMDPartitions orders partitions so that each RAID10 mirror group
// contains drives from different nodes. For layout n{effectiveCopies},
// consecutive effectiveCopies devices form a mirror group. Local partitions
// are placed first in each group for lower read latency.
//
// Without interleaving, all remote partitions come first followed by all local
// ones, which puts same-node drives into the same mirror pair — losing an
// entire mirror group if that node fails.
func InterleaveMDPartitions(ctx context.Context, numberOfCopies int, drivesPerCopy int, localPartitions []blkid.DeviceInfo, connectedPartitions []blkid.DeviceInfo, mdDeviceUUID string) []string {
	effectiveCopies := max(numberOfCopies, 2) //nolint:mnd // match DetermineRAIDLevel: at least 2 copies for resync support

	// Filter and group connected partitions by NVMEoFNamespaceID (= drive index).
	connectedByNSID := make(map[uint32][]string, drivesPerCopy)
	for _, partition := range connectedPartitions {
		if volumeid.IsMDUUIDMismatch(partition.MDUUID, mdDeviceUUID) {
			csilog.LogErrorS(ctx, nil, "MDUUID mismatch, skipping partition", "partitionMDUUID", partition.MDUUID, "mdDeviceUUID", mdDeviceUUID)
			continue
		}
		connectedByNSID[partition.NVMEoFNamespaceID] = append(connectedByNSID[partition.NVMEoFNamespaceID], filepath.Join("/dev", partition.Name))
	}

	// Collect and sort unique NSIDs to get a stable drive-index ordering.
	nsids := make([]uint32, 0, len(connectedByNSID))
	for nsid := range connectedByNSID {
		nsids = append(nsids, nsid)
	}
	slices.Sort(nsids)

	// Filter local partitions (sorted by PartitionUUID = positional drive index).
	validLocalPaths := make([]string, 0, len(localPartitions))
	for _, lp := range localPartitions {
		if volumeid.IsMDUUIDMismatch(lp.MDUUID, mdDeviceUUID) {
			csilog.LogErrorS(ctx, nil, "MDUUID mismatch, skipping local partition", "partitionMDUUID", lp.MDUUID, "mdDeviceUUID", mdDeviceUUID)
			continue
		}
		validLocalPaths = append(validLocalPaths, filepath.Join("/dev", lp.Name))
	}

	// Return early if no real partitions survived filtering.
	if len(validLocalPaths) == 0 && len(connectedByNSID) == 0 {
		return nil
	}

	// Build interleaved list: for each drive index, local partition first,
	// then connected partitions, padded with "missing" to effectiveCopies.
	raidDevices := effectiveCopies * drivesPerCopy
	allPaths := make([]string, 0, raidDevices)
	for driveIndex := range drivesPerCopy {
		group := make([]string, 0, effectiveCopies)

		// Local partition first (position in sorted slice = drive index).
		if driveIndex < len(validLocalPaths) {
			group = append(group, validLocalPaths[driveIndex])
		}

		// Connected partitions for this drive index (by NSID).
		if driveIndex < len(nsids) {
			group = append(group, connectedByNSID[nsids[driveIndex]]...)
		}

		// Pad to effectiveCopies with "missing" placeholders.
		for len(group) < effectiveCopies {
			group = append(group, "missing")
		}
		allPaths = append(allPaths, group...)
	}

	return allPaths
}

//nolint:revive // empty is not control flag
func AddPartitionsToMDDevice(ctx context.Context, localNodeID string, mdDeviceUUID string, mdDeviceName string, empty bool, localPartitions []blkid.DeviceInfo, partitions []blkid.DeviceInfo) error {
	allPartitionPaths := make([]string, 0, len(partitions)+len(localPartitions))
	allPartitionUUIDs := make([]string, 0, len(partitions)+len(localPartitions))
	for _, localPartition := range localPartitions {
		switch {
		case volumeid.IsMDUUIDMismatch(localPartition.MDUUID, mdDeviceUUID):
			csilog.LogErrorS(ctx, nil, "MDUUID mismatch, skipping local partition", "partitionMDUUID", localPartition.MDUUID, "mdDeviceUUID", mdDeviceUUID)
		case len(localPartition.Holders) > 0:
			csilog.LogErrorS(ctx, nil, "local partition has holders, skipping", "partitionName", localPartition.Name, "holders", localPartition.Holders)
		default:
			allPartitionPaths = append(allPartitionPaths, filepath.Join("/dev", localPartition.Name))
			allPartitionUUIDs = append(allPartitionUUIDs, nvmeof.NicePartitionName(localPartition, localNodeID))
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

func AssembleMDDevice(ctx context.Context, localNodeID string, volumeID string, localPartitions []blkid.DeviceInfo, nonEmptyPartitions []blkid.DeviceInfo) (string, error) {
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

	// add non-empty local partitions to assemble previously formatted MD device
	allPartitionPaths := make([]string, 0, len(localPartitions)+len(nonEmptyPartitions))
	allPartitionUUIDs := make([]string, 0, len(localPartitions)+len(nonEmptyPartitions))
	for _, localPartition := range localPartitions {
		eventsCounter, lpErr := localPartition.GetMDEventsCounter(ctx)
		if lpErr != nil {
			return "", fmt.Errorf("%w: %w", ErrGetMDEventsCounterFailed, lpErr)
		}
		if eventsCounter != blkid.MDEventsCounterEmpty {
			allPartitionPaths = append(allPartitionPaths, filepath.Join("/dev", localPartition.Name))
			allPartitionUUIDs = append(allPartitionUUIDs, nvmeof.NicePartitionName(localPartition, localNodeID))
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
