// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package goparted //nolint:testpackage // testing unexported functions

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/diskfs/go-diskfs"
	"github.com/diskfs/go-diskfs/backend/file"
	"github.com/diskfs/go-diskfs/disk"
	"github.com/diskfs/go-diskfs/partition/gpt"

	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/pkg/udevsettle"
)

func TestAlignUpSector(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name            string
		sector          uint64
		alignmentSector uint64
		expected        uint64
	}{
		{"already_aligned", 2048, 2048, 2048},
		{"needs_alignment", 2049, 2048, 4096},
		{"zero_sector", 0, 2048, 0},
		{"alignment_of_one", 12345, 1, 12345},
		{"one_before_boundary", 2047, 2048, 2048},
		{"small_alignment", 5, 4, 8},
		{"large_sector", 1000000, 2048, 1001472},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got := alignUpSector(tt.sector, tt.alignmentSector)
			if got != tt.expected {
				t.Fatalf("alignUpSector(%d, %d) = %d, want %d", tt.sector, tt.alignmentSector, got, tt.expected)
			}
		})
	}
}

//nolint:funlen // table-driven test with many cases
func TestCheckGap(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		gapStart      uint64
		gapEnd        uint64
		alignSectors  uint64
		minSectors    uint64
		wantStart     uint64
		wantEnd       uint64
		wantBigEnough bool
	}{
		{
			name:          "gap_large_enough",
			gapStart:      2048,
			gapEnd:        10000,
			alignSectors:  2048,
			minSectors:    4096,
			wantStart:     2048,
			wantEnd:       6143,
			wantBigEnough: true,
		},
		{
			name:          "gap_needs_alignment_still_fits",
			gapStart:      100,
			gapEnd:        10000,
			alignSectors:  2048,
			minSectors:    2048,
			wantStart:     2048,
			wantEnd:       4095,
			wantBigEnough: true,
		},
		{
			name:          "gap_too_small_after_alignment",
			gapStart:      100,
			gapEnd:        2500,
			alignSectors:  2048,
			minSectors:    2048,
			wantStart:     0,
			wantEnd:       0,
			wantBigEnough: false,
		},
		{
			name:          "start_greater_than_end",
			gapStart:      5000,
			gapEnd:        1000,
			alignSectors:  2048,
			minSectors:    100,
			wantStart:     0,
			wantEnd:       0,
			wantBigEnough: false,
		},
		{
			name:          "min_sectors_zero",
			gapStart:      0,
			gapEnd:        10000,
			alignSectors:  2048,
			minSectors:    0,
			wantStart:     0,
			wantEnd:       0,
			wantBigEnough: false,
		},
		{
			name:          "align_sectors_zero",
			gapStart:      0,
			gapEnd:        10000,
			alignSectors:  0,
			minSectors:    100,
			wantStart:     0,
			wantEnd:       0,
			wantBigEnough: false,
		},
		{
			name:          "exact_fit",
			gapStart:      2048,
			gapEnd:        4095,
			alignSectors:  2048,
			minSectors:    2048,
			wantStart:     2048,
			wantEnd:       4095,
			wantBigEnough: true,
		},
		{
			name:          "overflow_required_end",
			gapStart:      math.MaxUint64 - 10,
			gapEnd:        math.MaxUint64,
			alignSectors:  1,
			minSectors:    math.MaxUint64,
			wantStart:     0,
			wantEnd:       0,
			wantBigEnough: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			gotStart, gotEnd, gotOK := checkGap(tt.gapStart, tt.gapEnd, tt.alignSectors, tt.minSectors)
			if gotOK != tt.wantBigEnough {
				t.Fatalf("checkGap() ok = %v, want %v", gotOK, tt.wantBigEnough)
			}
			if gotOK {
				if gotStart != tt.wantStart || gotEnd != tt.wantEnd {
					t.Fatalf("checkGap() = (%d, %d), want (%d, %d)", gotStart, gotEnd, tt.wantStart, tt.wantEnd)
				}
			}
		})
	}
}

func TestGetGapSectors(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		gapStart     uint64
		gapEnd       uint64
		alignSectors uint64
		expected     uint64
	}{
		{"normal_gap", 2048, 6143, 2048, 4096},
		{"start_greater_than_end", 5000, 1000, 2048, 0},
		{"alignment_pushes_past_end", 100, 200, 2048, 0},
		{"no_alignment_needed", 2048, 4095, 2048, 2048},
		{"single_sector_gap_aligned", 2048, 2048, 1, 1},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got := getGapSectors(tt.gapStart, tt.gapEnd, tt.alignSectors)
			if got != tt.expected {
				t.Fatalf("getGapSectors(%d, %d, %d) = %d, want %d",
					tt.gapStart, tt.gapEnd, tt.alignSectors, got, tt.expected)
			}
		})
	}
}

