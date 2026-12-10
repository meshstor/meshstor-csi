// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume

import (
	"context"
	"fmt"
	"slices"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/mdraid"
	"github.com/meshstor/meshstor-csi/internal/nodeinfo"
	"github.com/meshstor/meshstor-csi/internal/nvmeof"
	"github.com/meshstor/meshstor-csi/internal/volumeid"
	"github.com/meshstor/meshstor-csi/internal/volumelock"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/pkg/csilog"
)

//nolint:funlen // one try-locked gate->assemble->bump sequence per queued volume
func AddImportedPartitions(
	ctx context.Context,
	k8sClient *k8s.Client,
	volumeLock *volumelock.Map,
	volumeCRs []meshstorv1.MeshStorVolume,
	localNodeID string,
	nodes map[string]nodeinfo.NodeInfo,
	keys nvmeof.AuthenticationKeys,
) error {
	emptyPartitions, nonEmptyPartitions, err := ConnectRemotePartitions(ctx, volumeCRs, localNodeID, nodes, keys)
	if err != nil {
		return err
	}
	LogConnectedPartitions(ctx, emptyPartitions, nonEmptyPartitions, localNodeID)

	devices, err := devicecache.GetDevices(ctx)
	if err != nil {
		return err
	}

	healthyMDDevices, unhealthyMDDevices := ClassifyMDDevices(ctx, devices)
	assembleMDDevices := IntegrateNonEmptyPartitions(ctx, k8sClient, volumeLock, nonEmptyPartitions, localNodeID, volumeCRs, healthyMDDevices, unhealthyMDDevices)
	IntegrateEmptyPartitions(ctx, volumeLock, emptyPartitions, localNodeID, volumeCRs, healthyMDDevices)

	for volumeID, partitions := range assembleMDDevices {
		volCtx := csilog.ContextEnrichPVC(ctx, volumeID)
		volumeCRIndex := slices.IndexFunc(volumeCRs, func(v meshstorv1.MeshStorVolume) bool { return v.Name == volumeID })
		if volumeCRIndex < 0 {
			csilog.LogWarningS(volCtx, "volume CR not found, skipping assemble", "volumeID", volumeID)
			continue
		}
		volumeCR := &volumeCRs[volumeCRIndex]
		// The lock holder (NodeStage, unstage, expand, ...) may be stopping or
		// assembling this very array; the try-lock keeps the two apart.
		err = volumeLock.Lock(volumeID)
		if err != nil {
			csilog.LogInfoS(volCtx, "volume is locked by a lifecycle call, skipping assemble this tick")
			continue
		}
		localPartitions, err := volumeid.FindPartitionsByVolumeID(volCtx, volumeID)
		if err != nil {
			volumeLock.Unlock(volumeID)
			csilog.LogErrorS(volCtx, err, "failed to find partitions by volume ID")

			continue
		}
		if len(localPartitions) > 0 && !HasAllLocalPartitions(volumeCR, localPartitions) {
			csilog.LogWarningS(volCtx, "local partitions count does not match stripeWidth",
				"localPartitions", len(localPartitions), "stripeWidth", max(volumeCR.Spec.StripeWidth, 1))
		}
		_, err = AssembleMDDevice(
			volCtx,
			k8sClient,
			localNodeID,
			volumeID,
			k8s.EffectiveSubsystem(volumeCR),
			k8s.EffectiveBitmap(volumeCR),
			WithoutCreating(localPartitions),
			partitions,
		)
		volumeLock.Unlock(volumeID)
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
		if mdraid.IsMDDeviceOperational(device) {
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
//
//nolint:funlen,gocognit // one routing decision per partition: no array, full array, stale start (reassemble or judge), re-add
func IntegrateNonEmptyPartitions(
	ctx context.Context,
	k8sClient SplitBrainClient,
	volumeLock *volumelock.Map,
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
		// A member with more events than the running array marks the array as a
		// stale start (udev auto-assembly of the first member the kernel saw);
		// neither mdadm nor the kernel compares events on a hot-add. A member md
		// was still rebuilding holds no complete copy, and a stall on its column's
		// complete member leaves it ahead: its lead marks nothing.
		superblock, _ := partition.ExamineMDSuperblock(volCtx) // an error reads as EventsUnknown, judged below
		behind := false
		if !superblock.RecoveryOffset {
			behind, err = runningArrayIsBehind(volCtx, &partition, mdDevice)
		}
		if err != nil {
			csilog.LogErrorS(volCtx, err, "failed to compare events with the MD device; not adding",
				"mdDeviceName", mdDevice.Name, "partition", nvmeof.NicePartitionName(partition, localNodeID))

			continue
		}
		if behind {
			mountPath, mountErr := IsMountedDevice(mdDevice.Name)
			if mountErr != nil {
				csilog.LogErrorS(volCtx, mountErr, "failed to check if MD device is mounted", "mdDeviceName", mdDevice.Name)

				continue
			}
			// An unmounted md array took no writes since its stale start, so the gated
			// reassembly may take the member when it is its column's top-ranked copy.
			remoteNodeID := nvmeof.ParseRemoteNodeIDFromNQN(partition.NVMEoFQualifiedName)
			colMax := k8s.ColMaxByColumn(volumeCR.Status.Partitions)
			topRanked := slices.ContainsFunc(volumeCR.Status.Partitions, func(entry meshstorv1.MeshStorVolumePartition) bool {
				return entry.NodeID == remoteNodeID && entry.PartitionUUID == partition.PartitionUUID &&
					entry.Column != nil && *entry.Column >= 1 && k8s.GenerationValue(entry) == colMax[*entry.Column]
			})
			if mountPath == "" && topRanked {
				csilog.LogErrorS(volCtx, nil, "MD device is behind a reconnected member; queuing a gated reassembly instead of adding",
					"mdDeviceName", mdDevice.Name, "partition", nvmeof.NicePartitionName(partition, localNodeID))
				assembleMDDevices[volumeCR.GetName()] = append(assembleMDDevices[volumeCR.GetName()], partition)

				continue
			}
			csilog.LogErrorS(volCtx, nil, "MD device is behind a reconnected member; leaving the member out for the split-brain check",
				"mdDeviceName", mdDevice.Name, "mountPath", mountPath, "partition", nvmeof.NicePartitionName(partition, localNodeID))
		}
		err = volumeLock.Lock(volumeCR.GetName())
		if err != nil {
			csilog.LogInfoS(volCtx, "volume is locked by a lifecycle call, skipping re-add this tick", "partition", nvmeof.NicePartitionName(partition, localNodeID))
			continue
		}
		// A member its own superblock calls the last of its column, or one ahead of the
		// md array (rule E), may hold writes the md array lacks: the re-add would rebuild
		// over them. A member ahead stays out even when the check lets it through.
		held := HoldSplitBrainCopy(volCtx, k8sClient, volumeCR.GetName(), localNodeID, &partition)
		if !held && !behind {
			err = ReAddPartitionsToMDDevice(volCtx, localNodeID, mdDeviceUUID, mdDevice.Name, []blkid.DeviceInfo{partition})
		}
		volumeLock.Unlock(volumeCR.GetName())
		if err != nil {
			csilog.LogErrorS(volCtx, err, "failed to add partitions to MD device", "partition", nvmeof.NicePartitionName(partition, localNodeID))
			continue
		}
	}

	return assembleMDDevices
}

// runningArrayIsBehind reports whether a candidate's superblock carries more
// events than the running array it would join, read from one in_sync member.
// Only positive counters are comparable: the sentinels sort below every real
// counter and must never read as "behind".
func runningArrayIsBehind(ctx context.Context, candidate *blkid.DeviceInfo, mdDevice blkid.DeviceInfo) (bool, error) {
	candidateSuperblock, err := candidate.ExamineMDSuperblock(ctx)
	if err != nil {
		return false, fmt.Errorf("%w: %w", ErrExamineMDSuperblockFailed, err)
	}
	if candidateSuperblock.Events <= 0 {
		return false, fmt.Errorf("%w: %s: no data-bearing events counter (%d)", ErrExamineMDSuperblockFailed, candidate.Name, candidateSuperblock.Events)
	}
	for memberName, memberState := range mdDevice.MDMembers {
		if !mdraid.HasMemberStateFlag(memberState, mdraid.MemberStateInSync) {
			continue
		}
		member, err := volumeid.FindPartitionByDeviceName(ctx, memberName)
		if err != nil {
			return false, err
		}
		memberSuperblock, err := member.ExamineMDSuperblock(ctx)
		if err != nil {
			return false, fmt.Errorf("%w: %w", ErrExamineMDSuperblockFailed, err)
		}
		if memberSuperblock.Events <= 0 {
			return false, fmt.Errorf("%w: %s: no data-bearing events counter (%d)", ErrExamineMDSuperblockFailed, memberName, memberSuperblock.Events)
		}

		return candidateSuperblock.Events > memberSuperblock.Events, nil
	}

	return false, fmt.Errorf("%w: %s has no in_sync member", ErrMDDeviceNotFound, mdDevice.Name)
}

// IntegrateEmptyPartitions adds empty (fresh) remote partitions to existing
// healthy MD devices. Routing splits by array fullness:
//
//   - Array full (HasAllMembers) — the relocation and expansion-staging case.
//     The fresh partitions go to AddPartitionsToMDDevice, which pins each into
//     a free slot of its own column and leaves a full column alone: there the
//     partition stays a non-member until a `--replace OLD --with NEW` (the
//     join step or the expansion pairing) takes it into OLD's slot. This path
//     is intentionally NOT serialized: every add is pinned to its column, and
//     the `--replace` inherits the replaced member's slot, so the column key
//     is preserved without per-tick role verification.
//   - Array NOT full (a genuine raid role is missing) — the HEAL case. Eligible
//     fresh spares are accumulated per MD device and added one slot at a time
//     via addFreshSpareSerialized, which gates each add on the target column
//     still holding a surviving member (a rebuild source) and seats only
//     the spare whose on-disk YY matches that column, so a fresh `--add` can
//     never silently seat a spare in the wrong column.
//
//nolint:funlen // cohesive routing: classify each partition then serialize the per-MD heal
func IntegrateEmptyPartitions(
	ctx context.Context,
	volumeLock *volumelock.Map,
	emptyPartitions []blkid.DeviceInfo,
	localNodeID string,
	volumeCRs []meshstorv1.MeshStorVolume,
	healthyMDDevices map[string]blkid.DeviceInfo,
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
		err := volumeLock.Lock(volumeCR.GetName())
		if err != nil {
			csilog.LogInfoS(volCtx, "volume is locked by a lifecycle call, skipping fresh partitions this tick", "mdDevice", mdDevice.Name)
			continue
		}
		if mdraid.HasAllMembers(mdDevice, volumeCR.Spec.ReplicaCount, volumeCR.Spec.StripeWidth) {
			// Pinned adds only: a full column leaves the partition to a `--replace OLD --with NEW`.
			err = AddPartitionsToMDDevice(volCtx, localNodeID, mdDeviceUUID, mdDevice.Name, volumeCR.Spec.ReplicaCount, nil, group.spares)
			volumeLock.Unlock(volumeCR.GetName())
			if err != nil {
				csilog.LogErrorS(volCtx, err, "failed to add partitions to MD device", "mdDevice", mdDevice.Name)
			}

			continue
		}

		err = addFreshSpareSerialized(volCtx, localNodeID, mdDevice, group.spares, volumeCR.Spec.ReplicaCount, volumeCR.Spec.StripeWidth)
		volumeLock.Unlock(volumeCR.GetName())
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
