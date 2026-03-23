// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package mdraid_test

import (
	"errors"
	"testing"

	"github.com/meshstor/meshstor-csi/internal/mdraid"
)

//nolint:funlen // test function with many cases
func TestDetermineRAIDLevel(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name            string
		numberOfCopies  int
		drivesPerCopy   int
		wantLevel       string
		wantLayout      string
		wantRaidDevices int
		wantErr         bool
	}{
		{
			name:            "single_device_raid1",
			numberOfCopies:  1,
			drivesPerCopy:   1,
			wantLevel:       "1",
			wantLayout:      "",
			wantRaidDevices: 2,
		},
		{
			name:            "two_copy_mirror",
			numberOfCopies:  2,
			drivesPerCopy:   1,
			wantLevel:       "1",
			wantLayout:      "",
			wantRaidDevices: 2,
		},
		{
			name:            "three_copy_mirror",
			numberOfCopies:  3,
			drivesPerCopy:   1,
			wantLevel:       "1",
			wantLayout:      "",
			wantRaidDevices: 3,
		},
		{
			name:            "raid10_degraded_two_drives",
			numberOfCopies:  1,
			drivesPerCopy:   2,
			wantLevel:       "10",
			wantLayout:      "n2",
			wantRaidDevices: 4,
		},
		{
			name:            "raid10_degraded_four_drives",
			numberOfCopies:  1,
			drivesPerCopy:   4,
			wantLevel:       "10",
			wantLayout:      "n2",
			wantRaidDevices: 8,
		},
		{
			name:            "raid10_2x2",
			numberOfCopies:  2,
			drivesPerCopy:   2,
			wantLevel:       "10",
			wantLayout:      "n2",
			wantRaidDevices: 4,
		},
		{
			name:            "raid10_3x2",
			numberOfCopies:  3,
			drivesPerCopy:   2,
			wantLevel:       "10",
			wantLayout:      "n3",
			wantRaidDevices: 6,
		},
		{
			name:            "raid10_2x4",
			numberOfCopies:  2,
			drivesPerCopy:   4,
			wantLevel:       "10",
			wantLayout:      "n2",
			wantRaidDevices: 8,
		},
		{
			name:          "zero_copies",
			drivesPerCopy: 1,
			wantErr:       true,
		},
		{
			name:           "zero_drives",
			numberOfCopies: 1,
			wantErr:        true,
		},
		{
			name:           "negative_copies",
			numberOfCopies: -1,
			drivesPerCopy:  1,
			wantErr:        true,
		},
		{
			name:           "negative_drives",
			numberOfCopies: 1,
			drivesPerCopy:  -1,
			wantErr:        true,
		},
		{
			name:    "both_zero",
			wantErr: true,
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			level, layout, raidDevices, err := mdraid.DetermineRAIDLevel(testCase.numberOfCopies, testCase.drivesPerCopy)

			if testCase.wantErr {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				if !errors.Is(err, mdraid.ErrInvalidRAIDParameters) {
					t.Fatalf("expected ErrInvalidRAIDParameters, got %v", err)
				}

				return
			}

			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if level != testCase.wantLevel {
				t.Errorf("level=%q, want %q", level, testCase.wantLevel)
			}
			if layout != testCase.wantLayout {
				t.Errorf("layout=%q, want %q", layout, testCase.wantLayout)
			}
			if raidDevices != testCase.wantRaidDevices {
				t.Errorf("raidDevices=%d, want %d", raidDevices, testCase.wantRaidDevices)
			}
		})
	}
}