func TestGetSortedPartitions(t *testing.T) {
	t.Parallel()

	t.Run("unsorted_partitions", func(t *testing.T) {
		t.Parallel()

		partitions := []*gpt.Partition{
			{Start: 5000, End: 6000},
			{Start: 1000, End: 2000},
			{Start: 3000, End: 4000},
		}

		sorted := getSortedPartitions(partitions)

		if len(sorted) != 3 {
			t.Fatalf("got %d partitions, want 3", len(sorted))
		}
		if sorted[0].Start != 1000 || sorted[1].Start != 3000 || sorted[2].Start != 5000 {
			t.Fatalf("partitions not sorted: starts = [%d, %d, %d]",
				sorted[0].Start, sorted[1].Start, sorted[2].Start)
		}
	})

	t.Run("original_not_modified", func(t *testing.T) {
		t.Parallel()

		partitions := []*gpt.Partition{
			{Start: 5000, End: 6000},
			{Start: 1000, End: 2000},
		}

		_ = getSortedPartitions(partitions)

		if partitions[0].Start != 5000 {
			t.Fatal("original slice was modified by getSortedPartitions")
		}
	})

	t.Run("empty_slice", func(t *testing.T) {
		t.Parallel()

		sorted := getSortedPartitions(nil)
		if len(sorted) != 0 {
			t.Fatalf("got %d partitions for nil input, want 0", len(sorted))
		}
	})

	t.Run("single_partition", func(t *testing.T) {
		t.Parallel()

		partitions := []*gpt.Partition{{Start: 2048, End: 4095}}
		sorted := getSortedPartitions(partitions)
		if len(sorted) != 1 || sorted[0].Start != 2048 {
			t.Fatal("single partition not returned correctly")
		}
	})
}

func TestIsPartitionTableRereadError(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		err      error
		expected bool
	}{
		{"nil_error", nil, false},
		{"matching_error", errors.New("error: " + partitionTableRereadMsg + ": blah"), true}, //nolint:err113 // test error
		{"unrelated_error", errors.New("disk not found"), false},                             //nolint:err113 // test error
		{"exact_message", errors.New(partitionTableRereadMsg), true},                         //nolint:err113 // test error
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got := isPartitionTableRereadError(tt.err)
			if got != tt.expected {
				t.Fatalf("isPartitionTableRereadError() = %v, want %v", got, tt.expected)
			}
		})
	}
}

// TestCreatePartition_ReturnsPostWipeDeviceInfo pins the contract that
// CreatePartition re-reads the partition AFTER the wipe, so the returned
// DeviceInfo carries the post-wipe (empty) MDUUID rather than a stale MD
// superblock left on reused sectors. A non-empty MDUUID here would get the
// fresh partition skipped by InterleaveMDPartitions / AddPartitionsToMDDevice
// via the IsMeshstorMDUUID + !IsMDUUIDMatch guard, leaving the MD array
// permanently degraded. The re-read runs under the device read lock, so no
// other create's table reread drops the partition node mid-read.
//
//nolint:paralleltest // gomonkey patches are process-global
func TestCreatePartition_ReturnsPostWipeDeviceInfo(t *testing.T) {
	const (
		parentName           = "loop0"
		partitionName        = "loop0p1"
		partitionUUID        = "77777770-f4bc-4070-98ec-64eef6e9f4ad"
		stalePartitionMDUUID = "77777801-4cf8-4c78-a4ca-bc39aaedf312"
	)

	patches := gomonkey.NewPatches()
	defer patches.Reset()

	// createPartitionEntry returns the pre-wipe view (stale MDUUID), mirroring
	// the read inside ensurePartitionVisible that happens before the wipe.
	patches.ApplyFunc(createPartitionEntry,
		func(_ context.Context, _ string, _ string, _ string, _ uint64) (*blkid.DeviceInfo, error) {
			return &blkid.DeviceInfo{
				Name:          partitionName,
				ParentName:    parentName,
				PartitionUUID: partitionUUID,
				MDUUID:        stalePartitionMDUUID,
			}, nil
		})

	reReadCount := 0
	reReadWithoutLock := false
	patches.ApplyFunc(findPartitionByPartitionUUID,
		func(_ context.Context, _ string, _ string) (*blkid.DeviceInfo, error) {
			reReadCount++
			if deviceMutex(parentName).TryLock() {
				reReadWithoutLock = true
				deviceMutex(parentName).Unlock()
			}

			return &blkid.DeviceInfo{
				Name:          partitionName,
				ParentName:    parentName,
				PartitionUUID: partitionUUID,
				MDUUID:        "",
			}, nil
		})

	got, err := CreatePartition(context.Background(), parentName, partitionUUID, partitionName, 16*1024*1024)
	if err != nil {
		t.Fatalf("CreatePartition: %v", err)
	}
	if got == nil {
		t.Fatal("CreatePartition returned nil DeviceInfo")
	}
	if got.MDUUID != "" {
		t.Errorf("returned DeviceInfo carries pre-wipe MDUUID %q; want empty (post-wipe re-read)", got.MDUUID)
	}
	if reReadCount != 1 {
		t.Errorf("post-wipe re-read count = %d; want 1", reReadCount)
	}
	if reReadWithoutLock {
		t.Error("the post-wipe re-read ran without the device read lock; a concurrent create's table reread can drop the new partition's node mid-read")
	}
}

