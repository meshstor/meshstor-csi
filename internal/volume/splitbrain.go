// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/nvmeof"
	"github.com/meshstor/meshstor-csi/internal/volumeid"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/pkg/csilog"
)

// SplitBrainClient is what a split-brain hold reads and writes: a fresh msvol, the move, and the PVC event.
type SplitBrainClient interface {
	GetVolume(ctx context.Context, name string) (*meshstorv1.MeshStorVolume, error)
	QuarantineVolumePartition(ctx context.Context, name string, nodeID string, partitionUUID string) (bool, error)
	RecordVolumeClaimEvent(ctx context.Context, volumeID string, nodeID string, eventType string, reason string, message string)
}

const splitBrainEventReason = "PartitionSplitBrain"

// HoldSplitBrainCopy reports whether the caller must skip erasing, wiping or adding partition this pass.
// Rule E looks up this volume's md array running on this node; a node without one judges by rule L alone.
//
// The order is the decision: a quarantined partition holds before the device
// is read, a partition an md array holds and one that never was whole proceed
// unjudged, and a failed read, lookup or write holds, so the next pass decides again.
//
//nolint:funlen // one function keeps the steps in the order that makes the decision
func HoldSplitBrainCopy(ctx context.Context, k8sClient SplitBrainClient, volumeName string, nodeID string, partition *blkid.DeviceInfo) bool {
	volumeCtx := csilog.ContextEnrichPVC(ctx, volumeName)
	fresh, err := k8sClient.GetVolume(volumeCtx, volumeName)
	if status.Code(err) == codes.NotFound {
		return false
	}
	if err != nil {
		csilog.LogWarningS(volumeCtx, "split-brain check cannot read the msvol; holding the partition", "deviceName", partition.Name, "error", err)

		return true
	}
	// DeleteVolume erases every partition of the volume, quarantined ones included.
	if fresh.Status.Phase == k8s.PhaseDeleting {
		return false
	}
	// An unknown node or a blank UUID matches no record the move wrote, and the move refuses it.
	holderNode := memberOwnerNode(*partition, nodeID)
	logFields := []any{"partition", nvmeof.NicePartitionName(*partition, nodeID), "deviceName", partition.Name}

	quarantinedUUIDs, _ := k8s.GetPartitionsFromVolumeCR(fresh.Status.QuarantinedPartitions, holderNode)
	if slices.Contains(quarantinedUUIDs, partition.PartitionUUID) {
		return true
	}
	if len(blkid.GetDeviceHolders(partition.Name, false)) > 0 {
		return false
	}

	superblock, err := partition.RereadMDSuperblock(volumeCtx)
	if err != nil || superblock.Events == blkid.EventsUnknown {
		csilog.LogWarningS(volumeCtx, "split-brain check cannot read the partition's md superblock; holding the partition",
			append(logFields, "events", superblock.Events, "error", err)...)

		return true
	}
	// A copy that never was whole holds nothing to keep, entry or not: a blank one (a crash can leave an expand
	// spare unregistered), and one with no role or a recovery offset, which reads ahead after a cut rebuild.
	if !superblock.IsFull() {
		return false
	}
	if partition.MDUUID != "" && !volumeid.IsMDUUIDMatch(partition.MDUUID, volumeid.GetMDDeviceUUID(volumeName)) {
		return false
	}
	last, decided := superblock.LastOfColumn()
	if !decided {
		csilog.LogWarningS(volumeCtx, "split-brain check cannot decide from the partition's md superblock; holding the partition",
			append(logFields, "role", superblock.Role, "arrayState", superblock.ArrayState)...)

		return true
	}

	why := "it was the last copy of its mirror column"
	if !last {
		// Rule E: a copy outside the md array stops counting events, so one ahead
		// of it took writes the md array lacks.
		mdDevice, lookupErr := FindMDDeviceByVolumeID(volumeCtx, volumeName)
		if errors.Is(lookupErr, ErrMDDeviceNotFound) {
			return false
		}
		if lookupErr != nil {
			csilog.LogWarningS(volumeCtx, "split-brain check cannot look up the running md array; holding the partition", append(logFields, "error", lookupErr)...)

			return true
		}
		ahead, compareErr := runningArrayIsBehind(volumeCtx, partition, *mdDevice)
		if compareErr != nil {
			csilog.LogWarningS(volumeCtx, "split-brain check cannot compare events with the running md array; holding the partition",
				append(logFields, "mdDeviceName", mdDevice.Name, "error", compareErr)...)

			return true
		}
		if !ahead {
			return false
		}
		why = "its events counter is ahead of the running md array"
	}

	added, err := k8sClient.QuarantineVolumePartition(volumeCtx, volumeName, holderNode, partition.PartitionUUID)
	if err != nil {
		csilog.LogErrorS(volumeCtx, err, "failed to quarantine a partition that may hold writes the running md array lacks",
			append(logFields, "holderNode", holderNode, "reason", why)...)

		return true
	}
	// A record already there was made, logged and its event posted by an earlier move.
	// The log line stays after the PVC event expires.
	if added {
		csilog.LogWarningS(volumeCtx, "quarantined a partition that may hold writes the running md array lacks",
			append(logFields, "holderNode", holderNode, "reason", why)...)
		message := fmt.Sprintf("partition %s on node %s may hold writes the running md array lacks (%s); "+
			"it is kept in status.quarantinedPartitions and no longer counts as a copy of the volume. "+
			"Removing it destroys those writes, so first check its data and copy out what you need. "+
			"Then run meshstor-cleanup --apply --force on node %s, which removes every stale and split-brain partition of every volume on that node",
			partition.PartitionUUID, holderNode, why, holderNode)
		k8sClient.RecordVolumeClaimEvent(volumeCtx, volumeName, nodeID, corev1.EventTypeWarning, splitBrainEventReason, message)
	}

	return true
}
