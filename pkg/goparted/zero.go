// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package goparted

import (
	"errors"
	"fmt"
	"os"
	"time"

	"golang.org/x/sys/unix"
)

// zeroChunkBytes bounds one zeroing request. A request holds the drive's
// page-cache invalidation lock, so a buffered read of the drive, such as a
// device scan, waits for at most one chunk.
const zeroChunkBytes uint64 = 1 << 30

// zeroTimeout bounds the zeroing of one range: a range that is not done in
// time fails its caller instead of holding it. A drive that zeroes by unmap
// does several GiB per second (about 7 on a WD_BLACK SN7100, so about 200 GiB
// fit).
//
//nolint:gochecknoglobals // tunable from tests
var zeroTimeout = 30 * time.Second

// ErrZeroingTooSlow stops a zeroing that used up zeroTimeout.
var ErrZeroingTooSlow = errors.New("drive zeroes too slowly")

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
