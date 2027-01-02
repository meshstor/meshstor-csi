// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package goparted //nolint:testpackage // testing unexported functions

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/diskfs/go-diskfs"
	"github.com/diskfs/go-diskfs/backend/file"
	"github.com/diskfs/go-diskfs/disk"
	"github.com/diskfs/go-diskfs/partition/gpt"
)

var errTableTest = errors.New("injected")

// patchImageDrive lets EnlargePartitionTable work on a disk image: only a
// block device reports its sector size, and only a drive has partitions in
// the kernel. rangeErr is what the kernel's side answers.
func patchImageDrive(t *testing.T, sectorSize diskfs.SectorSize, rangeErr error) *gomonkey.Patches {
	t.Helper()

	patches := gomonkey.ApplyFunc(diskfs.Open, func(path string, _ ...diskfs.OpenOpt) (*disk.Disk, error) {
		storage, err := file.OpenFromPath(path, true)
		if err != nil {
			return nil, err
		}

		return diskfs.OpenBackend(storage, diskfs.WithSectorSize(sectorSize))
	})
	patches.ApplyFunc(checkRangeUnpartitioned, func(_ string, _ uint64, _ uint64) error { return rangeErr })
	if sectorSize != diskfs.SectorSize512 {
		patches.ApplyFunc(exec.CommandContext, func(_ context.Context, name string, args ...string) *exec.Cmd {
			return exec.Command(name, append([]string{fmt.Sprintf("--sector-size=%d", sectorSize)}, args...)...) //nolint:gosec,noctx // a fake of the context variant
		})
	}
	t.Cleanup(patches.Reset)

	return patches
}

// requireSfdiskSectorSize skips the test when sfdisk, before util-linux 2.41,
// cannot be told the sector size of a disk image.
func requireSfdiskSectorSize(t *testing.T) {
	t.Helper()

	help, err := exec.CommandContext(t.Context(), "sfdisk", "--help").Output()
	if err != nil {
		t.Fatalf("sfdisk --help: %v", err)
	}
	if !strings.Contains(string(help), "--sector-size") {
		t.Skip("this sfdisk takes no --sector-size")
	}
}

// newPartitionedImage returns an image drive that holds the given entries.
// Around the two tables it has old bytes, as a used drive does.
func newPartitionedImage(t *testing.T, sectorSize diskfs.SectorSize, partitions []*gpt.Partition) (string, string) {
	t.Helper()

	imagePath, deviceName := newImageDrive(t, sectorSize)
	image, err := os.OpenFile(imagePath, os.O_RDWR, 0) //nolint:gosec // a test image under the test's own directory
	if err != nil {
		t.Fatalf("open the disk image: %v", err)
	}
	defer image.Close() //nolint:errcheck // the writes are checked below
	oldBytes := bytes.Repeat([]byte{0xa5}, 64*1024)
	for _, offset := range []int64{0, int64(128*testMebibyte) - int64(len(oldBytes))} {
		_, err = image.WriteAt(oldBytes, offset)
		if err != nil {
			t.Fatalf("write old bytes: %v", err)
		}
	}
	table := &gpt.Table{LogicalSectorSize: int(sectorSize), PhysicalSectorSize: int(sectorSize), ProtectiveMBR: true, Partitions: partitions}
	err = table.Write(image, int64(128*testMebibyte))
	if err != nil {
		t.Fatalf("write the entries: %v", err)
	}

	return imagePath, deviceName
}

// imageHeader is what one copy of the table says about itself.
type imageHeader struct {
	entries                 uint32
	self, other, array      uint64
	firstUsable, lastUsable uint64
	content                 []byte
}

