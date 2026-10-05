// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume_test

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"testing"

	"github.com/agiledragon/gomonkey/v2"

	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/internal/mdraid"
	"github.com/meshstor/meshstor-csi/internal/volume"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

const (
	addTestMDName = "md101"
	addTestMDUUID = "test-md-uuid"
	addTestNodeID = "ms-01-02"
	column1UUID   = "77777701-aaaa-44a4-9b2a-07d927c803a7"
	column2UUID   = "77777702-aaaa-44a4-9b2a-07d927c803a7"
)

// addCall is one mdadm add the seat issued.
type addCall struct {
	path  string
	reAdd bool
	slot  int
}

// seatFixture records what AddPartitionsToMDDevice handed to mdadm.
type seatFixture struct {
	adds        []addCall // single AddMember calls (fresh pinned/idle adds and stale re-adds)
	batchReAdds []string  // the non-empty path's AddMembers(reAdd=true)
	addErr      error
}

// stagedArrayView is the fresh scan the seat reads: the replicaCount=1,
// stripeWidth=2 array (four slots, one member per column at slots 0 and 2, so
// slots 1 and 3 are the columns' free slots) plus the given candidates.
func stagedArrayView(candidates ...blkid.DeviceInfo) []blkid.DeviceInfo {
	array := blkid.DeviceInfo{
		Name: addTestMDName, DeviceType: blkid.TypeMD10, MDUUID: addTestMDUUID,
		MDState: mdraid.MDArrayStateActive, MDAction: "idle", MDRaidDisks: 4, MDCopies: 2,
		MDMembers:     map[string]string{"nvme0n1p1": mdraid.MemberStateInSync, "nvme0n1p2": mdraid.MemberStateInSync},
		MDMemberSlots: map[string]int{"nvme0n1p1": 0, "nvme0n1p2": 2},
	}
	members := []blkid.DeviceInfo{
		{Name: "nvme0n1p1", PartitionUUID: column1UUID, MDUUID: addTestMDUUID, Column: 1, Slot: 0, Holders: []string{addTestMDName}},
		{Name: "nvme0n1p2", PartitionUUID: column2UUID, MDUUID: addTestMDUUID, Column: 2, Slot: 2, Holders: []string{addTestMDName}},
	}

	return slices.Concat([]blkid.DeviceInfo{array}, members, candidates)
}

// patchSeat stubs the seat's collaborators: live holders per device, the media
// reading per device (absent = a blank superblock, i.e. fresh), the fresh
// device scan, and the two mdadm entry points.
func patchSeat(t *testing.T, view []blkid.DeviceInfo, holders map[string][]string, readings map[string]blkid.MDSuperblock) *seatFixture {
	t.Helper()
	fixture := &seatFixture{}
	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)

	patches.ApplyFunc(blkid.GetDeviceHolders, func(deviceName string, _ bool) []string {
		return holders[deviceName]
	})
	patches.ApplyMethod(reflect.TypeFor[*blkid.DeviceInfo](), "ExamineMDSuperblock",
		func(device *blkid.DeviceInfo, _ context.Context) (blkid.MDSuperblock, error) {
			return readings[device.Name], nil
		})
	patches.ApplyFunc(devicecache.GetDevices, func(_ context.Context) ([]blkid.DeviceInfo, error) {
		return view, nil
	})
	patches.ApplyFunc(mdraid.AddMember, func(_ context.Context, _ string, partitionPath string, reAdd bool, slot int) error {
		fixture.adds = append(fixture.adds, addCall{path: partitionPath, reAdd: reAdd, slot: slot})

		return fixture.addErr
	})
	patches.ApplyFunc(mdraid.AddMembers, func(_ context.Context, _ string, partitionPaths []string, reAdd bool) error {
		if !reAdd {
			t.Fatalf("AddMembers called without --re-add for %v: a fresh add must be pinned through AddMember", partitionPaths)
		}
		fixture.batchReAdds = append(fixture.batchReAdds, partitionPaths...)

		return nil
	})

	return fixture
}

