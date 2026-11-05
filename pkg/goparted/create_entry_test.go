// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package goparted //nolint:testpackage // testing unexported functions

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/diskfs/go-diskfs"
	"github.com/diskfs/go-diskfs/backend/file"
	"github.com/diskfs/go-diskfs/disk"
	"github.com/diskfs/go-diskfs/partition/gpt"
	"golang.org/x/sys/unix"

	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

const testPartitionUUID = "77777770-f4bc-4070-98ec-64eef6e9f4ad"

// newImageDrive creates a sparse disk image that holds an empty GPT in
// sectors of sectorSize. It returns the image's path and a device name that
// goparted resolves to the image: goparted joins the name to /dev, and the
// join cleans the leading "..".
func newImageDrive(t *testing.T, sectorSize diskfs.SectorSize) (string, string) {
	t.Helper()

	imagePath := filepath.Join(t.TempDir(), "drive.img")
	image, err := diskfs.Create(imagePath, int64(128*testMebibyte), sectorSize)
	if err != nil {
		t.Fatalf("create the disk image: %v", err)
	}
	err = image.Partition(&gpt.Table{LogicalSectorSize: int(sectorSize), PhysicalSectorSize: int(sectorSize), ProtectiveMBR: true})
	if err != nil {
		t.Fatalf("write an empty GPT: %v", err)
	}
	err = image.Close()
	if err != nil {
		t.Fatalf("close the disk image: %v", err)
	}

	return imagePath, filepath.Join("..", imagePath)
}

// readImage returns the whole disk image, to tell whether a call changed
// anything on it.
func readImage(t *testing.T, imagePath string) []byte {
	t.Helper()

	content, err := os.ReadFile(imagePath) //nolint:gosec // a test image under the test's own directory
	if err != nil {
		t.Fatalf("read the disk image: %v", err)
	}

	return content
}

// openGPT opens the drive or disk image at path and returns it with its GPT.
// The caller closes the returned disk.
func openGPT(t *testing.T, path string, mode diskfs.OpenModeOption) (*disk.Disk, *gpt.Table) {
	t.Helper()

	opened, err := diskfs.Open(path, diskfs.WithOpenMode(mode))
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	table, err := opened.GetPartitionTable()
	if err != nil {
		t.Fatalf("read the partition table of %s: %v", path, err)
	}
	gptTable, isGPT := table.(*gpt.Table)
	if !isGPT {
		t.Fatalf("the partition table of %s is %T, want GPT", path, table)
	}

	return opened, gptTable
}

// findGPTEntry returns the entry partitionUUID of the GPT at path, or nil.
func findGPTEntry(t *testing.T, path string, partitionUUID string) *gpt.Partition {
	t.Helper()

	opened, gptTable := openGPT(t, path, diskfs.ReadOnly)
	defer opened.Close() //nolint:errcheck // a read-only test descriptor
	for _, entry := range gptTable.Partitions {
		if strings.EqualFold(entry.UUID(), partitionUUID) {
			return entry
		}
	}

	return nil
}

