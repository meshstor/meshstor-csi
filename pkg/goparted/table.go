// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package goparted

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/diskfs/go-diskfs"
	"github.com/diskfs/go-diskfs/partition/gpt"

	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

const (
	// maxPartitionNumber is the highest number the kernel gives a partition
	// (DISK_MAX_PARTS is 256, and number 0 is the drive itself).
	maxPartitionNumber = 255

	// enlargedTableEntries is how many entries EnlargePartitionTable makes
	// room for: maxPartitionNumber, rounded up to whole 4096-byte sectors.
	// The device scan reads a table of up to this length.
	enlargedTableEntries = 256

	// mainTableSector follows the protective MBR and the main header.
	mainTableSector = 2

	// legacyBIOSBootable is the attribute of a partition that the boot code
	// in the MBR starts.
	legacyBIOSBootable = 1 << 2
)

// ErrTableNotEnlargeable leaves a partition table at the length it has.
var ErrTableNotEnlargeable = errors.New("partition table cannot be made longer")

// EnlargePartitionTable gives deviceName's partition table room for every
// partition number the kernel takes, and reports whether it changed the
// table. The usual tools make a table with 128 entries, so a drive with many
// small volumes runs out of numbers long before it runs out of space. The
// partitions stay as they are, in use or not, and the kernel has nothing to
// read again.
//
// A drive that does not answer ends the call with ctx. The write left behind
// keeps the drive's lock until the drive answers or fails.
func EnlargePartitionTable(ctx context.Context, deviceName string) (bool, error) {
	type enlargeResult struct {
		enlarged bool
		err      error
	}
	results := make(chan enlargeResult, 1)
	go func() {
		enlarged, err := writeEnlargedTable(ctx, deviceName)
		results <- enlargeResult{enlarged, err}
	}()

	select {
	case result := <-results:
		return result.enlarged, result.err
	case <-ctx.Done():
		return false, ctx.Err()
	}
}