// TestAddPartitionsToMDDevice_SkipsLocalPartitionAlreadyMember reproduces the
// re-stage wedge: NodeStageVolume captures its localPartitions snapshot before
// the assemble, so its Holders is stale (empty) although the partition is a
// busy member by the time it gets here; re-adding it fails "Resource busy".
// The live holder state must be consulted, and the free remote partition must
// still be added — pinned into its own column's free slot.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestAddPartitionsToMDDevice_SkipsLocalPartitionAlreadyMember(t *testing.T) {
	remote := blkid.DeviceInfo{Name: "nvme2n1", PartitionUUID: column2UUID}
	fixture := patchSeat(t, stagedArrayView(remote), map[string][]string{"nvme0n1p1": {addTestMDName}}, nil)

	localPartitions := []blkid.DeviceInfo{{Name: "nvme0n1p1", PartitionUUID: column1UUID, MDUUID: addTestMDUUID, Holders: nil}}
	err := volume.AddPartitionsToMDDevice(context.Background(), addTestNodeID, addTestMDUUID, addTestMDName, localPartitions, []blkid.DeviceInfo{remote})
	if err != nil {
		t.Fatalf("AddPartitionsToMDDevice() returned error: %v", err)
	}

	want := []addCall{{path: "/dev/nvme2n1", reAdd: false, slot: 3}}
	if !slices.Equal(fixture.adds, want) {
		t.Fatalf("adds = %+v, want %+v (the held local skipped, the remote pinned into column 2)", fixture.adds, want)
	}
}

// TestAddPartitionsToMDDevice_PinsEachFreshPartitionIntoItsOwnColumn is the
// bug: on the meshstor md fork an unpinned `mdadm --add` lands in the lowest
// free slot of ANY column, so a column-2 partition took column 1's hole. Each
// fresh partition must be added with `--slot` set to a free slot of the
// column its UUID names — even when a lower hole exists in another column.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestAddPartitionsToMDDevice_PinsEachFreshPartitionIntoItsOwnColumn(t *testing.T) {
	local := blkid.DeviceInfo{Name: "nvme1n1p1", PartitionUUID: column1UUID}
	remote := blkid.DeviceInfo{Name: "nvme2n1", PartitionUUID: column2UUID}
	fixture := patchSeat(t, stagedArrayView(local, remote), nil, nil)

	err := volume.AddPartitionsToMDDevice(context.Background(), addTestNodeID, addTestMDUUID, addTestMDName, []blkid.DeviceInfo{local}, []blkid.DeviceInfo{remote})
	if err != nil {
		t.Fatalf("AddPartitionsToMDDevice() returned error: %v", err)
	}

	want := []addCall{{path: "/dev/nvme1n1p1", reAdd: false, slot: 1}, {path: "/dev/nvme2n1", reAdd: false, slot: 3}}
	if !slices.Equal(fixture.adds, want) {
		t.Fatalf("adds = %+v, want %+v", fixture.adds, want)
	}
}

// TestAddPartitionsToMDDevice_SkipsIncompleteReplacementLocalPartition verifies
// a stale replacement-role partition (an interrupted relocation's abandoned
// --with target) is never added: a plain add would re-seat it as a floating
// spare,replacement leftover. The host-local revival path reclaims it instead.
// A clean local partition must still be added, pinned into its column.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestAddPartitionsToMDDevice_SkipsIncompleteReplacementLocalPartition(t *testing.T) {
	t.Run("skips a replacement-role local partition", func(t *testing.T) {
		local := blkid.DeviceInfo{Name: "nvme1n1p1", PartitionUUID: column1UUID, MDUUID: addTestMDUUID}
		readings := map[string]blkid.MDSuperblock{
			"nvme1n1p1": {Events: 42, Role: "Replacement device 1", RecoveryOffset: true, RaidDisks: 4, Copies: 2},
		}
		fixture := patchSeat(t, stagedArrayView(local), nil, readings)

		err := volume.AddPartitionsToMDDevice(context.Background(), addTestNodeID, addTestMDUUID, addTestMDName, []blkid.DeviceInfo{local}, nil)
		if err != nil {
			t.Fatalf("AddPartitionsToMDDevice() returned error: %v", err)
		}
		if len(fixture.adds) != 0 {
			t.Errorf("replacement-role local partition was added (would re-seat a spare,replacement leftover): adds=%+v", fixture.adds)
		}
	})

	t.Run("adds a clean local partition", func(t *testing.T) {
		local := blkid.DeviceInfo{Name: "nvme1n1p1", PartitionUUID: column1UUID}
		fixture := patchSeat(t, stagedArrayView(local), nil, nil)

		err := volume.AddPartitionsToMDDevice(context.Background(), addTestNodeID, addTestMDUUID, addTestMDName, []blkid.DeviceInfo{local}, nil)
		if err != nil {
			t.Fatalf("AddPartitionsToMDDevice() returned error: %v", err)
		}
		want := []addCall{{path: "/dev/nvme1n1p1", reAdd: false, slot: 1}}
		if !slices.Equal(fixture.adds, want) {
			t.Errorf("adds = %+v, want %+v", fixture.adds, want)
		}
	})
}

