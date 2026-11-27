// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume

import (
	"context"
	"errors"
	"fmt"

	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/internal/mdraid"
	"github.com/meshstor/meshstor-csi/internal/nvmeof"
	"github.com/meshstor/meshstor-csi/internal/volumeid"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/pkg/csilog"
	"github.com/meshstor/meshstor-csi/pkg/goparted"
)

// ErrWipeRefused marks a wipe that a guard stopped before anything was written.
var ErrWipeRefused = errors.New("wiping the returning partition refused")

// ErrWipeNotBlank marks a wipe after which the superblock still reads data.
var ErrWipeNotBlank = errors.New("superblock still reads data after the wipe")

// wipeReturningPartition destroys the md superblock of a partition that is to
// be pinned again as a blank one. Every guard is read live right before the
// write and any doubt refuses it.
//
//nolint:funlen // one function keeps every guard before the single write
func wipeReturningPartition(ctx context.Context, localNodeID string, mdDeviceName string, mdDeviceUUID string, partition *blkid.DeviceInfo, column int) error {
	if mdDeviceUUID == "" {
		return fmt.Errorf("%w: no md array uuid given", ErrWipeRefused)
	}
	devicecache.Invalidate(ctx)
	deviceByName, err := deviceInfoByName(ctx)
	if err != nil {
		return fmt.Errorf("%w: read devices: %w", ErrWipeRefused, err)
	}

	mdDevice, found := deviceByName[mdDeviceName]
	if !found || !mdDevice.IsMDDevice() || !volumeid.IsMDUUIDMatch(mdDevice.MDUUID, mdDeviceUUID) {
		return fmt.Errorf("%w: md array %s with uuid %s is not running", ErrWipeRefused, mdDeviceName, mdDeviceUUID)
	}
	if !mdraid.IsMDDeviceOperational(mdDevice) {
		return fmt.Errorf("%w: md array %s is not operational", ErrWipeRefused, mdDeviceName)
	}

	stripeWidth := mdDevice.MDRaidDisks / mdDevice.MDCopies
	if presentColumnsCount(mdDevice, deviceByName, stripeWidth)[column] < 1 {
		return fmt.Errorf("%w: column %d of md array %s has no in-sync member", ErrWipeRefused, column, mdDeviceName)
	}

	live, found := deviceByName[partition.Name]
	if !found {
		return fmt.Errorf("%w: device %s is gone", ErrWipeRefused, partition.Name)
	}
	if partition.PartitionUUID == "" || live.PartitionUUID != partition.PartitionUUID {
		return fmt.Errorf("%w: device %s no longer carries partition uuid %q", ErrWipeRefused, partition.Name, partition.PartitionUUID)
	}
	if live.MDUUID != "" && !volumeid.IsMDUUIDMatch(live.MDUUID, mdDeviceUUID) {
		return fmt.Errorf("%w: device %s carries md uuid %s of another md array", ErrWipeRefused, partition.Name, live.MDUUID)
	}
	if len(live.Holders) > 0 || len(blkid.GetDeviceHolders(partition.Name, true)) > 0 {
		return fmt.Errorf("%w: device %s has a holder", ErrWipeRefused, partition.Name)
	}

	superblock, err := live.ExamineMDSuperblock(ctx)
	if err != nil {
		return fmt.Errorf("%w: %w: %w", ErrWipeRefused, ErrExamineMDSuperblockFailed, err)
	}
	if superblock.Events == blkid.EventsUnknown {
		return fmt.Errorf("%w: device %s has an unreadable events counter", ErrWipeRefused, partition.Name)
	}
	// A superblock that ran with no md uuid read may be another md array's.
	if live.MDUUID == "" && !superblock.IsEmpty() {
		return fmt.Errorf("%w: device %s holds a superblock whose md uuid did not read", ErrWipeRefused, partition.Name)
	}
	if superblock.IsFull() {
		behind, behindErr := runningArrayIsBehind(ctx, &live, mdDevice)
		if behindErr != nil {
			return fmt.Errorf("%w: %w", ErrWipeRefused, behindErr)
		}
		if behind {
			return fmt.Errorf("%w: device %s has more events than md array %s", ErrWipeRefused, partition.Name, mdDeviceName)
		}
	}

	// A remote partition's namespace is flushed itself, not its parent.
	flushTarget := live.ParentName
	if volumeid.IsMeshstorRemotePartition(live) {
		flushTarget = partition.Name
	}
	err = goparted.ZeroSuperblock(ctx, partition.Name, flushTarget)
	if err != nil {
		return fmt.Errorf("zero superblock of %s on node %s: %w", partition.Name, localNodeID, err)
	}
	csilog.LogInfoS(ctx, "wiped the md superblock of a returning partition",
		"partition", nvmeof.NicePartitionName(*partition, localNodeID), "mdDevice", mdDeviceName, "column", column, "events", superblock.Events)

	blank, err := live.RereadMDSuperblock(ctx)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrExamineMDSuperblockFailed, err)
	}
	if blank.Events != blkid.EventsNone {
		return fmt.Errorf("%w: %s reads %d events", ErrWipeNotBlank, partition.Name, blank.Events)
	}

	return nil
}
