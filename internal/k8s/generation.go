// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package k8s

import (
	"context"
	"errors"
	"fmt"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/pkg/csilog"
)

// ErrNotVolumeOwner marks a Generation write refused because Status.NodeName
// no longer names this node. Shared by every bump site: a previous owner's
// late write must never rank its stale copy above the new owner's live one.
var ErrNotVolumeOwner = errors.New("volume is not owned by this node")

// errBumpConflict marks a resourceVersion conflict on the conditioned apply.
var errBumpConflict = errors.New("generation bump lost a resourceVersion race")

var errNoLiftableMembers = errors.New("generation bump: no liftable in_sync member with a CR entry")

const BumpRetry = 3

func GenerationValue(partition meshstorv1.MeshStorVolumePartition) int64 {
	if partition.Generation == nil {
		return 0
	}

	return *partition.Generation
}

func ColMaxByColumn(partitions []meshstorv1.MeshStorVolumePartition) map[int]int64 {
	colMax := make(map[int]int64)
	for _, partition := range partitions {
		if partition.PartitionUUID == "" || partition.Column == nil || *partition.Column < 1 {
			continue
		}
		column := *partition.Column
		generation := GenerationValue(partition)
		current, seen := colMax[column]
		if !seen || generation > current {
			colMax[column] = generation
		}
	}

	return colMax
}

//nolint:revive // retryOnConflict selects the per-trigger retry policy (stage, assembly and unstage retry; decommission defers to the next probe), not a mode switch
func (c *Client) BumpObservedGenerations(ctx context.Context, volumeName string, localNodeID string, mdDeviceName string, retryOnConflict bool) error {
	var err error
	for attempt := 1; attempt <= BumpRetry; attempt++ {
		err = c.bumpObservedGenerationsOnce(ctx, volumeName, localNodeID, mdDeviceName)
		if err == nil {
			return nil
		}
		if !retryOnConflict || !errors.Is(err, errBumpConflict) || attempt == BumpRetry {
			return err
		}
		csilog.LogWarningS(ctx, "generation bump conflicted; retrying with a fresh read",
			"volume", volumeName, "attempt", attempt, "maxAttempts", BumpRetry, "error", err.Error())
	}

	return err
}

func (c *Client) bumpObservedGenerationsOnce(ctx context.Context, volumeName string, localNodeID string, mdDeviceName string) error {
	latest, err := c.GetVolume(ctx, volumeName)
	if err != nil {
		return err
	}
	if latest.Status.NodeName != localNodeID {
		return fmt.Errorf("%w: owner is %q, this node is %q", ErrNotVolumeOwner, latest.Status.NodeName, localNodeID)
	}

	devices, err := devicecache.GetDevices(ctx)
	if err != nil {
		return err
	}
	observed, liftable := buildObservedSnapshot(ctx, latest, devices, mdDeviceName, true)
	if liftable == 0 {
		return fmt.Errorf("%w on %s", errNoLiftableMembers, mdDeviceName)
	}

	return c.applyObservedSnapshot(ctx, volumeName, latest.ResourceVersion, observed)
}
