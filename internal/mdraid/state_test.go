// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package mdraid_test

import (
	"testing"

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

func TestHasAllMembers(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		mdDevice blkid.DeviceInfo
		want     bool
	}{
		{
			name: "all_present",
			mdDevice: blkid.DeviceInfo{
				MDMembers: map[string]string{
					"/dev/nvme0n1p1": "active",
					"/dev/nvme1n1p1": "active",
				},
				MDMembersTotal: 2,
			},
			want: true,
		},
		{
			name: "one_missing",
			mdDevice: blkid.DeviceInfo{
				MDMembers: map[string]string{
					"/dev/nvme0n1p1": "active",
				},
				MDMembersTotal: 2,
			},
			want: false,
		},
		{
			name: "zero_total_zero_present",
			mdDevice: blkid.DeviceInfo{
				MDMembers:      map[string]string{},
				MDMembersTotal: 0,
			},
			want: true,
		},
		{
			name: "faulty_still_counts_as_present",
			mdDevice: blkid.DeviceInfo{
				MDMembers: map[string]string{
					"/dev/nvme0n1p1": "active",
					"/dev/nvme1n1p1": "faulty",
				},
				MDMembersTotal: 2,
			},
			want: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := mdraid.HasAllMembers(tt.mdDevice)
			if got != tt.want {
				t.Fatalf("HasAllMembers() = %v, want %v", got, tt.want)
			}
		})
	}
}
