// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume //nolint:testpackage // tests unexported addFreshSpareSerialized + presentColumnsCount

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"testing"

	"github.com/agiledragon/gomonkey/v2"

	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/internal/mdraid"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

// testMember0 is the in-array member name reused across the serialized-add tests.
const testMember0 = "nvme0n1p3"

// testSpareNQN names a partition imported from node spare-node.
const testSpareNQN = blkid.NVMEoFSubsystemPrefix + ":tcp:spare-node:local-node"

// yyUUID builds a valid meshstor partition UUID for column yy.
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
		Name:        "md0",
		MDAction:    "idle",
		MDRaidDisks: 2,
		MDCopies:    2,
		MDMembers: map[string]string{
			testMember0: "in_sync",
		},
		MDMemberSlots: map[string]int{testMember0: 0},
	}

	// freeSlot 1 → column 1/2 = 0 → wantYY = 1.
	freshSpares := []blkid.DeviceInfo{
		{Name: "nvme2n1", PartitionUUID: yyUUID(1), NVMEoFQualifiedName: testSpareNQN},
	}

	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)

	// Member occupies slot 0 (column 1) — a surviving rebuild source for the
	// missing slot 1 in the same column.
	patches.ApplyFunc(devicecache.GetDevices, func(_ context.Context) ([]blkid.DeviceInfo, error) {
		return append([]blkid.DeviceInfo{
			{Name: testMember0, Slot: 0, Column: 1, PartitionUUID: yyUUID(1)},
		}, freshSpares...), nil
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

// TestAddFreshSpareSerialized_FillsALaterColumnWhenTheLowestHasNoSpare: with
// two copies away at once (replicaCount 3, stripeWidth 2), the one replacement
// copy holds a single spare per column. Its column-1 spare already took slot 1;
// slot 2 is still missing in column 1 and only the column-2 spare is ready. The
// add must not wait on slot 2: column 2 would stay at one copy while its spare
// sits ready. It is pinned into column 2's lowest missing slot, 4.
func TestAddFreshSpareSerialized_FillsALaterColumnWhenTheLowestHasNoSpare(t *testing.T) { //nolint:paralleltest // gomonkey patches package-level funcs
	ctx := context.Background()

	const column1Member, column1Replacement, column2Member = "nvme0n1p1", "nvme5n1", "nvme0n1p2"
	mdDevice := blkid.DeviceInfo{
		Name:        "md0",
		MDAction:    "idle",
		MDRaidDisks: 6,
		MDCopies:    3,
		MDMembers: map[string]string{
			column1Member:      "in_sync",
			column1Replacement: "in_sync",
			column2Member:      "in_sync",
		},
		MDMemberSlots: map[string]int{column1Member: 0, column1Replacement: 1, column2Member: 3},
	}
	freshSpares := []blkid.DeviceInfo{{Name: "nvme6n1", PartitionUUID: yyUUID(2), NVMEoFQualifiedName: testSpareNQN}}

	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	patches.ApplyFunc(devicecache.GetDevices, func(_ context.Context) ([]blkid.DeviceInfo, error) {
		return append([]blkid.DeviceInfo{
			{Name: column1Member, Slot: 0, Column: 1, PartitionUUID: yyUUID(1)},
			{Name: column1Replacement, Slot: 1, Column: 1, PartitionUUID: yyUUID(1)},
			{Name: column2Member, Slot: 3, Column: 2, PartitionUUID: yyUUID(2)},
		}, freshSpares...), nil
	})
	patches.ApplyFunc(mdraid.IsDeviceSyncInProgress, func(_ blkid.DeviceInfo) bool {
		return false
	})
	var addedPaths []string
	var addedSlots []int
	patches.ApplyFunc(mdraid.AddMember, func(_ context.Context, _ string, partitionPath string, _ bool, slot int) error {
		addedPaths = append(addedPaths, partitionPath)
		addedSlots = append(addedSlots, slot)

		return nil
	})

	err := addFreshSpareSerialized(ctx, "local-node", mdDevice, freshSpares, 3, 2)
	if err != nil {
		t.Fatalf("addFreshSpareSerialized returned error: %v", err)
	}
	if len(addedPaths) != 1 || addedPaths[0] != "/dev/nvme6n1" || addedSlots[0] != 4 {
		t.Fatalf("added %v at slots %v, want /dev/nvme6n1 pinned to slot 4 (column 2's lowest missing slot)", addedPaths, addedSlots)
	}
}

// TestAddFreshSpareSerialized_SkipsColumnWithoutSurvivor verifies the load-bearing
// gate: when the target column has NO surviving member, there is no rebuild
// source, so the helper must add NOTHING and leave the column for a later Probe.
// The sole member sits in column 2 (slot 2); the lowest missing slot is 0
// (column 1), which is entirely absent.
func TestAddFreshSpareSerialized_SkipsColumnWithoutSurvivor(t *testing.T) { //nolint:paralleltest // gomonkey patches package-level funcs
	ctx := context.Background()

	mdDevice := blkid.DeviceInfo{
		Name:        "md0",
		MDAction:    "idle",
		MDRaidDisks: 4,
		MDCopies:    2,
		MDMembers: map[string]string{
			testMember0: "in_sync",
		},
		MDMemberSlots: map[string]int{testMember0: 2},
	}

	// A fresh spare for the missing column 1 is available, but column 1 has no
	// survivor, so it must not be added.
	freshSpares := []blkid.DeviceInfo{
		{Name: "nvme2n1", PartitionUUID: yyUUID(1), NVMEoFQualifiedName: testSpareNQN},
	}

	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)

	// Member occupies slot 2 (column 2); column 1 (slots 0,1) is fully missing.
	patches.ApplyFunc(devicecache.GetDevices, func(_ context.Context) ([]blkid.DeviceInfo, error) {
		return append([]blkid.DeviceInfo{
			{Name: testMember0, Slot: 2, Column: 2, PartitionUUID: yyUUID(2)},
		}, freshSpares...), nil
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

// TestAddFreshSpareSerialized_SkipsWhenGeometryUnreadable pins the fail-closed
// guard: when the array's cached geometry is absent (MDCopies==0 — the layout was
// unreadable/reshaping/legacy at scan time), the helper adds NOTHING and skips the
// tick rather than seating a spare on a guessed geometry. The fixture uses
// MDRaidDisks=2 with MDCopies=0 to isolate the copies==0 guard specifically: in
// production both are 0 together, but a nonzero raidDisks here leaves a free slot
// for the slot search, so the test fails (panics on freeSlot/copies) if the guard
// is removed, not via an array with no free slot.
func TestAddFreshSpareSerialized_SkipsWhenGeometryUnreadable(t *testing.T) { //nolint:paralleltest // gomonkey patches package-level funcs
	ctx := context.Background()

	mdDevice := blkid.DeviceInfo{
		Name:        "md0",
		MDAction:    "idle",
		MDRaidDisks: 2,
		MDCopies:    0, // fail-closed: geometry unreadable at scan time
		MDMembers: map[string]string{
			testMember0: "in_sync",
		},
	}

	freshSpares := []blkid.DeviceInfo{
		{Name: "nvme2n1", PartitionUUID: yyUUID(1), NVMEoFQualifiedName: testSpareNQN},
	}

	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)

	addCalled := false
	patches.ApplyFunc(mdraid.AddMember, func(_ context.Context, _ string, _ string, _ bool, _ int) error {
		addCalled = true

		return nil
	})

	err := addFreshSpareSerialized(ctx, "local-node", mdDevice, freshSpares, 2, 1)
	if err != nil {
		t.Fatalf("addFreshSpareSerialized returned error: %v", err)
	}
	if addCalled {
		t.Fatal("expected mdraid.AddMember to NOT be called when MDCopies==0 (fail closed)")
	}
}

// TestAddFreshSpareSerialized_UnenumerableMemberKeepsSlotBusy pins the
// motivating scenario for array-side slot occupancy: a member whose block device
// is gone from the device scan (NVMe-oF namespace deleted after ctrl-loss-tmo,
// rdev still In_sync and positioned at slot 0 — pre-kick) must keep slot 0 busy.
// mdadm's own --slot pre-check skips a dev-* whose block/dev is unreadable, so
// pinning a spare onto slot 0 would not be refused: the kernel would seat the
// blank spare as the occupant's REPLACEMENT (WantReplacement set by the write
// error that killed it) or fail -EEXIST and leave an unpinned idle spare behind.
// With slot 2 genuinely free (column 2 has a survivor at slot 3) and a YY=2 spare
// available, exactly that spare must be added, pinned to slot 2 — never the
// YY=1 spare onto slot 0.
func TestAddFreshSpareSerialized_UnenumerableMemberKeepsSlotBusy(t *testing.T) { //nolint:paralleltest // gomonkey patches package-level funcs
	ctx := context.Background()

	const vanishedMember = "nvme1n1"
	const column2Member = "nvme0n1p5"
	mdDevice := blkid.DeviceInfo{
		Name:        "md0",
		MDAction:    "idle",
		MDRaidDisks: 4,
		MDCopies:    2,
		MDMembers: map[string]string{
			vanishedMember: blkid.MDMemberStateMissing, // slot 0, column 1: block device gone, rdev still positioned
			testMember0:    "in_sync",                  // slot 1, column 1
			column2Member:  "in_sync",                  // slot 3, column 2
		},
		MDMemberSlots: map[string]int{vanishedMember: 0, testMember0: 1, column2Member: 3},
	}

	freshSpares := []blkid.DeviceInfo{
		{Name: "nvme2n1", PartitionUUID: yyUUID(1), NVMEoFQualifiedName: testSpareNQN},
		{Name: "nvme3n1", PartitionUUID: yyUUID(2), NVMEoFQualifiedName: testSpareNQN},
	}

	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)

	// The vanished member is NOT enumerable: absent from the device cache.
	patches.ApplyFunc(devicecache.GetDevices, func(_ context.Context) ([]blkid.DeviceInfo, error) {
		return append([]blkid.DeviceInfo{
			{Name: testMember0, Slot: 1, Column: 1, PartitionUUID: yyUUID(1)},
			{Name: column2Member, Slot: 3, Column: 2, PartitionUUID: yyUUID(2)},
		}, freshSpares...), nil
	})
	patches.ApplyFunc(mdraid.IsDeviceSyncInProgress, func(_ blkid.DeviceInfo) bool {
		return false
	})

	var addedPaths []string
	var addedSlots []int
	patches.ApplyFunc(mdraid.AddMember, func(_ context.Context, _ string, partitionPath string, _ bool, slot int) error {
		addedPaths = append(addedPaths, partitionPath)
		addedSlots = append(addedSlots, slot)

		return nil
	})

	err := addFreshSpareSerialized(ctx, "local-node", mdDevice, freshSpares, 2, 2)
	if err != nil {
		t.Fatalf("addFreshSpareSerialized returned error: %v", err)
	}
	if len(addedPaths) != 1 {
		t.Fatalf("expected exactly 1 --add, got %d (%v)", len(addedPaths), addedPaths)
	}
	if addedPaths[0] != "/dev/nvme3n1" || addedSlots[0] != 2 {
		t.Fatalf("expected the YY=2 spare /dev/nvme3n1 pinned to slot 2, got %q at slot %d "+
			"(slot 0 is still held by the unenumerable member)", addedPaths[0], addedSlots[0])
	}
}

// TestAddFreshSpareSerialized_UnenumerableMemberFillsArray is the no-free-slot
// half of the motivating scenario: the only hole the device scan can see is
// slot 0, held by a member whose block device is not enumerable. The array is
// full from the kernel's point of view, so nothing must be added even though a
// matching fresh spare is available.
func TestAddFreshSpareSerialized_UnenumerableMemberFillsArray(t *testing.T) { //nolint:paralleltest // gomonkey patches package-level funcs
	ctx := context.Background()

	const vanishedMember = "nvme1n1"
	mdDevice := blkid.DeviceInfo{
		Name:        "md0",
		MDAction:    "idle",
		MDRaidDisks: 2,
		MDCopies:    2,
		MDMembers: map[string]string{
			vanishedMember: blkid.MDMemberStateMissing,
			testMember0:    "in_sync",
		},
		MDMemberSlots: map[string]int{vanishedMember: 0, testMember0: 1},
	}

	freshSpares := []blkid.DeviceInfo{
		{Name: "nvme2n1", PartitionUUID: yyUUID(1), NVMEoFQualifiedName: testSpareNQN},
	}

	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)

	patches.ApplyFunc(devicecache.GetDevices, func(_ context.Context) ([]blkid.DeviceInfo, error) {
		return append([]blkid.DeviceInfo{
			{Name: testMember0, Slot: 1, Column: 1, PartitionUUID: yyUUID(1)},
		}, freshSpares...), nil
	})
	patches.ApplyFunc(mdraid.IsDeviceSyncInProgress, func(_ blkid.DeviceInfo) bool {
		return false
	})

	addCalled := false
	patches.ApplyFunc(mdraid.AddMember, func(_ context.Context, _ string, _ string, _ bool, _ int) error {
		addCalled = true

		return nil
	})

	err := addFreshSpareSerialized(ctx, "local-node", mdDevice, freshSpares, 2, 1)
	if err != nil {
		t.Fatalf("addFreshSpareSerialized returned error: %v", err)
	}
	if addCalled {
		t.Fatal("expected NO --add: slot 0 is held by an unenumerable member, so the array has no free slot")
	}
}

// TestLowestMissingSlot covers the slot-selection that predicts where the kernel
// seats the next --add. Occupancy comes from the array's own sysfs
// (MDMemberSlots), so a member whose block device is not enumerable this scan
// (MDMemberStateMissing, absent from the device map) still keeps its kernel slot
// busy; an unpositioned member (slot none) has no entry and occupies nothing.
func TestLowestMissingSlot(t *testing.T) {
	t.Parallel()

	makeMDDevice := func(memberSlots map[string]int, memberStates map[string]string) blkid.DeviceInfo {
		states := make(map[string]string, len(memberSlots)+len(memberStates))
		for name := range memberSlots {
			states[name] = "in_sync"
		}
		maps.Copy(states, memberStates)

		return blkid.DeviceInfo{Name: "md0", MDMembers: states, MDMemberSlots: memberSlots}
	}

	tests := []struct {
		name         string
		memberSlots  map[string]int
		memberStates map[string]string // overrides/additions to the default in_sync states
		raidDisks    int
		want         int
	}{
		{name: "slot 1 missing", memberSlots: map[string]int{"a": 0}, raidDisks: 2, want: 1},
		{name: "slot 0 missing", memberSlots: map[string]int{"a": 1}, raidDisks: 2, want: 0},
		{name: "empty array lowest is 0", memberSlots: nil, raidDisks: 4, want: 0},
		{name: "middle hole", memberSlots: map[string]int{"a": 0, "b": 1, "c": 3}, raidDisks: 4, want: 2},
		{name: "all slots present", memberSlots: map[string]int{"a": 0, "b": 1}, raidDisks: 2, want: -1},
		{
			name:         "vanished member keeps its slot busy",
			memberSlots:  map[string]int{"a": 1, "ghost": 0},
			memberStates: map[string]string{"ghost": blkid.MDMemberStateMissing},
			raidDisks:    2,
			want:         -1,
		},
		{
			name:         "idle spare occupies no slot",
			memberSlots:  map[string]int{"a": 0},
			memberStates: map[string]string{"spare": blkid.MDMemberStateIdleSpare},
			raidDisks:    2,
			want:         1,
		},
		{
			name:         "active replacement shares its primary's slot",
			memberSlots:  map[string]int{"a": 0, "a-replacement": 0},
			memberStates: map[string]string{"a-replacement": "spare,replacement"},
			raidDisks:    2,
			want:         1,
		},
		{name: "out-of-range slot is skipped", memberSlots: map[string]int{"a": 9}, raidDisks: 2, want: 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := LowestMissingSlot(makeMDDevice(tt.memberSlots, tt.memberStates), tt.raidDisks)
			if got != tt.want {
				t.Fatalf("LowestMissingSlot() = %d, want %d", got, tt.want)
			}
		})
	}
}