// TestCreatePartitionEntry_ZeroesTheRangeBeforeWritingItsEntry pins the order
// that makes a new partition safe without any not-ready mark on the media:
// the range is zeroed while the table does not name it yet, and the entry
// written afterwards covers exactly the zeroed bytes.
//
//nolint:paralleltest // gomonkey patches are process-global
func TestCreatePartitionEntry_ZeroesTheRangeBeforeWritingItsEntry(t *testing.T) {
	imagePath, deviceName := newImageDrive(t, diskfs.SectorSize512)

	patches := gomonkey.NewPatches()
	defer patches.Reset()

	zeroCalls := 0
	var zeroedOffsetBytes, zeroedLengthBytes uint64
	entryExistedDuringZero := false
	patches.ApplyFunc(zeroFreeRange, func(_ context.Context, _ string, offsetBytes uint64, lengthBytes uint64) error {
		zeroCalls++
		zeroedOffsetBytes, zeroedLengthBytes = offsetBytes, lengthBytes
		entryExistedDuringZero = findGPTEntry(t, imagePath, testPartitionUUID) != nil

		return nil
	})
	patches.ApplyFunc(ensurePartitionVisible, func(_ context.Context, parentName string, partitionUUID string) (*blkid.DeviceInfo, error) {
		return &blkid.DeviceInfo{ParentName: parentName, PartitionUUID: partitionUUID}, nil
	})

	_, err := createPartitionEntry(context.Background(), deviceName, testPartitionUUID, "pvc-test-1", 16*testMebibyte)
	if err != nil {
		t.Fatalf("createPartitionEntry: %v", err)
	}

	if zeroCalls != 1 {
		t.Fatalf("the range was zeroed %d times, want once", zeroCalls)
	}
	if entryExistedDuringZero {
		t.Fatal("the GPT entry existed while its range was being zeroed; an interrupted zero would leave a partition that reads ready")
	}
	entry := findGPTEntry(t, imagePath, testPartitionUUID)
	if entry == nil {
		t.Fatal("no GPT entry after a successful create")
	}
	entryOffsetBytes := entry.Start * 512
	entryLengthBytes := (entry.End - entry.Start + 1) * 512
	if entryOffsetBytes != zeroedOffsetBytes || entryLengthBytes != zeroedLengthBytes {
		t.Fatalf("the entry covers bytes [%d, +%d) but [%d, +%d) was zeroed", entryOffsetBytes, entryLengthBytes, zeroedOffsetBytes, zeroedLengthBytes)
	}
	if entryLengthBytes != 16*testMebibyte {
		t.Fatalf("the entry is %d bytes, want %d", entryLengthBytes, 16*testMebibyte)
	}
}

// TestCreatePartitionEntry_FailedZeroWritesNoEntry pins the fail-closed half:
// when the range cannot be zeroed the table stays as it was, so nothing can
// pick up a partition that still holds old data.
//
//nolint:paralleltest // gomonkey patches are process-global
func TestCreatePartitionEntry_FailedZeroWritesNoEntry(t *testing.T) {
	imagePath, deviceName := newImageDrive(t, diskfs.SectorSize512)

	patches := gomonkey.NewPatches()
	defer patches.Reset()

	patches.ApplyFunc(zeroFreeRange, func(_ context.Context, _ string, _ uint64, _ uint64) error {
		return unix.EOPNOTSUPP
	})
	reprobed := false
	patches.ApplyFunc(ensurePartitionVisible, func(_ context.Context, _ string, _ string) (*blkid.DeviceInfo, error) {
		reprobed = true

		return &blkid.DeviceInfo{}, nil
	})

	_, err := createPartitionEntry(context.Background(), deviceName, testPartitionUUID, "pvc-test-1", 16*testMebibyte)
	if !errors.Is(err, unix.EOPNOTSUPP) {
		t.Fatalf("createPartitionEntry error = %v, want the zeroing error", err)
	}
	if findGPTEntry(t, imagePath, testPartitionUUID) != nil {
		t.Fatal("a GPT entry was written for a range that was not zeroed")
	}
	if reprobed {
		t.Fatal("the kernel was reprobed after a failed zero")
	}
}