// writeEnlargedTable checks deviceName's table and writes the longer one.
//
// sfdisk writes the backup table first and the main header last, and flushes
// each write. The kernel goes by the main table, so wherever a crash ends the
// writes that one is whole, and the next call does all of it again. sgdisk
// does not fit here: it ends with a sync of every filesystem of the node,
// which one hung volume blocks for good.
//
// sfdisk checks neither for a partition next to the table nor for a drive
// the machine boots from, so that is done here.
//
//nolint:funlen // it is just long, not complex
func writeEnlargedTable(ctx context.Context, deviceName string) (bool, error) {
	unlock := lockDevice(deviceName)
	defer unlock()

	devicePath := filepath.Join("/dev", deviceName)
	disk, err := diskfs.Open(devicePath, diskfs.WithOpenMode(diskfs.ReadOnly))
	if err != nil {
		return false, err
	}
	defer disk.Close() //nolint:errcheck // a read-only descriptor

	table, err := disk.GetPartitionTable()
	if err != nil {
		return false, fmt.Errorf("%w: %w", ErrDiskNotGPT, err)
	}
	gptTable, ok := table.(*gpt.Table)
	if !ok {
		return false, ErrDiskNotGPT
	}
	if gptTable.LogicalSectorSize <= 0 {
		return false, ErrInvalidSectorSize
	}

	sectorSize := uint64(gptTable.LogicalSectorSize)
	firstSectors := make([]byte, mainTableSector*sectorSize)
	_, err = disk.Backend.ReadAt(firstSectors, 0)
	if err != nil {
		return false, err
	}
	mbr, header := firstSectors[:sectorSize], firstSectors[sectorSize:]
	entries := binary.LittleEndian.Uint32(header[80:])
	if entries >= enlargedTableEntries {
		return false, nil
	}

	lastSector := uint64(disk.Size)/sectorSize - 1 //nolint:gosec // a drive's size is positive
	tableSectors := enlargedTableEntries * gpt.PartitionEntrySize / sectorSize
	firstUsableSector := mainTableSector + tableSectors
	backupTableSector := lastSector - tableSectors
	// Where every tool puts the two copies. On a drive that grew, or was
	// copied from a smaller one, the backup sits somewhere in the middle.
	if binary.LittleEndian.Uint64(header[32:]) != lastSector || binary.LittleEndian.Uint64(header[72:]) != mainTableSector {
		return false, fmt.Errorf("%w: it does not span the drive", ErrTableNotEnlargeable)
	}
	// sfdisk also writes the MBR new, with nothing but the entry that marks a
	// GPT drive. More entries (a hybrid MBR) or an active one are there for a
	// machine that boots the drive without reading its GPT.
	entryTypes := []byte{mbr[450], mbr[466], mbr[482], mbr[498]}
	if mbr[446] != 0 || !bytes.Equal(entryTypes, []byte{0xee, 0, 0, 0}) {
		return false, fmt.Errorf("%w: the machine may boot from its MBR", ErrTableNotEnlargeable)
	}
	// The kernel writes a drive in blocks of up to one page, so a write to the
	// table also rewrites what shares its first and last page, with the bytes
	// the drive's own cache holds. A partition's writes do not go through that
	// cache, so a partition in there would get old bytes back.
	pageSize := uint64(os.Getpagesize()) //nolint:gosec // a page size is positive
	mainTableEnd := (firstUsableSector*sectorSize + pageSize - 1) / pageSize * pageSize
	backupTableStart := backupTableSector * sectorSize / pageSize * pageSize
	for _, partition := range gptTable.Partitions {
		// Nobody can tell whether the machine's firmware reads a longer table,
		// and a node that does not boot is worse than one with 128 partitions.
		if partition.Type == gpt.EFISystemPartition || partition.Type == gpt.BIOSBoot || partition.Attributes&legacyBIOSBootable != 0 {
			return false, fmt.Errorf("%w: the machine may boot from partition %d", ErrTableNotEnlargeable, partition.Index)
		}
		if partition.Start*sectorSize < mainTableEnd || (partition.End+1)*sectorSize > backupTableStart {
			return false, fmt.Errorf("%w: partition %d is in the way", ErrTableNotEnlargeable, partition.Index)
		}
	}
	// A partition whose entry is gone while the kernel still serves it.
	sysfsDevicePath := filepath.Join(blkid.SysfsClassPath, deviceName)
	err = errors.Join(
		checkRangeUnpartitioned(sysfsDevicePath, 0, mainTableEnd),
		checkRangeUnpartitioned(sysfsDevicePath, backupTableStart, (lastSector+1)*sectorSize-backupTableStart),
	)
	if err != nil {
		return false, err
	}

	dump, err := exec.CommandContext(ctx, "sfdisk", "--dump", devicePath).Output() //nolint:gosec // the path of a selected drive
	if err != nil {
		return false, fmt.Errorf("sfdisk dump failed: %w", err)
	}
	// An empty line ends the header lines, unless the table has no partitions.
	// sfdisk takes the last line of a kind, so the new ones win over the
	// dumped ones, which fit the old length.
	headerLines, partitionLines, _ := strings.Cut(string(dump), "\n\n")
	headerLines = fmt.Sprintf("%s\ntable-length: %d\nfirst-lba: %d\nlast-lba: %d\n\n", headerLines, enlargedTableEntries,
		max(binary.LittleEndian.Uint64(header[40:]), firstUsableSector), min(binary.LittleEndian.Uint64(header[48:]), backupTableSector-1))
	commandArgs := []string{"sfdisk", "--no-reread", "--no-tell-kernel", "--wipe=never", "--wipe-partitions=never", "--quiet", devicePath}
	cmd := exec.CommandContext(ctx, commandArgs[0], commandArgs[1:]...) //nolint:gosec // the path of a selected drive
	cmd.Stdin = strings.NewReader(headerLines + partitionLines)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return false, fmt.Errorf("sfdisk failed: %s: %w", strings.TrimSuffix(string(output), "\n"), err)
	}

	return true, nil
}
