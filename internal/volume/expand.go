// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume

import (
	"context"
	"errors"
	"fmt"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/network"
	"github.com/meshstor/meshstor-csi/internal/nodeinfo"
	"github.com/meshstor/meshstor-csi/internal/nvmeof"
	"github.com/meshstor/meshstor-csi/internal/volumeid"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/pkg/csilog"
	"github.com/meshstor/meshstor-csi/pkg/goparted"
)

var (
	errNoFreeSpaceForExpansion = errors.New("no drive with enough free space for expansion partition")
	errNoTransportFound        = errors.New("no transport found")
)

// ExpandRemotePartitions creates expansion partitions on the local node for a
// remote volume that is in PhaseExpanding. For each local partition that is
// undersized relative to the target capacity, it creates a new partition of
// the target size and adds it to the CR as StateCreated. The function
// is idempotent: it uses a count-based guard (non-Deleting entries for this
// node > StripeWidth) to detect expansion already in flight, and a
// find-or-create pattern to recover from CR update failures.
//
//nolint:funlen // it is just long, not complex
func ExpandRemotePartitions(
	ctx context.Context,
	k8sClient *k8s.Client,
	volumeCR *meshstorv1.MeshStorVolume,
	localNode nodeinfo.NodeInfo,
	remoteNode nodeinfo.NodeInfo,
) error {
	if volumeCR.Status.Phase != k8s.PhaseExpanding {
		return nil
	}

	targetSize, err := k8s.GetPartitionCapacityBytes(volumeCR)
	if err != nil {
		return fmt.Errorf("failed to get target partition size: %w", err)
	}

	stripeWidth := max(volumeCR.Spec.StripeWidth, 1)

	for _, partition := range volumeCR.Status.Partitions {
		if partition.NodeID != localNode.NodeID || partition.State != k8s.StateSynced {
			continue
		}

		if partition.Size.Value() > 0 && uint64(partition.Size.Value()) >= targetSize { //nolint:gosec // negative Size treated as undersized
			continue
		}

		// Count-based idempotency: if non-Deleting entries for this node
		// exceed StripeWidth, expansion is already in flight.
		if countNonDeletingPartitions(volumeCR.Status.Partitions, localNode.NodeID) > stripeWidth {
			return nil
		}

		// Try in-place growth first
		grown, err := tryGrowPartition(ctx, k8sClient, volumeCR, partition, targetSize, localNode, remoteNode)
		if err != nil {
			return err
		}
		if grown {
			continue
		}

		// Find-or-create: check disk for existing expansion partition,
		// preserving this member's per-node slot index.
		oldYY, ok := volumeid.PartitionUUIDSeq(partition.PartitionUUID)
		if !ok {
			return fmt.Errorf("%w: %s", volumeid.ErrInvalidVolumeID, partition.PartitionUUID)
		}

		expansionPartition, err := findOrStageExpansionSpare(ctx, volumeCR, localNode, targetSize, oldYY)
		if err != nil {
			return fmt.Errorf("failed to find or create expansion partition: %w", err)
		}

		// Add to CR as StateCreated — picks up spare NSID from pre-allocated 2x pool
		updatedCR, err := k8sClient.UpdateVolumeLocalPartition(
			ctx, volumeCR, localNode.NodeID,
			expansionPartition.PartitionUUID,
			k8s.StateCreated,
			int64(expansionPartition.Size), //nolint:gosec // size is always positive
		)
		if err != nil {
			return fmt.Errorf("failed to update volume CR with expansion partition: %w", err)
		}
		volumeCR = updatedCR
		csilog.LogInfoS(ctx, "registered remote expansion partition in CR",
			"partition", nvmeof.NicePartitionName(*expansionPartition, localNode.NodeID),
			"sizeBytes", expansionPartition.Size,
		)
	}

	return nil
}

// countNonDeletingPartitions counts partition entries for a node that are not
// in StateDeleting. Used for count-based idempotency — if the count exceeds
// StripeWidth, an expansion is already in flight regardless of the exact
// state (StateCreated may have transitioned to StateSyncing).
func countNonDeletingPartitions(partitions []meshstorv1.MeshStorVolumePartition, nodeID string) int {
	count := 0
	for _, p := range partitions {
		if p.NodeID == nodeID && p.State != k8s.StateDeleting {
			count++
		}
	}

	return count
}

