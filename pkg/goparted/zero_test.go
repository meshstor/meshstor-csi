// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package goparted //nolint:testpackage // testing unexported functions

import (
	"bytes"
	"errors"
	"os"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	"golang.org/x/sys/unix"
)

const testMebibyte uint64 = 1024 * 1024

// newScratchFile returns an open sparse file of sizeBytes.
func newScratchFile(t *testing.T, sizeBytes uint64) *os.File {
	t.Helper()

	scratch, err := os.CreateTemp(t.TempDir(), "drive")
	if err != nil {
		t.Fatalf("create the drive file: %v", err)
	}
	t.Cleanup(func() { _ = scratch.Close() }) //nolint:errcheck // a test file
	err = scratch.Truncate(int64(sizeBytes))  //nolint:gosec // test sizes fit int64
	if err != nil {
		t.Fatalf("size the drive file: %v", err)
	}

	return scratch
}

// TestZeroFileRange_ZeroesTheRangeAndNothingElse pins the two properties a
// create relies on: every byte of the range reads as zero afterwards, on both
// sides of a chunk boundary too, and no byte outside the range changes,
// because the range sits between other volumes' partitions.
func TestZeroFileRange_ZeroesTheRangeAndNothingElse(t *testing.T) {
	t.Parallel()

	const (
		blockBytes  uint64 = 4096
		offsetBytes        = testMebibyte
		lengthBytes        = zeroChunkBytes + 3*testMebibyte
	)
	// The file is sparse: only the marker blocks below take space.
	scratch := newScratchFile(t, offsetBytes+lengthBytes+testMebibyte)

	marker := bytes.Repeat([]byte{0xA5}, int(blockBytes))
	insideOffsets := []uint64{
		offsetBytes,
		offsetBytes + zeroChunkBytes - blockBytes,
		offsetBytes + zeroChunkBytes,
		offsetBytes + lengthBytes - blockBytes,
	}
	outsideOffsets := []uint64{
		offsetBytes - blockBytes,
		offsetBytes + lengthBytes,
	}
	for _, markerOffset := range slices.Concat(insideOffsets, outsideOffsets) {
		_, err := scratch.WriteAt(marker, int64(markerOffset)) //nolint:gosec // test offsets fit int64
		if err != nil {
			t.Fatalf("write a marker at %d: %v", markerOffset, err)
		}
	}

	err := zeroFileRange(scratch, offsetBytes, lengthBytes)
	if errors.Is(err, unix.EOPNOTSUPP) {
		t.Skipf("the temporary directory's filesystem cannot punch holes: %v", err)
	}
	if err != nil {
		t.Fatalf("zeroFileRange: %v", err)
	}

	block := make([]byte, blockBytes)
	for _, markerOffset := range insideOffsets {
		_, err = scratch.ReadAt(block, int64(markerOffset)) //nolint:gosec // test offsets fit int64
		if err != nil {
			t.Fatalf("read at %d: %v", markerOffset, err)
		}
		if !bytes.Equal(block, make([]byte, blockBytes)) {
			t.Errorf("block at %d, inside the range, is not zero", markerOffset)
		}
	}
	for _, markerOffset := range outsideOffsets {
		_, err = scratch.ReadAt(block, int64(markerOffset)) //nolint:gosec // test offsets fit int64
		if err != nil {
			t.Fatalf("read at %d: %v", markerOffset, err)
		}
		if !bytes.Equal(block, marker) {
			t.Errorf("block at %d, outside the range, changed", markerOffset)
		}
	}
}

