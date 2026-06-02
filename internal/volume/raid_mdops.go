// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/internal/mdraid"
	"github.com/meshstor/meshstor-csi/internal/nvmeof"
	"github.com/meshstor/meshstor-csi/internal/volumeid"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/pkg/csilog"
	"github.com/meshstor/meshstor-csi/pkg/goparted"
)

// mdNameMutex serializes MD device-name allocation across the concurrent
// NodeStage / NodePublish-self-heal / reconciler paths. The name returned by
// mdraid.CalculateNextDeviceName is not reserved until mdadm registers the
// array in /sys/block, so allocation and the mdadm create/assemble that
// consumes it must run as one critical section — otherwise two volumes can
// receive the same name and collide on /dev/{md,ms}N.
//
//nolint:gochecknoglobals // process-wide lock for the shared md-name namespace
var mdNameMutex sync.Mutex

func CreateMDDevice(
	ctx context.Context,
	volumeID string,
	replicaCount int,
	stripeWidth int,
	subsystem string,
	bitmap string,
	localPartitions []blkid.DeviceInfo,
	connectedPartitions []blkid.DeviceInfo,
) (string, error) {
	chosenSubsystem, err := mdraid.ResolveSubsystem(subsystem, bitmap)
	if err != nil {
		return "", err
	}

	mdDeviceUUID := volumeid.GetMDDeviceUUID(volumeID)
	if mdDeviceUUID == "" {
		return "", ErrGetMDUUIDFailed
	}

	allPartitionPaths := InterleaveMDPartitions(ctx, volumeID, replicaCount, stripeWidth, localPartitions, connectedPartitions)
	if len(allPartitionPaths) == 0 {
		return "", ErrNoPartitionsFound
	}

	// Hold mdNameMutex across allocate+create so a concurrent allocation cannot
	// pick the same name before mdadm has registered this array in /sys/block.
	// Released before the slower WaitForMDDevice: by the time mdadm --create
	// returns, /sys/block/<name> exists, so the next allocation already sees it.
	mdNameMutex.Lock()
	mdDeviceName := mdraid.CalculateNextDeviceName(chosenSubsystem)
	err = mdraid.Create(ctx, mdDeviceName, mdDeviceUUID, replicaCount, stripeWidth, chosenSubsystem, bitmap, allPartitionPaths)
	mdNameMutex.Unlock()
	if err != nil {
		return "", err
	}

	err = goparted.WaitForMDDevice(ctx, mdDeviceName)
	if err != nil {
		return "", err
	}
	csilog.LogInfoS(ctx, "created MD device")

	return mdDeviceName, nil
}