// TestPresentColumnsCount pins the survivor accounting the add path relies on:
// members are grouped by DeviceInfo.Column, and ONLY in-sync members count (a
// still-syncing member is not a complete rebuild source). Out-of-range and
// unpositioned (Column==-1) members are skipped.
func TestPresentColumnsCount(t *testing.T) {
	t.Parallel()

	mdDevice := blkid.DeviceInfo{
		Name: "md0",
		MDMembers: map[string]string{
			"insync-col1":       "in_sync",
			"syncing-col2":      "spare", // rebuilding, NOT a survivor
			"insync-col2":       "in_sync",
			"unpositioned":      "in_sync",
			"syncing-only-col3": "spare",
		},
	}
	deviceByName := map[string]blkid.DeviceInfo{
		"insync-col1":       {Name: "insync-col1", Column: 1},
		"syncing-col2":      {Name: "syncing-col2", Column: 2},
		"insync-col2":       {Name: "insync-col2", Column: 2},
		"unpositioned":      {Name: "unpositioned", Column: -1},
		"syncing-only-col3": {Name: "syncing-only-col3", Column: 3},
	}

	got := presentColumnsCount(mdDevice, deviceByName, 3)

	if got[1] != 1 {
		t.Errorf("column 1 count = %d, want 1", got[1])
	}
	if got[2] != 1 {
		t.Errorf("column 2 count = %d, want 1 (syncing member must NOT be counted)", got[2])
	}
	if got[3] != 0 {
		t.Errorf("column 3 count = %d, want 0 (a column whose sole member is syncing has no survivor)", got[3])
	}
}