// readHeader returns the header at sector of the image, or an error when a
// reader would refuse it: wrong signature, header checksum or entry checksum.
func readHeader(image []byte, sectorSize uint64, sector uint64) (imageHeader, error) {
	raw := slices.Clone(image[sector*sectorSize : sector*sectorSize+92])
	if string(raw[:8]) != "EFI PART" {
		return imageHeader{}, fmt.Errorf("%w: no header at sector %d", errTableTest, sector)
	}
	checksum := binary.LittleEndian.Uint32(raw[16:])
	clear(raw[16:20])
	if crc32.ChecksumIEEE(raw) != checksum {
		return imageHeader{}, fmt.Errorf("%w: header checksum at sector %d", errTableTest, sector)
	}
	header := imageHeader{
		self: binary.LittleEndian.Uint64(raw[24:]), other: binary.LittleEndian.Uint64(raw[32:]),
		firstUsable: binary.LittleEndian.Uint64(raw[40:]), lastUsable: binary.LittleEndian.Uint64(raw[48:]),
		array: binary.LittleEndian.Uint64(raw[72:]), entries: binary.LittleEndian.Uint32(raw[80:]),
	}
	header.content = image[header.array*sectorSize : header.array*sectorSize+uint64(header.entries)*gpt.PartitionEntrySize]
	if crc32.ChecksumIEEE(header.content) != binary.LittleEndian.Uint32(raw[88:]) {
		return imageHeader{}, fmt.Errorf("%w: entry checksum of the header at sector %d", errTableTest, sector)
	}

	return header, nil
}

// threePartitions is a table with a low, a high and the last possible number.
// The first and the last one lie as close to the longer table as they may: in
// the next page of the drive, the unit that the kernel writes a drive in.
func threePartitions(sectorSize diskfs.SectorSize) []*gpt.Partition {
	sectorBytes := uint64(sectorSize)     //nolint:gosec // 512 or 4096
	pageBytes := uint64(os.Getpagesize()) //nolint:gosec // a page size is positive
	mebibyte := testMebibyte / sectorBytes
	tableBytes := uint64(256 * gpt.PartitionEntrySize)
	mainTableEnd := (2*sectorBytes + tableBytes + pageBytes - 1) / pageBytes * pageBytes
	backupTableStart := (128*testMebibyte - sectorBytes - tableBytes) / pageBytes * pageBytes

	return []*gpt.Partition{
		{Index: 1, Start: mainTableEnd / sectorBytes, End: mebibyte - 1, Type: gpt.LinuxFilesystem, Name: `"first" \ part, size=1`},
		{Index: 77, Start: 2 * mebibyte, End: 4*mebibyte - 1, Type: gpt.LinuxRAID, Name: "meshstor-01-f9ea-pvc-458809c8-9d47", GUID: testPartitionUUID},
		{Index: 128, Start: 5 * mebibyte, End: backupTableStart/sectorBytes - 1, Type: CreatingType, Name: "last"},
	}
}

