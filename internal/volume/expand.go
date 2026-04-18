// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume

import (
	"context"
	"errors"
	"fmt"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/nodeinfo"
	"github.com/meshstor/meshstor-csi/internal/volumeid"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/pkg/csilog"
)

var errNoFreeSpaceForExpansion = errors.New("no drive with enough free space for expansion partition")

// ExpandRemoteVolume creates expansion partitions on the local node for a
// remote volume that is in PhaseExpanding. For each local partition that is
// undersized relative to the target capacity, it creates a new partition of
// the target size and adds it to the CR as StateExpandCreated. The function
// is idempotent: it uses a count-based guard (non-Deleting entries for this
// node > DrivesPerCopy) to detect expansion already in flight, and a
// find-or-create pattern to recover from CR update failures.
func ExpandRemoteVolume(
	ctx context.Context,
	k8sClient *k8s.Client,
	volumeCR *meshstorv1.MeshStorVolume,
	localNode nodeinfo.NodeInfo,
) error {
	if volumeCR.Status.Phase != k8s.PhaseExpanding {
		return nil
	}

	targetSize, err := k8s.GetPartitionCapacityBytes(volumeCR)
	if err != nil {
		return fmt.Errorf("failed to get target partition size: %w", err)
	}

	drivesPerCopy := max(volumeCR.Spec.DrivesPerCopy, 1)

	for _, partition := range volumeCR.Status.Partitions {
		if partition.NodeID != localNode.NodeID || partition.State != k8s.StateSynced {
			continue
		}

		if partition.SizeBytes > 0 && uint64(partition.SizeBytes) >= targetSize { //nolint:gosec // negative SizeBytes treated as undersized
			continue
		}

		// Count-based idempotency: if non-Deleting entries for this node
		// exceed DrivesPerCopy, expansion is already in flight.
		if countNonDeletingPartitions(volumeCR.Status.Partitions, localNode.NodeID) > drivesPerCopy {
			csilog.LogInfoS(ctx, "expansion already in flight, skipping",
				"pvc", volumeCR.Name, "nodeID", localNode.NodeID)

			return nil
		}

		// Find-or-create: check disk for existing expansion partition
		expansionPartition, err := findOrCreateExpansionPartition(ctx, volumeCR, localNode, targetSize)
		if err != nil {
			return fmt.Errorf("failed to find or create expansion partition: %w", err)
		}

		// Add to CR as StateExpandCreated — picks up spare NSID from pre-allocated 2x pool
		_, err = k8sClient.UpdateVolumeLocalPartition(
			ctx, volumeCR, localNode.NodeID,
			expansionPartition.PartitionUUID,
			k8s.StateExpandCreated,
			int64(expansionPartition.Size), //nolint:gosec // size is always positive
		)
		if err != nil {
			return fmt.Errorf("failed to update volume CR with expansion partition: %w", err)
		}
		csilog.LogInfoS(ctx, "added expansion partition to CR",
			"pvc", volumeCR.Name,
			"partitionUUID", expansionPartition.PartitionUUID,
			"sizeBytes", expansionPartition.Size,
		)
	}

	return nil
}

// countNonDeletingPartitions counts partition entries for a node that are not
// in StateDeleting. Used for count-based idempotency — if the count exceeds
// DrivesPerCopy, an expansion is already in flight regardless of the exact
// state (StateExpandCreated may have transitioned to StateSyncing).
func countNonDeletingPartitions(partitions []meshstorv1.MeshStorVolumePartition, nodeID string) int {
	count := 0
	for _, p := range partitions {
		if p.NodeID == nodeID && p.State != k8s.StateDeleting {
			count++
		}
	}

	return count
}

// findOrCreateExpansionPartition checks disk for an existing partition that
// matches expansion criteria (correct volume, target size, UUID not in CR).
// If not found, creates a new partition of the target size.
func findOrCreateExpansionPartition(
	ctx context.Context,
	volumeCR *meshstorv1.MeshStorVolume,
	localNode nodeinfo.NodeInfo,
	targetSize uint64,
) (*blkid.DeviceInfo, error) {
	localPartitions, err := volumeid.FindPartitionsByVolumeID(ctx, volumeCR.Name)
	if err != nil {
		return nil, fmt.Errorf("failed to find partitions by volume ID: %w", err)
	}

	// Check for existing expansion partition on disk that isn't in CR yet
	crUUIDs := make(map[string]bool, len(volumeCR.Status.Partitions))
	for _, p := range volumeCR.Status.Partitions {
		if p.PartitionUUID != "" {
			crUUIDs[p.PartitionUUID] = true
		}
	}

	for i := range localPartitions {
		if localPartitions[i].Size >= targetSize && !crUUIDs[localPartitions[i].PartitionUUID] {
			csilog.LogInfoS(ctx, "found existing expansion partition on disk",
				"pvc", volumeCR.Name, "partitionUUID", localPartitions[i].PartitionUUID)

			return &localPartitions[i], nil
		}
	}

	// No existing expansion partition found — create one
	return createExpansionPartition(ctx, volumeCR, localNode, localPartitions, targetSize)
}

// createExpansionPartition creates a new partition of the target size on a
// local drive that has enough free space.
func createExpansionPartition(
	ctx context.Context,
	volumeCR *meshstorv1.MeshStorVolume,
	localNode nodeinfo.NodeInfo,
	existingPartitions []blkid.DeviceInfo,
	targetSize uint64,
) (*blkid.DeviceInfo, error) {
	// Find the drives that host existing partitions for this volume
	existingDrives := make(map[string]bool, len(existingPartitions))
	for _, p := range existingPartitions {
		existingDrives[p.ParentName] = true
	}

	selectedDevices, err := selectAvailableDevices(ctx, localNode, targetSize, existingPartitions, false)
	if err != nil {
		return nil, fmt.Errorf("failed to select available devices: %w", err)
	}

	// Prefer the same drive as the existing partition
	var preferredDevices []meshstorv1.MeshStorNodeDevice
	var otherDevices []meshstorv1.MeshStorNodeDevice
	for _, d := range selectedDevices {
		if existingDrives[d.Spec.Device] {
			preferredDevices = append(preferredDevices, d)
		} else {
			otherDevices = append(otherDevices, d)
		}
	}

	devicesToTry := append(preferredDevices, otherDevices...) //nolint:gocritic // intentional append to new slice

	newPartitions, err := createPartitionsOnDevices(ctx, volumeCR.Name, devicesToTry, targetSize, existingPartitions, 1, true)
	if err != nil {
		return nil, err
	}

	if len(newPartitions) == 0 {
		return nil, fmt.Errorf("%w on node %s", errNoFreeSpaceForExpansion, localNode.NodeID)
	}

	return &newPartitions[0], nil
}