// TestCreatePartitionEntry_ZeroesTheEntrysBytesOnA4096ByteSectorDrive pins the
// unit of the zeroed range: the table counts in the drive's logical sectors,
// so on a 4096-byte-sector drive a range computed in 512-byte sectors would
// zero the wrong bytes and publish a partition that was never zeroed.
//
//nolint:paralleltest // gomonkey patches are process-global
func TestCreatePartitionEntry_ZeroesTheEntrysBytesOnA4096ByteSectorDrive(t *testing.T) {
	const sectorBytes = 4096
	imagePath, deviceName := newImageDrive(t, diskfs.SectorSize4k)

	patches := gomonkey.NewPatches()
	defer patches.Reset()

	// Only a block device reports its sector size, so open the image the way
	// a 4096-byte-sector drive opens.
	patches.ApplyFunc(diskfs.Open, func(path string, _ ...diskfs.OpenOpt) (*disk.Disk, error) {
		storage, err := file.OpenFromPath(path, false)
		if err != nil {
			return nil, err
		}

		return diskfs.OpenBackend(storage, diskfs.WithSectorSize(diskfs.SectorSize4k))
	})
	var zeroedOffsetBytes, zeroedLengthBytes uint64
	patches.ApplyFunc(zeroFreeRange, func(_ context.Context, _ string, offsetBytes uint64, lengthBytes uint64) error {
		zeroedOffsetBytes, zeroedLengthBytes = offsetBytes, lengthBytes

		return nil
	})
	patches.ApplyFunc(ensurePartitionVisible, func(_ context.Context, parentName string, partitionUUID string) (*blkid.DeviceInfo, error) {
		return &blkid.DeviceInfo{ParentName: parentName, PartitionUUID: partitionUUID}, nil
	})

	_, err := createPartitionEntry(context.Background(), deviceName, testPartitionUUID, "pvc-test-1", 16*testMebibyte)
	if err != nil {
		t.Fatalf("createPartitionEntry: %v", err)
	}

	entry := findGPTEntry(t, imagePath, testPartitionUUID)
	if entry == nil {
		t.Fatal("no GPT entry after a successful create")
	}
	entryOffsetBytes := entry.Start * sectorBytes
	entryLengthBytes := (entry.End - entry.Start + 1) * sectorBytes
	if entryOffsetBytes != zeroedOffsetBytes || entryLengthBytes != zeroedLengthBytes {
		t.Fatalf("the entry covers bytes [%d, +%d) but [%d, +%d) was zeroed", entryOffsetBytes, entryLengthBytes, zeroedOffsetBytes, zeroedLengthBytes)
	}
	if entryLengthBytes != 16*testMebibyte {
		t.Fatalf("the entry is %d bytes, want %d", entryLengthBytes, 16*testMebibyte)
	}
}

// TestCreatePartitionEntry_ExpiredContextStartsNothing pins that a caller
// whose deadline already passed, for example while it waited for the device
// lock, starts nothing: the drive stays as it was.
//
//nolint:paralleltest // gomonkey patches are process-global
func TestCreatePartitionEntry_ExpiredContextStartsNothing(t *testing.T) {
	imagePath, deviceName := newImageDrive(t, diskfs.SectorSize512)
	before := readImage(t, imagePath)

	patches := gomonkey.NewPatches()
	defer patches.Reset()

	zeroed := false
	patches.ApplyFunc(zeroFreeRange, func(_ context.Context, _ string, _ uint64, _ uint64) error {
		zeroed = true

		return nil
	})
	reprobed := false
	patches.ApplyFunc(ensurePartitionVisible, func(_ context.Context, _ string, _ string) (*blkid.DeviceInfo, error) {
		reprobed = true

		return &blkid.DeviceInfo{}, nil
	})

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := createPartitionEntry(ctx, deviceName, testPartitionUUID, "pvc-test-1", 16*testMebibyte)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("createPartitionEntry error = %v, want context.Canceled", err)
	}
	if zeroed {
		t.Fatal("a range was zeroed for a caller that had already given up")
	}
	if reprobed {
		t.Fatal("the kernel was reprobed for a caller that had already given up")
	}
	if !bytes.Equal(readImage(t, imagePath), before) {
		t.Fatal("the drive changed for a caller that had already given up")
	}
}

