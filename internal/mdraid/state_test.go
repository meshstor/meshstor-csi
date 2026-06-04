// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package mdraid_test

import (
	"os"
	"path/filepath"
	"slices"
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
		{name: "faulty_blocked", state: "faulty,blocked", want: true},
		{name: "faulty_want_replacement", state: "faulty,want_replacement", want: true},
		{name: "missing", state: "missing", want: true},
		{name: "active", state: "active", want: false},
		{name: "spare", state: "spare", want: false},
		{name: "in_sync", state: "in_sync", want: false},
		{name: "in_sync_want_replacement", state: "in_sync,want_replacement", want: false},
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

//nolint:dupl // table-driven tests for different functions look similar by design
func TestIsMemberBeingReplaced(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		state string
		want  bool
	}{
		{name: "want_replacement_only", state: "want_replacement", want: true},
		{name: "in_sync_want_replacement", state: "in_sync,want_replacement", want: true},
		{name: "in_sync_want_replacement_failfast", state: "in_sync,want_replacement,failfast", want: true},
		{name: "faulty_want_replacement", state: "faulty,want_replacement", want: true},
		{name: "replacement_not_want", state: "replacement", want: false},
		{name: "spare_replacement", state: "spare,replacement", want: false},
		{name: "in_sync", state: "in_sync", want: false},
		{name: "faulty", state: "faulty", want: false},
		{name: "spare", state: "spare", want: false},
		{name: "missing", state: "missing", want: false},
		{name: "empty_string", state: "", want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := mdraid.IsMemberBeingReplaced(tt.state)
			if got != tt.want {
				t.Fatalf("IsMemberBeingReplaced(%q)=%v, want %v", tt.state, got, tt.want)
			}
		})
	}
}