// TestAddPartitionsToMDDevice_FullArrayAddsIdleSpares verifies a full array
// (no free slot anywhere: every rc>=2 relocation stages onto one) still takes
// fresh partitions unpinned, as idle spares for the follow-on `--replace`.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestAddPartitionsToMDDevice_FullArrayAddsIdleSpares(t *testing.T) {
	local := blkid.DeviceInfo{Name: "nvme1n1p1", PartitionUUID: column1UUID}
	remote := blkid.DeviceInfo{Name: "nvme2n1", PartitionUUID: column2UUID}
	view := stagedArrayView(local, remote)
	view[0].MDMembers["nvme8n1"] = mdraid.MemberStateInSync
	view[0].MDMembers["nvme9n1"] = mdraid.MemberStateInSync
	view[0].MDMemberSlots["nvme8n1"] = 1
	view[0].MDMemberSlots["nvme9n1"] = 3
	fixture := patchSeat(t, view, nil, nil)

	err := volume.AddPartitionsToMDDevice(context.Background(), addTestNodeID, addTestMDUUID, addTestMDName, []blkid.DeviceInfo{local}, []blkid.DeviceInfo{remote})
	if err != nil {
		t.Fatalf("AddPartitionsToMDDevice() returned error: %v", err)
	}

	want := []addCall{{path: "/dev/nvme1n1p1", reAdd: false, slot: -1}, {path: "/dev/nvme2n1", reAdd: false, slot: -1}}
	if !slices.Equal(fixture.adds, want) {
		t.Fatalf("adds = %+v, want %+v (unpinned idle spares on a full array)", fixture.adds, want)
	}
}

// TestAddPartitionsToMDDevice_ReAddsStalePartitionNeverFreshAdds verifies a
// partition carrying the array's own superblock with data-bearing events (a
// re-stage's stale local) goes through `--re-add`, which fails closed when the
// kernel rejects it, and never through `--add`, whose re-add attempt falls
// through to a column-blind fresh add.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestAddPartitionsToMDDevice_ReAddsStalePartitionNeverFreshAdds(t *testing.T) {
	stale := blkid.DeviceInfo{Name: "nvme1n1p1", PartitionUUID: column1UUID, MDUUID: addTestMDUUID}
	remote := blkid.DeviceInfo{Name: "nvme2n1", PartitionUUID: column2UUID}
	readings := map[string]blkid.MDSuperblock{
		"nvme1n1p1": {Events: 42, Role: "Active device 1", RaidDisks: 4, Copies: 2},
	}
	fixture := patchSeat(t, stagedArrayView(stale, remote), nil, readings)

	err := volume.AddPartitionsToMDDevice(context.Background(), addTestNodeID, addTestMDUUID, addTestMDName, []blkid.DeviceInfo{stale}, []blkid.DeviceInfo{remote})
	if err != nil {
		t.Fatalf("AddPartitionsToMDDevice() returned error: %v", err)
	}

	want := []addCall{{path: "/dev/nvme1n1p1", reAdd: true, slot: -1}, {path: "/dev/nvme2n1", reAdd: false, slot: 3}}
	if !slices.Equal(fixture.adds, want) {
		t.Fatalf("adds = %+v, want %+v (the stale local re-added, the fresh remote pinned)", fixture.adds, want)
	}
}

// TestAddPartitionsToMDDevice_SkipsColumnWithoutSurvivor verifies a fresh
// partition is not seated into a column that has no in_sync member to rebuild
// from: a blank spare would mirror nothing.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestAddPartitionsToMDDevice_SkipsColumnWithoutSurvivor(t *testing.T) {
	remote := blkid.DeviceInfo{Name: "nvme2n1", PartitionUUID: column2UUID}
	view := stagedArrayView(remote)
	view[0].MDMembers["nvme0n1p2"] = mdraid.MemberStateSpare // column 2's only member is still rebuilding
	fixture := patchSeat(t, view, nil, nil)

	err := volume.AddPartitionsToMDDevice(context.Background(), addTestNodeID, addTestMDUUID, addTestMDName, nil, []blkid.DeviceInfo{remote})
	if err != nil {
		t.Fatalf("AddPartitionsToMDDevice() returned error: %v", err)
	}
	if len(fixture.adds) != 0 {
		t.Fatalf("partition was seated into a column without a survivor: adds=%+v", fixture.adds)
	}
}