// TestEnsurePartitionVisible_WipesAndReturnsLocated pins that the under-lock
// phase only locates the new partition and wipes its superblock: zeroing the
// body is the zeroing worker's job, outside the device lock, so nothing long
// runs under the write lock.
//
//nolint:paralleltest // gomonkey patches are process-global
func TestEnsurePartitionVisible_WipesAndReturnsLocated(t *testing.T) {
	const (
		parentName    = "loop0"
		partitionName = "loop0p1"
		partitionUUID = "77777770-f4bc-4070-98ec-64eef6e9f4ad"
	)

	patches := gomonkey.NewPatches()
	defer patches.Reset()

	patches.ApplyFunc(ProbeDevice, func(_ context.Context, _ string) error { return nil })
	patches.ApplyFunc(UdevSettle, func(_ context.Context) error { return nil })
	patches.ApplyFunc(os.Stat, func(_ string) (os.FileInfo, error) { return nil, nil }) //nolint:nilnil // caller only checks err

	zeroSuperblockCalled := false
	patches.ApplyFunc(ZeroSuperblock, func(_ context.Context, _ string, _ string) error {
		zeroSuperblockCalled = true

		return nil
	})
	locateCount := 0
	patches.ApplyFunc(findPartitionByPartitionUUID,
		func(_ context.Context, _ string, _ string) (*blkid.DeviceInfo, error) {
			locateCount++

			return &blkid.DeviceInfo{Name: partitionName, ParentName: parentName, PartitionUUID: partitionUUID}, nil
		})

	got, err := ensurePartitionVisible(context.Background(), parentName, partitionUUID)
	if err != nil {
		t.Fatalf("ensurePartitionVisible: %v", err)
	}
	if got == nil || got.Name != partitionName {
		t.Fatalf("ensurePartitionVisible returned %+v; want partition %q", got, partitionName)
	}
	if !zeroSuperblockCalled {
		t.Error("ensurePartitionVisible did not call ZeroSuperblock")
	}
	if locateCount != 1 {
		t.Errorf("ensurePartitionVisible located the partition %d times; want 1", locateCount)
	}
}

// TestEnsurePartitionVisible_GivesUpByWallClock pins that a partition that
// never shows up holds the device write lock for partitionVisibleTimeout, not
// for every retry: with a busy udev queue each round waits out the settle, and
// a hundred such rounds kept the drive locked for over a quarter of an hour.
//
//nolint:paralleltest // gomonkey patches are process-global
func TestEnsurePartitionVisible_GivesUpByWallClock(t *testing.T) {
	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)

	rounds := 0
	patches.ApplyFunc(ProbeDevice, func(_ context.Context, _ string) error {
		rounds++

		return nil
	})
	patches.ApplyFunc(UdevSettle, func(_ context.Context) error {
		time.Sleep(20 * time.Millisecond)

		return nil
	})
	patches.ApplyFunc(findPartitionByPartitionUUID, func(_ context.Context, _ string, _ string) (*blkid.DeviceInfo, error) {
		return nil, ErrPartitionNotFound
	})

	original := partitionVisibleTimeout
	partitionVisibleTimeout = 150 * time.Millisecond
	t.Cleanup(func() { partitionVisibleTimeout = original })

	start := time.Now()
	_, err := ensurePartitionVisible(context.Background(), "loop0", "77777770-f4bc-4070-98ec-64eef6e9f4ad")
	elapsed := time.Since(start)

	if !errors.Is(err, ErrPartitionNotFound) {
		t.Fatalf("expected ErrPartitionNotFound, got %v", err)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("ensurePartitionVisible ran %v over %d rounds, exceeding the wall-clock bound", elapsed, rounds)
	}
}