//nolint:dupl // table-driven tests for different functions look similar by design
func TestIsUnsyncedReplacementMember(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		state string
		want  bool
	}{
		{name: "spare_replacement", state: "spare,replacement", want: true},
		{name: "replacement_only", state: "replacement", want: true},
		{name: "replacement_write_mostly", state: "replacement,write_mostly", want: true},
		{name: "in_sync_replacement_completed", state: "in_sync,replacement", want: false},
		{name: "want_replacement_not_replacement", state: "want_replacement", want: false},
		{name: "in_sync_want_replacement", state: "in_sync,want_replacement", want: false},
		{name: "in_sync", state: "in_sync", want: false},
		{name: "faulty", state: "faulty", want: false},
		{name: "spare", state: "spare", want: false},
		{name: "missing", state: "missing", want: false},
		{name: "empty_string", state: "", want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := mdraid.IsUnsyncedReplacementMember(tt.state)
			if got != tt.want {
				t.Fatalf("IsUnsyncedReplacementMember(%q)=%v, want %v", tt.state, got, tt.want)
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
			name: "all_in_sync",
			mdDevice: blkid.DeviceInfo{
				MDMembers: map[string]string{
					"nvme0n1p1": "in_sync",
					"nvme1n1p1": "in_sync",
				},
			},
			want: true,
		},
		{
			name: "one_faulty_one_in_sync",
			mdDevice: blkid.DeviceInfo{
				MDMembers: map[string]string{
					"nvme0n1p1": "in_sync",
					"nvme1n1p1": "faulty",
				},
			},
			want: true,
		},
		{
			name: "one_missing_one_in_sync",
			mdDevice: blkid.DeviceInfo{
				MDMembers: map[string]string{
					"nvme0n1p1": "in_sync",
					"nvme1n1p1": "missing",
				},
			},
			want: true,
		},
		{
			name: "in_sync_with_replacement_flags",
			mdDevice: blkid.DeviceInfo{
				MDMembers: map[string]string{
					"nvme0n1p1": "in_sync,want_replacement",
					"nvme1n1p1": "spare,replacement",
				},
			},
			want: true,
		},
		{
			// {spare, missing} stuck state — the cycle-2 broken array. The
			// spare cannot be promoted (no in_sync source) and the missing
			// slot cannot be removed (kernel still treats it as the data
			// source). Must report not-active so the lifecycle path tears
			// down and reassembles instead of stranding consumers.
			name: "spare_plus_missing_stuck_state",
			mdDevice: blkid.DeviceInfo{
				MDMembers: map[string]string{
					"nvme0n1p1": "spare",
					"nvme1n1p1": "missing",
				},
			},
			want: false,
		},
		{
			name: "all_faulty",
			mdDevice: blkid.DeviceInfo{
				MDMembers: map[string]string{
					"nvme0n1p1": "faulty",
					"nvme1n1p1": "missing",
				},
			},
			want: false,
		},
		{
			name: "single_in_sync_member",
			mdDevice: blkid.DeviceInfo{
				MDMembers: map[string]string{
					"nvme0n1p1": "in_sync",
				},
			},
			want: true,
		},
		{
			name: "single_faulty_member",
			mdDevice: blkid.DeviceInfo{
				MDMembers: map[string]string{
					"nvme0n1p1": "faulty",
				},
			},
			want: false,
		},
		{
			name: "single_spare_member",
			mdDevice: blkid.DeviceInfo{
				MDMembers: map[string]string{
					"nvme0n1p1": "spare",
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
		name         string
		mdDevice     blkid.DeviceInfo
		replicaCount int
		stripeWidth  int
		want         bool
	}{
		{
			name: "all_present",
			mdDevice: blkid.DeviceInfo{
				MDMembers: map[string]string{
					"/dev/nvme0n1p1": "active",
					"/dev/nvme1n1p1": "active",
				},
			},
			replicaCount: 1,
			stripeWidth:  2,
			want:         true,
		},
		{
			name: "one_missing",
			mdDevice: blkid.DeviceInfo{
				MDMembers: map[string]string{
					"/dev/nvme0n1p1": "active",
				},
			},
			replicaCount: 1,
			stripeWidth:  2,
			want:         false,
		},
		{
			// replicaCount=1, stripeWidth=1: sysfs only has the 1 real device
			// (mdadm "missing" placeholders do NOT create dev-* sysfs entries)
			name: "single_replica_single_drive_all_present",
			mdDevice: blkid.DeviceInfo{
				MDMembers: map[string]string{
					"/dev/nvme0n1p1": "in_sync",
				},
			},
			replicaCount: 1,
			stripeWidth:  1,
			want:         true,
		},
		{
			name: "zero_total_zero_present",
			mdDevice: blkid.DeviceInfo{
				MDMembers: map[string]string{},
			},
			replicaCount: 0,
			stripeWidth:  0,
			want:         true,
		},
		{
			name: "faulty_still_counts_as_present",
			mdDevice: blkid.DeviceInfo{
				MDMembers: map[string]string{
					"/dev/nvme0n1p1": "active",
					"/dev/nvme1n1p1": "faulty",
				},
			},
			replicaCount: 1,
			stripeWidth:  2,
			want:         true,
		},
		{
			name: "excess_members_during_replacement",
			mdDevice: blkid.DeviceInfo{
				MDMembers: map[string]string{
					"/dev/nvme0n1p5": "in_sync",
					"/dev/nvme1n1":   "in_sync",
					"/dev/nvme1n2":   "spare",
				},
			},
			replicaCount: 2,
			stripeWidth:  1,
			want:         true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := mdraid.HasAllMembers(tt.mdDevice, tt.replicaCount, tt.stripeWidth)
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
		name         string
		mdStatus     *procfs.MDStat
		replicaCount int
		stripeWidth  int
		expected     bool
	}{
		{
			name: "two_replicas_fully_synced",
			mdStatus: &procfs.MDStat{
				ActivityState: "active",
				DisksActive:   2,
				DisksTotal:    2,
			},
			replicaCount: 2,
			stripeWidth:  1,
			expected:     true,
		},
		{
			name: "two_replicas_clean_state",
			mdStatus: &procfs.MDStat{
				ActivityState: "clean",
				DisksActive:   2,
				DisksTotal:    2,
			},
			replicaCount: 2,
			stripeWidth:  1,
			expected:     true,
		},
		{
			name: "two_replicas_sync_in_progress",
			mdStatus: &procfs.MDStat{
				ActivityState: "resyncing",
				DisksActive:   2,
				DisksTotal:    2,
			},
			replicaCount: 2,
			stripeWidth:  1,
			expected:     false,
		},
		{
			name: "two_replicas_missing_member",
			mdStatus: &procfs.MDStat{
				ActivityState: "active",
				DisksActive:   1,
				DisksTotal:    2,
				DisksDown:     1,
			},
			replicaCount: 2,
			stripeWidth:  1,
			expected:     false,
		},
		{
			name: "two_replicas_failed_member",
			mdStatus: &procfs.MDStat{
				ActivityState: "active",
				DisksActive:   2,
				DisksTotal:    2,
				DisksFailed:   1,
			},
			replicaCount: 2,
			stripeWidth:  1,
			expected:     false,
		},
		{
			// replicaCount=1, stripeWidth=1: RAID1 with effectiveReplicaCount=2
			// (1 real device + 1 "missing" slot for future relocation)
			name: "single_replica_healthy_degraded",
			mdStatus: &procfs.MDStat{
				ActivityState: "clean",
				DisksActive:   1,
				DisksTotal:    2,
				DisksDown:     1,
			},
			replicaCount: 1,
			stripeWidth:  1,
			expected:     true,
		},
		{
			// replicaCount=1, stripeWidth=2: RAID10 with effectiveReplicaCount=2
			// (2 real devices + 2 "missing" slots)
			name: "single_replica_two_drives_healthy_degraded",
			mdStatus: &procfs.MDStat{
				ActivityState: "clean",
				DisksActive:   2,
				DisksTotal:    4,
				DisksDown:     2,
			},
			replicaCount: 1,
			stripeWidth:  2,
			expected:     true,
		},
		{
			// single-replica with a failed real device is not healthy
			name: "single_replica_failed_real_device",
			mdStatus: &procfs.MDStat{
				ActivityState: "active",
				DisksActive:   0,
				DisksTotal:    2,
				DisksFailed:   1,
				DisksDown:     2,
			},
			replicaCount: 1,
			stripeWidth:  1,
			expected:     false,
		},
		{
			name: "invalid_expected_members",
			mdStatus: &procfs.MDStat{
				ActivityState: "active",
				DisksActive:   2,
				DisksTotal:    2,
			},
			replicaCount: 0,
			stripeWidth:  0,
			expected:     false,
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			if actual := mdraid.AreExpectedMembersSynced(testCase.mdStatus, testCase.replicaCount, testCase.stripeWidth); actual != testCase.expected {
				t.Fatalf("AreExpectedMembersSynced()=%v, want %v", actual, testCase.expected)
			}
		})
	}
}

//nolint:funlen // table-driven test
func TestAreDeviceMembersSynced(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		mdDevice     blkid.DeviceInfo
		replicaCount int
		stripeWidth  int
		want         bool
	}{
		{
			name: "two_replicas_fully_synced",
			mdDevice: blkid.DeviceInfo{
				MDState:  "active",
				MDAction: "idle",
				MDMembers: map[string]string{
					"nvme0n1p1": "in_sync",
					"nvme1n1p1": "in_sync",
				},
			},
			replicaCount: 2,
			stripeWidth:  1,
			want:         true,
		},
		{
			name: "two_replicas_clean_state",
			mdDevice: blkid.DeviceInfo{
				MDState:  "clean",
				MDAction: "idle",
				MDMembers: map[string]string{
					"nvme0n1p1": "in_sync",
					"nvme1n1p1": "in_sync",
				},
			},
			replicaCount: 2,
			stripeWidth:  1,
			want:         true,
		},
		{
			name: "sync_in_progress_recover",
			mdDevice: blkid.DeviceInfo{
				MDState:  "active",
				MDAction: "recover",
				MDMembers: map[string]string{
					"nvme0n1p1": "in_sync",
					"nvme1n1p1": "in_sync",
				},
			},
			replicaCount: 2,
			stripeWidth:  1,
			want:         false,
		},
		{
			name: "sync_in_progress_resync",
			mdDevice: blkid.DeviceInfo{
				MDState:  "active",
				MDAction: "resync",
				MDMembers: map[string]string{
					"nvme0n1p1": "in_sync",
					"nvme1n1p1": "in_sync",
				},
			},
			replicaCount: 2,
			stripeWidth:  1,
			want:         false,
		},
		{
			name: "array_inactive",
			mdDevice: blkid.DeviceInfo{
				MDState:  "inactive",
				MDAction: "idle",
				MDMembers: map[string]string{
					"nvme0n1p1": "in_sync",
					"nvme1n1p1": "in_sync",
				},
			},
			replicaCount: 2,
			stripeWidth:  1,
			want:         false,
		},
		{
			name: "faulty_member",
			mdDevice: blkid.DeviceInfo{
				MDState:  "active",
				MDAction: "idle",
				MDMembers: map[string]string{
					"nvme0n1p1": "in_sync",
					"nvme1n1p1": "faulty",
				},
			},
			replicaCount: 2,
			stripeWidth:  1,
			want:         false,
		},
		{
			name: "missing_member",
			mdDevice: blkid.DeviceInfo{
				MDState:  "active",
				MDAction: "idle",
				MDMembers: map[string]string{
					"nvme0n1p1": "in_sync",
					"nvme1n1p1": "missing",
				},
			},
			replicaCount: 2,
			stripeWidth:  1,
			want:         false,
		},
		{
			name: "not_enough_in_sync",
			mdDevice: blkid.DeviceInfo{
				MDState:  "active",
				MDAction: "idle",
				MDMembers: map[string]string{
					"nvme0n1p1": "in_sync",
				},
			},
			replicaCount: 2,
			stripeWidth:  1,
			want:         false,
		},
		{
			// replicaCount=1: only 1 real member expected, placeholder missing
			// slots don't appear in MDMembers
			name: "single_replica_healthy",
			mdDevice: blkid.DeviceInfo{
				MDState:  "clean",
				MDAction: "idle",
				MDMembers: map[string]string{
					"nvme0n1p1": "in_sync",
				},
			},
			replicaCount: 1,
			stripeWidth:  1,
			want:         true,
		},
		{
			name: "single_replica_two_drives_healthy",
			mdDevice: blkid.DeviceInfo{
				MDState:  "clean",
				MDAction: "idle",
				MDMembers: map[string]string{
					"nvme0n1p1": "in_sync",
					"nvme0n1p2": "in_sync",
				},
			},
			replicaCount: 1,
			stripeWidth:  2,
			want:         true,
		},
		{
			name: "invalid_zero_members",
			mdDevice: blkid.DeviceInfo{
				MDState:   "active",
				MDAction:  "idle",
				MDMembers: map[string]string{},
			},
			replicaCount: 0,
			stripeWidth:  0,
			want:         false,
		},
		{
			name: "empty_md_action_treated_as_idle",
			mdDevice: blkid.DeviceInfo{
				MDState:  "active",
				MDAction: "",
				MDMembers: map[string]string{
					"nvme0n1p1": "in_sync",
					"nvme1n1p1": "in_sync",
				},
			},
			replicaCount: 2,
			stripeWidth:  1,
			want:         true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := mdraid.AreDeviceMembersSynced(tt.mdDevice, tt.replicaCount, tt.stripeWidth)
			if got != tt.want {
				t.Fatalf("AreDeviceMembersSynced()=%v, want %v", got, tt.want)
			}
		})
	}
}

func TestExpectedMissingMembers(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		replicaCount int
		stripeWidth  int
		want         int64
	}{
		{name: "single_replica_single_drive", replicaCount: 1, stripeWidth: 1, want: 1},
		{name: "single_replica_two_drives", replicaCount: 1, stripeWidth: 2, want: 2},
		{name: "two_replicas_single_drive", replicaCount: 2, stripeWidth: 1, want: 0},
		{name: "two_replicas_two_drives", replicaCount: 2, stripeWidth: 2, want: 0},
		{name: "three_replicas", replicaCount: 3, stripeWidth: 1, want: 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := mdraid.ExpectedMissingMembers(tt.replicaCount, tt.stripeWidth)
			if got != tt.want {
				t.Fatalf("ExpectedMissingMembers(%d, %d)=%d, want %d", tt.replicaCount, tt.stripeWidth, got, tt.want)
			}
		})
	}
}

