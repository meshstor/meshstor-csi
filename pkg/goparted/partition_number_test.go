// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package goparted //nolint:testpackage // testing unexported functions

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"os"
	"slices"
	"strconv"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/diskfs/go-diskfs"
	"github.com/diskfs/go-diskfs/partition/gpt"

	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

// numberedEntrySectors is the size of the entries writeNumberedEntries makes:
// small enough for 128 of them on the 128 MiB image drive.
const numberedEntrySectors = 128

// writeNumberedEntries adds one entry per number to the image drive's GPT and
// returns the table as go-diskfs reads it back, with the size the media gives.
func writeNumberedEntries(t *testing.T, imagePath string, numbers []int) *gpt.Table {
	t.Helper()

	image, gptTable := openGPT(t, imagePath, diskfs.ReadWrite)
	for _, number := range numbers {
		start := uint64(2048 + (number-1)*numberedEntrySectors) //nolint:gosec // a test partition number
		gptTable.Partitions = append(gptTable.Partitions, &gpt.Partition{
			Start: start,
			End:   start + numberedEntrySectors - 1,
			Type:  gpt.LinuxRAID,
			Name:  "number-" + strconv.Itoa(number),
			Index: number,
		})
	}
	err := image.Partition(gptTable)
	if err != nil {
		t.Fatalf("write %d entries: %v", len(numbers), err)
	}
	err = image.Close()
	if err != nil {
		t.Fatalf("close the disk image: %v", err)
	}

	image, gptTable = openGPT(t, imagePath, diskfs.ReadOnly)
	err = image.Close()
	if err != nil {
		t.Fatalf("close the disk image: %v", err)
	}

	return gptTable
}

// numbersUpTo returns 1..highest without the numbers in skip.
func numbersUpTo(highest int, skip ...int) []int {
	numbers := make([]int, 0, highest)
	for number := 1; number <= highest; number++ {
		if !slices.Contains(skip, number) {
			numbers = append(numbers, number)
		}
	}

	return numbers
}

// fakeSysfsNumbers builds a drive's sysfs directory in which the kernel serves
// one partition per number.
func fakeSysfsNumbers(t *testing.T, numbers []int) string {
	t.Helper()

	partitions := make([]fakeSysfsPartition, 0, len(numbers))
	for _, number := range numbers {
		partitions = append(partitions, fakeSysfsPartition{name: "nvme0n1p" + strconv.Itoa(number), number: strconv.Itoa(number)})
	}

	return newFakeSysfsDrive(t, partitions)
}

// TestLowestFreePartitionNumber pins the one rule behind the create and the
// free-space report: a new partition gets the lowest number that neither the
// table nor the kernel uses, so a drive is out of numbers only when all of
// them are in use, whatever the highest one is.
func TestLowestFreePartitionNumber(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		tableNumbers  []int
		kernelNumbers []int
		wantNumber    int
		wantErr       error
	}{
		{name: "empty drive", wantNumber: 1},
		{name: "no gap", tableNumbers: []int{1, 2, 3}, kernelNumbers: []int{1, 2, 3}, wantNumber: 4},
		{name: "gap below the highest", tableNumbers: []int{1, 3}, kernelNumbers: []int{1, 3}, wantNumber: 2},
		{name: "only the last number is in use", tableNumbers: []int{128}, kernelNumbers: []int{128}, wantNumber: 1},
		{name: "the kernel still serves a removed partition", tableNumbers: []int{2}, kernelNumbers: []int{1, 2}, wantNumber: 3},
		{name: "the kernel does not list an entry yet", tableNumbers: []int{1, 2}, kernelNumbers: []int{2}, wantNumber: 3},
		{name: "one number left", tableNumbers: numbersUpTo(128, 77), kernelNumbers: numbersUpTo(128, 77), wantNumber: 77},
		{name: "every number is in the table", tableNumbers: numbersUpTo(128), kernelNumbers: numbersUpTo(128), wantErr: ErrNoFreePartitionNumber},
		{name: "the kernel still serves the only number the table has free", tableNumbers: numbersUpTo(128, 77), kernelNumbers: numbersUpTo(128), wantErr: ErrNoFreePartitionNumber},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			imagePath, _ := newImageDrive(t, diskfs.SectorSize512)
			gptTable := writeNumberedEntries(t, imagePath, tt.tableNumbers)

			got, err := lowestFreePartitionNumber(gptTable, fakeSysfsNumbers(t, tt.kernelNumbers))
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("lowestFreePartitionNumber error = %v, want %v", err, tt.wantErr)
			}
			if got != tt.wantNumber {
				t.Fatalf("got number %d, want %d", got, tt.wantNumber)
			}
		})
	}
}

