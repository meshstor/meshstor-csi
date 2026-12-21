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
	errExpansionSpareHeld      = errors.New("the split-brain check holds the expansion spare candidate")
)

// ExpandRemotePartitions expands the provider's local partitions for a remote
// volume in PhaseExpanding, in two separate passes:
//
//  1. PROVISION — for each column with no at-target partition on disk
//     (slotsNeedingExpansion), grow the undersized original in place (and
//     re-export it) or stage an at-target same-YY spare.
//  2. REGISTER — an idempotent sweep: every at-target on-disk partition whose
//     CR entry is not yet at-target is registered via UpdateVolumeLocalPartition
//     (matched by UUID, so re-registering is a no-op). The reconciler then
//     exports it.
//
// The passes are separate on purpose: gating registration by "slot satisfied on
// disk" would orphan a partition created on disk but not yet registered when a
// crash interrupts — the findOrStageExpansionSpare reuse window. Pass 2 ensures
// such a partition always reaches the CR on a later reconcile.
//
//nolint:funlen // two clearly-delimited passes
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

	localPartitions, err := volumeid.FindPartitionsByVolumeID(ctx, volumeCR.Name)
	if err != nil {
		return fmt.Errorf("failed to find partitions by volume ID: %w", err)
	}

	// Exclude partitions the system is deleting so neither the provisioning
	// guard (slotsNeedingExpansion) nor the register sweep below acts on them.
	localPartitions, _ = FilterFreshLocalPartitions(ctx, localPartitions, volumeCR, localNode.NodeID)

	// Pass 1 — PROVISION each slot that lacks an at-target partition on disk.
	for _, yy := range slotsNeedingExpansion(localPartitions, targetSize, stripeWidth) {
		grown, growErr := tryGrowProviderSlot(ctx, k8sClient, volumeCR, yy, targetSize, localNode, remoteNode)
		if growErr != nil {
			return growErr
		}
		if grown {
			continue
		}

		_, stageErr := findOrStageExpansionSpare(ctx, k8sClient, volumeCR, localNode, targetSize, yy)
		if stageErr != nil {
			return fmt.Errorf("failed to find or stage expansion spare: %w", stageErr)
		}
	}

	// Re-read disk so the register sweep sees partitions just provisioned.
	localPartitions, err = volumeid.FindPartitionsByVolumeID(ctx, volumeCR.Name)
	if err != nil {
		return fmt.Errorf("failed to re-read partitions before register: %w", err)
	}

	localPartitions, _ = FilterFreshLocalPartitions(ctx, localPartitions, volumeCR, localNode.NodeID)

	// Pass 2 — REGISTER every at-target on-disk partition not yet at-target in the CR.
	for i := range localPartitions {
		partition := &localPartitions[i]
		if partition.Size < targetSize {
			continue
		}
		if crHasAtTargetEntry(volumeCR, localNode.NodeID, partition.PartitionUUID, targetSize) {
			continue
		}
		updatedCR, updateErr := k8sClient.UpdateVolumeLocalPartition(
			ctx, volumeCR, localNode.NodeID,
			partition.PartitionUUID,
			k8s.LocalPartitionState(*partition),
			int64(partition.Size), //nolint:gosec // size is always positive
		)
		if updateErr != nil {
			return fmt.Errorf("failed to update volume CR with expansion partition: %w", updateErr)
		}
		volumeCR = updatedCR
		csilog.LogInfoS(ctx, "registered remote expansion partition in CR",
			"partition", nvmeof.NicePartitionName(*partition, localNode.NodeID),
			"sizeBytes", partition.Size,
		)
	}

	return nil
}

// tryGrowProviderSlot grows the undersized original partition for column yy
// in place (and re-exports it), if such a StateSynced original exists in the CR
// for this node. Returns true when it grew (the slot is now satisfied), false
// when there is no growable original for yy or the grow was not possible — the
// caller then stages a spare.
func tryGrowProviderSlot(
	ctx context.Context,
	k8sClient *k8s.Client,
	volumeCR *meshstorv1.MeshStorVolume,
	yy int,
	targetSize uint64,
	localNode nodeinfo.NodeInfo,
	remoteNode nodeinfo.NodeInfo,
) (bool, error) {
	var original *meshstorv1.MeshStorVolumePartition
	for i := range volumeCR.Status.Partitions {
		entry := &volumeCR.Status.Partitions[i]
		if entry.NodeID != localNode.NodeID {
			continue
		}
		seq, ok := volumeid.PartitionUUIDSeq(entry.PartitionUUID)
		if ok && seq == yy && entry.State == k8s.StateSynced {
			original = entry

			break
		}
	}
	if original == nil {
		return false, nil
	}

	return tryGrowPartition(ctx, k8sClient, volumeCR, *original, targetSize, localNode, remoteNode)
}