// tryGrowPartition attempts to grow an existing partition in place to the
// target size. On success it re-enables the NVMe-oF namespace export and
// updates the CR partition size. Returns (true, nil) on success,
// (false, nil) when growth is not possible (not enough contiguous space or
// partition not found on disk), or (false, err) on unexpected errors.
//
//nolint:funlen // it is just long, not complex
func tryGrowPartition(
	ctx context.Context,
	k8sClient *k8s.Client,
	volumeCR *meshstorv1.MeshStorVolume,
	partition meshstorv1.MeshStorVolumePartition,
	targetSize uint64,
	localNode nodeinfo.NodeInfo,
	remoteNode nodeinfo.NodeInfo,
) (bool, error) {
	localPartitions, err := volumeid.FindPartitionsByVolumeID(ctx, volumeCR.Name)
	if err != nil {
		return false, fmt.Errorf("failed to find partitions by volume ID: %w", err)
	}

	// Find the partition on disk to get ParentName
	var diskPartition *blkid.DeviceInfo
	for i := range localPartitions {
		if localPartitions[i].PartitionUUID == partition.PartitionUUID {
			diskPartition = &localPartitions[i]

			break
		}
	}
	if diskPartition == nil {
		return false, nil
	}

	err = goparted.GrowPartition(ctx, diskPartition.ParentName, partition.PartitionUUID, targetSize)
	if err != nil {
		csilog.LogInfoS(ctx, "in-place grow failed, will create new partition",
			"partition", nvmeof.NiceMeshstorPartitionName(partition), "error", err)

		return false, nil
	}
	devicecache.Invalidate(ctx)

	transport, _, _, found := network.GetTransportAndAddresses(
		localNode.RDMAAddresses, remoteNode.RDMAAddresses,
		localNode.TCPAddresses, remoteNode.TCPAddresses,
	)
	if !found {
		return false, fmt.Errorf("%w between %s and %s", errNoTransportFound, localNode.NodeID, remoteNode.NodeID)
	}

	nvmeofPartition := nvmeof.Partition{
		PartitionUUID:     partition.PartitionUUID,
		RemoteNodeID:      volumeCR.Status.NodeName,
		NVMEoFNamespaceID: partition.NVMEoFNamespaceID,
		NVMEoFTransport:   transport,
	}
	err = nvmeof.ReenablePartitionExport(nvmeofPartition, localNode.NodeID)
	if err != nil {
		return false, fmt.Errorf("failed to reenable partition export: %w", err)
	}

	err = k8sClient.UpdatePartitionSize(ctx, volumeCR, partition.PartitionUUID, int64(targetSize)) //nolint:gosec // size is always positive
	if err != nil {
		return false, fmt.Errorf("failed to update partition size: %w", err)
	}

	csilog.LogInfoS(ctx, "grew partition in place",
		"partition", nvmeof.NiceMeshstorPartitionName(partition), "newSize", targetSize)

	return true, nil
}

// findOrStageExpansionSpare returns an at-target same-YY partition for the slot,
// reusing any on-disk same-YY partition at or above targetSize (registered in
// the CR or not), else creating one with the pinned YY. Dropping the old
// "not yet in CR" (!crUUIDs) filter is load-bearing for idempotency: a spare
// created+registered but not yet replaced/exported must be REUSED on re-entry,
// not skipped (which would mint a duplicate). The create branch is unchanged
// (same-drive-preferred device selection, pinned YY).
func findOrStageExpansionSpare(
	ctx context.Context,
	volumeCR *meshstorv1.MeshStorVolume,
	localNode nodeinfo.NodeInfo,
	targetSize uint64,
	oldYY int,
) (*blkid.DeviceInfo, error) {
	localPartitions, err := volumeid.FindPartitionsByVolumeID(ctx, volumeCR.Name)
	if err != nil {
		return nil, fmt.Errorf("failed to find partitions by volume ID: %w", err)
	}

	// Reuse ANY same-YY partition at or above target size. No !crUUIDs filter:
	// a registered-but-not-yet-replaced spare must be reused, not duplicated.
	for i := range localPartitions {
		candidate := &localPartitions[i]
		seq, ok := volumeid.PartitionUUIDSeq(candidate.PartitionUUID)
		if candidate.Size >= targetSize && ok && seq == oldYY {
			csilog.LogInfoS(ctx, "found existing expansion partition on disk",
				"partition", nvmeof.NicePartitionName(*candidate, localNode.NodeID))

			return candidate, nil
		}
	}

	// No existing expansion partition found — create one (pinned YY, same-drive preferred).
	return createExpansionPartition(ctx, volumeCR, localNode, localPartitions, targetSize, oldYY)
}

// createExpansionPartition creates a new partition of the target size on a
// local drive that has enough free space, preserving the superseded member's
// per-node slot index oldYY.
func createExpansionPartition(
	ctx context.Context,
	volumeCR *meshstorv1.MeshStorVolume,
	localNode nodeinfo.NodeInfo,
	existingPartitions []blkid.DeviceInfo,
	targetSize uint64,
	oldYY int,
) (*blkid.DeviceInfo, error) {
	// Find the drives that host existing partitions for this volume
	existingDrives := make(map[string]bool, len(existingPartitions))
	for _, p := range existingPartitions {
		existingDrives[p.ParentName] = true
	}

	selectedDevices, err := selectAvailableDevices(ctx, localNode, targetSize, existingPartitions, false, volumeCR.Spec.SectorSize)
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

	newPartitions, err := createPartitionsOnDevices(ctx, volumeCR.Name, localNode.NodeID, devicesToTry, targetSize, existingPartitions, 1, true, oldYY)
	if err != nil {
		return nil, err
	}

	if len(newPartitions) == 0 {
		return nil, fmt.Errorf("%w on node %s", errNoFreeSpaceForExpansion, localNode.NodeID)
	}

	return &newPartitions[0], nil
}

const replacementPollInterval = 10 * time.Second

// WaitForReplacements polls until every MD member (local + remote) reaches
// targetSize, invalidating the device cache between iterations so each
// poll reads fresh sysfs state. Returns nil on success; all error returns
// are gRPC status errors (passthrough from GetVolume, codes.Internal for
// readiness-check failures, codes.Canceled / codes.DeadlineExceeded for
// context cancellation).
func WaitForReplacements(ctx context.Context, k8sClient *k8s.Client, volumeID string, targetSize uint64) error {
	for {
		volumeCR, wrappedErr := k8sClient.GetVolume(ctx, volumeID)
		if wrappedErr != nil {
			return wrappedErr
		}

		ready, err := AllMDMembersExpanded(ctx, volumeCR, targetSize)
		if err != nil {
			return status.Errorf(codes.Internal, "Failed to check MD readiness: %v", err)
		}
		if ready {
			return nil
		}

		select {
		case <-ctx.Done():
			return status.FromContextError(ctx.Err()).Err()
		case <-time.After(replacementPollInterval):
		}

		devicecache.Invalidate(ctx)
	}
}
