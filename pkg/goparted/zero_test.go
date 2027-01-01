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
	"strings"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/diskfs/go-diskfs"
	"github.com/diskfs/go-diskfs/disk"
	"github.com/diskfs/go-diskfs/partition/gpt"
	"golang.org/x/sys/unix"
)

const (
	markReadyParentName    = "goparted-mark-ready-test"
	markReadyPartitionUUID = "77777770-f4bc-4070-98ec-64eef6e9f4ad"
	markReadySizeBytes     = 16 << 20
	markReadyStartSector   = 2048
	markReadyEndSector     = markReadyStartSector + markReadySizeBytes/512 - 1
)

// zeroCall is one zeroing request as the primitive issued it.
type zeroCall struct {
	offset uint64
	length uint64
}

func keepGoingAlways(uint64) bool { return true }

// newSparseFile returns a read-write temp file of sizeBytes that allocates no
// space, standing in for a partition device node.
func newSparseFile(t *testing.T, sizeBytes int64) *os.File {
	t.Helper()

	partitionFile, err := os.Create(filepath.Join(t.TempDir(), "partition"))
	if err != nil {
		t.Fatalf("create temp partition file: %v", err)
	}
	t.Cleanup(func() { _ = partitionFile.Close() })

	err = partitionFile.Truncate(sizeBytes)
	if err != nil {
		t.Fatalf("truncate temp partition file: %v", err)
	}

	return partitionFile
}

func TestZeroPartitionBody_ZeroesWithPunchHole(t *testing.T) {
	t.Parallel()

	const sizeBytes = 8 << 20

	partitionFile := newSparseFile(t, 0)
	_, err := partitionFile.Write(bytes.Repeat([]byte{0xAB}, sizeBytes))
	if err != nil {
		t.Fatalf("write pattern: %v", err)
	}

	err = ZeroPartitionBody(context.Background(), partitionFile, sizeBytes, 512, keepGoingAlways)
	if err != nil {
		t.Fatalf("ZeroPartitionBody: %v", err)
	}

	content, err := os.ReadFile(partitionFile.Name())
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if len(content) != sizeBytes {
		t.Fatalf("file size = %d after zeroing, want %d (KEEP_SIZE)", len(content), sizeBytes)
	}
	firstNonZero := slices.IndexFunc(content, func(b byte) bool { return b != 0 })
	if firstNonZero >= 0 {
		t.Fatalf("byte at offset %d is not zero after zeroing", firstNonZero)
	}
}

//nolint:paralleltest // gomonkey patches are process-global
func TestZeroPartitionBody_FallsBackToBlkZeroOutOnEOPNOTSUPP(t *testing.T) {
	const (
		writeBytes = 512 << 10
		sizeBytes  = 2*writeBytes + 4096
	)

	partitionFile := newSparseFile(t, int64(sizeBytes))

	patches := gomonkey.NewPatches()
	defer patches.Reset()

	fallocateCalls := 0
	patches.ApplyFunc(unix.Fallocate, func(int, uint32, int64, int64) error {
		fallocateCalls++

		return unix.EOPNOTSUPP
	})
	var zeroOutCalls []zeroCall
	patches.ApplyFunc(blkZeroOut, func(fileDescriptor uintptr, offset uint64, length uint64) error {
		if fileDescriptor != partitionFile.Fd() {
			t.Errorf("blkZeroOut descriptor = %d, want the partition descriptor %d", fileDescriptor, partitionFile.Fd())
		}
		zeroOutCalls = append(zeroOutCalls, zeroCall{offset: offset, length: length})

		return nil
	})

	err := ZeroPartitionBody(context.Background(), partitionFile, sizeBytes, 512, keepGoingAlways)
	if err != nil {
		t.Fatalf("ZeroPartitionBody: %v", err)
	}

	want := []zeroCall{{offset: 0, length: writeBytes}, {offset: writeBytes, length: writeBytes}, {offset: 2 * writeBytes, length: 4096}}
	if !slices.Equal(zeroOutCalls, want) {
		t.Errorf("blkZeroOut calls = %v, want %v", zeroOutCalls, want)
	}
	if fallocateCalls != 1 {
		t.Errorf("Fallocate attempts = %d, want 1 (fall back permanently after EOPNOTSUPP)", fallocateCalls)
	}
}