// TestEnsurePartitionVisible_ReprobesOnceWhenBoundIsSpent pins that the bound
// never skips the first reprobe: the table already holds the new entry, and
// until a reprobe the kernel does not know it.
//
//nolint:paralleltest // gomonkey patches are process-global
func TestEnsurePartitionVisible_ReprobesOnceWhenBoundIsSpent(t *testing.T) {
	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)

	rounds := 0
	patches.ApplyFunc(ProbeDevice, func(_ context.Context, _ string) error {
		rounds++

		return nil
	})
	patches.ApplyFunc(UdevSettle, func(_ context.Context) error { return nil })
	patches.ApplyFunc(findPartitionByPartitionUUID, func(_ context.Context, _ string, _ string) (*blkid.DeviceInfo, error) {
		return nil, ErrPartitionNotFound
	})

	original := partitionVisibleTimeout
	partitionVisibleTimeout = 0
	t.Cleanup(func() { partitionVisibleTimeout = original })

	_, err := ensurePartitionVisible(context.Background(), "loop0", "77777770-f4bc-4070-98ec-64eef6e9f4ad")

	if !errors.Is(err, ErrPartitionNotFound) {
		t.Fatalf("expected ErrPartitionNotFound, got %v", err)
	}
	if rounds != 1 {
		t.Fatalf("ensurePartitionVisible reprobed %d times with the bound spent; want 1", rounds)
	}
}

// A case named after a volume holds the size of that volume's md array. The
// md array is a little smaller than the volume, because md keeps its own
// metadata at the start of every partition: a 2Gi volume has 2045 MiB at
// stripeWidth 1 and 2044 MiB at stripeWidth 2.
//
// Every size runs at stripeWidth 1 and 3: the number of allocation groups and
// the log size must be the same at both.
//
//nolint:funlen // table-driven test with many cases
func TestBuildDynamicOpts(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		deviceSizeMiB uint64
		wantAGCount   string
		wantLogSize   string
	}{
		{"size unknown", 0, "agcount=4", "size=64m"},
		{"300 MiB, the smallest XFS accepts", 300, "agcount=4", "size=64m"},
		{"512Mi volume", 510, "agcount=7", "size=64m"},
		{"1Gi volume", 1022, "agcount=14", "size=64m"},
		{"2Gi volume, stripeWidth 2", 2044, "agcount=16", "size=102m"},
		{"2Gi volume, stripeWidth 1", 2045, "agcount=16", "size=102m"},
		{"last size with 16 groups", 3839, "agcount=16", "size=191m"},
		{"first size with 32 groups", 3840, "agcount=32", "size=112m"},
		{"4Gi volume, stripeWidth 2", 4090, "agcount=32", "size=119m"},
		{"4Gi volume, stripeWidth 1", 4091, "agcount=32", "size=119m"},
		{"8Gi volume", 8182, "agcount=32", "size=247m"},
		{"16Gi volume", 16366, "agcount=32", "size=503m"},
		{"32Gi volume", 32734, "agcount=32", "size=512m"},
		{"64Gi volume", 65470, "agcount=32", "size=512m"},
		{"1Ti volume", 1048060, "agcount=32", "size=512m"},
		{"just under 32 TiB, 32 groups of almost 1 TiB", 32*1024*1024 - 516, "agcount=32", "size=512m"},
		{"just under 40 TiB, a group is at most 1 TiB", 40*1024*1024 - 516, "agcount=40", "size=512m"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			gotData, gotLog := buildDynamicOpts(1, tt.deviceSizeMiB*1024*1024)
			wantData := []string{tt.wantAGCount}
			wantLog := []string{"internal", "version=2", "lazy-count=1", tt.wantLogSize}
			if !reflect.DeepEqual(gotData, wantData) || !reflect.DeepEqual(gotLog, wantLog) {
				t.Errorf("stripeWidth 1: got -d %v -l %v, want -d %v -l %v", gotData, gotLog, wantData, wantLog)
			}

			gotData, gotLog = buildDynamicOpts(3, tt.deviceSizeMiB*1024*1024)
			wantData = []string{"su=64k", "sw=3", tt.wantAGCount}
			wantLog = []string{"internal", "version=2", "lazy-count=1", "su=4096", tt.wantLogSize}
			if !reflect.DeepEqual(gotData, wantData) || !reflect.DeepEqual(gotLog, wantLog) {
				t.Errorf("stripeWidth 3: got -d %v -l %v, want -d %v -l %v", gotData, gotLog, wantData, wantLog)
			}
		})
	}
}

// xfsImage makes a sparse file big enough for mkfs.xfs and returns the name
// FormatXFS resolves to it (the name climbs out of /dev) and its path.
func xfsImage(t *testing.T) (string, string) {
	t.Helper()
	for _, tool := range []string{"mkfs.xfs", "xfs_db"} {
		_, err := exec.LookPath(tool)
		if err != nil {
			t.Skipf("%s is not installed: %v", tool, err)
		}
	}
	imagePath := filepath.Join(t.TempDir(), "xfs-image")
	err := os.WriteFile(imagePath, nil, 0o600)
	if err != nil {
		t.Fatalf("create image: %v", err)
	}
	err = os.Truncate(imagePath, 512*1024*1024)
	if err != nil {
		t.Fatalf("size image: %v", err)
	}

	return ".." + imagePath, imagePath
}

