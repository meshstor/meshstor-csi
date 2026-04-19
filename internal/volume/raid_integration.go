// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume

import (
	"context"
	"slices"

	"github.com/samber/lo"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/mdraid"
	"github.com/meshstor/meshstor-csi/internal/nodeinfo"
	"github.com/meshstor/meshstor-csi/internal/nvmeof"
	"github.com/meshstor/meshstor-csi/internal/volumeid"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/pkg/csilog"
)

func AddImportedPartitions(
	ctx context.Context,
	volumeCRs []meshstorv1.MeshStorVolume,
	localNodeID string,
	nodes map[string]nodeinfo.NodeInfo,
) error {
	emptyPartitions, nonEmptyPartitions, err := ConnectRemotePartitions(ctx, volumeCRs, localNodeID, nodes)
	if err != nil {
		return err
	}
	emptyPartitionNames := lo.Map(emptyPartitions, func(p blkid.DeviceInfo, _ int) string { return nvmeof.NicePartitionName(p, localNodeID) })
	if len(emptyPartitionNames) > 0 {
		csilog.LogInfoS(ctx, "empty remote partitions", "partitions", emptyPartitionNames)
	}
	nonEmptyPartitionNames := lo.Map(nonEmptyPartitions, func(p blkid.DeviceInfo, _ int) string { return nvmeof.NicePartitionName(p, localNodeID) })
	if len(nonEmptyPartitionNames) > 0 {
		csilog.LogInfoS(ctx, "non-empty remote partitions", "partitions", nonEmptyPartitionNames)
	}

	devices, err := devicecache.GetDevices(ctx)
	if err != nil {
		return err
	}

	healthyMDDevices, unhealthyMDDevices := ClassifyMDDevices(ctx, devices)
	assembleMDDevices := IntegrateNonEmptyPartitions(ctx, nonEmptyPartitions, localNodeID, volumeCRs, healthyMDDevices, unhealthyMDDevices)
	IntegrateEmptyPartitions(ctx, emptyPartitions, localNodeID, volumeCRs, healthyMDDevices, devices)

	for volumeID, partitions := range assembleMDDevices {
		volCtx := csilog.ContextEnrichPVC(ctx, volumeID)
		localPartitions, err := volumeid.FindPartitionsByVolumeID(volCtx, volumeID)
		if err != nil {
			csilog.LogErrorS(volCtx, err, "failed to find partitions by volume ID")
			continue
		}
		volumeCRIndex := slices.IndexFunc(volumeCRs, func(v meshstorv1.MeshStorVolume) bool { return v.Name == volumeID })
		if volumeCRIndex >= 0 && len(localPartitions) > 0 && !HasAllLocalPartitions(&volumeCRs[volumeCRIndex], localPartitions) {
			csilog.LogWarningS(volCtx, "local partitions count does not match drivesPerCopy",
				"localPartitions", len(localPartitions), "drivesPerCopy", max(volumeCRs[volumeCRIndex].Spec.DrivesPerCopy, 1))
		}
		_, err = AssembleMDDevice(volCtx, localNodeID, volumeID, localPartitions, partitions)
		if err != nil {
			csilog.LogErrorS(volCtx, err, "failed to assemble MD device")
			continue
		}
	}

	return nil
}

// ClassifyMDDevices separates MD devices into healthy (active members) and
// unhealthy (no active members) maps, keyed by MDUUID.
func ClassifyMDDevices(ctx context.Context, devices []blkid.DeviceInfo) (map[string]blkid.DeviceInfo, map[string][]blkid.DeviceInfo) {
	healthyMDDevices := make(map[string]blkid.DeviceInfo, 0)
	unhealthyMDDevices := make(map[string][]blkid.DeviceInfo, 0)
	for _, device := range devices {
		if !device.IsMDDevice() {
			continue
		}
		if mdraid.HasActiveMembers(device) {
			duplicateMD, duplicateFound := healthyMDDevices[device.MDUUID]
			if duplicateFound {
				csilog.LogErrorS(
					ctx,
					nil,
					"multiple healthy MD devices found with the same MDUUID, manual MD device stop is necessary",
					"mdDevices",
					[]string{duplicateMD.Name, device.Name},
					"mdDeviceUUID",
					device.MDUUID,
				)

				continue
			}
			healthyMDDevices[device.MDUUID] = device

			continue
		}
		unhealthyMDDevices[device.MDUUID] = append(unhealthyMDDevices[device.MDUUID], device)
	}

	return healthyMDDevices, unhealthyMDDevices
}