// TestZeroFileRange_AsksForWriteZeroesWithoutFallback pins the request the
// kernel gets: PUNCH_HOLE with KEEP_SIZE is the one mode that zeroes by Write
// Zeroes, may deallocate, and fails instead of writing zeros when the drive
// has no Write Zeroes. The requests must tile the range exactly, one chunk at
// a time.
//
//nolint:paralleltest // gomonkey patches are process-global
func TestZeroFileRange_AsksForWriteZeroesWithoutFallback(t *testing.T) {
	type request struct {
		mode   uint32
		offset int64
		length int64
	}
	const (
		offsetBytes = 3 * testMebibyte
		lengthBytes = 2*zeroChunkBytes + 5*testMebibyte
		wantMode    = unix.FALLOC_FL_PUNCH_HOLE | unix.FALLOC_FL_KEEP_SIZE
	)
	scratch := newScratchFile(t, testMebibyte)

	patches := gomonkey.NewPatches()
	defer patches.Reset()

	var requests []request
	patches.ApplyFunc(unix.Fallocate, func(_ int, mode uint32, offset int64, length int64) error {
		requests = append(requests, request{mode: mode, offset: offset, length: length})

		return nil
	})

	err := zeroFileRange(scratch, offsetBytes, lengthBytes)
	if err != nil {
		t.Fatalf("zeroFileRange: %v", err)
	}
	want := []request{
		{mode: wantMode, offset: int64(offsetBytes), length: int64(zeroChunkBytes)},
		{mode: wantMode, offset: int64(offsetBytes + zeroChunkBytes), length: int64(zeroChunkBytes)},
		{mode: wantMode, offset: int64(offsetBytes + 2*zeroChunkBytes), length: int64(5 * testMebibyte)},
	}
	if !slices.Equal(requests, want) {
		t.Fatalf("fallocate requests = %+v, want %+v", requests, want)
	}
}

// TestZeroFileRange_FailsWhenTheFlushFails pins that zeros still in the
// drive's volatile cache do not count: the caller writes the GPT entry right
// after, and a power loss could then leave the entry over the old data.
//
//nolint:paralleltest // gomonkey patches are process-global
func TestZeroFileRange_FailsWhenTheFlushFails(t *testing.T) {
	errFlush := errors.New("flush failed") //nolint:err113 // test error
	scratch := newScratchFile(t, 2*testMebibyte)

	patches := gomonkey.NewPatches()
	defer patches.Reset()

	patches.ApplyMethod(reflect.TypeFor[*os.File](), "Sync", func(_ *os.File) error { return errFlush })

	err := zeroFileRange(scratch, 0, testMebibyte)
	if errors.Is(err, unix.EOPNOTSUPP) {
		t.Skipf("the temporary directory's filesystem cannot punch holes: %v", err)
	}
	if !errors.Is(err, errFlush) {
		t.Fatalf("zeroFileRange error = %v, want the flush error", err)
	}
}

// TestZeroFileRange_StopsWhenItsTimeIsUp pins the time budget: once it is
// spent no further request is sent and the caller gets ErrZeroingTooSlow, so
// a slow drive fails the create instead of holding the device lock.
//
//nolint:paralleltest // changes the package's zeroing budget
func TestZeroFileRange_StopsWhenItsTimeIsUp(t *testing.T) {
	originalTimeout := zeroTimeout
	zeroTimeout = -time.Second
	defer func() { zeroTimeout = originalTimeout }()

	scratch := newScratchFile(t, 2*testMebibyte)
	marker := bytes.Repeat([]byte{0xA5}, 4096)
	_, err := scratch.WriteAt(marker, 0)
	if err != nil {
		t.Fatalf("write a marker: %v", err)
	}

	err = zeroFileRange(scratch, 0, testMebibyte)
	if !errors.Is(err, ErrZeroingTooSlow) {
		t.Fatalf("zeroFileRange error = %v, want ErrZeroingTooSlow", err)
	}
	block := make([]byte, len(marker))
	_, err = scratch.ReadAt(block, 0)
	if err != nil {
		t.Fatalf("read the marker back: %v", err)
	}
	if !bytes.Equal(block, marker) {
		t.Fatal("a request was sent after the time budget was spent")
	}
}
