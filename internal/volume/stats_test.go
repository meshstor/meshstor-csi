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
		replicaCount     int
		stripeWidth      int
		expectedAbnormal bool
		expectedMessage  string
	}{
		{
			name:             "missing_status",
			mdStatus:         nil,
			replicaCount:     1,
			stripeWidth:      2,
			expectedAbnormal: true,
			expectedMessage:  "Volume is not found in mdstat",
		},
		{
			// Corrected values: for replicaCount=1, stripeWidth=2, raw procfs would show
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
			replicaCount:     1,
			stripeWidth:      2,
			expectedAbnormal: false,
			expectedMessage:  "State: active, Partitions: 2/2",
		},
		{
			name: "two_replicas_healthy",
			mdStatus: &procfs.MDStat{
				ActivityState: "active",
				DisksActive:   2,
				DisksTotal:    2,
				DisksFailed:   0,
				DisksDown:     0,
			},
			replicaCount:     2,
			stripeWidth:      1,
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
			replicaCount:     1,
			stripeWidth:      2,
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
			replicaCount:     2,
			stripeWidth:      1,
			expectedAbnormal: true,
			expectedMessage:  "State: degraded, Partitions: 1/2, Failed: 1, Down: 1",
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			condition := volume.GetVolumeConditionFromMDStat(ctx, testCase.mdStatus, testCase.replicaCount, testCase.stripeWidth, nil)
			if condition.GetAbnormal() != testCase.expectedAbnormal {
				t.Fatalf("Abnormal=%v, want %v", condition.GetAbnormal(), testCase.expectedAbnormal)
			}
			if condition.GetMessage() != testCase.expectedMessage {
				t.Fatalf("Message=%q, want %q", condition.GetMessage(), testCase.expectedMessage)
			}
		})
	}
}
