// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume //nolint:testpackage // tests unexported addFreshSpareSerialized + presentSlotsByStripe

import (
	"context"
	"fmt"
	"testing"

	"github.com/agiledragon/gomonkey/v2"

	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/internal/mdraid"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

// testMember0 is the in-array member name reused across the serialized-add tests.
const testMember0 = "nvme0n1p3"

// yyUUID builds a valid meshstor partition UUID for stripe slot yy.
// Format: 777777YY-XXXX-44a4-9b2a-07d927c803a7 (36 chars).
func yyUUID(yy int) string {
	return fmt.Sprintf("777777%02d-aaaa-44a4-9b2a-07d927c803a7", yy)
}

// TestAddFreshSpareSerialized_HappyPath verifies the serialized add: one in-array
// member at slot 0 (column 1, the rebuild source), slot 1 missing, and a single
// fresh spare with YY=1. Exactly that spare's /dev path must be --add'ed once,
// with reAdd==false.
func TestAddFreshSpareSerialized_HappyPath(t *testing.T) { //nolint:paralleltest // gomonkey patches package-level funcs
	ctx := context.Background()

	mdDevice := blkid.DeviceInfo{
		Name:     "md0",
		MDAction: "idle",
		MDMembers: map[string]string{
			testMember0: "in_sync",
		},
	}

	// freeSlot 1 → column 1/2 = 0 → wantYY = 1.
	freshSpares := []blkid.DeviceInfo{
		{Name: "nvme2n1", PartitionUUID: yyUUID(1)},
	}

	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)

	// Member occupies slot 0 (column 1) — a surviving rebuild source for the
	// missing slot 1 in the same column.
	patches.ApplyFunc(devicecache.GetDevices, func(_ context.Context) ([]blkid.DeviceInfo, error) {
		return []blkid.DeviceInfo{
			{Name: testMember0, Slot: 0, PartitionUUID: yyUUID(1)},
		}, nil
	})
	patches.ApplyFunc(mdraid.IsDeviceSyncInProgress, func(_ blkid.DeviceInfo) bool {
		return false
	})

	var addedPaths []string
	var addedReAdd []bool
	var addedSlots []int
	patches.ApplyFunc(mdraid.AddMember, func(_ context.Context, _ string, partitionPath string, reAdd bool, slot int) error {
		addedPaths = append(addedPaths, partitionPath)
		addedReAdd = append(addedReAdd, reAdd)
		addedSlots = append(addedSlots, slot)

		return nil
	})

	err := addFreshSpareSerialized(ctx, "local-node", mdDevice, freshSpares, 2, 1)
	if err != nil {
		t.Fatalf("addFreshSpareSerialized returned error: %v", err)
	}
	if len(addedPaths) != 1 {
		t.Fatalf("expected exactly 1 --add, got %d (%v)", len(addedPaths), addedPaths)
	}
	if addedPaths[0] != "/dev/nvme2n1" {
		t.Fatalf("expected /dev/nvme2n1 added, got %q", addedPaths[0])
	}
	if addedReAdd[0] {
		t.Fatal("expected reAdd=false (fresh --add), got reAdd=true")
	}
	if addedSlots[0] != 1 {
		t.Fatalf("expected fresh spare pinned to slot 1 (column 1), got slot %d", addedSlots[0])
	}
}