// TestColumnFreeSlot pins the per-column slot choice the pinned add relies on:
// the lowest free slot INSIDE the column's own slot range — never the global
// lowest hole, which is what the kernel picks for an unpinned add.
func TestColumnFreeSlot(t *testing.T) {
	t.Parallel()

	// replicaCount=1, stripeWidth=2: column 1 = slots {0,1}, column 2 = {2,3};
	// one member per column, so each column keeps one free slot.
	array := blkid.DeviceInfo{MDRaidDisks: 4, MDCopies: 2}

	cases := []struct {
		name string
		yy   int
		busy map[int]bool
		want int
	}{
		{name: "column 1 offers its own free slot 1", yy: 1, busy: map[int]bool{0: true, 2: true}, want: 1},
		{name: "column 2 offers slot 3, not the lower hole in column 1", yy: 2, busy: map[int]bool{0: true, 2: true}, want: 3},
		{name: "a slot handed out earlier in the same call is not offered twice", yy: 1, busy: map[int]bool{0: true, 1: true, 2: true}, want: -1},
		{name: "a column beyond the geometry has no slot", yy: 3, busy: map[int]bool{0: true, 2: true}, want: -1},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			got := columnFreeSlot(array, testCase.yy, testCase.busy)
			if got != testCase.want {
				t.Fatalf("columnFreeSlot(yy=%d) = %d, want %d", testCase.yy, got, testCase.want)
			}
		})
	}
}

