// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package goparted

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unsafe"

	"github.com/diskfs/go-diskfs"
	"github.com/diskfs/go-diskfs/partition/gpt"
	"golang.org/x/sys/unix"

	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/pkg/csilog"
)

// CreatingType marks a GPT entry whose partition is created but not yet
// zeroed. go-diskfs reads type GUIDs back uppercased, so compare it with
// strings.EqualFold.
const CreatingType = gpt.Type(blkid.CreatingPartitionType)

// zeroChunkBytes bounds one zeroing request. A request holds the partition's
// page-cache invalidation lock until it is done and empties the page cache,
// so every read of the partition that misses the cache waits for the request
// in progress, and so does a stop. The probe of a device scan is about forty
// such reads: it waits about forty requests. Measured on an Intel Optane M10,
// which has no Write Zeroes and takes 166 MiB/s of BLKZEROOUT writes: the
// probe took 15 s behind 64 MiB requests, over the scan's 5 s limit, and
// 0.7 s behind 4 MiB ones; on a WD_BLACK SN7100, 7.3 GiB/s of Write Zeroes,
// 0.01 s. Neither drive zeroes slower at 4 MiB than at 64 MiB.
const zeroChunkBytes uint64 = 4 << 20

// zeroWriteChunkBytes bounds one zeroing request on a drive without Write
// Zeroes. There a request is that much real writing, and each small write to
// another partition of the drive waits behind it.
const zeroWriteChunkBytes uint64 = 512 << 10

// zeroWritePause leaves the drive free after each of these writes, so that
// waiting I/O, above all udev's reads during a partition delete, gets in
// between them. Measured: on an Intel Optane M10, about 3 ms a write, a delete
// beside the zeroing took 0.6 s instead of 2.4 s and the zeroing was 3% slower;
// on an Optane P4801X, 0.5 ms a write, the zeroing was 25% slower.
const zeroWritePause = 100 * time.Microsecond

var (
	ErrZeroingStopped          = errors.New("partition zeroing stopped")
	ErrPartitionChanged        = errors.New("partition entry changed since zeroing started")
	ErrMisalignedPartitionSize = errors.New("partition size is not a multiple of the logical block size")
)

// ZeroPartitionBody makes every byte of the partition open as partitionFile
// read as zero. It asks for Write Zeroes with deallocation allowed
// (fallocate PUNCH_HOLE), which fails fast instead of writing data when the
// drive has no Write Zeroes; after the first such failure it zeroes the rest
// with BLKZEROOUT, which writes zeros, in smaller chunks with a pause after
// each. Before each chunk it stops on a cancelled ctx or when keepGoing, given
// the bytes zeroed so far, returns false. A stopped or failed run is not
// flushed: the partition stays CREATING and is zeroed again from offset 0.
func ZeroPartitionBody(ctx context.Context, partitionFile *os.File, sizeBytes uint64, logicalBlockSize uint64, keepGoing func(zeroedBytes uint64) bool) error {
	if logicalBlockSize == 0 || sizeBytes%logicalBlockSize != 0 {
		return fmt.Errorf("%w: %s is %d bytes, logical block size %d", ErrMisalignedPartitionSize, partitionFile.Name(), sizeBytes, logicalBlockSize)
	}

	fileDescriptor := partitionFile.Fd()
	punchHole := true
	chunkBytes := zeroChunkBytes
	pause := unix.NsecToTimespec(zeroWritePause.Nanoseconds())
	for offset := uint64(0); offset < sizeBytes; {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !keepGoing(offset) {
			return ErrZeroingStopped
		}

		length := min(chunkBytes, sizeBytes-offset)
		var err error
		if punchHole {
			err = unix.Fallocate(int(fileDescriptor), unix.FALLOC_FL_PUNCH_HOLE|unix.FALLOC_FL_KEEP_SIZE, int64(offset), int64(length)) //nolint:gosec // descriptors and offsets fit int, int64
			if errors.Is(err, unix.EOPNOTSUPP) {
				punchHole = false
				chunkBytes = zeroWriteChunkBytes
				length = min(chunkBytes, length)
				csilog.LogInfoS(ctx, "no Write Zeroes on the drive, zeroing by writes", "partition", partitionFile.Name())
			}
		}
		if !punchHole {
			err = blkZeroOut(fileDescriptor, offset, length)
		}
		if err != nil {
			return fmt.Errorf("zeroing %s at offset %d, length %d: %w", partitionFile.Name(), offset, length, err)
		}
		offset += length

		if !punchHole {
			// time.Sleep would wait about 1 ms. A signal may end this one early.
			_ = unix.Nanosleep(&pause, nil)
		}
	}

	// Flush the drive's volatile cache so the zeros are durable before the
	// caller flips the entry to Linux RAID.
	return partitionFile.Sync()
}

