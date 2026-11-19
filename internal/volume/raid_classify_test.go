// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume_test

import (
	"context"
	"testing"

	"github.com/meshstor/meshstor-csi/internal/volume"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

//nolint:funlen // table-driven test
func TestClassifyMDDevices(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	testCases := []struct {
		name                   string
		devices                []blkid.DeviceInfo
		expectedHealthyCount   int
		expectedUnhealthyCount int
	}{
		{
			name:                   "empty_devices",
			devices:                []blkid.DeviceInfo{},
			expectedHealthyCount:   0,
			expectedUnhealthyCount: 0,
		},
		{
			name: "non_md_devices_ignored",
			devices: []blkid.DeviceInfo{
				{Name: "nvme0n1", DeviceType: blkid.TypeDisk},
				{Name: "nvme0n1p1", DeviceType: blkid.TypePartition},
			},
			expectedHealthyCount:   0,
			expectedUnhealthyCount: 0,
		},
		{
			name: "healthy_md_device",
			devices: []blkid.DeviceInfo{
				{
					Name:          "md0",
					DeviceType:    blkid.TypeMD,
					MDUUID:        "uuid-1",
					MDMembers:     map[string]string{"nvme0n1p1": "in_sync", "nvme1n1p1": "in_sync"},
					MDRaidDisks:   2,
					MDCopies:      2,
					MDMemberSlots: map[string]int{"nvme0n1p1": 0, "nvme1n1p1": 1},
				},
			},
			expectedHealthyCount:   1,
			expectedUnhealthyCount: 0,
		},
		{
			name: "unhealthy_md_device_all_faulty",
			devices: []blkid.DeviceInfo{
				{
					Name:          "md0",
					DeviceType:    blkid.TypeMD,
					MDUUID:        "uuid-1",
					MDMembers:     map[string]string{"nvme0n1p1": "faulty", "nvme1n1p1": "faulty"},
					MDRaidDisks:   2,
					MDCopies:      2,
					MDMemberSlots: map[string]int{"nvme0n1p1": 0, "nvme1n1p1": 1},
				},
			},
			expectedHealthyCount:   0,
			expectedUnhealthyCount: 1,
		},
		{
			name: "mixed_healthy_and_unhealthy",
			devices: []blkid.DeviceInfo{
				{
					Name:          "md0",
					DeviceType:    blkid.TypeMD,
					MDUUID:        "uuid-healthy",
					MDMembers:     map[string]string{"nvme0n1p1": "in_sync"},
					MDRaidDisks:   2,
					MDCopies:      2,
					MDMemberSlots: map[string]int{"nvme0n1p1": 0},
				},
				{
					Name:          "md1",
					DeviceType:    blkid.TypeMD,
					MDUUID:        "uuid-unhealthy",
					MDMembers:     map[string]string{"nvme1n1p1": "faulty"},
					MDRaidDisks:   2,
					MDCopies:      2,
					MDMemberSlots: map[string]int{"nvme1n1p1": 0},
				},
			},
			expectedHealthyCount:   1,
			expectedUnhealthyCount: 1,
		},
		{
			name: "raid1_type_device",
			devices: []blkid.DeviceInfo{
				{
					Name:          "md0",
					DeviceType:    blkid.TypeMD1,
					MDUUID:        "uuid-1",
					MDMembers:     map[string]string{"nvme0n1p1": "in_sync"},
					MDRaidDisks:   2,
					MDCopies:      2,
					MDMemberSlots: map[string]int{"nvme0n1p1": 0},
				},
			},
			expectedHealthyCount:   1,
			expectedUnhealthyCount: 0,
		},
		{
			name: "raid10_type_device",
			devices: []blkid.DeviceInfo{
				{
					Name:          "md0",
					DeviceType:    blkid.TypeMD10,
					MDUUID:        "uuid-1",
					MDMembers:     map[string]string{"nvme0n1p1": "in_sync"},
					MDRaidDisks:   2,
					MDCopies:      2,
					MDMemberSlots: map[string]int{"nvme0n1p1": 0},
				},
			},
			expectedHealthyCount:   1,
			expectedUnhealthyCount: 0,
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			healthy, unhealthy := volume.ClassifyMDDevices(ctx, testCase.devices)
			if len(healthy) != testCase.expectedHealthyCount {
				t.Fatalf("healthy count=%d, want %d", len(healthy), testCase.expectedHealthyCount)
			}
			if len(unhealthy) != testCase.expectedUnhealthyCount {
				t.Fatalf("unhealthy count=%d, want %d", len(unhealthy), testCase.expectedUnhealthyCount)
			}
		})
	}
}

func TestClassifyMDDevices_DuplicateHealthyUUID(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	devices := []blkid.DeviceInfo{
		{
			Name:          "md0",
			DeviceType:    blkid.TypeMD,
			MDUUID:        "same-uuid",
			MDMembers:     map[string]string{"nvme0n1p1": "in_sync"},
			MDRaidDisks:   2,
			MDCopies:      2,
			MDMemberSlots: map[string]int{"nvme0n1p1": 0},
		},
		{
			Name:          "md1",
			DeviceType:    blkid.TypeMD,
			MDUUID:        "same-uuid",
			MDMembers:     map[string]string{"nvme1n1p1": "in_sync"},
			MDRaidDisks:   2,
			MDCopies:      2,
			MDMemberSlots: map[string]int{"nvme1n1p1": 0},
		},
	}

	healthy, _ := volume.ClassifyMDDevices(ctx, devices)
	// Only first healthy should be kept, duplicate logged as error
	if len(healthy) != 1 {
		t.Fatalf("healthy count=%d, want 1 (duplicate UUID should be rejected)", len(healthy))
	}
}
