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

func TestIsMemberBeingReplaced(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		members map[string]string
		slots   map[string]int
		want    bool
	}{
		{
			name:    "live_replacement_at_the_same_slot",
			members: map[string]string{"old": "in_sync,want_replacement", "new": "spare,replacement"},
			slots:   map[string]int{"old": 0, "new": 0}, want: true,
		},
		{
			name:    "replacement_died",
			members: map[string]string{"old": "in_sync,want_replacement", "new": "faulty,replacement"},
			slots:   map[string]int{"old": 0}, want: false,
		},
		{
			name:    "no_replacement_member",
			members: map[string]string{"old": "in_sync,want_replacement"},
			slots:   map[string]int{"old": 0}, want: false,
		},
		{
			name:    "replacement_at_another_slot",
			members: map[string]string{"old": "in_sync,want_replacement", "new": "spare,replacement"},
			slots:   map[string]int{"old": 0, "new": 2}, want: false,
		},
		{
			name:    "no_want_replacement",
			members: map[string]string{"old": "in_sync", "new": "spare,replacement"},
			slots:   map[string]int{"old": 0, "new": 0}, want: false,
		},
		{
			name:    "old_unpositioned",
			members: map[string]string{"old": "faulty,want_replacement", "new": "spare,replacement"},
			slots:   map[string]int{"new": 0}, want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			mdDevice := blkid.DeviceInfo{MDMembers: tt.members, MDMemberSlots: tt.slots}
			got := mdraid.IsMemberBeingReplaced(mdDevice, "old")
			if got != tt.want {
				t.Fatalf("IsMemberBeingReplaced(%v, slots %v)=%v, want %v", tt.members, tt.slots, got, tt.want)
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
func TestIsMDDeviceOperational(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		mdDevice blkid.DeviceInfo
		want     bool
	}{
		{
			name: "all_in_sync",
			mdDevice: blkid.DeviceInfo{
				MDRaidDisks: 2,
				MDCopies:    2,
				MDMembers: map[string]string{
					"nvme0n1p1": "in_sync",
					"nvme1n1p1": "in_sync",
				},
				MDMemberSlots: map[string]int{"nvme0n1p1": 0, "nvme1n1p1": 1},
			},
			want: true,
		},
		{
			name: "one_faulty_one_in_sync",
			mdDevice: blkid.DeviceInfo{
				MDRaidDisks: 2,
				MDCopies:    2,
				MDMembers: map[string]string{
					"nvme0n1p1": "in_sync",
					"nvme1n1p1": "faulty",
				},
				MDMemberSlots: map[string]int{"nvme0n1p1": 0, "nvme1n1p1": 1},
			},
			want: true,
		},
		{
			name: "one_missing_one_in_sync",
			mdDevice: blkid.DeviceInfo{
				MDRaidDisks: 2,
				MDCopies:    2,
				MDMembers: map[string]string{
					"nvme0n1p1": "in_sync",
					"nvme1n1p1": "missing",
				},
				MDMemberSlots: map[string]int{"nvme0n1p1": 0, "nvme1n1p1": 1},
			},
			want: true,
		},
		{
			name: "in_sync_with_replacement_flags",
			mdDevice: blkid.DeviceInfo{
				MDRaidDisks: 2,
				MDCopies:    2,
				MDMembers: map[string]string{
					"nvme0n1p1": "in_sync,want_replacement",
					"nvme1n1p1": "spare,replacement",
				},
				MDMemberSlots: map[string]int{"nvme0n1p1": 0, "nvme1n1p1": 0},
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
				MDRaidDisks: 2,
				MDCopies:    2,
				MDMembers: map[string]string{
					"nvme0n1p1": "spare",
					"nvme1n1p1": "missing",
				},
				MDMemberSlots: map[string]int{"nvme0n1p1": 0, "nvme1n1p1": 1},
			},
			want: false,
		},
		{
			name: "all_faulty",
			mdDevice: blkid.DeviceInfo{
				MDRaidDisks: 2,
				MDCopies:    2,
				MDMembers: map[string]string{
					"nvme0n1p1": "faulty",
					"nvme1n1p1": "missing",
				},
				MDMemberSlots: map[string]int{"nvme0n1p1": 0, "nvme1n1p1": 1},
			},
			want: false,
		},
		{
			name: "single_in_sync_member",
			mdDevice: blkid.DeviceInfo{
				MDRaidDisks: 2,
				MDCopies:    2,
				MDMembers: map[string]string{
					"nvme0n1p1": "in_sync",
				},
				MDMemberSlots: map[string]int{"nvme0n1p1": 0},
			},
			want: true,
		},
		{
			name: "single_faulty_member",
			mdDevice: blkid.DeviceInfo{
				MDRaidDisks: 2,
				MDCopies:    2,
				MDMembers: map[string]string{
					"nvme0n1p1": "faulty",
				},
				MDMemberSlots: map[string]int{"nvme0n1p1": 0},
			},
			want: false,
		},
		{
			name: "single_spare_member",
			mdDevice: blkid.DeviceInfo{
				MDRaidDisks: 2,
				MDCopies:    2,
				MDMembers: map[string]string{
					"nvme0n1p1": "spare",
				},
				MDMemberSlots: map[string]int{"nvme0n1p1": 0},
			},
			want: false,
		},
		{
			name: "no_members",
			mdDevice: blkid.DeviceInfo{
				MDRaidDisks: 2,
				MDCopies:    2,
				MDMembers:   map[string]string{},
			},
			want: false,
		},
		{
			// array_state "broken": raid1/raid10 refused to fail the last in_sync
			// copy of a mirror and md now rejects every write. The members keep
			// their in_sync flags, so member state alone would call the array
			// alive and leave a dead FS mounted; the only recovery is stop +
			// reassemble, so it must read as inactive.
			name: "broken_array_with_in_sync_members",
			mdDevice: blkid.DeviceInfo{
				MDRaidDisks: 2,
				MDCopies:    2,
				MDState:     mdraid.MDArrayStateBroken,
				MDMembers: map[string]string{
					"nvme0n1p1": "in_sync",
					"nvme1n1p1": "in_sync",
				},
				MDMemberSlots: map[string]int{"nvme0n1p1": 0, "nvme1n1p1": 1},
			},
			want: false,
		},
		{
			name: "clean_array_with_in_sync_members",
			mdDevice: blkid.DeviceInfo{
				MDRaidDisks: 2,
				MDCopies:    2,
				MDState:     mdraid.MDArrayStateClean,
				MDMembers: map[string]string{
					"nvme0n1p1": "in_sync",
				},
				MDMemberSlots: map[string]int{"nvme0n1p1": 0},
			},
			want: true,
		},
		{
			// A raid10 serves only while every mirror column has an in_sync
			// member. A member whose block device is gone reads missing, and
			// the in_sync member of another column must not hide it.
			name: "raid10_column_lost_its_only_in_sync_member",
			mdDevice: blkid.DeviceInfo{
				MDRaidDisks: 4,
				MDCopies:    2,
				MDMembers: map[string]string{
					"nvme0n1p1": "in_sync",
					"nvme1n1p1": "missing",
				},
				MDMemberSlots: map[string]int{"nvme0n1p1": 0, "nvme1n1p1": 2},
			},
			want: false,
		},
		{
			name: "raid10_column_holds_only_a_rebuilding_member",
			mdDevice: blkid.DeviceInfo{
				MDRaidDisks: 4,
				MDCopies:    2,
				MDMembers: map[string]string{
					"nvme0n1p1": "in_sync",
					"nvme1n1p1": "in_sync",
					"nvme2n1p1": "spare",
				},
				MDMemberSlots: map[string]int{"nvme0n1p1": 0, "nvme1n1p1": 1, "nvme2n1p1": 3},
			},
			want: false,
		},
		{
			name: "raid10_every_column_has_an_in_sync_member",
			mdDevice: blkid.DeviceInfo{
				MDRaidDisks: 4,
				MDCopies:    2,
				MDMembers: map[string]string{
					"nvme0n1p1": "faulty",
					"nvme1n1p1": "in_sync",
					"nvme2n1p1": "in_sync",
				},
				MDMemberSlots: map[string]int{"nvme0n1p1": 0, "nvme1n1p1": 1, "nvme2n1p1": 2},
			},
			want: true,
		},
		{
			name: "raid1_one_in_sync_member_of_two",
			mdDevice: blkid.DeviceInfo{
				MDRaidDisks: 2,
				MDCopies:    2,
				MDMembers: map[string]string{
					"nvme0n1p1": "faulty",
					"nvme1n1p1": "in_sync",
				},
				MDMemberSlots: map[string]int{"nvme0n1p1": 0, "nvme1n1p1": 1},
			},
			want: true,
		},
		{
			// Only an md array that is being stopped reads no geometry: no column
			// can be shown to hold an in_sync member.
			name: "unreadable_geometry_is_not_alive",
			mdDevice: blkid.DeviceInfo{
				MDMembers: map[string]string{
					"nvme0n1p1": "in_sync",
					"nvme1n1p1": "in_sync",
				},
				MDMemberSlots: map[string]int{"nvme0n1p1": 0, "nvme1n1p1": 1},
			},
			want: false,
		},
		{
			// An in_sync member whose slot does not read serves no column.
			name: "in_sync_member_without_a_slot_serves_no_column",
			mdDevice: blkid.DeviceInfo{
				MDRaidDisks: 4,
				MDCopies:    2,
				MDMembers: map[string]string{
					"nvme0n1p1": "in_sync",
					"nvme1n1p1": "in_sync",
				},
				MDMemberSlots: map[string]int{"nvme0n1p1": 0},
			},
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := mdraid.IsMDDeviceOperational(tt.mdDevice)
			if got != tt.want {
				t.Fatalf("IsMDDeviceOperational() = %v, want %v", got, tt.want)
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

//nolint:funlen // one table of the md array shapes
func TestMDStatFromDevice(t *testing.T) {
	t.Parallel()

	type member struct {
		name  string
		state string
		slot  int // -1 for no slot
	}
	tests := []struct {
		name       string
		action     string
		raidDisks  int
		members    []member
		wantState  string
		wantTotal  int
		wantActive int
		wantDown   int
		wantFailed int
	}{
		{"raid1, two in sync", "idle", 2, []member{{"a", "in_sync", 0}, {"b", "in_sync", 1}}, "active", 2, 2, 0, 0},
		{"one faulty, attached", "idle", 2, []member{{"a", "faulty", -1}, {"b", "in_sync", 1}}, "active", 2, 1, 1, 1},
		{"one failed, its device gone", "idle", 2, []member{{"a", "missing", 0}, {"b", "in_sync", 1}}, "active", 2, 1, 1, 1},
		{"that one removed", "idle", 2, []member{{"b", "in_sync", 1}}, "active", 2, 1, 1, 0},
		{"recovery", "recover", 2, []member{{"a", "spare", 0}, {"b", "in_sync", 1}}, "recovering", 2, 1, 1, 0},
		{"recovery frozen", "frozen", 2, []member{{"a", "spare", 0}, {"b", "in_sync", 1}}, "active", 2, 1, 1, 0},
		{"idle spare beside a full pair", "idle", 2, []member{{"a", "in_sync", 0}, {"b", "in_sync", 1}, {"c", "idle-spare", -1}}, "active", 2, 2, 0, 0},
		{"two in-sync members in one slot", "idle", 2, []member{{"a", "in_sync", 0}, {"b", "in_sync", 1}, {"c", "in_sync", 1}}, "active", 2, 2, 0, 0},
		{"replacement running", "recover", 2, []member{{"a", "in_sync", 0}, {"b", "in_sync,want_replacement", 1}, {"c", "spare,replacement", 1}}, "recovering", 2, 2, 0, 0},
		{"replacement finished", "idle", 2, []member{{"a", "in_sync", 0}, {"b", "faulty", -1}, {"c", "in_sync", 1}}, "active", 2, 2, 0, 1},
		{"raid10, one removed", "idle", 4, []member{{"b", "in_sync", 1}, {"c", "in_sync", 2}, {"d", "in_sync", 3}}, "active", 4, 3, 1, 0},
		{"no member listed", "idle", 2, nil, "active", 2, 0, 2, 0},
	}

	const syncedPercent = 37.5
	deviceOf := func(action string, raidDisks int, members []member) blkid.DeviceInfo {
		mdDevice := blkid.DeviceInfo{
			Name:          "md101",
			MDAction:      action,
			MDRaidDisks:   raidDisks,
			MDMembers:     map[string]string{},
			MDMemberSlots: map[string]int{},
		}
		for _, m := range members {
			mdDevice.MDMembers[m.name] = m.state
			if m.slot >= 0 {
				mdDevice.MDMemberSlots[m.name] = m.slot
			}
		}

		return mdDevice
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := mdraid.MDStatFromDevice(deviceOf(tt.action, tt.raidDisks, tt.members), syncedPercent)
			if got.Name != "md101" || got.ActivityState != tt.wantState || got.BlocksSyncedPct != syncedPercent {
				t.Fatalf("got Name=%q State=%q Pct=%v, want md101 %q %v", got.Name, got.ActivityState, got.BlocksSyncedPct, tt.wantState, syncedPercent)
			}
			if got.DisksTotal != int64(tt.wantTotal) || got.DisksActive != int64(tt.wantActive) ||
				got.DisksDown != int64(tt.wantDown) || got.DisksFailed != int64(tt.wantFailed) {
				t.Fatalf("got total/active/down/failed = %d/%d/%d/%d, want %d/%d/%d/%d",
					got.DisksTotal, got.DisksActive, got.DisksDown, got.DisksFailed,
					tt.wantTotal, tt.wantActive, tt.wantDown, tt.wantFailed)
			}
		})
	}

	for action, wantState := range map[string]string{"resync": "resyncing", "repair": "resyncing", "check": "checking", "reshape": "reshaping"} {
		t.Run("action "+action, func(t *testing.T) {
			t.Parallel()
			got := mdraid.MDStatFromDevice(deviceOf(action, tests[0].raidDisks, tests[0].members), syncedPercent)
			if got.ActivityState != wantState {
				t.Fatalf("action %s: state %q, want %q", action, got.ActivityState, wantState)
			}
		})
	}
}

func TestIsPositionedInSyncMember(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		member blkid.DeviceInfo
		want   bool
	}{
		{"in-sync in column 1", blkid.DeviceInfo{MDState: "in_sync,write_error", Slot: 0, Column: 1}, true},
		{"in-sync without a slot", blkid.DeviceInfo{MDState: "in_sync", Slot: -1, Column: 1}, false},
		{"in-sync without a column", blkid.DeviceInfo{MDState: "in_sync", Slot: 0, Column: 0}, false},
		{"faulty in column 1", blkid.DeviceInfo{MDState: "faulty", Slot: 0, Column: 1}, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got := mdraid.IsPositionedInSyncMember(tt.member)
			if got != tt.want {
				t.Fatalf("IsPositionedInSyncMember() = %v, want %v", got, tt.want)
			}
		})
	}
}