// TestAddFreshSpareSerialized_RefusesSpareBesideItsNodesCopy: the heal must not
// seat a fresh spare into the free slot of a column whose surviving copy is on
// the spare's own node (a resize stages such a spare beside the member it will
// replace): from replicaCount 2 the node would hold both copies of the column,
// and the slot would be gone for a node that lacks one. At replicaCount 1 the
// resize relies on that very seat, so the spare is pinned beside its member.
//
//nolint:paralleltest // gomonkey patches package-level funcs
func TestAddFreshSpareSerialized_RefusesSpareBesideItsNodesCopy(t *testing.T) {
	cases := []struct {
		name         string
		replicaCount int
		wantSlots    []int
	}{
		{name: "two copies keep the spare out", replicaCount: 2, wantSlots: nil},
		{name: "a single copy takes the spare beside its member", replicaCount: 1, wantSlots: []int{1}},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			ctx := context.Background()

			// Slot 0: column 1's survivor, imported from spare-node. Slot 1: the
			// other node's copy, removed.
			mdDevice := blkid.DeviceInfo{
				Name:          "md0",
				MDAction:      "idle",
				MDRaidDisks:   2,
				MDCopies:      2,
				MDMembers:     map[string]string{testMember0: "in_sync"},
				MDMemberSlots: map[string]int{testMember0: 0},
			}
			freshSpares := []blkid.DeviceInfo{
				{Name: "nvme2n1", PartitionUUID: yyUUID(1), NVMEoFQualifiedName: testSpareNQN},
			}

			patches := gomonkey.NewPatches()
			t.Cleanup(patches.Reset)
			patches.ApplyFunc(devicecache.GetDevices, func(_ context.Context) ([]blkid.DeviceInfo, error) {
				return append([]blkid.DeviceInfo{
					{Name: testMember0, Slot: 0, Column: 1, PartitionUUID: yyUUID(1), NVMEoFQualifiedName: testSpareNQN},
				}, freshSpares...), nil
			})
			patches.ApplyFunc(mdraid.IsDeviceSyncInProgress, func(_ blkid.DeviceInfo) bool {
				return false
			})
			var addedSlots []int
			patches.ApplyFunc(mdraid.AddMember, func(_ context.Context, _ string, _ string, _ bool, slot int) error {
				addedSlots = append(addedSlots, slot)

				return nil
			})

			err := addFreshSpareSerialized(ctx, "local-node", mdDevice, freshSpares, testCase.replicaCount, 1)
			if err != nil {
				t.Fatalf("addFreshSpareSerialized returned error: %v", err)
			}
			if !slices.Equal(addedSlots, testCase.wantSlots) {
				t.Fatalf("added at slots %v, want %v (from replicaCount 2 a spare stays out beside its node's copy of the column)", addedSlots, testCase.wantSlots)
			}
		})
	}
}

