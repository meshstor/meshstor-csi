// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package reconciler

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"path/filepath"
	"strconv"

	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/internal/mdraid"
	"github.com/meshstor/meshstor-csi/internal/nodeinfo"
	"github.com/meshstor/meshstor-csi/internal/volumeid"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/pkg/csilog"
)

// mdSysfsBlockPath is the directory that holds the sysfs directory of every
// array of the node.
//
//nolint:gochecknoglobals // make path configurable for testing
var mdSysfsBlockPath = blkid.SysfsBlockPath

const (
	syncSpeedMinKnob = "sync_speed_min"
	syncSpeedMaxKnob = "sync_speed_max"
	syncDepthKnob    = "sync_io_depth"

	// syncSpeedUnit is the unit md counts sync speed in, KiB per second, in the
	// bits per second the node's rebuild speed limit is given in.
	syncSpeedUnit = 8 * 1024

	// maxSyncKnobValue is the largest number md can show for a sync knob: it
	// prints the knob as a signed 32-bit integer. A larger number would never
	// read back as written, so it would be written again on every tick.
	maxSyncKnobValue = math.MaxInt32
)

// ApplyRebuildThrottle makes every MeshStor array of the node hold the node's
// rebuild settings, through two per-array md sysfs knobs:
//
//   - sync_speed_max is the average speed md may sync the array at. It gets
//     the node's rebuild speed limit.
//   - sync_io_depth is how much sync I/O md lets build up while the array also
//     serves application I/O. It gets the node's sync depth, so a sync backs
//     off under application load and runs at full speed on an idle array.
//
// Zero for a setting hands its knob back to the node-wide sysctl. md forgets
// both knobs when an array is assembled, so this runs on every reconcile tick;
// a knob that already holds its value is not written.
//
// Only the local node's NodeInfo carries the settings, so for any other, such
// as the zero value of a node missing from the node listing, nothing is
// written and the arrays keep what they have.
//
// Nothing else is written: no other attribute of a MeshStor array (its
// sync_speed_min is only read), no array that is not MeshStor's, and nothing
// under /proc/sys/dev/raid.
func ApplyRebuildThrottle(ctx context.Context, localNode nodeinfo.NodeInfo) {
	if !localNode.IsLocal {
		return
	}

	devices, err := devicecache.GetDevices(ctx)
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to scan devices, md sync knobs are not checked this tick")

		return
	}

	speedLimit := min(localNode.RebuildSpeedLimit/syncSpeedUnit, maxSyncKnobValue)

	syncDepth := mdraid.SyncKnobSystem
	if localNode.RebuildSyncDepth != 0 {
		syncDepth = strconv.FormatUint(min(uint64(localNode.RebuildSyncDepth), maxSyncKnobValue), 10)
	}

	for _, device := range devices {
		// The type check keeps out a member partition, which carries the UUID of its array.
		if !device.IsMDDevice() || !volumeid.IsMeshstorMDUUID(device.MDUUID) {
			continue
		}

		mdSysfsPath := filepath.Join(mdSysfsBlockPath, device.Name, blkid.MDSysfsSubdir(device.Name))
		applySyncKnob(ctx, device.Name, mdSysfsPath, syncDepthKnob, syncDepth)

		// The limit comes last, so skipping it for an unreadable floor never skips the depth.
		syncSpeedMax := mdraid.SyncKnobSystem
		// The array's floor. It is read only when there is a limit; without one
		// it stays zero, which no limit is below.
		var syncSpeedMin uint64
		if localNode.RebuildSpeedLimit != 0 {
			// sync_speed_min is the speed md guarantees the array's sync, so the
			// limit is never set below it. While the floor cannot be read the
			// limit stays as it is.
			syncSpeedMin, err = mdraid.SyncKnobValue(filepath.Join(mdSysfsPath, syncSpeedMinKnob))
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}

			if err != nil {
				csilog.LogErrorS(ctx, fmt.Errorf("read %s: %w", syncSpeedMinKnob, err), "failed to set md sync knob", "mdDeviceName", device.Name, "knob", syncSpeedMaxKnob)

				continue
			}

			syncSpeedMax = strconv.FormatUint(max(speedLimit, syncSpeedMin), 10)
		}

		changed := applySyncKnob(ctx, device.Name, mdSysfsPath, syncSpeedMaxKnob, syncSpeedMax)
		// A limit below the floor leaves the array syncing at the floor. That can
		// be intended, but it is also where a limit typed in md's own unit, KiB
		// per second, ends up, because the setting is in bits per second. The
		// warning goes out only on a tick that writes the knob, so a settled node
		// still logs nothing per tick.
		if changed && speedLimit < syncSpeedMin {
			csilog.LogWarningS(ctx, "rebuild speed limit is below sync_speed_min, md syncs the array at sync_speed_min",
				"mdDeviceName", device.Name, "limitKiBPerSecond", speedLimit, "syncSpeedMin", syncSpeedMin)
		}
	}
}

// applySyncKnob makes one sync knob of one array hold want, logs a change and
// reports whether it wrote. A knob that is not there is passed over in
// silence: its array has stopped since the scan, or the kernel has no such
// knob. One that already holds want is silent too, so a settled node logs
// nothing per tick.
func applySyncKnob(ctx context.Context, mdDeviceName string, mdSysfsPath string, knob string, want string) bool {
	previous, changed, err := mdraid.SetSyncKnob(filepath.Join(mdSysfsPath, knob), want)
	if errors.Is(err, fs.ErrNotExist) {
		return false
	}

	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to set md sync knob", "mdDeviceName", mdDeviceName, "knob", knob)

		return false
	}

	if changed {
		csilog.LogInfoS(ctx, "md sync knob changed", "mdDeviceName", mdDeviceName, "knob", knob, "old", previous, "new", want)
	}

	return changed
}