// TestEnlargePartitionTable_MakesRoomFor256Entries pins the whole change: both
// copies of the table hold 256 entries, the entries that were there are the
// same bytes under the same numbers, and no byte outside the two tables
// changes.
//
//nolint:gocognit,paralleltest // one comparison per part of the table; gomonkey patches are process-global
func TestEnlargePartitionTable_MakesRoomFor256Entries(t *testing.T) {
	for _, sectorSize := range []diskfs.SectorSize{diskfs.SectorSize512, diskfs.SectorSize4k} {
		t.Run(strconv.Itoa(int(sectorSize)), func(t *testing.T) {
			if sectorSize != diskfs.SectorSize512 {
				requireSfdiskSectorSize(t)
			}
			imagePath, deviceName := newPartitionedImage(t, sectorSize, threePartitions(sectorSize))
			before := readImage(t, imagePath)
			patchImageDrive(t, sectorSize, nil)

			enlarged, err := EnlargePartitionTable(t.Context(), deviceName)
			if err != nil || !enlarged {
				t.Fatalf("EnlargePartitionTable() = %v, %v; want true, nil", enlarged, err)
			}

			after := readImage(t, imagePath)
			sectorBytes := uint64(sectorSize) //nolint:gosec // 512 or 4096
			lastSector := uint64(len(after))/sectorBytes - 1
			tableSectors := 256 * gpt.PartitionEntrySize / sectorBytes
			primary, err := readHeader(after, sectorBytes, 1)
			if err != nil {
				t.Fatalf("main table: %v", err)
			}
			backup, err := readHeader(after, sectorBytes, lastSector)
			if err != nil {
				t.Fatalf("backup table: %v", err)
			}
			if primary.entries != 256 || primary.self != 1 || primary.other != lastSector || primary.array != 2 {
				t.Errorf("main header = %d entries, self %d, other %d, array %d", primary.entries, primary.self, primary.other, primary.array)
			}
			if backup.entries != 256 || backup.self != lastSector || backup.other != 1 || backup.array != lastSector-tableSectors {
				t.Errorf("backup header = %d entries, self %d, other %d, array %d", backup.entries, backup.self, backup.other, backup.array)
			}
			for _, header := range []imageHeader{primary, backup} {
				if header.firstUsable != 2+tableSectors || header.lastUsable != lastSector-tableSectors-1 {
					t.Errorf("usable sectors %d to %d, want %d to %d", header.firstUsable, header.lastUsable, 2+tableSectors, lastSector-tableSectors-1)
				}
			}
			oldEntries := before[2*sectorBytes : 2*sectorBytes+128*gpt.PartitionEntrySize]
			if !bytes.Equal(primary.content[:len(oldEntries)], oldEntries) || len(bytes.Trim(primary.content[len(oldEntries):], "\x00")) != 0 {
				t.Error("the main table is not the old entries followed by empty ones")
			}
			if !bytes.Equal(backup.content, primary.content) {
				t.Error("the backup table differs from the main one")
			}
			partitionedFrom, partitionedTo := (2+tableSectors)*sectorBytes, (lastSector-tableSectors)*sectorBytes
			if !bytes.Equal(after[partitionedFrom:partitionedTo], before[partitionedFrom:partitionedTo]) {
				t.Error("bytes outside the two tables changed")
			}
			if !bytes.Equal(after[:440], before[:440]) || after[450] != 0xee || !bytes.Equal(after[454:512], before[454:512]) {
				t.Error("the boot code or the range of the protective MBR changed")
			}
		})
	}
}

// TestEnlargePartitionTable_EmptyDrive pins the usual new drive: a table that
// has no partitions yet.
//
//nolint:paralleltest // gomonkey patches are process-global
func TestEnlargePartitionTable_EmptyDrive(t *testing.T) {
	imagePath, deviceName := newPartitionedImage(t, diskfs.SectorSize512, nil)
	patchImageDrive(t, diskfs.SectorSize512, nil)

	enlarged, err := EnlargePartitionTable(t.Context(), deviceName)
	if err != nil || !enlarged {
		t.Fatalf("EnlargePartitionTable() = %v, %v; want true, nil", enlarged, err)
	}
	image := readImage(t, imagePath)
	for _, sector := range []uint64{1, uint64(len(image))/512 - 1} {
		header, headerErr := readHeader(image, 512, sector)
		if headerErr != nil || header.entries != 256 {
			t.Errorf("header at sector %d: %d entries, %v; want 256", sector, header.entries, headerErr)
		}
	}
}

// TestEnlargePartitionTable_LongEnoughTableIsLeftAlone pins that the next
// starts do not write: the table is long enough already.
//
//nolint:paralleltest // gomonkey patches are process-global
func TestEnlargePartitionTable_LongEnoughTableIsLeftAlone(t *testing.T) {
	imagePath, deviceName := newPartitionedImage(t, diskfs.SectorSize512, threePartitions(diskfs.SectorSize512))
	patchImageDrive(t, diskfs.SectorSize512, nil)
	_, err := EnlargePartitionTable(t.Context(), deviceName)
	if err != nil {
		t.Fatalf("first EnlargePartitionTable: %v", err)
	}
	before := readImage(t, imagePath)

	enlarged, err := EnlargePartitionTable(t.Context(), deviceName)
	if err != nil || enlarged {
		t.Fatalf("second EnlargePartitionTable() = %v, %v; want false, nil", enlarged, err)
	}
	if !bytes.Equal(readImage(t, imagePath), before) {
		t.Fatal("the second call wrote to the drive")
	}
}

