// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package goparted

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/pkg/csilog"
)

// zeroChunkBytes bounds one zeroing request. A request holds the drive's
// page-cache invalidation lock, so a buffered read of the drive, such as a
// device scan, waits for at most one chunk.
const zeroChunkBytes uint64 = 1 << 30

// sysfsSectorBytes is the unit of a partition's start and size in sysfs,
// whatever the drive's logical block size.
const sysfsSectorBytes uint64 = 512

// zeroTimeout bounds the zeroing of one range: a range that is not done in
// time fails its caller instead of holding it. A drive that zeroes by unmap
// does several GiB per second (about 7 on a WD_BLACK SN7100, so about 200 GiB
// fit).
//
//nolint:gochecknoglobals // tunable from tests
var zeroTimeout = 30 * time.Second

// ErrZeroingTooSlow stops a zeroing that used up zeroTimeout.
var ErrZeroingTooSlow = errors.New("drive zeroes too slowly")

// ErrRangeHoldsPartition refuses to zero a range that the GPT lists as free
// while the kernel still serves a partition inside it.
var ErrRangeHoldsPartition = errors.New("range overlaps a partition the kernel serves")

// zeroFreeRange makes the free range [offsetBytes, offsetBytes+lengthBytes)
// of the drive deviceName read as zero, durably. The caller holds the device
// write lock, took the range from the GPT it read under that lock, and writes
// the range's GPT entry only after this returns nil. An interruption at any
// point therefore leaves either free space or a partition whose every sector
// was zeroed first: no partition ever exists unzeroed, and nothing on the
// media has to mark one as not ready.
//
// The zeros go through the drive's own node, where no partition boundary
// bounds the write, so a range that overlaps a partition the kernel serves is
// refused before the first write.
func zeroFreeRange(ctx context.Context, deviceName string, offsetBytes uint64, lengthBytes uint64) error {
	err := checkRangeUnpartitioned(filepath.Join(blkid.SysfsClassPath, deviceName), offsetBytes, lengthBytes)
	if err != nil {
		return fmt.Errorf("not zeroing %s at offset %d, length %d: %w", deviceName, offsetBytes, lengthBytes, err)
	}

	deviceFile, err := os.OpenFile(filepath.Join("/dev", deviceName), os.O_WRONLY, 0) //nolint:gosec // no user input
	if err != nil {
		return err
	}
	startTime := time.Now()
	err = errors.Join(zeroFileRange(deviceFile, offsetBytes, lengthBytes), deviceFile.Close())
	if err != nil {
		return err
	}
	csilog.LogInfoS(ctx, "zeroed the range of a new partition",
		"device", deviceName, "offsetBytes", offsetBytes, "sizeBytes", lengthBytes, "elapsed", time.Since(startTime).Round(time.Millisecond).String())

	return nil
}

// zeroFileRange makes [offsetBytes, offsetBytes+lengthBytes) of the block
// device open as deviceFile read as zero and flushes the drive's cache, so
// the zeros are durable before the caller publishes the range. It asks for
// Write Zeroes with deallocation allowed (fallocate PUNCH_HOLE), which never
// falls back to writing zeros: a drive without Write Zeroes fails the call
// with EOPNOTSUPP instead of stalling it. A drive that has Write Zeroes but
// takes longer than zeroTimeout is stopped before the next request with
// ErrZeroingTooSlow.
func zeroFileRange(deviceFile *os.File, offsetBytes uint64, lengthBytes uint64) error {
	fileDescriptor := int(deviceFile.Fd()) //nolint:gosec // a file descriptor always fits an int
	deadline := time.Now().Add(zeroTimeout)
	for zeroedBytes := uint64(0); zeroedBytes < lengthBytes; zeroedBytes += zeroChunkBytes {
		if time.Now().After(deadline) {
			return fmt.Errorf("%w: %s zeroed %d of %d bytes in %s", ErrZeroingTooSlow, deviceFile.Name(), zeroedBytes, lengthBytes, zeroTimeout)
		}
		chunkOffsetBytes := offsetBytes + zeroedBytes
		chunkBytes := min(zeroChunkBytes, lengthBytes-zeroedBytes)
		err := unix.Fallocate(fileDescriptor, unix.FALLOC_FL_PUNCH_HOLE|unix.FALLOC_FL_KEEP_SIZE, int64(chunkOffsetBytes), int64(chunkBytes)) //nolint:gosec // drive offsets fit int64
		if err != nil {
			return fmt.Errorf("zeroing %s at offset %d, length %d: %w", deviceFile.Name(), chunkOffsetBytes, chunkBytes, err)
		}
	}

	return deviceFile.Sync()
}

// checkRangeUnpartitioned refuses [offsetBytes, offsetBytes+lengthBytes) when
// a partition listed under sysfsDevicePath, the drive's sysfs directory,
// overlaps it. The kernel's list is checked on top of the GPT the range came
// from: a table that lost an entry the kernel still serves would offer a live
// partition's sectors as free, and zeroing them destroys its data. A drive or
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
