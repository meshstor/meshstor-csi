// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package goparted //nolint:testpackage // testing unexported functions

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/diskfs/go-diskfs"
	"github.com/diskfs/go-diskfs/partition/gpt"
)

// TestLowestFreePartitionNumber_PartitionBesideTable pins where a partition is
// too close to one of the two partition tables. The image drive has 262144
// sectors of 512 bytes: the main table ends behind sector 33, in the page of
// sectors 32 to 39, and the backup begins at sector 262111, in the page of
// sectors 262104 to 262111. A 4096-byte sector is a whole page, so no
// partition can share one with a table.
//
//nolint:paralleltest // gomonkey patches are process-global
func TestLowestFreePartitionNumber_PartitionBesideTable(t *testing.T) {
	tests := []struct {
		name       string
		sectorSize diskfs.SectorSize
		start, end uint64
		wantRefuse bool
	}{
		{name: "ends at the last usable sector", sectorSize: diskfs.SectorSize512, start: 65536, end: 262110, wantRefuse: true},
		{name: "ends in the first sector of the backup table's page", sectorSize: diskfs.SectorSize512, start: 65536, end: 262104, wantRefuse: true},
		{name: "ends right before the backup table's page", sectorSize: diskfs.SectorSize512, start: 65536, end: 262103},
		{name: "starts at the first usable sector", sectorSize: diskfs.SectorSize512, start: 34, end: 2047, wantRefuse: true},
		{name: "starts in the last sector of the main table's page", sectorSize: diskfs.SectorSize512, start: 39, end: 2047, wantRefuse: true},
		{name: "starts right behind the main table's page", sectorSize: diskfs.SectorSize512, start: 40, end: 2047},
		{name: "4096-byte sectors, from the first usable sector", sectorSize: diskfs.SectorSize4k, start: 6, end: 255},
		{name: "4096-byte sectors, to the last usable sector", sectorSize: diskfs.SectorSize4k, start: 8192, end: 32762},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			imagePath, _ := newImageDrive(t, tt.sectorSize)
			patches := gomonkey.NewPatches()
			defer patches.Reset()

			openWithSectorSize(patches, tt.sectorSize)
			gptTable := writeOtherPartition(t, imagePath, tt.start, tt.end)

			number, err := lowestFreePartitionNumber(gptTable, fakeSysfsNumbers(t, nil))
			if !tt.wantRefuse && (number != 2 || err != nil) {
				t.Errorf("lowestFreePartitionNumber() = %d, %v; want 2", number, err)
			}
			if tt.wantRefuse && !errors.Is(err, ErrPartitionBesideTable) {
				t.Errorf("lowestFreePartitionNumber() = %d, %v; want ErrPartitionBesideTable", number, err)
			}
		})
	}
}

// TestPartitionBesideTable_DriveIsNotWritten pins that both callers get that
// answer: the free-space read names the partition, so the drive leaves the
// selection, and a create leaves the drive untouched.
//
//nolint:paralleltest // gomonkey patches are process-global
func TestPartitionBesideTable_DriveIsNotWritten(t *testing.T) {
	imagePath, deviceName := newImageDrive(t, diskfs.SectorSize512)
	writeOtherPartition(t, imagePath, 65536, 262110)
	before := readImage(t, imagePath)

	patches := gomonkey.ApplyFunc(checkRangeUnpartitioned, func(_ string, _ uint64, _ uint64) error { return nil })
	defer patches.Reset()

	gapBytes, err := GetBiggestGap(deviceName)
	if !errors.Is(err, ErrPartitionBesideTable) {
		t.Errorf("GetBiggestGap() = %d, %v; want ErrPartitionBesideTable", gapBytes, err)
	}
	_, err = createPartitionEntry(context.Background(), deviceName, testPartitionUUID, "pvc-test-1", 16*testMebibyte)
	if !errors.Is(err, ErrPartitionBesideTable) {
		t.Errorf("createPartitionEntry() = %v, want ErrPartitionBesideTable", err)
	}
	if !bytes.Equal(readImage(t, imagePath), before) {
		t.Error("the refused create changed the drive")
	}
}

// writeOtherPartition gives the image drive partition 1 of another program and
// returns the table it wrote.
func writeOtherPartition(t *testing.T, imagePath string, start uint64, end uint64) *gpt.Table {
	t.Helper()

	image, gptTable := openGPT(t, imagePath, diskfs.ReadWrite)
	gptTable.Partitions = append(gptTable.Partitions, &gpt.Partition{Start: start, End: end, Type: gpt.LinuxFilesystem, Index: 1})
	err := errors.Join(image.Partition(gptTable), image.Close())
	if err != nil {
		t.Fatalf("write the other program's partition: %v", err)
	}

	return gptTable
}