// TestEnlargePartitionTable_RefusedDriveIsNotWritten pins every reason to
// leave a drive as it is: the longer table would lie over a partition or share
// a page with it, whose old bytes the kernel may then write over it, the
// backup is not where it has to be, the machine may boot from the drive, or
// there is no GPT to make longer.
//
//nolint:paralleltest // gomonkey patches are process-global
func TestEnlargePartitionTable_RefusedDriveIsNotWritten(t *testing.T) {
	const lastSector = 128*2048 - 1
	entry := func(start uint64, end uint64, entryType gpt.Type) []*gpt.Partition {
		return []*gpt.Partition{{Index: 1, Start: start, End: end, Type: entryType, Name: "in-the-way"}}
	}
	tests := []struct {
		name       string
		partitions []*gpt.Partition
		rangeErr   error
		change     func(image []byte) []byte
		wantErr    error
	}{
		{name: "partition at the last sector of the longer main table", partitions: entry(65, 4095, gpt.LinuxRAID), wantErr: ErrTableNotEnlargeable},
		{name: "partition in the last page of the longer main table", partitions: entry(71, 4095, gpt.LinuxRAID), wantErr: ErrTableNotEnlargeable},
		{name: "partition at the first sector of the longer backup table", partitions: entry(2048, lastSector-64, gpt.LinuxRAID), wantErr: ErrTableNotEnlargeable},
		{name: "partition in the first page of the longer backup table", partitions: entry(2048, lastSector-71, gpt.LinuxRAID), wantErr: ErrTableNotEnlargeable},
		{name: "partition only the kernel knows", rangeErr: ErrRangeHoldsPartition, wantErr: ErrRangeHoldsPartition},
		{name: "EFI system partition", partitions: entry(2048, 4095, gpt.EFISystemPartition), wantErr: ErrTableNotEnlargeable},
		{name: "BIOS boot partition", partitions: entry(2048, 4095, gpt.BIOSBoot), wantErr: ErrTableNotEnlargeable},
		{name: "partition marked for a BIOS boot", partitions: []*gpt.Partition{{Index: 1, Start: 2048, End: 4095, Type: gpt.LinuxFilesystem, Attributes: 1 << 2}}, wantErr: ErrTableNotEnlargeable},
		{name: "hybrid MBR", change: func(image []byte) []byte {
			copy(image[462:478], image[446:462])
			image[450] = 0x07 // the first entry lists a partition, the second one marks the GPT

			return image
		}, wantErr: ErrTableNotEnlargeable},
		{name: "protective MBR marked active", change: func(image []byte) []byte {
			image[446] = 0x80

			return image
		}, wantErr: ErrTableNotEnlargeable},
		{name: "drive larger than its table", change: func(image []byte) []byte { return append(image, make([]byte, testMebibyte)...) }, wantErr: ErrTableNotEnlargeable},
		{name: "main table unreadable", change: func(image []byte) []byte {
			image[512+60] ^= 0xff // a byte of the disk GUID: the header checksum no longer holds

			return image
		}, wantErr: ErrDiskNotGPT},
		{name: "no partition table", change: func(image []byte) []byte { return make([]byte, len(image)) }, wantErr: ErrDiskNotGPT},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			imagePath, deviceName := newPartitionedImage(t, diskfs.SectorSize512, tt.partitions)
			if tt.change != nil {
				err := os.WriteFile(imagePath, tt.change(readImage(t, imagePath)), 0o600)
				if err != nil {
					t.Fatalf("change the disk image: %v", err)
				}
			}
			before := readImage(t, imagePath)
			patchImageDrive(t, diskfs.SectorSize512, tt.rangeErr)

			enlarged, err := EnlargePartitionTable(t.Context(), deviceName)
			if enlarged || !errors.Is(err, tt.wantErr) {
				t.Fatalf("EnlargePartitionTable() = %v, %v; want false, %v", enlarged, err, tt.wantErr)
			}
			if !bytes.Equal(readImage(t, imagePath), before) {
				t.Fatal("a refused drive was written")
			}
		})
	}
}

