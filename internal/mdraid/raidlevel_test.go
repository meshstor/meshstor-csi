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
		replicaCount    int
		stripeWidth     int
		wantLevel       string
		wantLayout      string
		wantRaidDevices int
		wantErr         bool
	}{
		{
			name:            "single_device_raid1",
			replicaCount:    1,
			stripeWidth:     1,
			wantLevel:       "1",
			wantLayout:      "",
			wantRaidDevices: 2,
		},
		{
			name:            "two_replica_mirror",
			replicaCount:    2,
			stripeWidth:     1,
			wantLevel:       "1",
			wantLayout:      "",
			wantRaidDevices: 2,
		},
		{
			name:            "three_replica_mirror",
			replicaCount:    3,
			stripeWidth:     1,
			wantLevel:       "1",
			wantLayout:      "",
			wantRaidDevices: 3,
		},
		{
			name:            "raid10_degraded_two_drives",
			replicaCount:    1,
			stripeWidth:     2,
			wantLevel:       "10",
			wantLayout:      "n2",
			wantRaidDevices: 4,
		},
		{
			name:            "raid10_degraded_four_drives",
			replicaCount:    1,
			stripeWidth:     4,
			wantLevel:       "10",
			wantLayout:      "n2",
			wantRaidDevices: 8,
		},
		{
			name:            "raid10_2x2",
			replicaCount:    2,
			stripeWidth:     2,
			wantLevel:       "10",
			wantLayout:      "n2",
			wantRaidDevices: 4,
		},
		{
			name:            "raid10_3x2",
			replicaCount:    3,
			stripeWidth:     2,
			wantLevel:       "10",
			wantLayout:      "n3",
			wantRaidDevices: 6,
		},
		{
			name:            "raid10_2x4",
			replicaCount:    2,
			stripeWidth:     4,
			wantLevel:       "10",
			wantLayout:      "n2",
			wantRaidDevices: 8,
		},
		{
			name:        "zero_replicas",
			stripeWidth: 1,
			wantErr:     true,
		},
		{
			name:         "zero_drives",
			replicaCount: 1,
			wantErr:      true,
		},
		{
			name:         "negative_replicas",
			replicaCount: -1,
			stripeWidth:  1,
			wantErr:      true,
		},
		{
			name:         "negative_drives",
			replicaCount: 1,
			stripeWidth:  -1,
			wantErr:      true,
		},
		{
			name:    "both_zero",
			wantErr: true,
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			level, layout, raidDevices, err := mdraid.DetermineRAIDLevel(testCase.replicaCount, testCase.stripeWidth)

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