// TestAddPartitionsToMDDevice_HoldsPinnedAddsWhileSyncing verifies no pinned
// add is issued into a holed array while a sync runs; the call succeeds so the
// caller retries later.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestAddPartitionsToMDDevice_HoldsPinnedAddsWhileSyncing(t *testing.T) {
	remote := blkid.DeviceInfo{Name: "nvme2n1", PartitionUUID: column2UUID}
	view := stagedArrayView(remote)
	view[0].MDAction = "resync"
	fixture := patchSeat(t, view, nil, nil)

	err := volume.AddPartitionsToMDDevice(context.Background(), addTestNodeID, addTestMDUUID, addTestMDName, nil, []blkid.DeviceInfo{remote})
	if err != nil {
		t.Fatalf("AddPartitionsToMDDevice() returned error: %v", err)
	}
	if len(fixture.adds) != 0 {
		t.Fatalf("partition was added into a syncing array: adds=%+v", fixture.adds)
	}
}

// TestAddPartitionsToMDDevice_PinsWhileRecovering verifies a running recovery
// does not hold a pinned add: mdadm freezes it around the pin and it restarts
// covering the new member. The rebuilding member keeps its slot busy but is no
// survivor, so the column-2 partition still lands in column 2's free slot.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestAddPartitionsToMDDevice_PinsWhileRecovering(t *testing.T) {
	remote := blkid.DeviceInfo{Name: "nvme2n1", PartitionUUID: column2UUID}
	view := stagedArrayView(remote)
	view[0].MDAction = "recover"
	view[0].MDMembers["nvme8n1"] = mdraid.MemberStateSpare // column 1's second member, still rebuilding
	view[0].MDMemberSlots["nvme8n1"] = 1
	fixture := patchSeat(t, view, nil, nil)

	err := volume.AddPartitionsToMDDevice(context.Background(), addTestNodeID, addTestMDUUID, addTestMDName, nil, []blkid.DeviceInfo{remote})
	if err != nil {
		t.Fatalf("AddPartitionsToMDDevice() returned error: %v", err)
	}

	want := []addCall{{path: "/dev/nvme2n1", reAdd: false, slot: 3}}
	if !slices.Equal(fixture.adds, want) {
		t.Fatalf("adds = %+v, want %+v (a running recovery must not hold the pin)", fixture.adds, want)
	}
}

// TestAddPartitionsToMDDevice_SkipsWhenGeometryUnreadable verifies nothing is
// added when the array's geometry cannot map a column to its slots — an
// unreadable geometry must never read as "full" and turn into an unpinned add.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestAddPartitionsToMDDevice_SkipsWhenGeometryUnreadable(t *testing.T) {
	remote := blkid.DeviceInfo{Name: "nvme2n1", PartitionUUID: column2UUID}
	view := stagedArrayView(remote)
	view[0].MDCopies = 0
	view[0].MDRaidDisks = 0
	fixture := patchSeat(t, view, nil, nil)

	err := volume.AddPartitionsToMDDevice(context.Background(), addTestNodeID, addTestMDUUID, addTestMDName, nil, []blkid.DeviceInfo{remote})
	if err != nil {
		t.Fatalf("AddPartitionsToMDDevice() returned error: %v", err)
	}
	if len(fixture.adds) != 0 {
		t.Fatalf("partition was added under an unreadable geometry: adds=%+v", fixture.adds)
	}
}

// TestAddPartitionsToMDDevice_FailsWhenArrayIsNotInTheFreshView verifies the
// seat fails closed when the fresh scan no longer shows the array under the
// expected name and UUID.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestAddPartitionsToMDDevice_FailsWhenArrayIsNotInTheFreshView(t *testing.T) {
	remote := blkid.DeviceInfo{Name: "nvme2n1", PartitionUUID: column2UUID}
	fixture := patchSeat(t, []blkid.DeviceInfo{remote}, nil, nil)

	err := volume.AddPartitionsToMDDevice(context.Background(), addTestNodeID, addTestMDUUID, addTestMDName, nil, []blkid.DeviceInfo{remote})
	if !errors.Is(err, volume.ErrMDDeviceNotFound) {
		t.Fatalf("AddPartitionsToMDDevice() error = %v, want ErrMDDeviceNotFound", err)
	}
	if len(fixture.adds) != 0 {
		t.Fatalf("partition was added although the array was not found: adds=%+v", fixture.adds)
	}
}