func runXFSTool(t *testing.T, name string, args ...string) string {
	t.Helper()
	output, err := exec.CommandContext(t.Context(), name, args...).CombinedOutput() //nolint:gosec // xfsprogs on the test's own image
	if err != nil {
		t.Fatalf("%s %v: %v: %s", name, args, err, output)
	}

	return strings.TrimSpace(string(output))
}

// FormatXFS must leave the filesystem a volume already carries alone: NodeStage
// formats whenever spec.formattedAt is unset, and a CR that lost the field (a
// restore, a lossy writer) would otherwise run mkfs.xfs -f over its data.
// Whatever never held the volume's data is still formatted: a blank device,
// another filesystem's stale signature, or an interrupted mkfs.xfs, which the
// kernel refuses to mount.
//
//nolint:paralleltest // runs mkfs.xfs on a file image
func TestFormatXFS_KeepsOnlyTheVolumesOwnFilesystem(t *testing.T) {
	const (
		fsUUID      = "77777901-6223-44a4-9b2a-07d927c803a7"
		otherFSUUID = "77777901-ba5e-44a4-9b2a-07d927c803a7"
		dataLabel   = "userdata"
	)
	tests := []struct {
		name           string
		existingFSUUID string
		interruptMkfs  bool
		wantFormatted  bool
	}{
		{"own filesystem is kept", fsUUID, false, false},
		{"interrupted mkfs is redone", fsUUID, true, true},
		{"another filesystem is overwritten", otherFSUUID, false, true},
		{"blank device is formatted", "", false, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			deviceName, imagePath := xfsImage(t)
			if tt.existingFSUUID != "" {
				runXFSTool(t, "mkfs.xfs", "-q", "-f", "-L", dataLabel, "-m", "uuid="+tt.existingFSUUID, imagePath)
			}
			if tt.interruptMkfs {
				runXFSTool(t, "xfs_db", "-x", "-c", "sb 0", "-c", "write inprogress 1", imagePath)
			}

			formatted, err := FormatXFS(t.Context(), deviceName, fsUUID, 1)
			if err != nil {
				t.Fatalf("FormatXFS: %v", err)
			}
			if formatted != tt.wantFormatted {
				t.Fatalf("FormatXFS formatted = %t, want %t", formatted, tt.wantFormatted)
			}

			wantLabel := dataLabel
			if tt.wantFormatted {
				wantLabel = ""
			}
			got := runXFSTool(t, "xfs_db", "-r", "-c", "label", "-c", "uuid", "-c", "sb 0", "-c", "print inprogress", imagePath)
			want := fmt.Sprintf("label = %q\nUUID = %s\ninprogress = 0", wantLabel, fsUUID)
			if got != want {
				t.Fatalf("superblock after FormatXFS:\n%s\nwant:\n%s", got, want)
			}
		})
	}
}

// The real mkfs.xfs must accept what buildDynamicOpts asks for. Its log needs
// 64 MiB and must fit inside one allocation group; when the groups are too
// small for that, mkfs.xfs fails and the volume's pod never starts. The sizes
// are round ones, the md arrays of round volumes (a little smaller than the
// volume), and the steps of the rule.
//
//nolint:paralleltest // gomonkey patches are process-global
func TestFormatXFS_FormatsSmallVolumes(t *testing.T) {
	const (
		fsUUID        = "77777904-6223-44a4-9b2a-07d927c803a7"
		mib    uint64 = 1024 * 1024
	)
	for _, stripeWidth := range []int{1, 2, 3, 8} {
		for _, deviceSize := range []uint64{
			301 * mib, 476 * mib, 510 * mib, 512 * mib, // just above the 300 MiB that XFS needs; 500 MB; a 512Mi volume; 512 MiB
			1022 * mib, 1024 * mib, 1024*mib + mib/2, // a 1Gi volume; 1 GiB; not a whole number of MiB
			2044 * mib, 2048 * mib, 2049 * mib, // a 2Gi volume; 2 GiB; just above
			3839 * mib, 3840 * mib, // the step from 16 to 32 allocation groups
			4090 * mib, 4096 * mib, // a 4Gi volume; 4 GiB
		} {
			t.Run(fmt.Sprintf("stripeWidth %d, %d KiB", stripeWidth, deviceSize/1024), func(t *testing.T) {
				deviceName, imagePath := xfsImage(t)
				err := os.Truncate(imagePath, int64(deviceSize)) //nolint:gosec // a few GiB
				if err != nil {
					t.Fatalf("size image: %v", err)
				}
				patches := gomonkey.ApplyFunc(blkid.GetDeviceSize, func(string) uint64 { return deviceSize })
				defer patches.Reset()

				formatted, err := FormatXFS(t.Context(), deviceName, fsUUID, stripeWidth)
				if err != nil {
					t.Fatalf("FormatXFS: %v", err)
				}
				if !formatted {
					t.Fatal("FormatXFS left a blank device unformatted")
				}
			})
		}
	}
}