//nolint:funlen // it is just many test cases here
func TestCorrectedMDStat(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		mdStat       *procfs.MDStat
		replicaCount int
		stripeWidth  int
		wantTotal    int64
		wantActive   int64
		wantDown     int64
		wantFailed   int64
	}{
		{
			name: "single_replica_healthy",
			mdStat: &procfs.MDStat{
				ActivityState: "clean",
				DisksTotal:    2,
				DisksActive:   1,
				DisksDown:     1,
			},
			replicaCount: 1,
			stripeWidth:  1,
			wantTotal:    1,
			wantActive:   1,
			wantDown:     0,
		},
		{
			name: "single_replica_two_drives_healthy",
			mdStat: &procfs.MDStat{
				ActivityState: "clean",
				DisksTotal:    4,
				DisksActive:   2,
				DisksDown:     2,
			},
			replicaCount: 1,
			stripeWidth:  2,
			wantTotal:    2,
			wantActive:   2,
			wantDown:     0,
		},
		{
			name: "two_replicas_no_correction_needed",
			mdStat: &procfs.MDStat{
				ActivityState: "active",
				DisksTotal:    2,
				DisksActive:   2,
				DisksDown:     0,
			},
			replicaCount: 2,
			stripeWidth:  1,
			wantTotal:    2,
			wantActive:   2,
			wantDown:     0,
		},
		{
			name: "single_replica_with_real_failure",
			mdStat: &procfs.MDStat{
				ActivityState: "active",
				DisksTotal:    2,
				DisksActive:   0,
				DisksDown:     2,
				DisksFailed:   1,
			},
			replicaCount: 1,
			stripeWidth:  1,
			wantTotal:    1,
			wantActive:   0,
			wantDown:     1,
			wantFailed:   1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := mdraid.CorrectedMDStat(tt.mdStat, tt.replicaCount, tt.stripeWidth)
			if got.DisksTotal != tt.wantTotal {
				t.Fatalf("DisksTotal=%d, want %d", got.DisksTotal, tt.wantTotal)
			}
			if got.DisksActive != tt.wantActive {
				t.Fatalf("DisksActive=%d, want %d", got.DisksActive, tt.wantActive)
			}
			if got.DisksDown != tt.wantDown {
				t.Fatalf("DisksDown=%d, want %d", got.DisksDown, tt.wantDown)
			}
			if got.DisksFailed != tt.wantFailed {
				t.Fatalf("DisksFailed=%d, want %d", got.DisksFailed, tt.wantFailed)
			}
		})
	}
}

