// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package mdraid

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// Glob patterns for finding existing MD/MS devices in /dev and /sys/block.
// Exposed as vars so tests can point them at a t.TempDir.
//
//nolint:gochecknoglobals // make patterns configurable for testing
var (
	mdDeviceGlob = "/dev/m[ds][0-9][0-9][0-9]*"
	sysBlockGlob = "/sys/block/m[ds][0-9][0-9][0-9]*"
	msStatPath   = "/proc/msstat"
)

// CalculateNextDeviceName finds the next available md/ms device name. The
// prefix is "ms" when /proc/msstat exists (the meshstor-md kernel module
// is loaded), otherwise "md". The chosen namespace is scanned in both
// /dev/<prefix>[0-9][0-9][0-9]* and /sys/block/<prefix>[0-9][0-9][0-9]*
// (sysfs catches stale arrays whose /dev node has been removed but whose
// kernel state still reserves the name) and the next sequential number is
// returned. md and ms are independent kernel namespaces, so a number used
// in one does not constrain the other.
func CalculateNextDeviceName() string {
	prefix := "md"
	_, err := os.Stat(msStatPath)
	if err == nil {
		prefix = "ms"
	}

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
		number := strings.TrimPrefix(name, prefix)
		numberInt, err := strconv.Atoi(number)
		if err != nil {
			continue
		}
		if numberInt > highestNumber {
			highestNumber = numberInt
		}
	}

	return fmt.Sprintf("%s%d", prefix, highestNumber+1)
}