// TestAddFreshSpareSerialized_SkipsColumnWithoutSurvivor verifies the load-bearing
// gate: when the target stripe column has NO surviving member, there is no rebuild
// source, so the helper must add NOTHING and leave the column for a later Probe.
// The sole member sits in column 2 (slot 2); the lowest missing slot is 0
// (column 1), which is entirely absent.
func TestAddFreshSpareSerialized_SkipsColumnWithoutSurvivor(t *testing.T) { //nolint:paralleltest // gomonkey patches package-level funcs
	ctx := context.Background()

	mdDevice := blkid.DeviceInfo{
		Name:     "md0",
		MDAction: "idle",
		MDMembers: map[string]string{
			testMember0: "in_sync",
		},
	}

	// A fresh spare for the missing column 1 is available, but column 1 has no
	// survivor, so it must not be added.
	freshSpares := []blkid.DeviceInfo{
		{Name: "nvme2n1", PartitionUUID: yyUUID(1)},
	}

	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)

	// Member occupies slot 2 (column 2); column 1 (slots 0,1) is fully missing.
	patches.ApplyFunc(devicecache.GetDevices, func(_ context.Context) ([]blkid.DeviceInfo, error) {
		return []blkid.DeviceInfo{
			{Name: testMember0, Slot: 2, PartitionUUID: yyUUID(2)},
		}, nil
	})
	patches.ApplyFunc(mdraid.IsDeviceSyncInProgress, func(_ blkid.DeviceInfo) bool {
		return false
	})

	addCalled := false
	patches.ApplyFunc(mdraid.AddMember, func(_ context.Context, _ string, _ string, _ bool, _ int) error {
		addCalled = true

		return nil
	})

	err := addFreshSpareSerialized(ctx, "local-node", mdDevice, freshSpares, 2, 2)
	if err != nil {
		t.Fatalf("addFreshSpareSerialized returned error: %v", err)
	}
	if addCalled {
		t.Fatal("expected mdraid.AddMember to NOT be called for a column with no survivor")
	}
}

// TestLowestMissingSlot covers the slot-selection that predicts where the kernel
// seats the next --add. The earlier inverted form returned -1 for every input;
// these cases pin the correct lowest-free-slot behavior.
func TestLowestMissingSlot(t *testing.T) {
	t.Parallel()

	makeMDDevice := func(members ...string) blkid.DeviceInfo {
		memberStates := make(map[string]string, len(members))
		for _, name := range members {
			memberStates[name] = "in_sync"
		}

		return blkid.DeviceInfo{Name: "md0", MDMembers: memberStates}
	}
	devices := func(slots map[string]int) map[string]blkid.DeviceInfo {
		byName := make(map[string]blkid.DeviceInfo, len(slots))
		for name, slot := range slots {
			byName[name] = blkid.DeviceInfo{Name: name, Slot: slot}
		}

		return byName
	}

	tests := []struct {
		name                string
		members             []string
		slots               map[string]int
		effectiveReplicaCnt int
		stripeWidth         int
		want                int
	}{
		{name: "slot 1 missing", members: []string{"a"}, slots: map[string]int{"a": 0}, effectiveReplicaCnt: 2, stripeWidth: 1, want: 1},
		{name: "slot 0 missing", members: []string{"a"}, slots: map[string]int{"a": 1}, effectiveReplicaCnt: 2, stripeWidth: 1, want: 0},
		{name: "empty array lowest is 0", members: nil, slots: nil, effectiveReplicaCnt: 2, stripeWidth: 2, want: 0},
		{name: "middle hole", members: []string{"a", "b", "c"}, slots: map[string]int{"a": 0, "b": 1, "c": 3}, effectiveReplicaCnt: 2, stripeWidth: 2, want: 2},
		{name: "all slots present", members: []string{"a", "b"}, slots: map[string]int{"a": 0, "b": 1}, effectiveReplicaCnt: 2, stripeWidth: 1, want: -1},
		{name: "member missing from device map is skipped", members: []string{"a", "ghost"}, slots: map[string]int{"a": 1}, effectiveReplicaCnt: 2, stripeWidth: 1, want: 0},
		{name: "out-of-range slot is skipped", members: []string{"a"}, slots: map[string]int{"a": 9}, effectiveReplicaCnt: 2, stripeWidth: 1, want: 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := LowestMissingSlot(makeMDDevice(tt.members...), devices(tt.slots), tt.effectiveReplicaCnt, tt.stripeWidth)
			if got != tt.want {
				t.Fatalf("LowestMissingSlot = %d, want %d", got, tt.want)
			}
		})
	}
}