// Zeroing by writes leaves the drive free for a moment after each request; hole
// punches follow each other at once. The pause has to be the system call: Go's
// own sleep waits ten times longer than asked.
//
//nolint:paralleltest // gomonkey patches are process-global
func TestZeroPartitionBody_PausesAfterEachWriteOnly(t *testing.T) {
	const sizeBytes = 2*zeroChunkBytes + 2*zeroWriteChunkBytes

	partitionFile := newSparseFile(t, int64(sizeBytes))

	patches := gomonkey.NewPatches()
	defer patches.Reset()

	var steps []string
	patches.ApplyFunc(unix.Fallocate, func(_ int, _ uint32, offset int64, _ int64) error {
		if uint64(offset) >= 2*zeroChunkBytes { //nolint:gosec // offsets are non-negative
			return unix.EOPNOTSUPP
		}
		steps = append(steps, "punch")

		return nil
	})
	patches.ApplyFunc(blkZeroOut, func(uintptr, uint64, uint64) error {
		steps = append(steps, "write")

		return nil
	})
	patches.ApplyFunc(unix.Nanosleep, func(duration *unix.Timespec, _ *unix.Timespec) error {
		steps = append(steps, time.Duration(duration.Nano()).String())

		return nil
	})

	err := ZeroPartitionBody(context.Background(), partitionFile, sizeBytes, 512, keepGoingAlways)
	if err != nil {
		t.Fatalf("ZeroPartitionBody: %v", err)
	}

	want := []string{"punch", "punch", "write", "100µs", "write", "100µs"}
	if !slices.Equal(steps, want) {
		t.Errorf("steps = %v, want %v", steps, want)
	}
}

// A byte left out of the zeroing shows a deleted volume's data in a new one, so
// the smaller writes must go on exactly where the last hole punch ended.
//
//nolint:paralleltest // gomonkey patches are process-global
func TestZeroPartitionBody_LeavesNoGapWhenWriteZeroesStopsWorking(t *testing.T) {
	const sizeBytes = 3*zeroChunkBytes + 4096

	partitionFile := newSparseFile(t, int64(sizeBytes))

	patches := gomonkey.NewPatches()
	defer patches.Reset()

	var zeroed []zeroCall
	patches.ApplyFunc(unix.Fallocate, func(_ int, _ uint32, offset int64, length int64) error {
		if offset > 0 {
			return unix.EOPNOTSUPP
		}
		zeroed = append(zeroed, zeroCall{offset: uint64(offset), length: uint64(length)}) //nolint:gosec // recorded offsets are non-negative

		return nil
	})
	patches.ApplyFunc(blkZeroOut, func(_ uintptr, offset uint64, length uint64) error {
		zeroed = append(zeroed, zeroCall{offset: offset, length: length})

		return nil
	})

	err := ZeroPartitionBody(context.Background(), partitionFile, sizeBytes, 512, keepGoingAlways)
	if err != nil {
		t.Fatalf("ZeroPartitionBody: %v", err)
	}

	zeroedEnd := uint64(0)
	for _, call := range zeroed {
		if call.offset != zeroedEnd {
			t.Fatalf("a request starts at %d, want %d, the end of the one before it; requests = %v", call.offset, zeroedEnd, zeroed)
		}
		zeroedEnd += call.length
	}
	if zeroedEnd != sizeBytes {
		t.Errorf("zeroed up to %d, want the partition's end %d", zeroedEnd, sizeBytes)
	}
}