// TestLowestFreePartitionNumber_UnreadableKernelListIsRefused pins the
// fail-closed side: no number is given out while the kernel's list is
// unknown, and that is not reported as a full table.
func TestLowestFreePartitionNumber_UnreadableKernelListIsRefused(t *testing.T) {
	t.Parallel()

	imagePath, _ := newImageDrive(t, diskfs.SectorSize512)
	gptTable := writeNumberedEntries(t, imagePath, nil)

	got, err := lowestFreePartitionNumber(gptTable, t.TempDir()+"/gone")
	if err == nil || errors.Is(err, ErrNoFreePartitionNumber) {
		t.Fatalf("got number %d, error %v from an unreadable drive, want a read error", got, err)
	}
}

// shrinkTable rewrites the primary GPT header of the image drive so that the
// table has entryCount entries. go-diskfs reads the primary header only.
func shrinkTable(t *testing.T, imagePath string, entryCount uint32) {
	t.Helper()

	const (
		sectorBytes     = 512
		headerBytes     = 92
		entryBytes      = 128
		entryArrayStart = 2 * sectorBytes
	)
	image, err := os.OpenFile(imagePath, os.O_RDWR, 0) //nolint:gosec // a test image under the test's own directory
	if err != nil {
		t.Fatalf("open the disk image: %v", err)
	}
	defer image.Close() //nolint:errcheck // a test image

	header := make([]byte, headerBytes)
	_, err = image.ReadAt(header, sectorBytes)
	if err != nil {
		t.Fatalf("read the GPT header: %v", err)
	}
	entries := make([]byte, entryCount*entryBytes)
	_, err = image.ReadAt(entries, entryArrayStart)
	if err != nil {
		t.Fatalf("read the GPT entries: %v", err)
	}
	binary.LittleEndian.PutUint32(header[80:84], entryCount)
	binary.LittleEndian.PutUint32(header[88:92], crc32.ChecksumIEEE(entries))
	binary.LittleEndian.PutUint32(header[16:20], 0)
	binary.LittleEndian.PutUint32(header[16:20], crc32.ChecksumIEEE(header))
	_, err = image.WriteAt(header, sectorBytes)
	if err != nil {
		t.Fatalf("write the GPT header: %v", err)
	}
}

// TestLowestFreePartitionNumber_FollowsTheTablesOwnSize pins that the limit is
// the size of the table on the media, not a fixed 128: go-diskfs refuses a
// number above that size, so the helper must never give one out.
func TestLowestFreePartitionNumber_FollowsTheTablesOwnSize(t *testing.T) {
	t.Parallel()

	const smallTableSize = 64
	imagePath, _ := newImageDrive(t, diskfs.SectorSize512)
	writeNumberedEntries(t, imagePath, numbersUpTo(smallTableSize-1))
	shrinkTable(t, imagePath, smallTableSize)

	gptTable := writeNumberedEntries(t, imagePath, nil)
	got, err := lowestFreePartitionNumber(gptTable, fakeSysfsNumbers(t, nil))
	if err != nil || got != smallTableSize {
		t.Fatalf("with %d of %d numbers in use: got %d, %v; want %d", smallTableSize-1, smallTableSize, got, err, smallTableSize)
	}

	gptTable = writeNumberedEntries(t, imagePath, []int{smallTableSize})
	got, err = lowestFreePartitionNumber(gptTable, fakeSysfsNumbers(t, nil))
	if !errors.Is(err, ErrNoFreePartitionNumber) {
		t.Fatalf("with all %d numbers in use: got %d, %v; want ErrNoFreePartitionNumber", smallTableSize, got, err)
	}
}

