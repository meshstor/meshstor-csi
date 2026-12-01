// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package k8s

// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes,verbs=get
// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes/status,verbs=patch

import (
	"context"
	"fmt"
	"slices"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
)

// QuarantineVolumePartition moves (nodeID, partitionUUID) from status.partitions to status.quarantinedPartitions
// in state SplitBrain. added is true only when this call made the move.
//
// The move is one patch from one read, conditional on that read's
// resourceVersion: the entry leaves as the record arrives, so the partition
// is in exactly one list, never both and never neither.
// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes,verbs=get
// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes/status,verbs=patch
func (c *Client) QuarantineVolumePartition(ctx context.Context, name string, nodeID string, partitionUUID string) (bool, error) {
	// A blank UUID would match the node's pending requests, which carry none.
	if partitionUUID == "" {
		return false, fmt.Errorf("%w: blank partition UUID on node %s", ErrQuarantineEntryNotFound, nodeID)
	}
	added := false
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		latest, err := c.GetVolume(ctx, name)
		if err != nil {
			return err
		}
		quarantinedUUIDs, _ := GetPartitionsFromVolumeCR(latest.Status.QuarantinedPartitions, nodeID)
		if slices.Contains(quarantinedUUIDs, partitionUUID) {
			return nil
		}
		entryIndex := slices.IndexFunc(latest.Status.Partitions, func(entry meshstorv1.MeshStorVolumePartition) bool {
			return entry.NodeID == nodeID && entry.PartitionUUID == partitionUUID
		})
		if entryIndex < 0 {
			return ErrQuarantineEntryNotFound
		}
		if len(latest.Status.Partitions) == 1 {
			return ErrQuarantineLastEntry
		}

		patch := client.MergeFromWithOptions(latest.DeepCopy(), client.MergeFromWithOptimisticLock{})
		updated := latest.DeepCopy()
		record := updated.Status.Partitions[entryIndex]
		record.State = StateSplitBrain
		record.UpdatedAt = &metav1.Time{Time: time.Now()}
		updated.Status.Partitions = slices.Delete(updated.Status.Partitions, entryIndex, entryIndex+1)
		updated.Status.QuarantinedPartitions = append(updated.Status.QuarantinedPartitions, record)
		err = c.inner.Status().Patch(ctx, updated, patch, client.FieldOwner(FieldManagerNonPartition))
		if err != nil {
			return err
		}
		added = true

		return nil
	})

	return added, err
}

// RemoveVolumeQuarantinedPartition drops the record of (nodeID, partitionUUID), for meshstor-cleanup after its
// own erase; DeleteVolume's records go with the reap.
//
// Read, filter and patch run inside one RetryOnConflict closure and the patch
// carries the read's resourceVersion, so a record written in between is
// re-read instead of reverted. Nothing to drop writes nothing.
// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes,verbs=get
// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes/status,verbs=patch
func (c *Client) RemoveVolumeQuarantinedPartition(ctx context.Context, name string, nodeID string, partitionUUID string) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		latest, err := c.GetVolume(ctx, name)
		if err != nil {
			return err
		}
		kept := slices.DeleteFunc(slices.Clone(latest.Status.QuarantinedPartitions), func(record meshstorv1.MeshStorVolumePartition) bool {
			return record.NodeID == nodeID && record.PartitionUUID == partitionUUID
		})
		if len(kept) == len(latest.Status.QuarantinedPartitions) {
			return nil
		}
		patch := client.MergeFromWithOptions(latest.DeepCopy(), client.MergeFromWithOptimisticLock{})
		updated := latest.DeepCopy()
		updated.Status.QuarantinedPartitions = kept

		return c.inner.Status().Patch(ctx, updated, patch, client.FieldOwner(FieldManagerNonPartition))
	})
}