//nolint:paralleltest // gomonkey patches are process-global
func TestZeroPartitionBody_LastChunkIsRemainder(t *testing.T) {
	const sizeBytes = zeroChunkBytes + 4096

	partitionFile := newSparseFile(t, int64(sizeBytes))

	patches := gomonkey.NewPatches()
	defer patches.Reset()

	var fallocateCalls []zeroCall
	patches.ApplyFunc(unix.Fallocate, func(fileDescriptor int, mode uint32, offset int64, length int64) error {
		if uintptr(fileDescriptor) != partitionFile.Fd() { //nolint:gosec // test descriptors are small
			t.Errorf("Fallocate descriptor = %d, want the partition descriptor %d", fileDescriptor, partitionFile.Fd())
		}
		if mode != unix.FALLOC_FL_PUNCH_HOLE|unix.FALLOC_FL_KEEP_SIZE {
			t.Errorf("Fallocate mode = %#x, want PUNCH_HOLE|KEEP_SIZE", mode)
		}
		fallocateCalls = append(fallocateCalls, zeroCall{offset: uint64(offset), length: uint64(length)}) //nolint:gosec // recorded offsets are non-negative

		return nil
	})

	err := ZeroPartitionBody(context.Background(), partitionFile, sizeBytes, 512, keepGoingAlways)
	if err != nil {
		t.Fatalf("ZeroPartitionBody: %v", err)
	}

	want := []zeroCall{{offset: 0, length: zeroChunkBytes}, {offset: zeroChunkBytes, length: 4096}}
	if !slices.Equal(fallocateCalls, want) {
		t.Errorf("Fallocate calls = %v, want %v", fallocateCalls, want)
	}
}

//nolint:paralleltest // gomonkey patches are process-global
func TestZeroPartitionBody_RefusesMisalignedSize(t *testing.T) {
	tests := []struct {
		name             string
		sizeBytes        uint64
		logicalBlockSize uint64
	}{
		{"size_not_block_multiple", 4097, 512},
		{"zero_block_size", 4096, 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			partitionFile := newSparseFile(t, 8192)

			patches := gomonkey.NewPatches()
			defer patches.Reset()

			fallocateCalls := 0
			patches.ApplyFunc(unix.Fallocate, func(int, uint32, int64, int64) error {
				fallocateCalls++

				return nil
			})

			err := ZeroPartitionBody(context.Background(), partitionFile, tt.sizeBytes, tt.logicalBlockSize, keepGoingAlways)
			if !errors.Is(err, ErrMisalignedPartitionSize) {
				t.Fatalf("err = %v, want ErrMisalignedPartitionSize", err)
			}
			if fallocateCalls != 0 {
				t.Errorf("Fallocate calls = %d, want 0", fallocateCalls)
			}
		})
	}
}

//nolint:paralleltest // gomonkey patches are process-global
func TestZeroPartitionBody_StopsOnCancelledContext(t *testing.T) {
	partitionFile := newSparseFile(t, int64(2*zeroChunkBytes))

	patches := gomonkey.NewPatches()
	defer patches.Reset()

	fallocateCalls := 0
	patches.ApplyFunc(unix.Fallocate, func(int, uint32, int64, int64) error {
		fallocateCalls++

		return nil
	})

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := ZeroPartitionBody(ctx, partitionFile, 2*zeroChunkBytes, 512, keepGoingAlways)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if fallocateCalls != 0 {
		t.Errorf("Fallocate calls = %d, want 0", fallocateCalls)
	}
}

//nolint:paralleltest // gomonkey patches are process-global
func TestZeroPartitionBody_StopsBetweenChunks(t *testing.T) {
	partitionFile := newSparseFile(t, int64(2*zeroChunkBytes))

	patches := gomonkey.NewPatches()
	defer patches.Reset()

	fallocateCalls := 0
	patches.ApplyFunc(unix.Fallocate, func(int, uint32, int64, int64) error {
		fallocateCalls++

		return nil
	})
	syncCalls := 0
	patches.ApplyMethod(reflect.TypeFor[*os.File](), "Sync", func(*os.File) error {
		syncCalls++

		return nil
	})

	var zeroedBytesSeen []uint64
	keepGoing := func(zeroedBytes uint64) bool {
		zeroedBytesSeen = append(zeroedBytesSeen, zeroedBytes)

		return len(zeroedBytesSeen) < 2
	}

	err := ZeroPartitionBody(context.Background(), partitionFile, 2*zeroChunkBytes, 512, keepGoing)
	if !errors.Is(err, ErrZeroingStopped) {
		t.Fatalf("err = %v, want ErrZeroingStopped", err)
	}
	if fallocateCalls != 1 {
		t.Errorf("Fallocate calls = %d, want 1", fallocateCalls)
	}
	if syncCalls != 0 {
		t.Errorf("Sync calls = %d, want 0 (a stopped zeroing is not flushed)", syncCalls)
	}
	if !slices.Equal(zeroedBytesSeen, []uint64{0, zeroChunkBytes}) {
		t.Errorf("keepGoing saw zeroed bytes %v, want [0 %d]", zeroedBytesSeen, zeroChunkBytes)
	}
}