// TestReAddPartitionsToMDDevice_ReAddsReconnectedMembers verifies a reconnected
// member with data goes through the `mdadm --re-add` batch and never through
// the pinned seat.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestReAddPartitionsToMDDevice_ReAddsReconnectedMembers(t *testing.T) {
	member := blkid.DeviceInfo{Name: "nvme2n1", PartitionUUID: column2UUID, MDUUID: addTestMDUUID}
	fixture := patchSeat(t, stagedArrayView(member), nil, map[string]blkid.MDSuperblock{"nvme2n1": {Events: 42, Role: "Active device 2"}})

	err := volume.ReAddPartitionsToMDDevice(context.Background(), addTestNodeID, addTestMDUUID, addTestMDName, []blkid.DeviceInfo{member})
	if err != nil {
		t.Fatalf("AddPartitionsToMDDevice() returned error: %v", err)
	}
	if !slices.Equal(fixture.batchReAdds, []string{"/dev/nvme2n1"}) || len(fixture.adds) != 0 {
		t.Fatalf("batch re-adds = %v, single adds = %+v; want one batch re-add only", fixture.batchReAdds, fixture.adds)
	}
}

// TestAddPartitionsToMDDevice_PropagatesTheAddError verifies an mdadm failure
// reaches the caller (NodeStage answers Unavailable, the reconciler retries).
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestAddPartitionsToMDDevice_PropagatesTheAddError(t *testing.T) {
	remote := blkid.DeviceInfo{Name: "nvme2n1", PartitionUUID: column2UUID}
	fixture := patchSeat(t, stagedArrayView(remote), nil, nil)
	fixture.addErr = errors.New("mdadm add failed: --slot 3 is already in use") //nolint:err113 // test-only sentinel

	err := volume.AddPartitionsToMDDevice(context.Background(), addTestNodeID, addTestMDUUID, addTestMDName, nil, []blkid.DeviceInfo{remote})
	if !errors.Is(err, fixture.addErr) {
		t.Fatalf("AddPartitionsToMDDevice() error = %v, want the mdadm error", err)
	}
}

// TestAddPartitionsToMDDevice_FreshAddsSpareRoleSuperblock: a failed pin (the
// mdadm fork removes the device again) leaves this array's superblock on the
// partition with the spare role and a live events counter. It holds no data
// and `--re-add` of a spare is "not possible"; it must be pinned fresh.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestAddPartitionsToMDDevice_FreshAddsSpareRoleSuperblock(t *testing.T) {
	remote := blkid.DeviceInfo{Name: "nvme2n1", PartitionUUID: column2UUID, MDUUID: addTestMDUUID}
	readings := map[string]blkid.MDSuperblock{"nvme2n1": {Events: 22, Role: "spare", RaidDisks: 4, Copies: 2}}
	fixture := patchSeat(t, stagedArrayView(remote), nil, readings)

	err := volume.AddPartitionsToMDDevice(context.Background(), addTestNodeID, addTestMDUUID, addTestMDName, nil, []blkid.DeviceInfo{remote})
	if err != nil {
		t.Fatalf("AddPartitionsToMDDevice() returned error: %v", err)
	}

	want := []addCall{{path: "/dev/nvme2n1", reAdd: false, slot: 3}}
	if !slices.Equal(fixture.adds, want) {
		t.Fatalf("adds = %+v, want %+v (a spare-role superblock is added fresh, pinned)", fixture.adds, want)
	}
}

// TestAddPartitionsToMDDevice_SkipsStalePartitionOutsideItsSavedSlot: the
// kernel returns a `--re-add` to its saved slot only when that slot is free,
// and otherwise seats it wherever it finds room. A stale partition whose saved
// slot is taken, or lies in another column, is left to the revive.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestAddPartitionsToMDDevice_SkipsStalePartitionOutsideItsSavedSlot(t *testing.T) {
	cases := []struct{ name, role string }{
		{name: "saved slot taken", role: "Active device 0"},             // slot 0 is held by nvme0n1p1
		{name: "saved slot in another column", role: "Active device 3"}, // slot 3 is free, but in column 2
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			stale := blkid.DeviceInfo{Name: "nvme1n1p1", PartitionUUID: column1UUID, MDUUID: addTestMDUUID}
			readings := map[string]blkid.MDSuperblock{"nvme1n1p1": {Events: 42, Role: testCase.role, RaidDisks: 4, Copies: 2}}
			fixture := patchSeat(t, stagedArrayView(stale), nil, readings)

			err := volume.AddPartitionsToMDDevice(context.Background(), addTestNodeID, addTestMDUUID, addTestMDName, []blkid.DeviceInfo{stale}, nil)
			if err != nil {
				t.Fatalf("AddPartitionsToMDDevice() returned error: %v", err)
			}
			if len(fixture.adds) != 0 {
				t.Fatalf("stale partition was added although its saved slot is not free in its column: adds=%+v", fixture.adds)
			}
		})
	}
}
