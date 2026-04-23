// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package goparted //nolint:testpackage // testing unexported functions

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"strings"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/diskfs/go-diskfs/partition/gpt"

	"github.com/meshstor/meshstor-csi/pkg/blkid"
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

// TestEnsurePartitionDevNode_ReturnsPostWipeDeviceInfo pins the contract that
// the DeviceInfo returned by ensurePartitionDevNode reflects the partition's
// state *after* ZeroSuperblock has run, not before. Without this guarantee, a
// freshly-created local partition that happened to land on disk sectors
// carrying a stale MD superblock would surface to callers with a non-empty
// MDUUID and be skipped by InterleaveMDPartitions / AddPartitionsToMDDevice
// via IsMDUUIDMismatch, leaving the MD array permanently degraded.
//
//nolint:paralleltest // gomonkey patches are process-global
func TestEnsurePartitionDevNode_ReturnsPostWipeDeviceInfo(t *testing.T) {
	const (
		parentName           = "loop0"
		partitionName        = "loop0p1"
		partitionUUID        = "77777770-f4bc-4070-98ec-64eef6e9f4ad"
		stalePartitionMDUUID = "77777771-4cf8-4c78-a4ca-bc39aaedf312"
	)

	patches := gomonkey.NewPatches()
	defer patches.Reset()

	patches.ApplyFunc(ProbeDevice, func(_ context.Context, _ string) error { return nil })
	patches.ApplyFunc(UdevSettle, func(_ context.Context) error { return nil })
	patches.ApplyFunc(os.Stat, func(_ string) (os.FileInfo, error) { return nil, nil }) //nolint:nilnil // caller only checks err
	patches.ApplyFunc(ZeroSuperblock, func(_ context.Context, _ string, _ string) error { return nil })
	patches.ApplyFunc(zeroPartition, func(_ context.Context, _ string) error { return nil })

	findCallCount := 0
	patches.ApplyFunc(findPartitionByPartitionUUID, func(_ context.Context, _ string, _ string) (*blkid.DeviceInfo, error) {
		findCallCount++
		if findCallCount == 1 {
			return &blkid.DeviceInfo{
				Name:          partitionName,
				ParentName:    parentName,
				PartitionUUID: partitionUUID,
				MDUUID:        stalePartitionMDUUID,
			}, nil
		}

		return &blkid.DeviceInfo{
			Name:          partitionName,
			ParentName:    parentName,
			PartitionUUID: partitionUUID,
			MDUUID:        "",
		}, nil
	})

	got, err := ensurePartitionDevNode(context.Background(), parentName, partitionUUID)
	if err != nil {
		t.Fatalf("ensurePartitionDevNode: %v", err)
	}
	if got == nil {
		t.Fatal("ensurePartitionDevNode returned nil DeviceInfo")
	}
	if got.MDUUID != "" {
		t.Errorf("returned DeviceInfo carries pre-wipe MDUUID %q; want empty (post-wipe)", got.MDUUID)
	}
	if findCallCount != 2 {
		t.Errorf("findPartitionByPartitionUUID call count = %d; want 2 (one before wipe, one after)", findCallCount)
	}
}

//nolint:funlen // table-driven test with many cases
func TestBuildMkfsXFSArgs(t *testing.T) {
	t.Parallel()

	const (
		gib uint64 = 1024 * 1024 * 1024
		mib uint64 = 1024 * 1024
	)

	tests := []struct {
		name          string
		drivesPerCopy int
		deviceSize    uint64
		wantAGCount   string // "" means none expected
		wantLogSize2g bool
		wantStripe    bool // su=64k,sw=N for RAID10
	}{
		{"raid1_below_agcount", 1, 512 * mib, "", false, false},
		{"raid1_agcount_only", 1, 2 * gib, "agcount=16", false, false},
		{"raid1_just_below_log", 1, 39 * gib, "agcount=16", false, false},
		{"raid1_at_log_threshold", 1, 40 * gib, "agcount=16", true, false},
		{"raid10_below_agcount", 2, 1 * gib, "", false, true},
		{"raid10_agcount_only", 2, 3 * gib, "agcount=32", false, true},
		{"raid10_just_below_log", 2, 79 * gib, "agcount=32", false, true},
		{"raid10_at_log_threshold", 2, 80 * gib, "agcount=32", true, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			args := buildMkfsXFSArgs("md0", "00000000-0000-0000-0000-000000000000", tt.drivesPerCopy, tt.deviceSize)
			joined := strings.Join(args, " ")

			if !strings.Contains(joined, "mkfs.xfs -f -K") {
				t.Fatalf("missing base flags: %q", joined)
			}
			if !strings.HasSuffix(joined, "/dev/md0") {
				t.Fatalf("device path missing or not last: %q", joined)
			}

			gotSize2g := strings.Contains(joined, "size=2g")
			if gotSize2g != tt.wantLogSize2g {
				t.Fatalf("size=2g: got %v, want %v: %q", gotSize2g, tt.wantLogSize2g, joined)
			}

			if tt.wantAGCount == "" && strings.Contains(joined, "agcount=") {
				t.Fatalf("unexpected agcount: %q", joined)
			}
			if tt.wantAGCount != "" && !strings.Contains(joined, tt.wantAGCount) {
				t.Fatalf("missing %s: %q", tt.wantAGCount, joined)
			}

			hasStripe := strings.Contains(joined, "su=64k") && strings.Contains(joined, fmt.Sprintf("sw=%d", tt.drivesPerCopy))
			if hasStripe != tt.wantStripe {
				t.Fatalf("stripe geometry: got %v, want %v: %q", hasStripe, tt.wantStripe, joined)
			}
		})
	}
}
