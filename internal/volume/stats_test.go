// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume_test

import (
	"context"
	"testing"

	"github.com/prometheus/procfs"

	"github.com/meshstor/meshstor-csi/internal/volume"
)

//nolint:funlen // there are just many test cases here
func TestGetVolumeConditionFromMDStat(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	testCases := []struct {
		name             string
		mdStatus         *procfs.MDStat
		numberOfCopies   int
		drivesPerCopy    int
		expectedAbnormal bool
		expectedMessage  string
	}{
		{
			name:             "missing_status",
			mdStatus:         nil,
			numberOfCopies:   1,
			drivesPerCopy:    2,
			expectedAbnormal: true,
			expectedMessage:  "Volume is not found in mdstat",
		},
		{
			// Corrected values: for numberOfCopies=1, drivesPerCopy=2, raw procfs would show
			// DisksTotal=4, DisksDown=2, but CorrectedMDStat subtracts the 2 expected missing
			// slots before this function is called.
			name: "healthy_status_corrected",
			mdStatus: &procfs.MDStat{
				ActivityState: "active",
				DisksActive:   2,
				DisksTotal:    2,
				DisksFailed:   0,
				DisksDown:     0,
			},
			numberOfCopies:   1,
			drivesPerCopy:    2,
			expectedAbnormal: false,
			expectedMessage:  "State: active, Partitions: 2/2",
		},
		{
			name: "two_copies_healthy",
			mdStatus: &procfs.MDStat{
				ActivityState: "active",
				DisksActive:   2,
				DisksTotal:    2,
				DisksFailed:   0,
				DisksDown:     0,
			},
			numberOfCopies:   2,
			drivesPerCopy:    1,
			expectedAbnormal: false,
			expectedMessage:  "State: active, Partitions: 2/2",
		},
		{
			name: "unfulfilled_status",
			mdStatus: &procfs.MDStat{
				ActivityState: "active",
				DisksActive:   1,
				DisksTotal:    1,
			},
			numberOfCopies:   1,
			drivesPerCopy:    2,
			expectedAbnormal: true,
			expectedMessage:  "State: unfulfilled, Partitions: 1/1",
		},
		{
			name: "degraded_status_with_failures",
			mdStatus: &procfs.MDStat{
				ActivityState: "degraded",
				DisksActive:   1,
				DisksTotal:    2,
				DisksFailed:   1,
				DisksDown:     1,
			},
			numberOfCopies:   2,
			drivesPerCopy:    1,
			expectedAbnormal: true,
			expectedMessage:  "State: degraded, Partitions: 1/2, Failed: 1, Down: 1",
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			condition := volume.GetVolumeConditionFromMDStat(ctx, testCase.mdStatus, testCase.numberOfCopies, testCase.drivesPerCopy, nil)
			if condition.GetAbnormal() != testCase.expectedAbnormal {
				t.Fatalf("Abnormal=%v, want %v", condition.GetAbnormal(), testCase.expectedAbnormal)
			}
			if condition.GetMessage() != testCase.expectedMessage {
				t.Fatalf("Message=%q, want %q", condition.GetMessage(), testCase.expectedMessage)
			}
		})
	}
}