// InterleaveMDPartitions orders partitions for `mdadm --create` so that RAID10
// mirror group k holds exactly the YY=k+1 partition of every node. Members are
// grouped by the stripe slot YY decoded from their PartitionUUID (NOT by NSID):
// for layout n{effectiveReplicaCount}, consecutive effectiveReplicaCount devices
// form one mirror group. Local partitions are placed first in each group for
// lower read latency. Members not belonging to volumeID are skipped, using the
// same rule as FindPartitionsByVolumeID; a member whose UUID does not decode to
// a valid YY is skipped (fail-closed); a stripe slot with more than
// effectiveReplicaCount members, or a member whose decoded YY falls outside
// [1, stripeWidth], returns nil (fail-closed) rather than silently dropping a member.
//
// Only `mdadm --create` consumes this ordering (sole caller CreateMDDevice) on a
// brand-new all-blank array, where the ordering *defines* the mirror layout.
// --assemble/--add/--replace use superblock roles and never call this.
func InterleaveMDPartitions(
	ctx context.Context,
	volumeID string,
	replicaCount int,
	stripeWidth int,
	localPartitions []blkid.DeviceInfo,
	connectedPartitions []blkid.DeviceInfo,
) []string {
	effectiveReplicaCount := max(replicaCount, 2) //nolint:mnd // match DetermineRAIDLevel: at least 2 replicas for resync support

	// Group every member by its YY stripe slot, keeping only partitions that
	// belong to this volume. Membership matches FindPartitionsByVolumeID: a
	// meshstor partition whose UUID carries the volume's suffix. MD superblocks do
	// not exist yet at --create, so the on-disk partition identity — not the MD
	// UUID — decides membership. localPartitions lead connectedPartitions in the
	// iteration and entries are appended, so each local sorts ahead of its remote
	// mirrors within its group (lower read latency).
	volumeIDSuffix := volumeid.GetVolumeIDSuffix(volumeID, 18, 40) //nolint:mnd // "pvc-" (4) + 8 hex + "-" (1) + 4 random hex + "-" (1) = 18 bytes to skip
	byYY := make(map[int][]string, stripeWidth)
	for _, partition := range slices.Concat(localPartitions, connectedPartitions) {
		if !volumeid.IsMeshstorPartition(partition) || !strings.HasSuffix(partition.PartitionUUID, volumeIDSuffix) {
			csilog.LogErrorS(ctx, nil, "partition does not belong to volume, skipping", "partition", partition.Name, "partitionUUID", partition.PartitionUUID)

			continue
		}
		yy, ok := volumeid.PartitionUUIDSeq(partition.PartitionUUID)
		if !ok {
			csilog.LogErrorS(ctx, nil, "undecodable YY, skipping partition", "partition", partition.Name, "partitionUUID", partition.PartitionUUID)

			continue
		}
		byYY[yy] = append(byYY[yy], filepath.Join("/dev", partition.Name))
	}

	if len(byYY) == 0 {
		return nil
	}

	// Any member decoding to a YY outside [1, stripeWidth] would be invisible to
	// the YY=1..stripeWidth emit loop and silently dropped from --create. Fail
	// closed (the SK invariant never assigns such a YY, so a hit means corruption).
	for yy := range byYY {
		if yy < 1 || yy > stripeWidth {
			csilog.LogErrorS(ctx, nil, "stripe slot out of range; refusing to create",
				"yy", yy, "stripeWidth", stripeWidth)

			return nil
		}
	}

	// Emit mirror groups in stripe order YY=1..stripeWidth, padded to
	// effectiveReplicaCount with "missing". An over-populated slot fails closed.
	allPaths := make([]string, 0, effectiveReplicaCount*stripeWidth)
	for yy := 1; yy <= stripeWidth; yy++ {
		group := byYY[yy]
		if len(group) > effectiveReplicaCount {
			csilog.LogErrorS(ctx, nil, "stripe slot over-populated; refusing to create",
				"yy", yy, "members", len(group), "want", effectiveReplicaCount)

			return nil
		}
		missingCount := effectiveReplicaCount - len(group)
		for range missingCount {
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
		holders := blkid.GetDeviceHolders(localPartition.Name, false)
		switch {
		case localPartition.MDUUID != "" && !volumeid.IsMDUUIDMatch(localPartition.MDUUID, mdDeviceUUID):
			csilog.LogErrorS(ctx, nil, "MDUUID mismatch, skipping local partition", "partitionMDUUID", localPartition.MDUUID, "mdDeviceUUID", mdDeviceUUID)
		case len(holders) > 0:
			csilog.LogErrorS(ctx, nil, "local partition has holders, skipping", "partition", nvmeof.NicePartitionName(localPartition, localNodeID), "holders", holders)
		case localPartition.IsIncompleteReplacement(ctx):
			// Refuse to re-add an interrupted relocation's abandoned replacement on the
			// local node. `mdadm --add` would re-seat it as a floating spare,replacement
			// leftover; it holds only a subset of an in_sync source's data, so leaving it
			// out cannot reduce redundancy. It stays a CR orphan that reviveHostLocalOrphan
			// reclaims (zeroes + re-adds as a clean spare) once the array is fully synced.
			csilog.LogWarningS(ctx, "skipping re-add of incomplete replacement local partition; revival reclaims it",
				"partition", nvmeof.NicePartitionName(localPartition, localNodeID))
		default:
			allPartitionPaths = append(allPartitionPaths, filepath.Join("/dev", localPartition.Name))
			allPartitionUUIDs = append(allPartitionUUIDs, nvmeof.NicePartitionName(localPartition, localNodeID))
		}
	}
	for _, partition := range partitions {
		if len(partition.Holders) > 0 {
			csilog.LogErrorS(ctx, nil, "remote partition has holders, skipping", "partition", nvmeof.NicePartitionName(partition, localNodeID), "holders", partition.Holders)
			continue
		}
		if partition.MDUUID != "" && !volumeid.IsMDUUIDMatch(partition.MDUUID, mdDeviceUUID) {
			csilog.LogErrorS(ctx, nil, "MDUUID mismatch, skipping partition", "partitionMDUUID", partition.MDUUID, "mdDeviceUUID", mdDeviceUUID)
			continue
		}
		// Refuse to re-add an interrupted relocation's abandoned replacement.
		// mdadm --add re-adds it carrying its replacement role (spare,replacement),
		// recreating the 3-member wedge. It holds only a subset of an in_sync
		// source's data, so leaving it out cannot reduce redundancy; it stays a
		// CR orphan, retired by initiateRetireOrphan (remote) or reclaimed by
		// reviveHostLocalOrphan (host) once the array is fully synced.
		if partition.IsIncompleteReplacement(ctx) {
			csilog.LogWarningS(ctx, "skipping re-add of incomplete replacement partition", "partition", nvmeof.NicePartitionName(partition, localNodeID))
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
	csilog.LogInfoS(ctx, "added partitions to MD device", "partitions", allPartitionUUIDs)

	return nil
}

// StopMDDevicesForVolume unmounts and stops any MD device whose MDUUID
// matches the volume's deterministic UUID. Used when callers need the
// volume's underlying partitions released (so their `Holders` set in sysfs
// is empty) before re-inspecting holder state — e.g. before
// ConnectRemotePartitions, whose holders filter would otherwise hide
// partitions still claimed by an unhealthy MD.
//
// Also kept as the tear-down step inside AssembleMDDevice: if all members
// went faulty after an NVMe-oF disconnect, the assembled /dev/{md,ms}N still
// exists and still claims the underlying partitions, so the next
// `mdadm --assemble` at a fresh /dev/{md,ms}M would fail with "Found some drive
// for an array that is already active" unless we stop the unhealthy MD
// first.
func StopMDDevicesForVolume(ctx context.Context, volumeID string) error {
	mdDeviceUUID := volumeid.GetMDDeviceUUID(volumeID)
	if mdDeviceUUID == "" {
		return ErrGetMDUUIDFailed
	}
	devices, err := devicecache.GetDevices(ctx)
	if err != nil {
		return err
	}
	for _, device := range devices {
		if !device.IsMDDevice() {
			continue
		}
		if !volumeid.IsMDUUIDMatch(device.MDUUID, mdDeviceUUID) {
			continue
		}
		err = UnmountMDDevice(ctx, device.Name)
		if err != nil {
			csilog.LogErrorS(ctx, err, "failed to unmount MD device", "mdDeviceName", device.Name)
			return err
		}
		err = mdraid.Stop(ctx, device.Name)
		if err != nil {
			return err
		}
		csilog.LogInfoS(ctx, "stopped MD device", "mdDeviceName", device.Name)
	}
	devicecache.Invalidate(ctx)

	return nil
}

func AssembleMDDevice(
	ctx context.Context,
	localNodeID string,
	volumeID string,
	subsystem string,
	bitmap string,
	localPartitions []blkid.DeviceInfo,
	nonEmptyPartitions []blkid.DeviceInfo,
) (string, error) {
	chosenSubsystem, err := mdraid.ResolveSubsystem(subsystem, bitmap)
	if err != nil {
		return "", err
	}

	// Stop any pre-existing MD device claiming our partitions. Required
	// because `mdadm --assemble` to a fresh /dev/{md,ms}M otherwise fails with
	// "Found some drive for an array that is already active". Self-heal
	// callers (FindOrAssembleMDDevice) have already invoked this; the call
	// here is the safety net for the AddImportedPartitions path and any
	// future caller.
	err = StopMDDevicesForVolume(ctx, volumeID)
	if err != nil {
		return "", err
	}
	mdDeviceUUID := volumeid.GetMDDeviceUUID(volumeID)
	if mdDeviceUUID == "" {
		return "", ErrGetMDUUIDFailed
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
	for _, partition := range nonEmptyPartitions {
		if partition.MDUUID != "" && !volumeid.IsMDUUIDMatch(partition.MDUUID, mdDeviceUUID) {
			csilog.LogErrorS(ctx, nil, "MDUUID mismatch, skipping partition", "partitionMDUUID", partition.MDUUID, "mdDeviceUUID", mdDeviceUUID)
			continue
		}
		allPartitionPaths = append(allPartitionPaths, filepath.Join("/dev", partition.Name))
		allPartitionUUIDs = append(allPartitionUUIDs, nvmeof.NicePartitionName(partition, localNodeID))
	}
	if len(allPartitionPaths) == 0 {
		return "", fmt.Errorf("%w: no partitions to assemble", volumeid.ErrInvalidVolumeID)
	}

	// Hold mdNameMutex across allocate+assemble for the same reason as
	// CreateMDDevice: the allocated name is not reserved until mdadm registers
	// the array in /sys/block.
	mdNameMutex.Lock()
	mdDeviceName := mdraid.CalculateNextDeviceName(chosenSubsystem)
	err = mdraid.Assemble(ctx, mdDeviceName, allPartitionPaths)
	mdNameMutex.Unlock()
	if err != nil {
		return "", err
	}
	csilog.LogInfoS(ctx, "assembled MD device", "partitions", allPartitionUUIDs)

	return mdDeviceName, nil
}