// crHasAtTargetEntry reports whether the CR already records a non-deleting,
// at-target partition with this UUID for nodeID.
func crHasAtTargetEntry(volumeCR *meshstorv1.MeshStorVolume, nodeID, partitionUUID string, targetSize uint64) bool {
	for _, entry := range volumeCR.Status.Partitions {
		if entry.NodeID != nodeID || entry.PartitionUUID != partitionUUID {
			continue
		}
		if entry.State == k8s.StateDeleting {
			continue
		}
		if entry.Size.Value() > 0 && uint64(entry.Size.Value()) >= targetSize { //nolint:gosec // negative Size treated as undersized
			return true
		}
	}

	return false
}

// tryGrowPartition attempts to grow an existing partition in place to the
// target size. On success it makes the NVMe-oF target re-read the size of
// the exported partition and updates the CR partition size. Returns (true, nil) on success,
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
	err = nvmeof.RevalidatePartitionExportSize(nvmeofPartition, localNode.NodeID)
	if err != nil {
		return false, fmt.Errorf("failed to revalidate partition export size: %w", err)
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
// (same-drive-preferred device selection, pinned YY). A candidate the
// split-brain check holds returns errExpansionSpareHeld and carves nothing, so
// a retry rescans instead of carving one more spare of the slot each time.
func findOrStageExpansionSpare(
	ctx context.Context,
	k8sClient SplitBrainClient,
	volumeCR *meshstorv1.MeshStorVolume,
	localNode nodeinfo.NodeInfo,
	targetSize uint64,
	oldYY int,
) (*blkid.DeviceInfo, error) {
	localPartitions, err := volumeid.FindPartitionsByVolumeID(ctx, volumeCR.Name)
	if err != nil {
		return nil, fmt.Errorf("failed to find partitions by volume ID: %w", err)
	}

	// Never reuse (or feed to create-placement) a partition the system is
	// deleting: reviving it would re-export retired data and race the
	// reconciler's physical removal. Drop StateDeleting on-disk partitions.
	localPartitions, _ = FilterFreshLocalPartitions(ctx, localPartitions, volumeCR, localNode.NodeID)

	// Reuse ANY same-YY partition at or above target size. No !crUUIDs filter:
	// a registered-but-not-yet-replaced spare must be reused, not duplicated.
	for i := range localPartitions {
		candidate := &localPartitions[i]
		seq, ok := volumeid.PartitionUUIDSeq(candidate.PartitionUUID)
		if candidate.Size < targetSize || !ok || seq != oldYY {
			continue
		}
		// A reusable spare is blank; a held one may carry data and stays as it is.
		// A spare carved beside it would be one more leftover per retry: fail, and the next call rescans.
		if HoldSplitBrainCopy(ctx, k8sClient, volumeCR.Name, localNode.NodeID, candidate) {
			return nil, fmt.Errorf("%w: %s", errExpansionSpareHeld, nvmeof.NicePartitionName(*candidate, localNode.NodeID))
		}
		csilog.LogInfoS(ctx, "found existing expansion partition on disk",
			"partition", nvmeof.NicePartitionName(*candidate, localNode.NodeID))

		return candidate, nil
	}

	// No existing expansion partition found — create one (pinned YY, same-drive preferred).
	return createExpansionPartition(ctx, volumeCR, localNode, localPartitions, targetSize, oldYY)
}

// createExpansionPartition creates a new partition of the target size on a
// local drive that has enough free space, preserving the superseded member's
// per-node slot index oldYY. A drive holding another column of the volume is
// never used: each drive holds at most one column.
func createExpansionPartition(
	ctx context.Context,
	volumeCR *meshstorv1.MeshStorVolume,
	localNode nodeinfo.NodeInfo,
	existingPartitions []blkid.DeviceInfo,
	targetSize uint64,
	oldYY int,
) (*blkid.DeviceInfo, error) {
	// Find the drives that host this column, and those of the other columns
	columnDrives := make(map[string]bool, len(existingPartitions))
	otherColumnDrives := make(map[string]bool, len(existingPartitions))
	for _, p := range existingPartitions {
		yy, ok := volumeid.PartitionUUIDSeq(p.PartitionUUID)
		if ok && yy == oldYY {
			columnDrives[p.ParentName] = true
		} else {
			otherColumnDrives[p.ParentName] = true
		}
	}

	selectedDevices, err := selectAvailableDevices(ctx, localNode, targetSize, existingPartitions, false, volumeCR.Spec.SectorSize)
	if err != nil {
		return nil, fmt.Errorf("failed to select available devices: %w", err)
	}

	// Prefer the same drive as the superseded partition
	var preferredDevices []meshstorv1.MeshStorNodeDevice
	var otherDevices []meshstorv1.MeshStorNodeDevice
	for _, device := range selectedDevices {
		if otherColumnDrives[device.Spec.Device] {
			continue
		}
		if columnDrives[device.Spec.Device] {
			preferredDevices = append(preferredDevices, device)
		} else {
			otherDevices = append(otherDevices, device)
		}
	}

	devicesToTry := append(preferredDevices, otherDevices...) //nolint:gocritic // intentional append to new slice

	newPartitions, err := createPartitionsOnDevices(ctx, volumeCR.Name, localNode.NodeID, devicesToTry, targetSize, existingPartitions, 1, true, oldYY, volumeCR.Status.QuarantinedPartitions)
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
