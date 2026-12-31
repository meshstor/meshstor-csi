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

// TestCreatePartitionEntry_ChecksTheRangeBeforeWritingItsEntry pins the order
// that keeps a live partition safe: the range is checked against the
// partitions the kernel serves while the table does not name it yet, and the
// entry written afterwards covers exactly the checked bytes.
//
//nolint:paralleltest // gomonkey patches are process-global
func TestCreatePartitionEntry_ChecksTheRangeBeforeWritingItsEntry(t *testing.T) {
	imagePath, deviceName := newImageDrive(t, diskfs.SectorSize512)

	patches := gomonkey.NewPatches()
	defer patches.Reset()

	checks := 0
	var checkedOffsetBytes, checkedLengthBytes uint64
	entryExistedDuringCheck := false
	patches.ApplyFunc(checkRangeUnpartitioned, func(_ string, offsetBytes uint64, lengthBytes uint64) error {
		checks++
		checkedOffsetBytes, checkedLengthBytes = offsetBytes, lengthBytes
		entryExistedDuringCheck = findGPTEntry(t, imagePath, testPartitionUUID) != nil

		return nil
	})
	patches.ApplyFunc(lowestFreePartitionNumber, func(_ *gpt.Table, _ string) (int, error) { return 1, nil })
	patches.ApplyFunc(ensurePartitionVisible, func(_ context.Context, parentName string, partitionUUID string) (*blkid.DeviceInfo, error) {
		return &blkid.DeviceInfo{ParentName: parentName, PartitionUUID: partitionUUID}, nil
	})

	_, err := createPartitionEntry(context.Background(), deviceName, testPartitionUUID, "pvc-test-1", 16*testMebibyte)
	if err != nil {
		t.Fatalf("createPartitionEntry: %v", err)
	}

	if checks != 1 {
		t.Fatalf("the range was checked %d times, want once", checks)
	}
	if entryExistedDuringCheck {
		t.Fatal("the GPT entry existed before its range was checked against the kernel's partitions")
	}
	entry := findGPTEntry(t, imagePath, testPartitionUUID)
	if entry == nil {
		t.Fatal("no GPT entry after a successful create")
	}
	entryOffsetBytes := entry.Start * 512
	entryLengthBytes := (entry.End - entry.Start + 1) * 512
	if entryOffsetBytes != checkedOffsetBytes || entryLengthBytes != checkedLengthBytes {
		t.Fatalf("the entry covers bytes [%d, +%d) but [%d, +%d) was checked", entryOffsetBytes, entryLengthBytes, checkedOffsetBytes, checkedLengthBytes)
	}
	if entryLengthBytes != 16*testMebibyte {
		t.Fatalf("the entry is %d bytes, want %d", entryLengthBytes, 16*testMebibyte)
	}
}

// TestCreatePartitionEntry_UncheckedRangeWritesNoEntry pins the fail-closed
// half: when the kernel's partitions cannot be listed the table stays as it
// was, and no reprobe is tried, because nothing says a leftover is in the way.
//
//nolint:paralleltest // gomonkey patches are process-global
func TestCreatePartitionEntry_UncheckedRangeWritesNoEntry(t *testing.T) {
	imagePath, deviceName := newImageDrive(t, diskfs.SectorSize512)
	before := readImage(t, imagePath)
	errSysfs := errors.New("sysfs unreadable") //nolint:err113 // test error

	patches := gomonkey.NewPatches()
	defer patches.Reset()

	patches.ApplyFunc(checkRangeUnpartitioned, func(_ string, _ uint64, _ uint64) error {
		return errSysfs
	})
	patches.ApplyFunc(ProbeDevice, func(_ context.Context, _ string) error {
		t.Fatal("the drive was reprobed although no partition was found in the range")

		return nil
	})
	patches.ApplyFunc(ensurePartitionVisible, func(_ context.Context, _ string, _ string) (*blkid.DeviceInfo, error) {
		t.Fatal("the kernel was asked for a partition whose entry must not exist")

		return &blkid.DeviceInfo{}, nil
	})

	_, err := createPartitionEntry(context.Background(), deviceName, testPartitionUUID, "pvc-test-1", 16*testMebibyte)
	if !errors.Is(err, errSysfs) {
		t.Fatalf("createPartitionEntry error = %v, want the check's error", err)
	}
	if !bytes.Equal(readImage(t, imagePath), before) {
		t.Fatal("the drive changed although its range could not be checked")
	}
}

