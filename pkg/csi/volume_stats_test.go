// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package csi //nolint:testpackage // it tests internal functions

import (
	"context"
	"reflect"
	"testing"

	"github.com/prometheus/procfs"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/internal/volumeid"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

func TestGetVolumeConditionFromMDStat(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	testCases := []struct {
		name             string
		mdStatus         *procfs.MDStat
		expectedAbnormal bool
		expectedMessage  string
	}{
		{
			name:             "missing_status",
			mdStatus:         nil,
			expectedAbnormal: true,
			expectedMessage:  "Volume is not found in mdstat",
		},
		{
			name: "healthy_status",
			mdStatus: &procfs.MDStat{
				ActivityState: "active",
				DisksActive:   2,
				DisksTotal:    2,
				DisksFailed:   0,
				DisksDown:     0,
			},
			expectedAbnormal: false,
			expectedMessage:  "State: active, Partitions: 2/2",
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
			expectedAbnormal: true,
			expectedMessage:  "State: degraded, Partitions: 1/2, Failed: 1, Down: 1",
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			condition := getVolumeConditionFromMDStat(ctx, testCase.mdStatus, int64(2*1))
			if condition.GetAbnormal() != testCase.expectedAbnormal {
				t.Fatalf("Abnormal=%v, want %v", condition.GetAbnormal(), testCase.expectedAbnormal)
			}
			if condition.GetMessage() != testCase.expectedMessage {
				t.Fatalf("Message=%q, want %q", condition.GetMessage(), testCase.expectedMessage)
			}
		})
	}
}

func TestIsMDSyncInProgress(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name     string
		mdStatus *procfs.MDStat
		expected bool
	}{
		{
			name: "nil_mdstat",
		},
		{
			name: "resyncing",
			mdStatus: &procfs.MDStat{
				ActivityState: "resyncing",
			},
			expected: true,
		},
		{
			name: "recovering",
			mdStatus: &procfs.MDStat{
				ActivityState: "recovering",
			},
			expected: true,
		},
		{
			name: "active",
			mdStatus: &procfs.MDStat{
				ActivityState: "active",
			},
			expected: false,
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			if actual := isMDSyncInProgress(testCase.mdStatus); actual != testCase.expected {
				t.Fatalf("isMDSyncInProgress()=%v, want %v", actual, testCase.expected)
			}
		})
	}
}

//nolint:funlen // it is just many test cases here
func TestAreExpectedMDMembersSynced(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name            string
		mdStatus        *procfs.MDStat
		expectedMembers int64
		expected        bool
	}{
		{
			name: "fully_synced_expected_members",
			mdStatus: &procfs.MDStat{
				ActivityState: "active",
				DisksActive:   2,
				DisksTotal:    2,
			},
			expectedMembers: 2,
			expected:        true,
		},
		{
			name: "sync_in_progress",
			mdStatus: &procfs.MDStat{
				ActivityState: "resyncing",
				DisksActive:   2,
				DisksTotal:    2,
			},
			expectedMembers: 2,
			expected:        false,
		},
		{
			name: "missing_expected_member",
			mdStatus: &procfs.MDStat{
				ActivityState: "active",
				DisksActive:   1,
				DisksTotal:    2,
			},
			expectedMembers: 2,
			expected:        false,
		},
		{
			name: "failed_member",
			mdStatus: &procfs.MDStat{
				ActivityState: "active",
				DisksActive:   2,
				DisksTotal:    2,
				DisksFailed:   1,
			},
			expectedMembers: 2,
			expected:        false,
		},
		{
			name: "invalid_expected_members",
			mdStatus: &procfs.MDStat{
				ActivityState: "active",
				DisksActive:   2,
				DisksTotal:    2,
			},
			expectedMembers: 0,
			expected:        false,
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			if actual := areExpectedMDMembersSynced(testCase.mdStatus, testCase.expectedMembers); actual != testCase.expected {
				t.Fatalf("areExpectedMDMembersSynced()=%v, want %v", actual, testCase.expected)
			}
		})
	}
}

func TestIsPartitionKnown(t *testing.T) {
	t.Parallel()

	volumeResources := []meshstorv1.MeshStorVolume{
		{
			Status: meshstorv1.MeshStorVolumeStatus{
				Partitions: []meshstorv1.MeshStorVolumePartition{
					{
						PartitionUUID: "partition-uuid-one",
					},
				},
			},
		},
	}

	knownPartition := blkid.DeviceInfo{
		PartitionUUID: "partition-uuid-one",
	}
	known := isPartitionKnown(knownPartition, volumeResources)
	if !known {
		t.Fatal("isPartitionKnown returned false, want true")
	}

	unknownPartition := blkid.DeviceInfo{
		PartitionUUID: "partition-uuid-two",
	}
	known = isPartitionKnown(unknownPartition, volumeResources)
	if known {
		t.Fatal("isPartitionKnown returned true, want false")
	}
}

func TestCountCSIPartitions(t *testing.T) {
	t.Parallel()

	volumeResources := []meshstorv1.MeshStorVolume{
		{
			Status: meshstorv1.MeshStorVolumeStatus{
				Partitions: []meshstorv1.MeshStorVolumePartition{
					{
						PartitionUUID: volumeid.PartitionPrefix + "known-partition",
					},
				},
			},
		},
	}

	// countCSIPartitions uses devicecache.GetDevices which falls through to
	// blkid.ProcessAllDevices when no cache is present. On test environments
	// without /sys/block this returns an empty list, so we use a cached context.
	ctx := devicecache.NewContext(context.Background())
	devicecache.Preload(ctx, []blkid.DeviceInfo{
		{
			Name:          "device1p1",
			ParentName:    "device1",
			DeviceType:    blkid.TypePartition,
			PartitionUUID: volumeid.PartitionPrefix + "known-partition",
		},
		{
			Name:          "device1p2",
			ParentName:    "device1",
			DeviceType:    blkid.TypePartition,
			PartitionUUID: volumeid.PartitionPrefix + "unknown-partition",
		},
		{
			Name:          "device2p1",
			ParentName:    "device2",
			DeviceType:    blkid.TypePartition,
			PartitionUUID: volumeid.PartitionPrefix + "other-device",
		},
		{
			Name:          "device1",
			ParentName:    "",
			DeviceType:    blkid.TypeDisk,
			PartitionUUID: volumeid.PartitionPrefix + "not-a-partition",
		},
		{
			Name:          "device1p3",
			ParentName:    "device1",
			DeviceType:    blkid.TypePartition,
			PartitionUUID: "non-matching-prefix",
		},
	})

	knownCount, unknownCount := countCSIPartitions(ctx, "device1", volumeResources)
	expectedCounts := []uint16{1, 1}
	actualCounts := []uint16{knownCount, unknownCount}
	if !reflect.DeepEqual(actualCounts, expectedCounts) {
		t.Fatalf("knownCount=%d unknownCount=%d, want %v", knownCount, unknownCount, expectedCounts)
	}
}