// TestEnlargePartitionTable_FailedWriteIsReported pins that a failed sfdisk is
// an error that says why, not a table that was made longer.
//
//nolint:paralleltest // gomonkey patches are process-global
func TestEnlargePartitionTable_FailedWriteIsReported(t *testing.T) {
	_, deviceName := newPartitionedImage(t, diskfs.SectorSize512, threePartitions(diskfs.SectorSize512))
	patches := patchImageDrive(t, diskfs.SectorSize512, nil)
	patches.ApplyFunc(exec.CommandContext, func(_ context.Context, _ string, args ...string) *exec.Cmd {
		if slices.Contains(args, "--dump") {
			return exec.Command("sfdisk", args...) //nolint:gosec,noctx // a fake of the context variant
		}

		return exec.Command("sh", "-c", "echo 'write failed: Input/output error' >&2; exit 1") //nolint:noctx // a fake of the context variant
	})

	enlarged, err := EnlargePartitionTable(t.Context(), deviceName)
	if enlarged || err == nil || !strings.Contains(err.Error(), "Input/output error") {
		t.Fatalf("EnlargePartitionTable() = %v, %v; want false and sfdisk's own message", enlarged, err)
	}
}

// TestEnlargePartitionTable_HungDriveEndsWithTheCaller pins that a drive that
// does not answer cannot hold up the driver's start.
//
//nolint:paralleltest // gomonkey patches are process-global
func TestEnlargePartitionTable_HungDriveEndsWithTheCaller(t *testing.T) {
	answered := make(chan struct{})
	patches := gomonkey.ApplyFunc(diskfs.Open, func(_ string, _ ...diskfs.OpenOpt) (*disk.Disk, error) {
		<-answered

		return nil, errTableTest
	})
	defer patches.Reset()
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()

	_, err := EnlargePartitionTable(ctx, "nvme9n9")
	close(answered)
	lockDevice("nvme9n9")() // the read left behind has ended
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("EnlargePartitionTable() error = %v, want the caller's deadline", err)
	}
}

// TestLowestFreePartitionNumber_StopsAtTheKernelsHighest pins the other end of
// a 256-entry table: the kernel serves no partition with number 256, so a
// drive is full once 1 to 255 are in use.
//
//nolint:paralleltest // gomonkey patches are process-global
func TestLowestFreePartitionNumber_StopsAtTheKernelsHighest(t *testing.T) {
	imagePath, deviceName := newImageDrive(t, diskfs.SectorSize512)
	patches := patchImageDrive(t, diskfs.SectorSize512, nil)
	_, err := EnlargePartitionTable(t.Context(), deviceName)
	if err != nil {
		t.Fatalf("EnlargePartitionTable: %v", err)
	}
	patches.Reset()

	gptTable := writeNumberedEntries(t, imagePath, numbersUpTo(255, 200))
	got, err := lowestFreePartitionNumber(gptTable, fakeSysfsNumbers(t, numbersUpTo(255, 200)))
	if err != nil || got != 200 {
		t.Fatalf("lowestFreePartitionNumber() = %d, %v with number 200 free, want 200", got, err)
	}
	got, err = lowestFreePartitionNumber(gptTable, fakeSysfsNumbers(t, numbersUpTo(255)))
	if !errors.Is(err, ErrNoFreePartitionNumber) {
		t.Fatalf("lowestFreePartitionNumber() = %d, %v with 1 to 255 in use, want %v", got, err, ErrNoFreePartitionNumber)
	}
}