//nolint:paralleltest // gomonkey patches are process-global
func TestZeroPartitionBody_PropagatesNonFallbackError(t *testing.T) {
	partitionFile := newSparseFile(t, int64(2*zeroChunkBytes))

	patches := gomonkey.NewPatches()
	defer patches.Reset()

	fallocateCalls := 0
	patches.ApplyFunc(unix.Fallocate, func(int, uint32, int64, int64) error {
		fallocateCalls++
		if fallocateCalls == 2 {
			return unix.EIO
		}

		return nil
	})
	zeroOutCalls := 0
	patches.ApplyFunc(blkZeroOut, func(uintptr, uint64, uint64) error {
		zeroOutCalls++

		return nil
	})
	syncCalls := 0
	patches.ApplyMethod(reflect.TypeFor[*os.File](), "Sync", func(*os.File) error {
		syncCalls++

		return nil
	})

	err := ZeroPartitionBody(context.Background(), partitionFile, 2*zeroChunkBytes, 512, keepGoingAlways)
	if !errors.Is(err, unix.EIO) {
		t.Fatalf("err = %v, want EIO", err)
	}
	if zeroOutCalls != 0 {
		t.Errorf("blkZeroOut calls = %d, want 0 (only EOPNOTSUPP falls back)", zeroOutCalls)
	}
	if syncCalls != 0 {
		t.Errorf("Sync calls = %d, want 0", syncCalls)
	}
}

func TestBlkZeroOut_ReturnsKernelErrno(t *testing.T) {
	t.Parallel()

	partitionFile := newSparseFile(t, 8192)

	err := blkZeroOut(partitionFile.Fd(), 0, 4096)
	if !errors.Is(err, unix.ENOTTY) {
		t.Fatalf("blkZeroOut on a regular file: err = %v, want ENOTTY", err)
	}
}

// newGPTImage writes a 64 MiB GPT image holding one 16 MiB entry of
// partitionType and returns its path.
func newGPTImage(t *testing.T, partitionType gpt.Type) string {
	t.Helper()

	imagePath := filepath.Join(t.TempDir(), "disk.img")
	image, err := diskfs.Create(imagePath, 64<<20, diskfs.SectorSizeDefault)
	if err != nil {
		t.Fatalf("create image: %v", err)
	}

	err = image.Partition(&gpt.Table{
		LogicalSectorSize:  512,
		PhysicalSectorSize: 512,
		ProtectiveMBR:      true,
		Partitions: []*gpt.Partition{{
			Index: 1,
			Start: markReadyStartSector,
			End:   markReadyEndSector,
			Type:  partitionType,
			Name:  "meshstor-test",
			GUID:  markReadyPartitionUUID,
		}},
	})
	if err != nil {
		t.Fatalf("partition image: %v", err)
	}

	err = image.Close()
	if err != nil {
		t.Fatalf("close image: %v", err)
	}

	return imagePath
}

// readImageEntry returns the only GPT entry of the image at imagePath.
func readImageEntry(t *testing.T, imagePath string) *gpt.Partition {
	t.Helper()

	image, err := diskfs.Open(imagePath, diskfs.WithOpenMode(diskfs.ReadOnly))
	if err != nil {
		t.Fatalf("open image: %v", err)
	}
	defer image.Close() //nolint:errcheck // read-only test image

	table, err := image.GetPartitionTable()
	if err != nil {
		t.Fatalf("read image GPT: %v", err)
	}
	gptTable, ok := table.(*gpt.Table)
	if !ok || len(gptTable.Partitions) != 1 {
		t.Fatalf("image GPT = %+v, want one GPT entry", table)
	}

	return gptTable.Partitions[0]
}