func TestCorrectedMDStatNil(t *testing.T) {
	t.Parallel()

	got := mdraid.CorrectedMDStat(nil, 1, 1)
	if got != nil {
		t.Fatal("CorrectedMDStat(nil) should return nil")
	}
}

//nolint:funlen // there are just many test cases here
func TestHasExcessMembers(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		mdDevice     blkid.DeviceInfo
		replicaCount int
		stripeWidth  int
		want         bool
	}{
		{
			name: "normal_two_replicas",
			mdDevice: blkid.DeviceInfo{
				MDMembers: map[string]string{"nvme0n1p1": "in_sync", "nvme1n1p1": "in_sync"},
			},
			replicaCount: 2,
			stripeWidth:  1,
			want:         false,
		},
		{
			name: "single_replica_after_relocation",
			mdDevice: blkid.DeviceInfo{
				MDMembers: map[string]string{"nvme0n1p1": "in_sync", "nvme1n1p1": "in_sync"},
			},
			replicaCount: 1,
			stripeWidth:  1,
			want:         true,
		},
		{
			name: "single_replica_two_drives_after_relocation",
			mdDevice: blkid.DeviceInfo{
				MDMembers: map[string]string{
					"nvme0n1p1": "in_sync", "nvme0n1p2": "in_sync",
					"nvme1n1p1": "in_sync", "nvme1n1p2": "in_sync",
				},
			},
			replicaCount: 1,
			stripeWidth:  2,
			want:         true,
		},
		{
			name: "single_replica_no_relocation",
			mdDevice: blkid.DeviceInfo{
				MDMembers: map[string]string{"nvme0n1p1": "in_sync"},
			},
			replicaCount: 1,
			stripeWidth:  1,
			want:         false,
		},
		{
			name: "two_replicas_with_spare",
			mdDevice: blkid.DeviceInfo{
				MDMembers: map[string]string{"nvme0n1p1": "in_sync", "nvme1n1p1": "in_sync", "nvme2n1p1": "spare"},
			},
			replicaCount: 2,
			stripeWidth:  1,
			want:         true,
		},
		{
			name: "no_members",
			mdDevice: blkid.DeviceInfo{
				MDMembers: map[string]string{},
			},
			replicaCount: 1,
			stripeWidth:  1,
			want:         false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := mdraid.HasExcessMembers(tt.mdDevice, tt.replicaCount, tt.stripeWidth)
			if got != tt.want {
				t.Fatalf("HasExcessMembers() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestFindIdleSpareMembers(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		mdMembers map[string]string
		want      []string
	}{
		{
			name:      "no_members",
			mdMembers: map[string]string{},
			want:      nil,
		},
		{
			name:      "all_in_sync",
			mdMembers: map[string]string{"nvme0n1p1": "in_sync", "nvme1n1p1": "in_sync"},
			want:      nil,
		},
		{
			name:      "single_idle_spare",
			mdMembers: map[string]string{"nvme0n1p1": "in_sync", "nvme1n1p1": "idle-spare"},
			want:      []string{"nvme1n1p1"},
		},
		{
			name:      "multiple_idle_spares_sorted",
			mdMembers: map[string]string{"nvme2n1p1": "idle-spare", "nvme0n1p1": "in_sync", "nvme1n1p1": "idle-spare"},
			want:      []string{"nvme1n1p1", "nvme2n1p1"},
		},
		{
			name:      "rebuilding_and_replacement_excluded",
			mdMembers: map[string]string{"nvme0n1p1": "spare", "nvme1n1p1": "spare,replacement", "nvme2n1p1": "idle-spare"},
			want:      []string{"nvme2n1p1"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := mdraid.FindIdleSpareMembers(tt.mdMembers)
			if !slices.Equal(got, tt.want) {
				t.Fatalf("FindIdleSpareMembers() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestFindIdleSpareMember(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		mdMembers map[string]string
		wantFound bool
	}{
		{
			name:      "no_members",
			mdMembers: map[string]string{},
			wantFound: false,
		},
		{
			name:      "all_in_sync",
			mdMembers: map[string]string{"nvme0n1p1": "in_sync", "nvme1n1p1": "in_sync"},
			wantFound: false,
		},
		{
			name:      "idle_spare_member",
			mdMembers: map[string]string{"nvme0n1p1": "in_sync", "nvme1n1p1": "idle-spare"},
			wantFound: true,
		},
		{
			name:      "rebuilding_spare_not_idle",
			mdMembers: map[string]string{"nvme0n1p1": "in_sync", "nvme1n1p1": "spare"},
			wantFound: false,
		},
		{
			name:      "replacement_member_not_idle",
			mdMembers: map[string]string{"nvme0n1p1": "in_sync", "nvme1n1p1": "spare,replacement"},
			wantFound: false,
		},
		{
			name:      "idle_spare_among_others",
			mdMembers: map[string]string{"nvme0n1p1": "in_sync", "nvme1n1p1": "spare,replacement", "nvme2n1p1": "idle-spare"},
			wantFound: true,
		},
		{
			name:      "faulty_not_idle_spare",
			mdMembers: map[string]string{"nvme0n1p1": "faulty", "nvme1n1p1": "in_sync"},
			wantFound: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := mdraid.FindIdleSpareMember(tt.mdMembers)
			if tt.wantFound && got == "" {
				t.Fatal("FindIdleSpareMember() returned empty, want a member name")
			}
			if !tt.wantFound && got != "" {
				t.Fatalf("FindIdleSpareMember() = %q, want empty", got)
			}
		})
	}
}

//nolint:paralleltest,funlen // tests modify mdraid.MDStatPath/MSStatPath globals; covers md and ms cases
func TestGetMDStat_DispatchesByPrefix(t *testing.T) {
	mdContent := `Personalities : [raid1]
md101 : active raid1 nvme0n1p1[0] nvme1n1p1[1]
      1048512 blocks super 1.2 [2/2] [UU]

unused devices: <none>
`
	msContent := `Personalities : [raid1]
ms5 : active raid1 nvme2n1p1[0] nvme3n1p1[1]
      2097024 blocks super 1.2 [2/2] [UU]

unused devices: <none>
`

	mdDir := t.TempDir()
	msDir := t.TempDir()
	mdPath := filepath.Join(mdDir, "mdstat")
	msPath := filepath.Join(msDir, "msstat")

	err := os.WriteFile(mdPath, []byte(mdContent), 0o600)
	if err != nil {
		t.Fatalf("write mdstat: %v", err)
	}
	err = os.WriteFile(msPath, []byte(msContent), 0o600)
	if err != nil {
		t.Fatalf("write msstat: %v", err)
	}

	origMD := mdraid.MDStatPath
	origMS := mdraid.MSStatPath
	mdraid.MDStatPath = mdPath
	mdraid.MSStatPath = msPath
	t.Cleanup(func() {
		mdraid.MDStatPath = origMD
		mdraid.MSStatPath = origMS
	})

	mdStat, err := mdraid.GetMDStat("md101")
	if err != nil {
		t.Fatalf("GetMDStat md101: %v", err)
	}
	if mdStat == nil || mdStat.Name != "md101" {
		t.Fatalf("md101: got %+v, want Name=md101", mdStat)
	}
	if mdStat.DisksTotal != 2 || mdStat.DisksActive != 2 {
		t.Fatalf("md101: got DisksTotal=%d DisksActive=%d, want 2/2", mdStat.DisksTotal, mdStat.DisksActive)
	}

	msStat, err := mdraid.GetMDStat("ms5")
	if err != nil {
		t.Fatalf("GetMDStat ms5: %v", err)
	}
	if msStat == nil || msStat.Name != "ms5" {
		t.Fatalf("ms5: got %+v, want Name=ms5", msStat)
	}
	if msStat.DisksTotal != 2 || msStat.DisksActive != 2 {
		t.Fatalf("ms5: got DisksTotal=%d DisksActive=%d, want 2/2", msStat.DisksTotal, msStat.DisksActive)
	}

	missing, err := mdraid.GetMDStat("md999")
	if err != nil {
		t.Fatalf("GetMDStat md999: %v", err)
	}
	if missing != nil {
		t.Fatalf("md999: got %+v, want nil", missing)
	}
}

//nolint:paralleltest // tests modify mdraid.MSStatPath global
func TestGetMDStat_MissingFileReturnsNil(t *testing.T) {
	tmp := t.TempDir()
	origMS := mdraid.MSStatPath
	mdraid.MSStatPath = filepath.Join(tmp, "does-not-exist")
	t.Cleanup(func() { mdraid.MSStatPath = origMS })

	stat, err := mdraid.GetMDStat("ms5")
	if err != nil {
		t.Fatalf("GetMDStat ms5 with missing file: %v", err)
	}
	if stat != nil {
		t.Fatalf("got %+v, want nil", stat)
	}
}