// TestAddFreshSpareSerialized_FillsAnotherColumnWhileOneRecovers: a recovery
// holds only its own column. Column 1's slot-1 member still rebuilds and its
// slot 2 is missing (replicaCount 3, stripeWidth 2), so column 1 takes no
// second spare this tick, while column 2's missing slot 4 is filled beside the
// running recovery. A resync holds the whole array.
//
//nolint:paralleltest // gomonkey patches package-level funcs
func TestAddFreshSpareSerialized_FillsAnotherColumnWhileOneRecovers(t *testing.T) {
	testCases := []struct {
		name      string
		action    string
		wantSlots []int
	}{
		{name: "recovery", action: mdraid.MDActionRecover, wantSlots: []int{4}},
		{name: "resync", action: "resync"},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			mdDevice := blkid.DeviceInfo{
				Name:        "md0",
				MDAction:    testCase.action,
				MDRaidDisks: 6,
				MDCopies:    3,
				MDMembers: map[string]string{
					testMember0: mdraid.MemberStateInSync,
					"nvme0n1p4": mdraid.MemberStateSpare, // column 1's second member, still rebuilding
					"nvme0n1p5": mdraid.MemberStateInSync,
				},
				MDMemberSlots: map[string]int{testMember0: 0, "nvme0n1p4": 1, "nvme0n1p5": 3},
			}
			freshSpares := []blkid.DeviceInfo{
				{Name: "nvme2n1", PartitionUUID: yyUUID(1), NVMEoFQualifiedName: testSpareNQN},
				{Name: "nvme3n1", PartitionUUID: yyUUID(2), NVMEoFQualifiedName: testSpareNQN},
			}
			patches := gomonkey.ApplyFunc(devicecache.GetDevices, func(_ context.Context) ([]blkid.DeviceInfo, error) {
				return append([]blkid.DeviceInfo{
					{Name: testMember0, Slot: 0, Column: 1, PartitionUUID: yyUUID(1)},
					{Name: "nvme0n1p4", Slot: 1, Column: 1, PartitionUUID: yyUUID(1)},
					{Name: "nvme0n1p5", Slot: 3, Column: 2, PartitionUUID: yyUUID(2)},
				}, freshSpares...), nil
			})
			t.Cleanup(patches.Reset)
			var addedSlots []int
			patches.ApplyFunc(mdraid.AddMember, func(_ context.Context, _ string, _ string, _ bool, slot int) error {
				addedSlots = append(addedSlots, slot)

				return nil
			})

			err := addFreshSpareSerialized(context.Background(), "local-node", mdDevice, freshSpares, 3, 2)
			if err != nil {
				t.Fatalf("addFreshSpareSerialized returned error: %v", err)
			}
			if !slices.Equal(addedSlots, testCase.wantSlots) {
				t.Fatalf("pinned slots %v, want %v (column 1 still syncs a member; a recovery holds only its own column)", addedSlots, testCase.wantSlots)
			}
		})
	}
}

// errNotLargeEnough is mdadm's refusal of a partition smaller than the array's
// members.
var errNotLargeEnough = errors.New("not large enough to join array")

