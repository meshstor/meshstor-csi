// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package goparted //nolint:testpackage // testing unexported functions

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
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

// fakeSysfsPartition is one partition directory under a fake drive's sysfs
// directory. An empty start or size leaves that file out.
type fakeSysfsPartition struct {
	name  string
	start string
	size  string
}

// newFakeSysfsDrive builds a drive's sysfs directory the way the kernel lays
// it out: the drive's own attribute files, attribute directories that are not
// partitions, and one directory per partition.
func newFakeSysfsDrive(t *testing.T, partitions []fakeSysfsPartition) string {
	t.Helper()

	sysfsDevicePath := filepath.Join(t.TempDir(), "nvme0n1")
	files := map[string]string{
		"size":                             "976773168\n",
		"queue/write_zeroes_max_bytes":     "2097152\n",
		"holders/placeholder":              "",
		"queue/logical_block_size":         "512\n",
		"power/runtime_suspended_time":     "0\n",
		"integrity/protection_interval_by": "0\n",
	}
	for _, partition := range partitions {
		files[filepath.Join(partition.name, "partition")] = "1\n"
		if partition.start != "" {
			files[filepath.Join(partition.name, "start")] = partition.start + "\n"
		}
		if partition.size != "" {
			files[filepath.Join(partition.name, "size")] = partition.size + "\n"
		}
	}
	for name, content := range files {
		path := filepath.Join(sysfsDevicePath, name)
		err := os.MkdirAll(filepath.Dir(path), 0o750)
		if err != nil {
			t.Fatalf("create %s: %v", filepath.Dir(path), err)
		}
		err = os.WriteFile(path, []byte(content), 0o600)
		if err != nil {
			t.Fatalf("write %s: %v", path, err)
		}
	}

	return sysfsDevicePath
}

// TestCheckRangeUnpartitioned pins the last check before the zeros are
// written: a range is refused when any partition the kernel serves shares even
// one sector with it, or when a partition's extent cannot be read; a partition
// that only touches the range is not in the way.
//
//nolint:funlen // table-driven test with many cases
func TestCheckRangeUnpartitioned(t *testing.T) {
	t.Parallel()

	// The range is sectors [204800, 237568): 16 MiB at 100 MiB.
	const (
		offsetBytes = 100 * testMebibyte
		lengthBytes = 16 * testMebibyte
	)
	tests := []struct {
		name       string
		partitions []fakeSysfsPartition
		wantErr    bool
		wantHeld   bool
	}{
		{name: "no partitions"},
		{
			name:       "a partition ends where the range starts",
			partitions: []fakeSysfsPartition{{name: "nvme0n1p1", start: "202752", size: "2048"}},
		},
		{
			name:       "a partition starts where the range ends",
			partitions: []fakeSysfsPartition{{name: "nvme0n1p1", start: "237568", size: "2048"}},
		},
		{
			name:       "a partition's last sector is the range's first",
			partitions: []fakeSysfsPartition{{name: "nvme0n1p1", start: "202752", size: "2049"}},
			wantErr:    true,
			wantHeld:   true,
		},
		{
			name:       "a partition's first sector is the range's last",
			partitions: []fakeSysfsPartition{{name: "nvme0n1p1", start: "237567", size: "2048"}},
			wantErr:    true,
			wantHeld:   true,
		},
		{
			name:       "a partition inside the range",
			partitions: []fakeSysfsPartition{{name: "nvme0n1p1", start: "210000", size: "8"}},
			wantErr:    true,
			wantHeld:   true,
		},
		{
			name:       "the range inside a partition",
			partitions: []fakeSysfsPartition{{name: "nvme0n1p1", start: "2048", size: "1000000"}},
			wantErr:    true,
			wantHeld:   true,
		},
		{
			name: "the second partition overlaps",
			partitions: []fakeSysfsPartition{
				{name: "nvme0n1p1", start: "2048", size: "2048"},
				{name: "nvme0n1p2", start: "220000", size: "2048"},
			},
			wantErr:  true,
			wantHeld: true,
		},
		{
			name:       "a partition's start cannot be read",
			partitions: []fakeSysfsPartition{{name: "nvme0n1p1", size: "2048"}},
			wantErr:    true,
		},
		{
			name:       "a partition's size is not a number",
			partitions: []fakeSysfsPartition{{name: "nvme0n1p1", start: "2048", size: "unknown"}},
			wantErr:    true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			err := checkRangeUnpartitioned(newFakeSysfsDrive(t, tt.partitions), offsetBytes, lengthBytes)
			if (err != nil) != tt.wantErr {
				t.Fatalf("checkRangeUnpartitioned() error = %v, want an error: %v", err, tt.wantErr)
			}
			if errors.Is(err, ErrRangeHoldsPartition) != tt.wantHeld {
				t.Fatalf("checkRangeUnpartitioned() error = %v, want ErrRangeHoldsPartition: %v", err, tt.wantHeld)
			}
		})
	}

	t.Run("the drive has no sysfs directory", func(t *testing.T) {
		t.Parallel()

		err := checkRangeUnpartitioned(filepath.Join(t.TempDir(), "absent"), offsetBytes, lengthBytes)
		if err == nil {
			t.Fatal("checkRangeUnpartitioned() accepted a range on a drive whose partitions it cannot list")
		}
	})
}

// TestZeroFreeRange_ListsTheKernelsPartitionsBeforeWriting pins that the
// overlap check gates the write: a drive whose partitions cannot be listed is
// refused before anything is written to it. /dev/null stands in for a drive
// that opens fine and has no sysfs directory.
//
//nolint:paralleltest // gomonkey patches are process-global
func TestZeroFreeRange_ListsTheKernelsPartitionsBeforeWriting(t *testing.T) {
	patches := gomonkey.NewPatches()
	defer patches.Reset()

	wrote := false
	patches.ApplyFunc(zeroFileRange, func(_ *os.File, _ uint64, _ uint64) error {
		wrote = true

		return nil
	})

	err := zeroFreeRange(context.Background(), "null", testMebibyte, testMebibyte)
	if err == nil {
		t.Fatal("zeroFreeRange accepted a drive whose partitions it cannot list")
	}
	if wrote {
		t.Fatal("zeros were written to a drive whose partitions could not be listed")
	}
}
