// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package mdraid_test

import (
	"testing"

	"github.com/prometheus/procfs"

	"github.com/meshstor/meshstor-csi/internal/mdraid"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

func TestIsMemberFaulty(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		state string
		want  bool
	}{
		{name: "faulty", state: "faulty", want: true},
		{name: "missing", state: "missing", want: true},
		{name: "active", state: "active", want: false},
		{name: "spare", state: "spare", want: false},
		{name: "rebuilding", state: "rebuilding", want: false},
		{name: "empty_string", state: "", want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := mdraid.IsMemberFaulty(tt.state)
			if got != tt.want {
				t.Fatalf("IsMemberFaulty(%q)=%v, want %v", tt.state, got, tt.want)
			}
		})
	}
}

//nolint:funlen // it is just many test cases here
func TestHasActiveMembers(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		mdDevice blkid.DeviceInfo
		want     bool
	}{
		{
			name: "all_active",
			mdDevice: blkid.DeviceInfo{
				MDMembers: map[string]string{
					"/dev/nvme0n1p1": "active",
					"/dev/nvme1n1p1": "active",
				},
			},
			want: true,
		},
		{
			name: "one_faulty_one_active",
			mdDevice: blkid.DeviceInfo{
				MDMembers: map[string]string{
					"/dev/nvme0n1p1": "active",
					"/dev/nvme1n1p1": "faulty",
				},
			},
			want: true,
		},
		{
			name: "one_missing_one_active",
			mdDevice: blkid.DeviceInfo{
				MDMembers: map[string]string{
					"/dev/nvme0n1p1": "active",
					"/dev/nvme1n1p1": "missing",
				},
			},
			want: true,
		},
		{
			name: "all_faulty",
			mdDevice: blkid.DeviceInfo{
				MDMembers: map[string]string{
					"/dev/nvme0n1p1": "faulty",
					"/dev/nvme1n1p1": "missing",
				},
			},
			want: false,
		},
		{
			name: "single_active_member",
			mdDevice: blkid.DeviceInfo{
				MDMembers: map[string]string{
					"/dev/nvme0n1p1": "active",
				},
			},
			want: true,
		},
		{
			name: "single_faulty_member",
			mdDevice: blkid.DeviceInfo{
				MDMembers: map[string]string{
					"/dev/nvme0n1p1": "faulty",
				},
			},
			want: false,
		},
		{
			name: "no_members",
			mdDevice: blkid.DeviceInfo{
				MDMembers: map[string]string{},
			},
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := mdraid.HasActiveMembers(tt.mdDevice)
			if got != tt.want {
				t.Fatalf("HasActiveMembers() = %v, want %v", got, tt.want)
			}
		})
	}
}