// openImageAsParent pre-opens the image and patches diskfs.Open to hand it to
// MarkPartitionReady in place of /dev/<markReadyParentName>.
func openImageAsParent(t *testing.T, imagePath string) *gomonkey.Patches {
	t.Helper()

	image, err := diskfs.Open(imagePath, diskfs.WithOpenMode(diskfs.ReadWrite))
	if err != nil {
		t.Fatalf("open image: %v", err)
	}

	wantDevicePath := filepath.Join("/dev", markReadyParentName)

	return gomonkey.ApplyFunc(diskfs.Open, func(devicePath string, _ ...diskfs.OpenOpt) (*disk.Disk, error) {
		if devicePath != wantDevicePath {
			t.Errorf("diskfs.Open(%q), want %q", devicePath, wantDevicePath)
		}

		return image, nil
	})
}

//nolint:paralleltest // gomonkey patches are process-global
func TestMarkPartitionReady_FlipsCreatingEntry(t *testing.T) {
	imagePath := newGPTImage(t, CreatingType)
	before := readImageEntry(t, imagePath)
	if !strings.EqualFold(string(before.Type), string(CreatingType)) {
		t.Fatalf("image entry type = %s, want CREATING %s", before.Type, CreatingType)
	}

	patches := openImageAsParent(t, imagePath)
	var syncedPaths []string
	patches.ApplyMethod(reflect.TypeFor[*os.File](), "Sync", func(file *os.File) error {
		syncedPaths = append(syncedPaths, file.Name())

		return nil
	})
	err := MarkPartitionReady(context.Background(), markReadyParentName, markReadyPartitionUUID, markReadySizeBytes)
	patches.Reset()
	if err != nil {
		t.Fatalf("MarkPartitionReady: %v", err)
	}

	after := readImageEntry(t, imagePath)
	if after.Type != gpt.LinuxRAID {
		t.Errorf("entry type = %s, want Linux RAID %s", after.Type, gpt.LinuxRAID)
	}
	if !strings.EqualFold(after.GUID, markReadyPartitionUUID) || after.Start != before.Start || after.End != before.End || after.Name != before.Name {
		t.Errorf("entry = %+v after the flip, want GUID/Start/End/Name of %+v", after, before)
	}
	if !slices.Contains(syncedPaths, imagePath) {
		t.Errorf("synced files = %v, want the parent %s flushed so the flip survives a crash", syncedPaths, imagePath)
	}
}

//nolint:paralleltest // gomonkey patches are process-global
func TestMarkPartitionReady_RefusesChangedEntry(t *testing.T) {
	tests := []struct {
		name          string
		partitionType gpt.Type
		partitionUUID string
		sizeBytes     uint64
	}{
		{"wrong_size", CreatingType, markReadyPartitionUUID, markReadySizeBytes + 512},
		{"already_linux_raid", gpt.LinuxRAID, markReadyPartitionUUID, markReadySizeBytes},
		{"uuid_absent", CreatingType, "77777771-f4bc-4070-98ec-64eef6e9f4ad", markReadySizeBytes},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			imagePath := newGPTImage(t, tt.partitionType)
			before, err := os.ReadFile(imagePath) //nolint:gosec // test temp image
			if err != nil {
				t.Fatalf("read image: %v", err)
			}

			patches := openImageAsParent(t, imagePath)
			err = MarkPartitionReady(context.Background(), markReadyParentName, tt.partitionUUID, tt.sizeBytes)
			patches.Reset()
			if !errors.Is(err, ErrPartitionChanged) {
				t.Fatalf("err = %v, want ErrPartitionChanged", err)
			}

			after, err := os.ReadFile(imagePath) //nolint:gosec // test temp image
			if err != nil {
				t.Fatalf("read image: %v", err)
			}
			if !bytes.Equal(before, after) {
				t.Error("image changed although the flip was refused")
			}
		})
	}
}

//nolint:paralleltest // gomonkey patches are process-global
func TestMarkPartitionReady_RefusesExpiredContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	patches := gomonkey.ApplyFunc(diskfs.Open, func(string, ...diskfs.OpenOpt) (*disk.Disk, error) {
		t.Fatal("diskfs.Open called with an expired context")

		return nil, nil //nolint:nilnil // unreachable after t.Fatal
	})
	defer patches.Reset()

	err := MarkPartitionReady(ctx, markReadyParentName, markReadyPartitionUUID, markReadySizeBytes)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}
