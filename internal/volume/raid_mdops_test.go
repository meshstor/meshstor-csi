// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume_test

import (
	"context"
	"slices"
	"testing"

	"github.com/meshstor/meshstor-csi/internal/volume"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

//nolint:funlen // table-driven test with many cases
func TestInterleaveMDPartitions(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	testCases := []struct {
		name                string
		numberOfCopies      int
		drivesPerCopy       int
		localPartitions     []blkid.DeviceInfo
		connectedPartitions []blkid.DeviceInfo
		expectedPaths       []string
	}{
		{
			name:           "raid10_2x2_local_first_per_group",
			numberOfCopies: 2,
			drivesPerCopy:  2,
			localPartitions: []blkid.DeviceInfo{
				{Name: "nvme0n1p1", PartitionUUID: "aaa"},
				{Name: "nvme1n1p1", PartitionUUID: "bbb"},
			},
			connectedPartitions: []blkid.DeviceInfo{
				{Name: "nvme2c0n1p1", NVMEoFNamespaceID: 1},
				{Name: "nvme2c0n2p1", NVMEoFNamespaceID: 2},
			},
			expectedPaths: []string{
				"/dev/nvme0n1p1", "/dev/nvme2c0n1p1",
				"/dev/nvme1n1p1", "/dev/nvme2c0n2p1",
			},
		},
		{
			name:           "raid10_3x2_three_copies",
			numberOfCopies: 3,
			drivesPerCopy:  2,
			localPartitions: []blkid.DeviceInfo{
				{Name: "nvme0n1p1", PartitionUUID: "aaa"},
				{Name: "nvme1n1p1", PartitionUUID: "bbb"},
			},
			connectedPartitions: []blkid.DeviceInfo{
				{Name: "nvme2c0n1p1", NVMEoFNamespaceID: 1},
				{Name: "nvme2c0n2p1", NVMEoFNamespaceID: 2},
				{Name: "nvme3c0n1p1", NVMEoFNamespaceID: 1},
				{Name: "nvme3c0n2p1", NVMEoFNamespaceID: 2},
			},
			expectedPaths: []string{
				"/dev/nvme0n1p1", "/dev/nvme2c0n1p1", "/dev/nvme3c0n1p1",
				"/dev/nvme1n1p1", "/dev/nvme2c0n2p1", "/dev/nvme3c0n2p1",
			},
		},
		{
			name:           "raid10_degraded_1x2_local_with_missing",
			numberOfCopies: 1,
			drivesPerCopy:  2,
			localPartitions: []blkid.DeviceInfo{
				{Name: "nvme0n1p1", PartitionUUID: "aaa"},
				{Name: "nvme1n1p1", PartitionUUID: "bbb"},
			},
			connectedPartitions: []blkid.DeviceInfo{},
			expectedPaths: []string{
				"/dev/nvme0n1p1", "missing",
				"/dev/nvme1n1p1", "missing",
			},
		},
		{
			name:           "raid10_2x3_three_drives_per_copy",
			numberOfCopies: 2,
			drivesPerCopy:  3,
			localPartitions: []blkid.DeviceInfo{
				{Name: "nvme0n1p1", PartitionUUID: "aaa"},
				{Name: "nvme1n1p1", PartitionUUID: "bbb"},
				{Name: "nvme2n1p1", PartitionUUID: "ccc"},
			},
			connectedPartitions: []blkid.DeviceInfo{
				{Name: "nvme3c0n1p1", NVMEoFNamespaceID: 1},
				{Name: "nvme3c0n2p1", NVMEoFNamespaceID: 2},
				{Name: "nvme3c0n3p1", NVMEoFNamespaceID: 3},
			},
			expectedPaths: []string{
				"/dev/nvme0n1p1", "/dev/nvme3c0n1p1",
				"/dev/nvme1n1p1", "/dev/nvme3c0n2p1",
				"/dev/nvme2n1p1", "/dev/nvme3c0n3p1",
			},
		},
		{
			name:            "raid10_2x2_no_local_partitions",
			numberOfCopies:  2,
			drivesPerCopy:   2,
			localPartitions: []blkid.DeviceInfo{},
			connectedPartitions: []blkid.DeviceInfo{
				{Name: "nvme2c0n1p1", NVMEoFNamespaceID: 1},
				{Name: "nvme2c0n2p1", NVMEoFNamespaceID: 2},
				{Name: "nvme3c0n1p1", NVMEoFNamespaceID: 1},
				{Name: "nvme3c0n2p1", NVMEoFNamespaceID: 2},
			},
			expectedPaths: []string{
				"/dev/nvme2c0n1p1", "/dev/nvme3c0n1p1",
				"/dev/nvme2c0n2p1", "/dev/nvme3c0n2p1",
			},
		},
		{
			name:           "raid10_2x2_partial_remote",
			numberOfCopies: 2,
			drivesPerCopy:  2,
			localPartitions: []blkid.DeviceInfo{
				{Name: "nvme0n1p1", PartitionUUID: "aaa"},
				{Name: "nvme1n1p1", PartitionUUID: "bbb"},
			},
			connectedPartitions: []blkid.DeviceInfo{
				{Name: "nvme2c0n1p1", NVMEoFNamespaceID: 1},
			},
			expectedPaths: []string{
				"/dev/nvme0n1p1", "/dev/nvme2c0n1p1",
				"/dev/nvme1n1p1", "missing",
			},
		},
		{
			name:                "no_partitions_returns_nil",
			numberOfCopies:      2,
			drivesPerCopy:       2,
			localPartitions:     []blkid.DeviceInfo{},
			connectedPartitions: []blkid.DeviceInfo{},
			expectedPaths:       nil,
		},
		{
			name:           "raid10_2x2_mduuid_mismatch_skipped",
			numberOfCopies: 2,
			drivesPerCopy:  2,
			localPartitions: []blkid.DeviceInfo{
				{Name: "nvme0n1p1", PartitionUUID: "aaa"},
				{Name: "nvme1n1p1", PartitionUUID: "bbb", MDUUID: "77777771-wrong-uuid"},
			},
			connectedPartitions: []blkid.DeviceInfo{
				{Name: "nvme2c0n1p1", NVMEoFNamespaceID: 1},
				{Name: "nvme2c0n2p1", NVMEoFNamespaceID: 2, MDUUID: "77777771-wrong-uuid"},
			},
			expectedPaths: []string{
				"/dev/nvme0n1p1", "/dev/nvme2c0n1p1",
				"missing", "missing",
			},
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			result := volume.InterleaveMDPartitions(ctx, testCase.numberOfCopies, testCase.drivesPerCopy, testCase.localPartitions, testCase.connectedPartitions, "")

			if !slices.Equal(result, testCase.expectedPaths) {
				t.Errorf("InterleaveMDPartitions() =\n  %v\nwant:\n  %v", result, testCase.expectedPaths)
			}
		})
	}
}