//nolint:funlen // it is just many test cases here
func TestHasAllMembers(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		mdDevice       blkid.DeviceInfo
		numberOfCopies int
		drivesPerCopy  int
		want           bool
	}{
		{
			name: "all_present",
			mdDevice: blkid.DeviceInfo{
				MDMembers: map[string]string{
					"/dev/nvme0n1p1": "active",
					"/dev/nvme1n1p1": "active",
				},
			},
			numberOfCopies: 1,
			drivesPerCopy:  2,
			want:           true,
		},
		{
			name: "one_missing",
			mdDevice: blkid.DeviceInfo{
				MDMembers: map[string]string{
					"/dev/nvme0n1p1": "active",
				},
			},
			numberOfCopies: 1,
			drivesPerCopy:  2,
			want:           false,
		},
		{
			name: "zero_total_zero_present",
			mdDevice: blkid.DeviceInfo{
				MDMembers: map[string]string{},
			},
			numberOfCopies: 0,
			drivesPerCopy:  0,
			want:           true,
		},
		{
			name: "faulty_still_counts_as_present",
			mdDevice: blkid.DeviceInfo{
				MDMembers: map[string]string{
					"/dev/nvme0n1p1": "active",
					"/dev/nvme1n1p1": "faulty",
				},
			},
			numberOfCopies: 1,
			drivesPerCopy:  2,
			want:           true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := mdraid.HasAllMembers(tt.mdDevice, tt.numberOfCopies, tt.drivesPerCopy)
			if got != tt.want {
				t.Fatalf("HasAllMembers() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestIsSyncInProgress(t *testing.T) {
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
			name: "reshaping",
			mdStatus: &procfs.MDStat{
				ActivityState: "reshaping",
			},
			expected: true,
		},
		{
			name: "checking",
			mdStatus: &procfs.MDStat{
				ActivityState: "checking",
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

			if actual := mdraid.IsSyncInProgress(testCase.mdStatus); actual != testCase.expected {
				t.Fatalf("IsSyncInProgress()=%v, want %v", actual, testCase.expected)
			}
		})
	}
}

//nolint:funlen // it is just many test cases here
func TestAreExpectedMembersSynced(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name           string
		mdStatus       *procfs.MDStat
		numberOfCopies int
		drivesPerCopy  int
		expected       bool
	}{
		{
			name: "two_copies_fully_synced",
			mdStatus: &procfs.MDStat{
				ActivityState: "active",
				DisksActive:   2,
				DisksTotal:    2,
			},
			numberOfCopies: 2,
			drivesPerCopy:  1,
			expected:       true,
		},
		{
			name: "two_copies_clean_state",
			mdStatus: &procfs.MDStat{
				ActivityState: "clean",
				DisksActive:   2,
				DisksTotal:    2,
			},
			numberOfCopies: 2,
			drivesPerCopy:  1,
			expected:       true,
		},
		{
			name: "two_copies_sync_in_progress",
			mdStatus: &procfs.MDStat{
				ActivityState: "resyncing",
				DisksActive:   2,
				DisksTotal:    2,
			},
			numberOfCopies: 2,
			drivesPerCopy:  1,
			expected:       false,
		},
		{
			name: "two_copies_missing_member",
			mdStatus: &procfs.MDStat{
				ActivityState: "active",
				DisksActive:   1,
				DisksTotal:    2,
				DisksDown:     1,
			},
			numberOfCopies: 2,
			drivesPerCopy:  1,
			expected:       false,
		},
		{
			name: "two_copies_failed_member",
			mdStatus: &procfs.MDStat{
				ActivityState: "active",
				DisksActive:   2,
				DisksTotal:    2,
				DisksFailed:   1,
			},
			numberOfCopies: 2,
			drivesPerCopy:  1,
			expected:       false,
		},
		{
			// numberOfCopies=1, drivesPerCopy=1: RAID1 with effectiveCopies=2
			// (1 real device + 1 "missing" slot for future relocation)
			name: "single_copy_healthy_degraded",
			mdStatus: &procfs.MDStat{
				ActivityState: "clean",
				DisksActive:   1,
				DisksTotal:    2,
				DisksDown:     1,
			},
			numberOfCopies: 1,
			drivesPerCopy:  1,
			expected:       true,
		},
		{
			// numberOfCopies=1, drivesPerCopy=2: RAID10 with effectiveCopies=2
			// (2 real devices + 2 "missing" slots)
			name: "single_copy_two_drives_healthy_degraded",
			mdStatus: &procfs.MDStat{
				ActivityState: "clean",
				DisksActive:   2,
				DisksTotal:    4,
				DisksDown:     2,
			},
			numberOfCopies: 1,
			drivesPerCopy:  2,
			expected:       true,
		},
		{
			// single-copy with a failed real device is not healthy
			name: "single_copy_failed_real_device",
			mdStatus: &procfs.MDStat{
				ActivityState: "active",
				DisksActive:   0,
				DisksTotal:    2,
				DisksFailed:   1,
				DisksDown:     2,
			},
			numberOfCopies: 1,
			drivesPerCopy:  1,
			expected:       false,
		},
		{
			name: "invalid_expected_members",
			mdStatus: &procfs.MDStat{
				ActivityState: "active",
				DisksActive:   2,
				DisksTotal:    2,
			},
			numberOfCopies: 0,
			drivesPerCopy:  0,
			expected:       false,
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			if actual := mdraid.AreExpectedMembersSynced(testCase.mdStatus, testCase.numberOfCopies, testCase.drivesPerCopy); actual != testCase.expected {
				t.Fatalf("AreExpectedMembersSynced()=%v, want %v", actual, testCase.expected)
			}
		})
	}
}
