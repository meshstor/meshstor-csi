// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package goparted

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"

	"github.com/diskfs/go-diskfs/partition/gpt"
)

// sysfsSectorBytes is the unit of a partition's start and size in sysfs,
// whatever the drive's logical block size.
const sysfsSectorBytes uint64 = 512

// ErrRangeHoldsPartition refuses a new partition in a range that the GPT
// lists as free while the kernel still serves a partition inside it.
var ErrRangeHoldsPartition = errors.New("range overlaps a partition the kernel serves")

// ErrPartitionBesideTable refuses a new partition on a drive where a write to
// the partition table would also write a piece of a partition.
var ErrPartitionBesideTable = errors.New("a partition shares a memory page with the partition table")

// ErrNoFreePartitionNumber refuses a new partition on a drive whose every
// partition number is in use, however much of the drive is free.
var ErrNoFreePartitionNumber = errors.New("no free partition number")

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

// lowestFreePartitionNumber returns the number a new partition on the drive
// gets: the lowest one that neither gptTable nor the kernel uses, as sgdisk,
// parted and sfdisk number a new partition. It is the only place that decides
// whether the drive has a number left, for the create and for the free-space
// report alike, so the two cannot disagree; without one it returns
// ErrNoFreePartitionNumber. A drive whose table no create may write has none to
// give either: ErrPartitionBesideTable.
//
// The table has as many numbers as its header says, and go-diskfs refuses a
// higher one before it writes; the kernel serves none above
// maxPartitionNumber. The kernel's numbers in use count too: it keeps
// serving a removed partition while something holds it open, and does not
// show a new partition under that number until then, so the create would wait
// out its whole bound under the drive lock, fail and leave its entry behind.
// A drive whose sysfs entries cannot be read gives out no number.
func lowestFreePartitionNumber(gptTable *gpt.Table, sysfsDevicePath string) (int, error) {
	err := checkTablePagesUnshared(gptTable)
	if err != nil {
		return 0, err
	}

	usedNumbers := make(map[int]bool, len(gptTable.Partitions))
	for _, partition := range gptTable.Partitions {
		usedNumbers[partition.GetIndex()] = true
	}
	entries, err := os.ReadDir(sysfsDevicePath)
	if err != nil {
		return 0, err
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		content, err := os.ReadFile(filepath.Join(sysfsDevicePath, entry.Name(), "partition")) //nolint:gosec // the path is built from the drive's sysfs entries
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return 0, err
		}
		number, err := strconv.Atoi(strings.TrimSpace(string(content)))
		if err != nil {
			return 0, err
		}
		usedNumbers[number] = true
	}

	tableSize := int(reflect.ValueOf(gptTable).Elem().FieldByName("partitionArraySize").Int())
	highestNumber := min(tableSize, maxPartitionNumber)
	for number := 1; number <= highestNumber; number++ {
		if !usedNumbers[number] {
			return number, nil
		}
	}

	return 0, fmt.Errorf("%w: all %d of the partition table are in use", ErrNoFreePartitionNumber, highestNumber)
}

// checkTablePagesUnshared returns ErrPartitionBesideTable when a partition has
// sectors in the last page of the main table or the first page of the backup.
// The kernel writes a drive in blocks of up to one page, with the bytes the
// drive's own cache holds. A partition's writes do not go through that cache,
// so a write to the table could put old bytes back into such a partition.
func checkTablePagesUnshared(gptTable *gpt.Table) error {
	pageSize := uint64(os.Getpagesize())             //nolint:gosec // a page size is positive
	sectorSize := uint64(gptTable.LogicalSectorSize) //nolint:gosec // both callers of lowestFreePartitionNumber refused a size that is not positive
	firstUsableSector := reflect.ValueOf(gptTable).Elem().FieldByName("firstDataSector").Uint()
	mainTableEnd := (firstUsableSector*sectorSize + pageSize - 1) / pageSize * pageSize
	backupTableStart := (gptTable.LastDataSector() + 1) * sectorSize / pageSize * pageSize
	for _, partition := range gptTable.Partitions {
		if partition.Start*sectorSize < mainTableEnd || (partition.End+1)*sectorSize > backupTableStart {
			return fmt.Errorf("%w: partition %d", ErrPartitionBesideTable, partition.GetIndex())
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