// TestCreatePartitionEntry_TakesItsNumberFromTheSharedRule pins that the entry
// gets the number of lowestFreePartitionNumber, the rule the free-space report
// asks too, and not one above the highest in the table.
//
//nolint:paralleltest // gomonkey patches are process-global
func TestCreatePartitionEntry_TakesItsNumberFromTheSharedRule(t *testing.T) {
	imagePath, deviceName := newImageDrive(t, diskfs.SectorSize512)
	writeNumberedEntries(t, imagePath, []int{1, 3, 128})

	patches := gomonkey.NewPatches()
	defer patches.Reset()

	patches.ApplyFunc(checkRangeUnpartitioned, func(_ string, _ uint64, _ uint64) error {
		return nil
	})
	patches.ApplyFunc(lowestFreePartitionNumber, func(_ *gpt.Table, _ string) (int, error) {
		return 2, nil
	})
	patches.ApplyFunc(ensurePartitionVisible, func(_ context.Context, parentName string, partitionUUID string) (*blkid.DeviceInfo, error) {
		return &blkid.DeviceInfo{ParentName: parentName, PartitionUUID: partitionUUID}, nil
	})

	_, err := createPartitionEntry(context.Background(), deviceName, testPartitionUUID, "pvc-test-1", 16*testMebibyte)
	if err != nil {
		t.Fatalf("createPartitionEntry beside number 128: %v", err)
	}
	entry := findGPTEntry(t, imagePath, testPartitionUUID)
	if entry == nil {
		t.Fatal("no GPT entry after a successful create")
	}
	if entry.GetIndex() != 2 {
		t.Fatalf("the entry got number %d, want 2", entry.GetIndex())
	}
}

// TestCreatePartitionEntry_WithoutAFreeNumberWritesNothing pins the fail-closed
// half: a drive without a free number is refused by name before the table is
// touched, and the kernel is not asked for a partition that has no entry.
//
//nolint:paralleltest // gomonkey patches are process-global
func TestCreatePartitionEntry_WithoutAFreeNumberWritesNothing(t *testing.T) {
	imagePath, deviceName := newImageDrive(t, diskfs.SectorSize512)
	before := readImage(t, imagePath)

	patches := gomonkey.NewPatches()
	defer patches.Reset()

	patches.ApplyFunc(checkRangeUnpartitioned, func(_ string, _ uint64, _ uint64) error {
		return nil
	})
	patches.ApplyFunc(lowestFreePartitionNumber, func(_ *gpt.Table, _ string) (int, error) {
		return 0, ErrNoFreePartitionNumber
	})
	patches.ApplyFunc(ensurePartitionVisible, func(_ context.Context, _ string, _ string) (*blkid.DeviceInfo, error) {
		t.Fatal("the kernel was asked for a partition whose entry must not exist")

		return &blkid.DeviceInfo{}, nil
	})

	_, err := createPartitionEntry(context.Background(), deviceName, testPartitionUUID, "pvc-test-1", 16*testMebibyte)
	if !errors.Is(err, ErrNoFreePartitionNumber) {
		t.Fatalf("createPartitionEntry error = %v, want ErrNoFreePartitionNumber", err)
	}
	if !bytes.Equal(readImage(t, imagePath), before) {
		t.Fatal("the drive changed although it has no free partition number")
	}
}

// TestGetBiggestGap_DriveWithoutAFreeNumberTakesNoPartition pins what placement
// reads: a drive that the create would refuse for want of a number reports 0
// and no error, so its msnd is kept and says 0, and a drive with a number
// reports its gap.
//
//nolint:paralleltest // gomonkey patches are process-global
func TestGetBiggestGap_DriveWithoutAFreeNumberTakesNoPartition(t *testing.T) {
	_, deviceName := newImageDrive(t, diskfs.SectorSize512)

	patches := gomonkey.NewPatches()
	defer patches.Reset()

	var askedTable *gpt.Table
	numberErr := ErrNoFreePartitionNumber
	patches.ApplyFunc(lowestFreePartitionNumber, func(gptTable *gpt.Table, _ string) (int, error) {
		askedTable = gptTable

		return 0, numberErr
	})

	gapBytes, err := GetBiggestGap(deviceName)
	if gapBytes != 0 || err != nil {
		t.Fatalf("GetBiggestGap without a free number = %d, %v; want 0", gapBytes, err)
	}
	if askedTable == nil {
		t.Fatal("the report did not ask the rule the create uses")
	}

	numberErr = nil
	gapBytes, err = GetBiggestGap(deviceName)
	if err != nil || gapBytes < int64(100*testMebibyte) {
		t.Fatalf("GetBiggestGap with a free number = %d, %v; want the gap of an empty 128 MiB drive", gapBytes, err)
	}
}
