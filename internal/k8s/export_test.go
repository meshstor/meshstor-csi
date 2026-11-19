// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package k8s

import (
	"context"

	"sigs.k8s.io/controller-runtime/pkg/client"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
)

// ApplyVolumeObservedPartitions is a test-only seam with no production caller:
// it applies a hand-crafted observed body under FieldManagerObserved with
// ForceOwnership, skipping the ownership and resourceVersion conditions of
// UpdateVolumePartitionStatesByMDName. Bodies carry observed-owned fields only
// (NodeID, NVMEoFNamespaceID, State, Slot, Column, Generation, UpdatedAt) and
// omit entries in ReplacedPartitionStates.
func (c *Client) ApplyVolumeObservedPartitions(
	ctx context.Context,
	name string,
	observed []meshstorv1.MeshStorVolumePartition,
) error {
	if len(observed) == 0 {
		return nil
	}

	applyObj := NewVolumeStatusApplyObj(name, stampFullEntries(observed))

	return c.inner.Status().Apply(
		ctx,
		client.ApplyConfigurationFromUnstructured(applyObj),
		client.FieldOwner(FieldManagerObserved),
		client.ForceOwnership,
	)
}

// ErrMDArrayNotOperational exposes the refusal of a rank or stats write from
// an md array that is not operational.
var ErrMDArrayNotOperational = errMDArrayNotOperational
