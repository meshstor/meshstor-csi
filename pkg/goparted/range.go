// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package goparted

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// sysfsSectorBytes is the unit of a partition's start and size in sysfs,
// whatever the drive's logical block size.
const sysfsSectorBytes uint64 = 512

// ErrRangeHoldsPartition refuses a new partition in a range that the GPT
// lists as free while the kernel still serves a partition inside it.
var ErrRangeHoldsPartition = errors.New("range overlaps a partition the kernel serves")

// checkRangeUnpartitioned refuses [offsetBytes, offsetBytes+lengthBytes) when
// a partition listed under sysfsDevicePath, the drive's sysfs directory,
// overlaps it. The kernel's list is checked on top of the GPT the range came
// from: a table that lost an entry the kernel still serves would offer a live
// partition's sectors as free. The kernel keeps that partition's device node,
// a new entry over the same sectors takes the node over, and whatever then
// wipes or zeroes the new partition destroys the live one's data. A drive or
// partition whose sysfs entries cannot be read refuses the range too.
func checkRangeUnpartitioned(sysfsDevicePath string, offsetBytes uint64, lengthBytes uint64) error {
	entries, err := os.ReadDir(sysfsDevicePath)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		partitionPath := filepath.Join(sysfsDevicePath, entry.Name())
		_, err = os.Stat(filepath.Join(partitionPath, "partition"))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		startSectors, err := readSysfsSectors(filepath.Join(partitionPath, "start"))
		if err != nil {
			return err
		}
		sizeSectors, err := readSysfsSectors(filepath.Join(partitionPath, "size"))
		if err != nil {
			return err
		}
		partitionOffsetBytes := startSectors * sysfsSectorBytes
		partitionEndBytes := partitionOffsetBytes + sizeSectors*sysfsSectorBytes
		if offsetBytes < partitionEndBytes && partitionOffsetBytes < offsetBytes+lengthBytes {
			return fmt.Errorf("%w: %s holds bytes [%d, %d)", ErrRangeHoldsPartition, entry.Name(), partitionOffsetBytes, partitionEndBytes)
		}
	}

	return nil
}

// readSysfsSectors reads a sector count from a sysfs file.
func readSysfsSectors(path string) (uint64, error) {
	content, err := os.ReadFile(path) //nolint:gosec // the path is built from the drive's sysfs entries
	if err != nil {
		return 0, err
	}

	return strconv.ParseUint(strings.TrimSpace(string(content)), 10, 64)
}
