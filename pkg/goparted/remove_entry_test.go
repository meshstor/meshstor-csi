// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package goparted //nolint:testpackage // testing unexported functions

import (
	"bytes"
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/diskfs/go-diskfs"
	"github.com/diskfs/go-diskfs/backend/file"
	"github.com/diskfs/go-diskfs/disk"
	"github.com/diskfs/go-diskfs/partition/gpt"

	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

const (
	removedPartitionName = "nvme0n1p1"
	// removedEntryStart is where the test's entry begins, in the drive's
	// logical sectors.
	removedEntryStart = 4096
)

// writeRemovedEntry gives the image drive the one entry the test removes.
func writeRemovedEntry(t *testing.T, imagePath string) {
	t.Helper()

	image, gptTable := openGPT(t, imagePath, diskfs.ReadWrite)
	gptTable.Partitions = append(gptTable.Partitions, &gpt.Partition{
		Start: removedEntryStart,
		End:   removedEntryStart + 2047,
		Type:  gpt.LinuxRAID,
		Name:  "pvc-test-1",
		GUID:  testPartitionUUID,
		Index: 1,
	})
	err := errors.Join(image.Partition(gptTable), image.Close())
	if err != nil {
		t.Fatalf("write the entry: %v", err)
	}
}

// openWithSectorSize makes go-diskfs open the image the way a drive of that
// sector size opens: only a block device reports its sector size.
func openWithSectorSize(patches *gomonkey.Patches, sectorSize diskfs.SectorSize) {
	patches.ApplyFunc(diskfs.Open, func(path string, _ ...diskfs.OpenOpt) (*disk.Disk, error) {
		storage, err := file.OpenFromPath(path, false)
		if err != nil {
			return nil, err
		}

		return diskfs.OpenBackend(storage, diskfs.WithSectorSize(sectorSize))
	})
}

// TestRemovePartition_WipesOnlyWhatIsStillItsEntry pins the check between the
// caller's device name and the wipe. A partition number, and with it a device
// name, goes to the next new partition as soon as it is free, and the caller
// read the name before it took the drive lock. So the wipe runs only while the
// kernel's partition of that name begins where the entry with the caller's
// partition UUID begins; otherwise nothing is wiped and nothing is written.
//
//nolint:paralleltest,funlen // gomonkey patches are process-global; one table of cases
func TestRemovePartition_WipesOnlyWhatIsStillItsEntry(t *testing.T) {
	const otherPartitionUUID = "77777770-0000-4070-98ec-64eef6e9f4ad"
	tests := []struct {
		name           string
		sectorSize     diskfs.SectorSize
		removedUUID    string
		kernelStart    uint64 // where the kernel starts the named partition, in 512-byte sectors
		kernelStartErr error
		wantErr        error
		wantWipe       bool
	}{
		{name: "the name still is the entry", sectorSize: diskfs.SectorSize512, removedUUID: testPartitionUUID, kernelStart: removedEntryStart, wantWipe: true},
		{
			name: "the name still is the entry on a 4096-byte-sector drive", sectorSize: diskfs.SectorSize4k, removedUUID: testPartitionUUID, kernelStart: removedEntryStart * 8,
			wantWipe: true,
		},
		{
			name: "a 4096-byte-sector entry is not compared in 512-byte sectors", sectorSize: diskfs.SectorSize4k, removedUUID: testPartitionUUID, kernelStart: removedEntryStart,
			wantErr: ErrPartitionNameStale,
		},
		{
			name: "the name now belongs to a partition that starts elsewhere", sectorSize: diskfs.SectorSize512, removedUUID: testPartitionUUID, kernelStart: removedEntryStart + 2048,
			wantErr: ErrPartitionNameStale,
		},
		{
			name: "the kernel serves no partition of that name", sectorSize: diskfs.SectorSize512, removedUUID: testPartitionUUID, kernelStartErr: os.ErrNotExist,
			wantErr: ErrPartitionNameStale,
		},
		{name: "the entry is gone and the name is another partition's", sectorSize: diskfs.SectorSize512, removedUUID: otherPartitionUUID, kernelStart: removedEntryStart},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			imagePath, deviceName := newImageDrive(t, tt.sectorSize)

			patches := gomonkey.NewPatches()
			defer patches.Reset()

			openWithSectorSize(patches, tt.sectorSize)
			writeRemovedEntry(t, imagePath)
			before := readImage(t, imagePath)

			patches.ApplyFunc(blkid.GetDeviceHolders, func(_ string, _ bool) []string {
				return nil
			})
			var startPath string
			patches.ApplyFunc(readSysfsSectors, func(path string) (uint64, error) {
				startPath = path

				return tt.kernelStart, tt.kernelStartErr
			})
			var wipedNames []string
			entryExistedDuringWipe := false
			patches.ApplyFunc(ZeroSuperblock, func(_ context.Context, partitionName string, _ string) error {
				wipedNames = append(wipedNames, partitionName)
				entryExistedDuringWipe = findGPTEntry(t, imagePath, testPartitionUUID) != nil

				return nil
			})
			reprobes := 0
			patches.ApplyFunc(ProbeDevice, func(_ context.Context, _ string) error {
				reprobes++

				return nil
			})
			patches.ApplyFunc(UdevSettle, func(_ context.Context) error {
				return nil
			})

			err := RemovePartition(context.Background(), &blkid.DeviceInfo{Name: removedPartitionName, ParentName: deviceName, PartitionUUID: tt.removedUUID})
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("RemovePartition error = %v, want %v", err, tt.wantErr)
			}
			// A refused removal leaves the kernel alone; every other one ends
			// with the kernel reading the table again.
			wantReprobes := 1
			if tt.wantErr != nil {
				wantReprobes = 0
			}
			if reprobes != wantReprobes {
				t.Fatalf("reprobed %d times, want %d", reprobes, wantReprobes)
			}
			entryLeft := findGPTEntry(t, imagePath, testPartitionUUID) != nil
			if !tt.wantWipe {
				if len(wipedNames) != 0 || !entryLeft || !bytes.Equal(readImage(t, imagePath), before) {
					t.Fatalf("wiped %v, entry left = %v: want no wipe and an unchanged drive", wipedNames, entryLeft)
				}

				return
			}
			if len(wipedNames) != 1 || wipedNames[0] != removedPartitionName || entryLeft {
				t.Fatalf("wiped %v, entry left = %v: want one wipe of %s and no entry", wipedNames, entryLeft, removedPartitionName)
			}
			if !entryExistedDuringWipe {
				t.Fatal("the entry was removed before the partition was wiped: a crash in between leaves signatures on free sectors")
			}
			if !strings.HasSuffix(startPath, "/"+removedPartitionName+"/start") {
				t.Fatalf("the name was checked against %q, want the start of %s under its drive", startPath, removedPartitionName)
			}
		})
	}
}