// TestCreatePartitionEntry_ChecksTheEntrysBytesOnA4096ByteSectorDrive pins the
// unit of the checked range: the table counts in the drive's logical sectors,
// so on a 4096-byte-sector drive a range computed in 512-byte sectors would
// check the wrong bytes and miss a partition the entry lands on.
//
//nolint:paralleltest // gomonkey patches are process-global
func TestCreatePartitionEntry_ChecksTheEntrysBytesOnA4096ByteSectorDrive(t *testing.T) {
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
	var checkedOffsetBytes, checkedLengthBytes uint64
	patches.ApplyFunc(checkRangeUnpartitioned, func(_ string, offsetBytes uint64, lengthBytes uint64) error {
		checkedOffsetBytes, checkedLengthBytes = offsetBytes, lengthBytes

		return nil
	})
	patches.ApplyFunc(lowestFreePartitionNumber, func(_ *gpt.Table, _ string) (int, error) { return 1, nil })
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
	if entryOffsetBytes != checkedOffsetBytes || entryLengthBytes != checkedLengthBytes {
		t.Fatalf("the entry covers bytes [%d, +%d) but [%d, +%d) was checked", entryOffsetBytes, entryLengthBytes, checkedOffsetBytes, checkedLengthBytes)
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

	checked := false
	patches.ApplyFunc(checkRangeUnpartitioned, func(_ string, _ uint64, _ uint64) error {
		checked = true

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
	if checked {
		t.Fatal("a range was picked for a caller that had already given up")
	}
	if reprobed {
		t.Fatal("the kernel was reprobed for a caller that had already given up")
	}
	if !bytes.Equal(readImage(t, imagePath), before) {
		t.Fatal("the drive changed for a caller that had already given up")
	}
}

// TestCreatePartitionEntry_RunsToItsEndPastTheCallersDeadline pins that a
// create whose caller gives up after it started still writes the entry and
// reprobes the kernel with a live context. Stopping after the table write
// would leave an entry the kernel does not know.
//
//nolint:paralleltest // gomonkey patches are process-global
func TestCreatePartitionEntry_RunsToItsEndPastTheCallersDeadline(t *testing.T) {
	imagePath, deviceName := newImageDrive(t, diskfs.SectorSize512)
	before := readImage(t, imagePath)

	patches := gomonkey.NewPatches()
	defer patches.Reset()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	patches.ApplyFunc(checkRangeUnpartitioned, func(_ string, _ uint64, _ uint64) error {
		// The caller gives up while the create is under way.
		cancel()

		return nil
	})
	patches.ApplyFunc(lowestFreePartitionNumber, func(_ *gpt.Table, _ string) (int, error) { return 1, nil })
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
		name       string
		heldAfter  bool
		probeErr   error
		wantChecks int
		wantErr    error
		wantEntry  bool
	}{
		{name: "the kernel drops it", wantChecks: 2, wantEntry: true},
		{name: "the partition is still in use", heldAfter: true, wantChecks: 2, wantErr: ErrRangeHoldsPartition},
		{name: "the reprobe fails", probeErr: errProbe, wantChecks: 1, wantErr: errProbe},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			imagePath, deviceName := newImageDrive(t, diskfs.SectorSize512)

			patches := gomonkey.NewPatches()
			defer patches.Reset()

			checks := 0
			patches.ApplyFunc(checkRangeUnpartitioned, func(_ string, _ uint64, _ uint64) error {
				checks++
				if checks == 1 || tt.heldAfter {
					return ErrRangeHoldsPartition
				}

				return nil
			})
			probes := 0
			patches.ApplyFunc(ProbeDevice, func(_ context.Context, _ string) error {
				probes++

				return tt.probeErr
			})
			patches.ApplyFunc(lowestFreePartitionNumber, func(_ *gpt.Table, _ string) (int, error) { return 1, nil })
			patches.ApplyFunc(ensurePartitionVisible, func(_ context.Context, parentName string, partitionUUID string) (*blkid.DeviceInfo, error) {
				return &blkid.DeviceInfo{ParentName: parentName, PartitionUUID: partitionUUID}, nil
			})

			_, err := createPartitionEntry(context.Background(), deviceName, testPartitionUUID, "pvc-test-1", 16*testMebibyte)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("createPartitionEntry error = %v, want %v", err, tt.wantErr)
			}
			if probes != 1 || checks != tt.wantChecks {
				t.Fatalf("reprobed %d times and checked the range %d times, want 1 and %d", probes, checks, tt.wantChecks)
			}
			if (findGPTEntry(t, imagePath, testPartitionUUID) != nil) != tt.wantEntry {
				t.Fatalf("GPT entry written = %v, want %v", !tt.wantEntry, tt.wantEntry)
			}
		})
	}
}