// TestFormatXFS_PassesNoDiscard pins -K: the array is built from zeroed
// members, and on drives whose deallocated blocks need not read zero a
// whole-device discard could make mirror copies differ again.
//
//nolint:paralleltest // gomonkey patches are process-global
func TestFormatXFS_PassesNoDiscard(t *testing.T) {
	var gotArgv []string
	patches := gomonkey.ApplyFunc(exec.CommandContext, func(_ context.Context, name string, args ...string) *exec.Cmd {
		gotArgv = append([]string{name}, args...)

		return exec.Command("true") //nolint:noctx // test double; exec.CommandContext is the patched target
	})
	defer patches.Reset()
	patches.ApplyFunc(blkid.GetXFSUUID, func(context.Context, string) (string, error) { return "", nil })

	_, err := FormatXFS(context.Background(), "ms-test-nonexistent", "77777770-f4bc-4070-98ec-64eef6e9f4ad", 1)
	if err != nil {
		t.Fatalf("FormatXFS: %v", err)
	}

	want := []string{"mkfs.xfs", "-f", "-K"}
	if len(gotArgv) < len(want) || !reflect.DeepEqual(gotArgv[:len(want)], want) {
		t.Fatalf("argv = %v; want it to start with %v", gotArgv, want)
	}
}

// TestFormatXFS_TurnsOffNewerFeatures pins the features FormatXFS names as off.
// The superblock cannot show it: some builds of mkfs.xfs leave them off by
// default, and the one in the driver image turns them on.
//
//nolint:paralleltest // gomonkey patches are process-global
func TestFormatXFS_TurnsOffNewerFeatures(t *testing.T) {
	var gotArgv []string
	patches := gomonkey.ApplyFunc(exec.CommandContext, func(_ context.Context, name string, args ...string) *exec.Cmd {
		gotArgv = append([]string{name}, args...)

		return exec.Command("true") //nolint:noctx // test double; exec.CommandContext is the patched target
	})
	defer patches.Reset()
	patches.ApplyFunc(blkid.GetXFSUUID, func(context.Context, string) (string, error) { return "", nil })

	_, err := FormatXFS(context.Background(), "ms-test-nonexistent", "77777770-f4bc-4070-98ec-64eef6e9f4ad", 1)
	if err != nil {
		t.Fatalf("FormatXFS: %v", err)
	}

	gotOptions := strings.Split(strings.Join(gotArgv, ","), ",")
	for _, want := range []string{"metadir=0", "exchange=0", "parent=0"} {
		if !slices.Contains(gotOptions, want) {
			t.Errorf("argv = %v; want %s in it", gotArgv, want)
		}
	}
}

// TestZeroSuperblock_FlushesPartitionBeforeWipe pins the order: the partition's
// own page cache is dropped before wipefs and mdadm read it, so a page cached
// while nvmet or md held the partition cannot hide a superblock from them.
//
//nolint:paralleltest // gomonkey patches are process-global
func TestZeroSuperblock_FlushesPartitionBeforeWipe(t *testing.T) {
	var gotCommands [][]string
	patches := gomonkey.ApplyFunc(exec.CommandContext, func(_ context.Context, name string, args ...string) *exec.Cmd {
		gotCommands = append(gotCommands, append([]string{name}, args...))

		return exec.Command("true") //nolint:noctx // test double; exec.CommandContext is the patched target
	})
	defer patches.Reset()

	err := ZeroSuperblock(context.Background(), "nvme0n1p3", "nvme0n1")
	if err != nil {
		t.Fatalf("ZeroSuperblock: %v", err)
	}

	want := [][]string{
		{"blockdev", "--flushbufs", "/dev/nvme0n1p3"},
		{"wipefs", "--all", "/dev/nvme0n1p3"},
		{"mdadm", "--zero-superblock", "/dev/nvme0n1p3"},
		{"blockdev", "--flushbufs", "/dev/nvme0n1"},
	}
	if !reflect.DeepEqual(gotCommands, want) {
		t.Fatalf("commands = %v; want %v", gotCommands, want)
	}
}

//nolint:paralleltest // gomonkey patches process-global symbols
func TestWaitForMDDevice_TimesOutByWallClock(t *testing.T) {
	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	// Settle always succeeds; the device node never appears (nonexistent name),
	// so os.Stat fails naturally — no stdlib patching needed.
	patches.ApplyFunc(UdevSettle, func(_ context.Context) error { return nil })

	original := waitForMDDeviceTimeout
	waitForMDDeviceTimeout = 50 * time.Millisecond
	t.Cleanup(func() { waitForMDDeviceTimeout = original })

	start := time.Now()
	err := WaitForMDDevice(context.Background(), "ms-test-nonexistent-deadbeef")
	elapsed := time.Since(start)

	if !errors.Is(err, ErrMDDeviceNotFound) {
		t.Fatalf("expected ErrMDDeviceNotFound, got %v", err)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("WaitForMDDevice ran %v, exceeding the wall-clock bound", elapsed)
	}
}