// IntegrateNonEmptyPartitions adds non-empty remote partitions to existing
// healthy MD devices or queues them for assembly. Returns a map of volume IDs
// to partitions that need new MD device assembly.
func IntegrateNonEmptyPartitions(
	ctx context.Context,
	nonEmptyPartitions []blkid.DeviceInfo,
	localNodeID string,
	volumeCRs []meshstorv1.MeshStorVolume,
	healthyMDDevices map[string]blkid.DeviceInfo,
	unhealthyMDDevices map[string][]blkid.DeviceInfo,
) map[string][]blkid.DeviceInfo {
	assembleMDDevices := make(map[string][]blkid.DeviceInfo, 0)
	for _, partition := range nonEmptyPartitions {
		volumeCR, err := FindVolumeCRByPartitionUUID(partition, localNodeID, volumeCRs)
		if err != nil {
			csilog.LogErrorS(ctx, err, "failed to find volume CR by partition UUID", "partition", nvmeof.NicePartitionName(partition, localNodeID))
			continue
		}
		volCtx := csilog.ContextEnrichPVC(ctx, volumeCR.GetName())
		mdDeviceUUID := volumeid.GetMDDeviceUUID(volumeCR.GetName())
		mdDevice, healthyFound := healthyMDDevices[mdDeviceUUID]
		if !healthyFound {
			_, unhealthyFound := unhealthyMDDevices[mdDeviceUUID]
			if unhealthyFound {
				csilog.LogErrorS(volCtx, nil, "unhealthy MD device found", "partition", nvmeof.NicePartitionName(partition, localNodeID))
				continue
			}
			assembleMDDevices[volumeCR.GetName()] = append(assembleMDDevices[volumeCR.GetName()], partition)

			continue
		}
		if mdraid.HasAllMembers(mdDevice, volumeCR.Spec.NumberOfCopies, volumeCR.Spec.DrivesPerCopy) {
			// All members are present, no need to add the partition, member replacement is handled by ProcessMemberReplacements.
			continue
		}
		err = AddPartitionsToMDDevice(volCtx, localNodeID, mdDeviceUUID, mdDevice.Name, false, nil, []blkid.DeviceInfo{partition})
		if err != nil {
			csilog.LogErrorS(volCtx, err, "failed to add partitions to MD device", "partition", nvmeof.NicePartitionName(partition, localNodeID))
			continue
		}
	}

	return assembleMDDevices
}

// IntegrateEmptyPartitions adds empty (fresh) remote partitions to existing
// healthy MD devices.
func IntegrateEmptyPartitions(
	ctx context.Context,
	emptyPartitions []blkid.DeviceInfo,
	localNodeID string,
	volumeCRs []meshstorv1.MeshStorVolume,
	healthyMDDevices map[string]blkid.DeviceInfo,
	devices []blkid.DeviceInfo,
) {
	for _, partition := range emptyPartitions {
		volumeCR, err := FindVolumeCRByPartitionUUID(partition, localNodeID, volumeCRs)
		if err != nil {
			csilog.LogErrorS(ctx, err, "failed to find volume CR by partition UUID", "partition", nvmeof.NicePartitionName(partition, localNodeID))
			continue
		}
		volCtx := csilog.ContextEnrichPVC(ctx, volumeCR.GetName())
		if volumeCR.Spec.FormattedAt.IsZero() {
			csilog.LogWarningS(volCtx, "PVC is not formatted, formatted MD device should be created by NodeStageVolume event")
			continue
		}
		mdDeviceUUID := volumeid.GetMDDeviceUUID(volumeCR.GetName())
		mdDevice, found := healthyMDDevices[mdDeviceUUID]
		if !found {
			csilog.LogErrorS(volCtx, nil, "no healthy MD device found", "partition", nvmeof.NicePartitionName(partition, localNodeID))
			continue
		}
		if mdraid.HasAllMembers(mdDevice, volumeCR.Spec.NumberOfCopies, volumeCR.Spec.DrivesPerCopy) {
			targetSize, sizeErr := k8s.GetPartitionCapacityBytes(volumeCR)
			if sizeErr != nil {
				csilog.LogErrorS(volCtx, sizeErr, "failed to get target partition size", "partition", nvmeof.NicePartitionName(partition, localNodeID))

				continue
			}
			expectedMembers := volumeCR.Spec.NumberOfCopies * max(volumeCR.Spec.DrivesPerCopy, 1)
			members := filterMDMembers(devices, &mdDevice)
			if countResizedInSyncMembers(members, targetSize) >= expectedMembers {
				// Array full and all members at target — nothing to add.
				continue
			}
			// Array full but at least one member undersized — add as spare for expansion.
		}
		err = AddPartitionsToMDDevice(volCtx, localNodeID, mdDeviceUUID, mdDevice.Name, true, nil, []blkid.DeviceInfo{partition})
		if err != nil {
			csilog.LogErrorS(volCtx, err, "failed to add partitions to MD device", "partition", nvmeof.NicePartitionName(partition, localNodeID))
			continue
		}
	}
}

func FindVolumeCRByPartitionUUID(partition blkid.DeviceInfo, nodeID string, volumeCRs []meshstorv1.MeshStorVolume) (*meshstorv1.MeshStorVolume, error) {
	for _, volumeCR := range volumeCRs {
		if volumeCR.Status.NodeName != nodeID {
			continue
		}
		remoteNodeID := nvmeof.ParseRemoteNodeIDFromNQN(partition.NVMEoFQualifiedName)
		for _, remotePartition := range volumeCR.Status.Partitions {
			if remotePartition.NodeID != remoteNodeID {
				continue
			}
			if remotePartition.PartitionUUID != partition.PartitionUUID {
				continue
			}
			if !slices.Contains(k8s.MountablePartitionStates, remotePartition.State) {
				continue
			}

			return &volumeCR, nil
		}
	}

	return nil, ErrVolumeCRNotFound
}
