// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package mdraid

import (
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
)

// mdDeviceGlob is the glob pattern used to find existing md devices in /dev.
//
//nolint:gochecknoglobals // make pattern configurable for testing
var mdDeviceGlob = "/dev/md[0-9][0-9][0-9]*"

// sysBlockGlob is the glob pattern used to find existing md devices in sysfs.
// Scanning sysfs catches stale MDs whose /dev node has been removed (e.g.
// after NVMe-oF disconnect) but whose kernel state still reserves the name.
//
//nolint:gochecknoglobals // make pattern configurable for testing
var sysBlockGlob = "/sys/block/md[0-9][0-9][0-9]*"

// CalculateNextDeviceName finds the next available md device name by scanning
// both /dev/md[0-9][0-9][0-9]* and /sys/block/md[0-9][0-9][0-9]* and returning
// the next sequential number higher than any observed in either location.
func CalculateNextDeviceName() string {
	devFiles, _ := filepath.Glob(mdDeviceGlob)
	sysFiles, _ := filepath.Glob(sysBlockGlob)

	names := make(map[string]struct{}, len(devFiles)+len(sysFiles))
	for _, file := range devFiles {
		names[filepath.Base(file)] = struct{}{}
	}
	for _, file := range sysFiles {
		names[filepath.Base(file)] = struct{}{}
	}

	highestNumber := 100
	for name := range names {
		number := strings.TrimPrefix(name, "md")
		numberInt, err := strconv.Atoi(number)
		if err != nil {
			continue
		}
		if numberInt > highestNumber {
			highestNumber = numberInt
		}
	}

	return fmt.Sprintf("md%d", highestNumber+1)
}