// TestUdevSettle_BoundsSettleWithoutUdevadm checks UdevSettle waits through
// udevsettle.Settle for at most 10 s and runs no udevadm: the node image's
// eudev udevadm never gets an answer from the host's systemd-udevd.
//
//nolint:paralleltest // gomonkey patches are process-global; t.Setenv
func TestUdevSettle_BoundsSettleWithoutUdevadm(t *testing.T) {
	t.Setenv("PATH", t.TempDir())

	var deadline time.Time
	patches := gomonkey.ApplyFunc(udevsettle.Settle, func(ctx context.Context) error {
		deadline, _ = ctx.Deadline()

		return nil
	})
	defer patches.Reset()

	start := time.Now()
	err := UdevSettle(context.Background())
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("UdevSettle: %v", err)
	}
	bound := deadline.Sub(start)
	if bound <= 0 || bound > 10*time.Second+elapsed {
		t.Fatalf("udevsettle.Settle deadline %v after the call, want within 10 s", bound)
	}
}

// TestUdevSettle_CarriesOnWhenUdevDoesNotSettle checks a host udev queue that
// stays busy past the bound does not fail the caller: its on-disk change has
// already happened by the time it settles.
//
//nolint:paralleltest // gomonkey patches are process-global
func TestUdevSettle_CarriesOnWhenUdevDoesNotSettle(t *testing.T) {
	patches := gomonkey.ApplyFunc(udevsettle.Settle, func(_ context.Context) error {
		return fmt.Errorf("udev queue not empty: %w", context.DeadlineExceeded)
	})
	defer patches.Reset()

	err := UdevSettle(context.Background())
	if err != nil {
		t.Fatalf("UdevSettle: %v, want nil", err)
	}
}

// TestUdevSettle_ReturnsCallerCancellation checks the caller's own end still
// stops it: a cancelled NodeStage must not carry on to the next step.
//
//nolint:paralleltest // gomonkey patches are process-global
func TestUdevSettle_ReturnsCallerCancellation(t *testing.T) {
	patches := gomonkey.ApplyFunc(udevsettle.Settle, func(ctx context.Context) error {
		return fmt.Errorf("connect to udevd: %w", ctx.Err())
	})
	defer patches.Reset()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := UdevSettle(ctx)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("UdevSettle: %v, want context.Canceled", err)
	}
}

// TestErrPartitionNotFound_ClaimsNoWaitTime pins that the error names no
// duration: GrowPartition returns it from one table lookup, a single scan miss
// returns it, and the wait for a new partition ends after a varying time.
func TestErrPartitionNotFound_ClaimsNoWaitTime(t *testing.T) {
	t.Parallel()

	if strings.Contains(ErrPartitionNotFound.Error(), "second") {
		t.Fatalf("ErrPartitionNotFound claims a wait time: %q", ErrPartitionNotFound)
	}
}