// TestCreatePartitionEntry_RunsToItsEndPastTheCallersDeadline pins that a
// create whose caller gives up during the zeroing still writes the entry and
// reprobes the kernel with a live context. Stopping after the zeroing would
// zero the range again on every retry and never finish a large partition;
// stopping after the table write would leave an entry the kernel does not
// know.
//
//nolint:paralleltest // gomonkey patches are process-global
func TestCreatePartitionEntry_RunsToItsEndPastTheCallersDeadline(t *testing.T) {
	imagePath, deviceName := newImageDrive(t, diskfs.SectorSize512)
	before := readImage(t, imagePath)

	patches := gomonkey.NewPatches()
	defer patches.Reset()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	patches.ApplyFunc(zeroFreeRange, func(_ context.Context, _ string, _ uint64, _ uint64) error {
		// The caller gives up during the zeroing.
		cancel()

		return nil
	})
	var reprobeContextErr error
	reprobed := false
	patches.ApplyFunc(ensurePartitionVisible, func(reprobeCtx context.Context, parentName string, partitionUUID string) (*blkid.DeviceInfo, error) {
		reprobed = true
		reprobeContextErr = reprobeCtx.Err()

		return &blkid.DeviceInfo{ParentName: parentName, PartitionUUID: partitionUUID}, nil
	})

	_, err := createPartitionEntry(ctx, deviceName, testPartitionUUID, "pvc-test-1", 16*testMebibyte)
	if err != nil {
		t.Fatalf("createPartitionEntry: %v", err)
	}
	if bytes.Equal(readImage(t, imagePath), before) {
		t.Fatal("the partition table was not written")
	}
	if !reprobed || reprobeContextErr != nil {
		t.Fatalf("reprobed = %v with context error %v, want a reprobe on a live context", reprobed, reprobeContextErr)
	}
}

// TestCreatePartitionEntry_ReprobesOnceWhenTheKernelKeptAPartition pins what
// happens when the range holds a partition the table no longer lists: one
// reprobe lets the kernel drop it, and the create goes on only if the range
// is clear afterwards. A partition still in use keeps the range refused, and
// the create never loops.
//
//nolint:paralleltest // gomonkey patches are process-global
func TestCreatePartitionEntry_ReprobesOnceWhenTheKernelKeptAPartition(t *testing.T) {
	errProbe := errors.New("partprobe failed") //nolint:err113 // test error
	tests := []struct {
		name          string
		heldAfter     bool
		probeErr      error
		wantZeroCalls int
		wantErr       error
		wantEntry     bool
	}{
		{name: "the kernel drops it", wantZeroCalls: 2, wantEntry: true},
		{name: "the partition is still in use", heldAfter: true, wantZeroCalls: 2, wantErr: ErrRangeHoldsPartition},
		{name: "the reprobe fails", probeErr: errProbe, wantZeroCalls: 1, wantErr: errProbe},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			imagePath, deviceName := newImageDrive(t, diskfs.SectorSize512)

			patches := gomonkey.NewPatches()
			defer patches.Reset()

			zeroCalls := 0
			patches.ApplyFunc(zeroFreeRange, func(_ context.Context, _ string, _ uint64, _ uint64) error {
				zeroCalls++
				if zeroCalls == 1 || tt.heldAfter {
					return ErrRangeHoldsPartition
				}

				return nil
			})
			probes := 0
			patches.ApplyFunc(ProbeDevice, func(_ context.Context, _ string) error {
				probes++

				return tt.probeErr
			})
			patches.ApplyFunc(ensurePartitionVisible, func(_ context.Context, parentName string, partitionUUID string) (*blkid.DeviceInfo, error) {
				return &blkid.DeviceInfo{ParentName: parentName, PartitionUUID: partitionUUID}, nil
			})

			_, err := createPartitionEntry(context.Background(), deviceName, testPartitionUUID, "pvc-test-1", 16*testMebibyte)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("createPartitionEntry error = %v, want %v", err, tt.wantErr)
			}
			if probes != 1 || zeroCalls != tt.wantZeroCalls {
				t.Fatalf("reprobed %d times and tried the range %d times, want 1 and %d", probes, zeroCalls, tt.wantZeroCalls)
			}
			if (findGPTEntry(t, imagePath, testPartitionUUID) != nil) != tt.wantEntry {
				t.Fatalf("GPT entry written = %v, want %v", !tt.wantEntry, tt.wantEntry)
			}
		})
	}
}
