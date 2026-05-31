// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume //nolint:testpackage // tests unexported functions

import (
	"slices"
	"testing"

	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

func TestSlotsNeedingExpansion(t *testing.T) { //nolint:funlen // table-driven
	t.Parallel()

	const target = 2 << 30
	// YY=01 → 77777701-..., YY=02 → 77777702-...
	uuid := func(yy string) string { return "777777" + yy + "-aaaa-44a4-9b2a-07d927c803a7" }

	tests := []struct {
		name        string
		present     []blkid.DeviceInfo
		stripeWidth int
		want        []int
	}{
		{
			name:        "empty disk, sw=2, both slots need expansion",
			present:     nil,
			stripeWidth: 2,
			want:        []int{1, 2},
		},
		{
			name: "both slots at target, none need expansion",
			present: []blkid.DeviceInfo{
				{PartitionUUID: uuid("01"), Size: target},
				{PartitionUUID: uuid("02"), Size: target},
			},
			stripeWidth: 2,
			want:        nil,
		},
		{
			name: "slot 1 undersized, slot 2 at target",
			present: []blkid.DeviceInfo{
				{PartitionUUID: uuid("01"), Size: 1 << 30},
				{PartitionUUID: uuid("02"), Size: target},
			},
			stripeWidth: 2,
			want:        []int{1},
		},
		{
			name: "at-target spare covers slot even with undersized original present",
			present: []blkid.DeviceInfo{
				{PartitionUUID: uuid("01"), Size: 1 << 30},                            // old undersized
				{PartitionUUID: "77777701-bbbb-44a4-9b2a-07d927c803a7", Size: target}, // new spare, same YY
			},
			stripeWidth: 1,
			want:        nil,
		},
		{
			name: "undecodable UUID contributes to no slot",
			present: []blkid.DeviceInfo{
				{PartitionUUID: "not-a-meshstor-uuid", Size: target},
			},
			stripeWidth: 1,
			want:        []int{1},
		},
		{
			name:        "sw=1 empty",
			present:     nil,
			stripeWidth: 1,
			want:        []int{1},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := slotsNeedingExpansion(tt.present, target, tt.stripeWidth)
			if !slices.Equal(got, tt.want) {
				t.Fatalf("slotsNeedingExpansion() = %v, want %v", got, tt.want)
			}
		})
	}
}