// TestGetBiggestGap_DriveThatDoesNotAnswerReportsUnknownFreeSpace checks a
// drive whose partition table read hangs gives -1 (free space unknown) and no
// error within the bound, so the heartbeat that reads it is not held until the
// kernel fails it.
//
//nolint:paralleltest // gomonkey patches are process-global
func TestGetBiggestGap_DriveThatDoesNotAnswerReportsUnknownFreeSpace(t *testing.T) {
	release := make(chan struct{})
	patches := gomonkey.ApplyFunc(diskfs.Open, func(_ string, _ ...diskfs.OpenOpt) (*disk.Disk, error) {
		<-release

		return nil, os.ErrDeadlineExceeded
	})
	t.Cleanup(patches.Reset)
	t.Cleanup(func() { close(release) })

	original := biggestGapTimeout
	biggestGapTimeout = 100 * time.Millisecond
	t.Cleanup(func() { biggestGapTimeout = original })

	type gapResult struct {
		gapBytes int64
		err      error
	}
	results := make(chan gapResult, 1)
	go func() {
		gapBytes, err := GetBiggestGap("hung-test-drive")
		results <- gapResult{gapBytes, err}
	}()

	select {
	case result := <-results:
		if result.gapBytes != -1 || result.err != nil {
			t.Fatalf("GetBiggestGap = %d, %v; want -1, nil", result.gapBytes, result.err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("GetBiggestGap still waits on a drive that does not answer")
	}
}

// TestGetBiggestGap_ReturnsReadErrorInTime checks a read that fails before the
// bound still returns its error: only a read that does not end is turned into
// no free space.
//
//nolint:paralleltest // gomonkey patches are process-global
func TestGetBiggestGap_ReturnsReadErrorInTime(t *testing.T) {
	patches := gomonkey.ApplyFunc(diskfs.Open, func(_ string, _ ...diskfs.OpenOpt) (*disk.Disk, error) {
		return nil, os.ErrPermission
	})
	t.Cleanup(patches.Reset)

	_, err := GetBiggestGap("failing-test-drive")
	if !errors.Is(err, os.ErrPermission) {
		t.Fatalf("GetBiggestGap error = %v, want %v", err, os.ErrPermission)
	}
}

// TestGetBiggestGap_ClosesTheDiskWhenTheTableDoesNotRead checks a failed table
// read closes the disk it opened instead of leaving the handle to the garbage
// collector.
//
//nolint:paralleltest // gomonkey patches are process-global
func TestGetBiggestGap_ClosesTheDiskWhenTheTableDoesNotRead(t *testing.T) {
	imagePath := filepath.Join(t.TempDir(), "blank.img")
	err := os.WriteFile(imagePath, make([]byte, 1<<20), 0o600)
	if err != nil {
		t.Fatalf("write blank image: %v", err)
	}
	imageFile, err := os.Open(imagePath) //nolint:gosec // a test image under the test's own directory
	if err != nil {
		t.Fatalf("open blank image: %v", err)
	}
	t.Cleanup(func() { _ = imageFile.Close() })
	patches := gomonkey.ApplyFunc(diskfs.Open, func(_ string, opts ...diskfs.OpenOpt) (*disk.Disk, error) {
		return diskfs.OpenBackend(file.New(imageFile, true), opts...)
	})
	t.Cleanup(patches.Reset)

	_, err = GetBiggestGap("blank-test-drive")
	if !errors.Is(err, ErrDiskNotGPT) {
		t.Fatalf("GetBiggestGap error = %v, want %v", err, ErrDiskNotGPT)
	}
	_, err = imageFile.Stat()
	if !errors.Is(err, os.ErrClosed) {
		t.Fatalf("the disk is still open after a failed table read (Stat error = %v)", err)
	}
}

// TestPartitionTableWriters_CloseTheDiskWhenTheTableDoesNotRead checks each
// table writer closes the disk it opened when the table does not read, under
// its drive lock, instead of leaving the handle to the garbage collector.
//
//nolint:paralleltest // gomonkey patches are process-global
func TestPartitionTableWriters_CloseTheDiskWhenTheTableDoesNotRead(t *testing.T) {
	const partitionUUID = "77777770-f4bc-4070-98ec-64eef6e9f4ad"
	writers := map[string]func() error{
		"createPartitionEntry": func() error {
			_, err := createPartitionEntry(context.Background(), "blank-test-drive", partitionUUID, "blank-test", 1<<20)

			return err
		},
		"RemovePartition": func() error {
			return RemovePartition(context.Background(), &blkid.DeviceInfo{Name: "blank-test-drive1", ParentName: "blank-test-drive", PartitionUUID: partitionUUID})
		},
		"GrowPartition": func() error {
			return GrowPartition(context.Background(), "blank-test-drive", partitionUUID, 2<<20)
		},
	}
	for name, write := range writers {
		t.Run(name, func(t *testing.T) {
			imagePath := filepath.Join(t.TempDir(), "blank.img")
			err := os.WriteFile(imagePath, make([]byte, 1<<20), 0o600)
			if err != nil {
				t.Fatalf("write blank image: %v", err)
			}
			imageFile, err := os.OpenFile(imagePath, os.O_RDWR, 0) //nolint:gosec // a test image under the test's own directory
			if err != nil {
				t.Fatalf("open blank image: %v", err)
			}
			t.Cleanup(func() { _ = imageFile.Close() })
			patches := gomonkey.ApplyFunc(diskfs.Open, func(_ string, opts ...diskfs.OpenOpt) (*disk.Disk, error) {
				return diskfs.OpenBackend(file.New(imageFile, false), opts...)
			})
			patches.ApplyFunc(blkid.GetDeviceHolders, func(_ string, _ bool) []string {
				return nil
			})
			patches.ApplyFunc(ZeroSuperblock, func(_ context.Context, _ string, _ string) error {
				return nil
			})
			t.Cleanup(patches.Reset)

			err = write()
			if err == nil {
				t.Fatalf("%s on a disk without a partition table returned no error", name)
			}
			_, err = imageFile.Stat()
			if !errors.Is(err, os.ErrClosed) {
				t.Fatalf("%s left the disk open after a failed table read (Stat error = %v)", name, err)
			}
		})
	}
}
