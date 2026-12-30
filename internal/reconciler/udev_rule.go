// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package reconciler

import (
	"context"
	"os"
	"path/filepath"
	"strings"

	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/internal/volumeid"
	"github.com/meshstor/meshstor-csi/pkg/csilog"
)

// udevDataPath holds the host udevd's record of every device, a file named
// b<MAJ:MIN> for a block device with one E:<property>=<value> line per property.
//
//nolint:gochecknoglobals // make path configurable for testing
var udevDataPath = "/run/udev/data"

// ReportMissingUdevRule logs an error when the host's udev may assemble
// MeshStor's md arrays itself, and repeats it every pass until that is fixed.
// The recommended udev rule marks every MeshStor device ANACONDA=1, which the
// distributions' md assembly rule skips. An empty partition counts too: when
// another node writes the md superblock into it, its record stays as it is until
// the next boot, and by then udev has assembled the md array. A device with no
// readable record says nothing about the rule and is passed over. Nothing is
// refused for it: a node that stopped serving would lose more than it protects.
func ReportMissingUdevRule(ctx context.Context) {
	devices, err := devicecache.GetDevices(ctx)
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to scan devices, the udev rule is not checked this tick")

		return
	}

	unmarkedNames := make([]string, 0)
	for _, device := range devices {
		if !strings.HasPrefix(device.PartitionUUID, volumeid.PartitionPrefix) {
			continue
		}
		record, err := os.ReadFile(filepath.Join(udevDataPath, "b"+device.MajMin)) //nolint:gosec // fixed path, MAJ:MIN comes from sysfs
		if err == nil && !strings.Contains(string(record), "E:ANACONDA=1\n") {
			unmarkedNames = append(unmarkedNames, device.Name)
		}
	}
	if len(unmarkedNames) == 0 {
		return
	}

	csilog.LogErrorS(ctx, nil, "the recommended udev rule did not apply to MeshStor devices of this node, so the host's udev may assemble their md arrays before the driver does; "+
		"install /etc/udev/rules.d/10-mdadm-no-udev-assemble.rules as the chart's install notes show, "+
		"then run `udevadm control --reload-rules`, `udevadm trigger` and, on Ubuntu, `update-initramfs -u -k all`; "+
		"a host whose own md assembly rule is removed or masked is safe without it",
		"devices", unmarkedNames)
}
