// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume

import (
	"context"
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
	LogConnectedPartitions(ctx, emptyPartitions, nonEmptyPartitions, localNodeID)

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
		if volumeCRIndex < 0 {
			csilog.LogWarningS(volCtx, "volume CR not found, skipping assemble", "volumeID", volumeID)
			continue
		}
		volumeCR := &volumeCRs[volumeCRIndex]
		if len(localPartitions) > 0 && !HasAllLocalPartitions(volumeCR, localPartitions) {
			csilog.LogWarningS(volCtx, "local partitions count does not match stripeWidth",
				"localPartitions", len(localPartitions), "stripeWidth", max(volumeCR.Spec.StripeWidth, 1))
		}
		_, err = AssembleMDDevice(
			volCtx,
			localNodeID,
			volumeID,
			k8s.EffectiveSubsystem(volumeCR),
			k8s.EffectiveBitmap(volumeCR),
			localPartitions,
			partitions,
		)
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
		if mdraid.HasAllMembers(mdDevice, volumeCR.Spec.ReplicaCount, volumeCR.Spec.StripeWidth) {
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
// healthy MD devices. Routing splits by array fullness:
//
//   - Array full (HasAllMembers) with at least one undersized member — the
//     expansion-staging case. Each fresh partition is added directly via the
//     batch AddPartitionsToMDDevice(..., empty=true, ...) so it becomes an idle
//     spare for a later expansion `--replace`. This path is intentionally NOT
//     serialized: the follow-on `--replace` inherits the replaced member's
//     superblock role, so the stripe key (SK) is preserved without per-tick
//     role verification.
//   - Array NOT full (a genuine raid role is missing) — the HEAL case. Eligible
//     fresh spares are accumulated per MD device and added one slot at a time
//     via addFreshSpareSerialized, which gates each add on the target stripe
//     column still holding a surviving member (a rebuild source) and seats only
//     the spare whose on-disk YY matches that column, so a fresh `--add` can
//     never silently seat a spare in the wrong stripe.
//
//nolint:funlen // cohesive routing: classify each partition then serialize the per-MD heal
func IntegrateEmptyPartitions(
	ctx context.Context,
	emptyPartitions []blkid.DeviceInfo,
	localNodeID string,
	volumeCRs []meshstorv1.MeshStorVolume,
	healthyMDDevices map[string]blkid.DeviceInfo,
	devices []blkid.DeviceInfo,
) {
	// Group fresh spares by their target MD device, carrying the resolved volume
	// CR and MD device so the heal loop below never has to re-resolve them (and
	// never has to swallow a lookup error).
	type mdHealGroup struct {
		volumeCR *meshstorv1.MeshStorVolume
		mdDevice blkid.DeviceInfo
		spares   []blkid.DeviceInfo
	}
	groups := make(map[string]*mdHealGroup)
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
		group, ok := groups[mdDeviceUUID]
		if !ok {
			group = &mdHealGroup{volumeCR: volumeCR, mdDevice: mdDevice}
			groups[mdDeviceUUID] = group
		}
		group.spares = append(group.spares, partition)
	}

	for mdDeviceUUID, group := range groups {
		volumeCR := group.volumeCR
		mdDevice := group.mdDevice
		volCtx := csilog.ContextEnrichPVC(ctx, volumeCR.GetName())
		if mdraid.HasAllMembers(mdDevice, volumeCR.Spec.ReplicaCount, volumeCR.Spec.StripeWidth) {
			targetSize, sizeErr := k8s.GetPartitionCapacityBytes(volumeCR)
			if sizeErr != nil {
				csilog.LogErrorS(volCtx, sizeErr, "failed to get target partition size")

				continue
			}
			expectedMembers := volumeCR.Spec.ReplicaCount * max(volumeCR.Spec.StripeWidth, 1)
			members := filterMDMembers(devices, &mdDevice)
			if countResizedInSyncMembers(members, targetSize) >= expectedMembers {
				// Array full and all members at target — nothing to add.
				continue
			}
			// Array full but at least one member undersized — add as spare for expansion.
			// Direct batch add: the follow-on `--replace` is SK-preserving via superblock roles.
			err := AddPartitionsToMDDevice(volCtx, localNodeID, mdDeviceUUID, mdDevice.Name, true, nil, group.spares)
			if err != nil {
				csilog.LogErrorS(volCtx, err, "failed to add partitions to MD device", "mdDevice", mdDevice.Name)
			}

			continue
		}

		err := addFreshSpareSerialized(volCtx, localNodeID, mdDevice, group.spares, volumeCR.Spec.ReplicaCount, volumeCR.Spec.StripeWidth)
		if err != nil {
			csilog.LogErrorS(volCtx, err, "failed to add fresh spare to MD device", "mdDevice", mdDevice.Name)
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