// TestRemovePartition_DiskWithoutGPTStillLosesTheSuperblock pins what the
// reconciler relies on when it gives up a partition because of ErrDiskNotGPT:
// the partition is wiped first, so it does not come back with a superblock
// once the main table is rebuilt from its backup. A wipe that fails is not
// reported as ErrDiskNotGPT, so the partition is not given up.
//
//nolint:paralleltest // gomonkey patches are process-global
func TestRemovePartition_DiskWithoutGPTStillLosesTheSuperblock(t *testing.T) {
	errWipeFailed := errors.New("wipe failed") //nolint:err113 // test error
	for wipeErr, wantErr := range map[error]error{nil: ErrDiskNotGPT, errWipeFailed: errWipeFailed} {
		imagePath, deviceName := newImageDrive(t, diskfs.SectorSize512)
		writeRemovedEntry(t, imagePath)
		// The main header is damaged, the protective MBR in front of it is not.
		image, err := os.OpenFile(imagePath, os.O_WRONLY, 0) //nolint:gosec // a test image under the test's own directory
		if err != nil {
			t.Fatalf("open the disk image: %v", err)
		}
		_, err = image.WriteAt(make([]byte, diskfs.SectorSize512), int64(diskfs.SectorSize512))
		err = errors.Join(err, image.Close())
		if err != nil {
			t.Fatalf("damage the GPT header: %v", err)
		}
		before := readImage(t, imagePath)

		patches := gomonkey.NewPatches()
		patches.ApplyFunc(blkid.GetDeviceHolders, func(_ string, _ bool) []string {
			return nil
		})
		var wipedNames []string
		patches.ApplyFunc(ZeroSuperblock, func(_ context.Context, partitionName string, _ string) error {
			wipedNames = append(wipedNames, partitionName)

			return wipeErr
		})
		err = RemovePartition(context.Background(), &blkid.DeviceInfo{Name: removedPartitionName, ParentName: deviceName, PartitionUUID: testPartitionUUID})
		patches.Reset()

		if len(wipedNames) != 1 || wipedNames[0] != removedPartitionName {
			t.Fatalf("wiped %v, want %s", wipedNames, removedPartitionName)
		}
		if !errors.Is(err, wantErr) || (wipeErr != nil && errors.Is(err, ErrDiskNotGPT)) {
			t.Fatalf("RemovePartition error = %v after a wipe that returned %v, want %v", err, wipeErr, wantErr)
		}
		if !bytes.Equal(readImage(t, imagePath), before) {
			t.Fatal("the removal wrote to a disk without a readable GPT")
		}
	}
}