// TestAddFreshSpareSerialized_SkipsSpareTooSmallForTheArray: a heal carved F
// before the array grew, and the resize carved F' of the same column at the
// new size. mdadm refuses F, so offering it first and returning its error
// left the column degraded with F' ready. F is left out; F' is pinned.
//
//nolint:paralleltest // gomonkey patches package-level funcs
func TestAddFreshSpareSerialized_SkipsSpareTooSmallForTheArray(t *testing.T) {
	mdDevice := blkid.DeviceInfo{
		Name:          "md0",
		MDAction:      mdraid.MDActionIdle,
		MDRaidDisks:   2,
		MDCopies:      2,
		Size:          2145386496,
		MDMembers:     map[string]string{testMember0: mdraid.MemberStateInSync},
		MDMemberSlots: map[string]int{testMember0: 0},
	}
	freshSpares := []blkid.DeviceInfo{
		{Name: "nvme2n1", PartitionUUID: yyUUID(1), NVMEoFQualifiedName: testSpareNQN, Size: 1073741824},
		{Name: "nvme3n1", PartitionUUID: "77777701-bbbb-44a4-9b2a-07d927c803a7", NVMEoFQualifiedName: testSpareNQN, Size: 2147483648},
	}
	patches := gomonkey.ApplyFunc(devicecache.GetDevices, func(_ context.Context) ([]blkid.DeviceInfo, error) {
		return append([]blkid.DeviceInfo{{Name: testMember0, Slot: 0, Column: 1, PartitionUUID: yyUUID(1)}}, freshSpares...), nil
	})
	t.Cleanup(patches.Reset)
	var adds []string
	patches.ApplyFunc(mdraid.AddMember, func(_ context.Context, _ string, partitionPath string, _ bool, slot int) error {
		adds = append(adds, fmt.Sprintf("%s@%d", partitionPath, slot))
		if partitionPath == "/dev/nvme2n1" {
			return errNotLargeEnough
		}

		return nil
	})

	err := addFreshSpareSerialized(context.Background(), "local-node", mdDevice, freshSpares, 2, 1)
	if err != nil {
		t.Fatalf("addFreshSpareSerialized returned error: %v", err)
	}
	want := []string{"/dev/nvme3n1@1"}
	if !slices.Equal(adds, want) {
		t.Fatalf("adds = %v, want %v (the partition too small for the array left out, the right-sized one pinned)", adds, want)
	}
}

// TestAddFreshSpareSerialized_SizeSkipLeavesUnreadSizesToMdadm: a size that did
// not read (0) skips nothing, and the rule compares the array's size with
// the partition's size times stripeWidth.
//
//nolint:paralleltest // gomonkey patches package-level funcs
func TestAddFreshSpareSerialized_SizeSkipLeavesUnreadSizesToMdadm(t *testing.T) {
	oneColumn := []blkid.DeviceInfo{{Name: testMember0, Slot: 0, Column: 1, PartitionUUID: yyUUID(1)}}
	twoColumns := []blkid.DeviceInfo{
		{Name: testMember0, Slot: 0, Column: 1, PartitionUUID: yyUUID(1)},
		{Name: "nvme0n1p4", Slot: 2, Column: 2, PartitionUUID: yyUUID(2)},
	}
	cases := []struct {
		name          string
		raidDisks     int
		stripeWidth   int
		mdDeviceSize  uint64
		partitionSize uint64
		devices       []blkid.DeviceInfo
	}{
		{name: "partition size unread", raidDisks: 2, stripeWidth: 1, mdDeviceSize: 2145386496, partitionSize: 0, devices: oneColumn},
		{name: "array size unread", raidDisks: 2, stripeWidth: 1, mdDeviceSize: 0, partitionSize: 1073741824, devices: oneColumn},
		{name: "two columns, partition at half the array", raidDisks: 4, stripeWidth: 2, mdDeviceSize: 4290772992, partitionSize: 2145386496, devices: twoColumns},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			members := map[string]string{}
			slots := map[string]int{}
			for _, device := range testCase.devices {
				members[device.Name] = mdraid.MemberStateInSync
				slots[device.Name] = device.Slot
			}
			mdDevice := blkid.DeviceInfo{
				Name: "md0", MDAction: mdraid.MDActionIdle, MDRaidDisks: testCase.raidDisks, MDCopies: 2,
				Size: testCase.mdDeviceSize, MDMembers: members, MDMemberSlots: slots,
			}
			freshSpares := []blkid.DeviceInfo{
				{Name: "nvme2n1", PartitionUUID: yyUUID(1), NVMEoFQualifiedName: testSpareNQN, Size: testCase.partitionSize},
			}
			patches := gomonkey.ApplyFunc(devicecache.GetDevices, func(_ context.Context) ([]blkid.DeviceInfo, error) {
				return slices.Concat(testCase.devices, freshSpares), nil
			})
			t.Cleanup(patches.Reset)
			var adds []string
			patches.ApplyFunc(mdraid.AddMember, func(_ context.Context, _ string, partitionPath string, _ bool, slot int) error {
				adds = append(adds, fmt.Sprintf("%s@%d", partitionPath, slot))

				return nil
			})

			err := addFreshSpareSerialized(context.Background(), "local-node", mdDevice, freshSpares, 2, testCase.stripeWidth)
			if err != nil {
				t.Fatalf("addFreshSpareSerialized returned error: %v", err)
			}
			want := []string{"/dev/nvme2n1@1"}
			if !slices.Equal(adds, want) {
				t.Fatalf("adds = %v, want %v (the size rule must not skip this partition)", adds, want)
			}
		})
	}
}

// testRefusedSparePath is the fresh spare mdadm refuses in the retry tests.
const testRefusedSparePath = "/dev/nvme2n1"

// slotRefusedError is an mdadm refusal that names the refused partition.
type slotRefusedError struct{ path string }

