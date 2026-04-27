// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/meshstor/meshstor-csi/internal/mdraid"
	"github.com/meshstor/meshstor-csi/internal/nvmeof"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/pkg/csilog"
	"github.com/meshstor/meshstor-csi/pkg/goparted"
)

// ErrLingeringHolders is returned when a partition still has kernel
// holders after the tool's tear-down sequence finished.
var ErrLingeringHolders = errors.New("partition still has holders after tear-down")

// teardownAndRetire releases kernel state for a partition (nvmet
// namespace, MD array) and then deletes its GPT entry. Order:
//
//  1. nvmet unexport (always attempted; benign if no namespace exists).
//  2. mdraid.Stop for any md* holder.
//  3. Re-check holders. If non-empty, abort with an error.
//  4. goparted.RemovePartition.
//
// Errors at any step are returned to the caller. The caller logs and
// moves on to the next partition.
func teardownAndRetire(ctx context.Context, partition blkid.DeviceInfo) error {
	csilog.LogInfoS(ctx, "tearing down partition",
		"partition", partition.Name,
		"uuid", partition.PartitionUUID,
		"holders", partition.Holders,
	)

	removed, err := nvmeof.RemoveNamespaceByPartitionUUID(partition.PartitionUUID)
	if err != nil {
		return fmt.Errorf("nvmet unexport: %w", err)
	}
	if removed {
		csilog.LogInfoS(ctx, "removed nvmet namespace", "uuid", partition.PartitionUUID)
	}

	for _, holder := range partition.Holders {
		if !strings.HasPrefix(holder, "md") {
			continue
		}
		err = mdraid.Stop(ctx, holder)
		if err != nil {
			return fmt.Errorf("stop %s: %w", holder, err)
		}
		csilog.LogInfoS(ctx, "stopped md array", "md", holder)
	}

	lingering := blkid.GetDeviceHolders(partition.Name, true)
	if len(lingering) > 0 {
		return fmt.Errorf("%w: %s holders=%v", ErrLingeringHolders, partition.Name, lingering)
	}

	err = goparted.RemovePartition(ctx, &partition)
	if err != nil {
		return fmt.Errorf("remove partition: %w", err)
	}
	csilog.LogInfoS(ctx, "removed partition", "partition", partition.Name, "uuid", partition.PartitionUUID)

	return nil
}
