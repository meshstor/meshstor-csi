// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package goparted //nolint:testpackage // testing unexported functions

import (
	"errors"
	"math"
	"testing"

	"github.com/diskfs/go-diskfs/partition/gpt"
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