// blkZeroOut zeroes [offset, offset+length) of the block device behind
// fileDescriptor: Write Zeroes without deallocation, or zero-page writes when
// the drive has no Write Zeroes.
func blkZeroOut(fileDescriptor uintptr, offset uint64, length uint64) error {
	_, _, errno := unix.Syscall(unix.SYS_IOCTL, fileDescriptor, unix.BLKZEROOUT, uintptr(unsafe.Pointer(&[2]uint64{offset, length}))) //nolint:gosec // BLKZEROOUT takes a pointer to its range
	if errno != 0 {
		return errno
	}

	return nil
}

// MarkPartitionReady flips the GPT entry partitionUUID on parentName from
// CREATING to Linux RAID once its sizeBytes are zeroed. It refuses with
// ErrPartitionChanged unless the entry is still CREATING with the zeroed
// size, so an entry removed or re-created meanwhile is never marked ready.
// The geometry is unchanged, so no partprobe or settle follows.
func MarkPartitionReady(ctx context.Context, parentName string, partitionUUID string, sizeBytes uint64) error {
	unlock := lockDevice(parentName)
	defer unlock()

	if ctx.Err() != nil {
		return ctx.Err()
	}

	parentPath := filepath.Join("/dev", parentName)
	disk, err := diskfs.Open(parentPath, diskfs.WithOpenMode(diskfs.ReadWrite))
	if err != nil {
		return err
	}

	table, err := disk.GetPartitionTable()
	if err != nil {
		return errors.Join(err, disk.Close())
	}
	gptTable, ok := table.(*gpt.Table)
	if !ok {
		return errors.Join(ErrDiskNotGPT, disk.Close())
	}
	if gptTable.LogicalSectorSize <= 0 {
		return errors.Join(ErrInvalidSectorSize, disk.Close())
	}
	sectorSize := uint64(gptTable.LogicalSectorSize)

	entryIndex := slices.IndexFunc(gptTable.Partitions, func(partition *gpt.Partition) bool {
		return strings.EqualFold(partition.UUID(), partitionUUID)
	})
	if entryIndex < 0 {
		return errors.Join(fmt.Errorf("%w: %s has no entry %s", ErrPartitionChanged, parentName, partitionUUID), disk.Close())
	}
	entry := gptTable.Partitions[entryIndex]
	if !strings.EqualFold(string(entry.Type), string(CreatingType)) {
		return errors.Join(fmt.Errorf("%w: entry %s on %s has type %s", ErrPartitionChanged, partitionUUID, parentName, entry.Type), disk.Close())
	}
	entrySizeBytes := (entry.End - entry.Start + 1) * sectorSize
	if entrySizeBytes != sizeBytes {
		return errors.Join(fmt.Errorf("%w: entry %s on %s is %d bytes, zeroed %d", ErrPartitionChanged, partitionUUID, parentName, entrySizeBytes, sizeBytes), disk.Close())
	}

	entry.Type = gpt.LinuxRAID
	err = disk.Partition(gptTable)
	if err != nil && !isPartitionTableRereadError(err) {
		return errors.Join(err, disk.Close())
	}

	// go-diskfs leaves the new table in the parent's page cache, and the
	// reread that would sync it is refused while the zeroing worker holds the
	// partition. Flush it, so a crash cannot revert the entry to CREATING
	// after the partition is put to use.
	parentFile, err := disk.Backend.Sys()
	if err != nil {
		return errors.Join(err, disk.Close())
	}
	err = parentFile.Sync()
	if err != nil {
		return errors.Join(err, disk.Close())
	}

	return disk.Close()
}