func (e slotRefusedError) Error() string { return "mdadm refused " + e.path }

// retryArray is a one-column array with its in_sync member at slot 0 and
// raidDisks-1 free slots.
func retryArray(raidDisks int) blkid.DeviceInfo {
	return blkid.DeviceInfo{
		Name: "md0", MDAction: mdraid.MDActionIdle, MDRaidDisks: raidDisks, MDCopies: raidDisks,
		MDMembers:     map[string]string{testMember0: mdraid.MemberStateInSync},
		MDMemberSlots: map[string]int{testMember0: 0},
	}
}

// retrySpares are two fresh remote partitions of column 1: F, then F'.
func retrySpares() []blkid.DeviceInfo {
	return []blkid.DeviceInfo{
		{Name: "nvme2n1", PartitionUUID: yyUUID(1), NVMEoFQualifiedName: testSpareNQN},
		{Name: "nvme3n1", PartitionUUID: "77777701-bbbb-44a4-9b2a-07d927c803a7", NVMEoFQualifiedName: testSpareNQN},
	}
}

// patchRetryScan stubs the device scan with the member and retrySpares. A
// retry uses the scan the call started from, so a second read fails the test.
func patchRetryScan(t *testing.T) *gomonkey.Patches {
	t.Helper()
	member := blkid.DeviceInfo{Name: testMember0, Slot: 0, Column: 1, PartitionUUID: yyUUID(1)}
	reads := 0
	patches := gomonkey.ApplyFunc(devicecache.GetDevices, func(_ context.Context) ([]blkid.DeviceInfo, error) {
		reads++
		if reads > 1 {
			t.Errorf("device scan read %d times, want once per call", reads)
		}

		return slices.Concat([]blkid.DeviceInfo{member}, retrySpares()), nil
	})
	t.Cleanup(patches.Reset)

	return patches
}

// TestAddFreshSpareSerialized_RetriesTheNextSpareForTheSameSlotAfterARefusal:
// mdadm can refuse a partition the size rule lets through (one within mdadm's
// data offset of the member size). The refusal must not end the call while
// another fresh spare of the column is ready: it is tried for the same slot.
//
//nolint:paralleltest // gomonkey patches package-level funcs
func TestAddFreshSpareSerialized_RetriesTheNextSpareForTheSameSlotAfterARefusal(t *testing.T) {
	patches := patchRetryScan(t)
	var adds []string
	patches.ApplyFunc(mdraid.AddMember, func(_ context.Context, _ string, partitionPath string, _ bool, slot int) error {
		adds = append(adds, fmt.Sprintf("%s@%d", partitionPath, slot))
		if partitionPath == testRefusedSparePath {
			return slotRefusedError{path: partitionPath}
		}

		return nil
	})

	err := addFreshSpareSerialized(context.Background(), "local-node", retryArray(2), retrySpares(), 2, 1)
	if err != nil {
		t.Fatalf("addFreshSpareSerialized returned error: %v", err)
	}
	want := []string{testRefusedSparePath + "@1", "/dev/nvme3n1@1"}
	if !slices.Equal(adds, want) {
		t.Fatalf("adds = %v, want %v (the next fresh spare tried for the refused slot)", adds, want)
	}
}

// TestAddFreshSpareSerialized_StopsAtTheRefusedSlot: the array view is read
// before this tick's re-adds, so a refused slot may now hold a returning
// member. Moving on to the column's next free slot would seat a fresh spare
// beside that member's recovery: two members syncing in one column. After a
// refusal only the refused slot is retried, and the first error returned.
//
//nolint:paralleltest // gomonkey patches package-level funcs
func TestAddFreshSpareSerialized_StopsAtTheRefusedSlot(t *testing.T) {
	patches := patchRetryScan(t)
	var adds []string
	patches.ApplyFunc(mdraid.AddMember, func(_ context.Context, _ string, partitionPath string, _ bool, slot int) error {
		adds = append(adds, fmt.Sprintf("%s@%d", partitionPath, slot))

		return slotRefusedError{path: partitionPath}
	})

	err := addFreshSpareSerialized(context.Background(), "local-node", retryArray(3), retrySpares(), 3, 1)
	wantErr := slotRefusedError{path: testRefusedSparePath}
	if !errors.Is(err, wantErr) {
		t.Fatalf("err = %v, want the first refusal %v", err, wantErr)
	}
	want := []string{testRefusedSparePath + "@1", "/dev/nvme3n1@1"}
	if !slices.Equal(adds, want) {
		t.Fatalf("adds = %v, want %v (never a later slot after a refusal)", adds, want)
	}
}

// TestAddFreshSpareSerialized_ReadsAFreshDeviceScan: the spares were picked
// from an earlier scan, so the call drops the cache before its one read and
// checks each spare against what the names resolve to now.
//
//nolint:paralleltest // gomonkey patches package-level funcs
func TestAddFreshSpareSerialized_ReadsAFreshDeviceScan(t *testing.T) {
	invalidated := false
	patches := gomonkey.ApplyFunc(devicecache.Invalidate, func(_ context.Context) { invalidated = true })
	t.Cleanup(patches.Reset)
	member := blkid.DeviceInfo{Name: testMember0, Slot: 0, Column: 1, PartitionUUID: yyUUID(1)}
	patches.ApplyFunc(devicecache.GetDevices, func(_ context.Context) ([]blkid.DeviceInfo, error) {
		if !invalidated {
			t.Error("device scan read before the cache was invalidated")
		}

		return slices.Concat([]blkid.DeviceInfo{member}, retrySpares()), nil
	})
	patches.ApplyFunc(mdraid.AddMember, func(_ context.Context, _ string, _ string, _ bool, _ int) error { return nil })

	err := addFreshSpareSerialized(context.Background(), "local-node", retryArray(2), retrySpares(), 2, 1)
	if err != nil {
		t.Fatalf("addFreshSpareSerialized returned error: %v", err)
	}
}

// TestAddFreshSpareSerialized_SkipsASpareWhoseNameNowHoldsAnotherPartition:
// mdadm writes a superblock onto whatever the name resolves to now. A name
// that an NVMe-oF reconnect gave to another partition since the spares were
// picked is left out, on the first add as on a retry.
//
//nolint:paralleltest // gomonkey patches package-level funcs
func TestAddFreshSpareSerialized_SkipsASpareWhoseNameNowHoldsAnotherPartition(t *testing.T) {
	renamed := retrySpares()
	renamed[0].PartitionUUID = "77777701-cccc-44a4-9b2a-07d927c803a7"
	member := blkid.DeviceInfo{Name: testMember0, Slot: 0, Column: 1, PartitionUUID: yyUUID(1)}
	patches := gomonkey.ApplyFunc(devicecache.GetDevices, func(_ context.Context) ([]blkid.DeviceInfo, error) {
		return slices.Concat([]blkid.DeviceInfo{member}, renamed), nil
	})
	t.Cleanup(patches.Reset)
	var adds []string
	patches.ApplyFunc(mdraid.AddMember, func(_ context.Context, _ string, partitionPath string, _ bool, slot int) error {
		adds = append(adds, fmt.Sprintf("%s@%d", partitionPath, slot))

		return nil
	})

	err := addFreshSpareSerialized(context.Background(), "local-node", retryArray(2), retrySpares(), 2, 1)
	if err != nil {
		t.Fatalf("addFreshSpareSerialized returned error: %v", err)
	}
	want := []string{"/dev/nvme3n1@1"}
	if !slices.Equal(adds, want) {
		t.Fatalf("adds = %v, want %v (a renamed device is never added)", adds, want)
	}
}

// TestAddFreshSpareSerialized_AddsOnlyIntoTheArrayTheScanShowed: a stopped md
// array's name is free at once, and the next one assembled on the node takes
// it. An add by the old name would copy another volume's data onto the spare.
//
//nolint:paralleltest // gomonkey patches package-level funcs
func TestAddFreshSpareSerialized_AddsOnlyIntoTheArrayTheScanShowed(t *testing.T) {
	const thisUUID, otherUUID = "77777801-d712-4d33-8076-03166f8f8fa1", "77777801-bbbb-4b4b-9b2a-17d927c803a7"
	testCases := []struct {
		name     string
		arrays   []blkid.DeviceInfo // the md arrays that run when the add starts
		wantAdds []string
	}{
		{name: "the same array", arrays: []blkid.DeviceInfo{{Name: "md0", MDUUID: thisUUID}}, wantAdds: []string{testRefusedSparePath + "@1"}},
		{name: "another array has the name, this one runs under a new name", arrays: []blkid.DeviceInfo{{Name: "md0", MDUUID: otherUUID}, {Name: "md1", MDUUID: thisUUID}}},
		{name: "the name is gone", arrays: []blkid.DeviceInfo{{Name: "md1", MDUUID: thisUUID}}},
		{name: "the UUID is unreadable", arrays: []blkid.DeviceInfo{{Name: "md0"}}},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			member := blkid.DeviceInfo{Name: testMember0, Slot: 0, Column: 1, PartitionUUID: yyUUID(1)}
			patches := gomonkey.ApplyFunc(devicecache.GetDevices, func(_ context.Context) ([]blkid.DeviceInfo, error) {
				return slices.Concat([]blkid.DeviceInfo{member}, testCase.arrays, retrySpares()), nil
			})
			t.Cleanup(patches.Reset)
			var adds []string
			patches.ApplyFunc(mdraid.AddMember, func(_ context.Context, _ string, partitionPath string, _ bool, slot int) error {
				adds = append(adds, fmt.Sprintf("%s@%d", partitionPath, slot))

				return nil
			})
			mdDevice := retryArray(2)
			mdDevice.MDUUID = thisUUID

			err := addFreshSpareSerialized(context.Background(), "local-node", mdDevice, retrySpares(), 2, 1)
			if !slices.Equal(adds, testCase.wantAdds) {
				t.Fatalf("adds = %v, want %v", adds, testCase.wantAdds)
			}
			if len(testCase.wantAdds) == 0 && !errors.Is(err, ErrMDDeviceNotFound) {
				t.Fatalf("err = %v, want %v", err, ErrMDDeviceNotFound)
			}
			if len(testCase.wantAdds) > 0 && err != nil {
				t.Fatalf("addFreshSpareSerialized returned error: %v", err)
			}
		})
	}
}
