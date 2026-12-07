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
	"github.com/meshstor/meshstor-csi/pkg/goparted"
)

const (
	addTestMDName = "md101"
	addTestMDUUID = "test-md-uuid"
	addTestNodeID = "ms-01-02"
	column1UUID   = "77777701-aaaa-44a4-9b2a-07d927c803a7"
	column2UUID   = "77777702-aaaa-44a4-9b2a-07d927c803a7"
	// addTestRemoteNQN names a partition imported from node ms-03-04.
	addTestRemoteNQN = blkid.NVMEoFSubsystemPrefix + ":tcp:ms-03-04:" + addTestNodeID
	// column1SpareUUID names a second partition of column 1: the bigger one a
	// resize stages beside the column's member on the same node.
	column1SpareUUID = "77777701-bbbb-44a4-9b2a-07d927c803a7"
	// column2SecondUUID names another node's partition of column 2.
	column2SecondUUID = "77777702-bbbb-44a4-9b2a-07d927c803a7"
	// addTestOtherRemoteNQN names a partition imported from node ms-05-06.
	addTestOtherRemoteNQN = blkid.NVMEoFSubsystemPrefix + ":tcp:ms-05-06:" + addTestNodeID
)

// addCall is one mdadm add the seat issued.
type addCall struct {
	path  string
	reAdd bool
	slot  int
}

// seatFixture records what AddPartitionsToMDDevice handed to mdadm.
type seatFixture struct {
	adds   []addCall // every AddMember call: pinned adds and re-adds
	addErr error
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
		{Name: "nvme0n1p1", PartitionUUID: column1UUID, MDUUID: addTestMDUUID, MDState: mdraid.MemberStateInSync, Column: 1, Slot: 0, Holders: []string{addTestMDName}},
		{Name: "nvme0n1p2", PartitionUUID: column2UUID, MDUUID: addTestMDUUID, MDState: mdraid.MemberStateInSync, Column: 2, Slot: 2, Holders: []string{addTestMDName}},
	}

	return slices.Concat([]blkid.DeviceInfo{array}, members, candidates)
}

// patchSeat stubs the seat's collaborators: live holders per device, the media
// reading per device (absent = a blank superblock, i.e. fresh), the fresh
// device scan, and the mdadm add.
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
	err := volume.AddPartitionsToMDDevice(context.Background(), addTestNodeID, addTestMDUUID, addTestMDName, 1, localPartitions, []blkid.DeviceInfo{remote})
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

	err := volume.AddPartitionsToMDDevice(context.Background(), addTestNodeID, addTestMDUUID, addTestMDName, 1, []blkid.DeviceInfo{local}, []blkid.DeviceInfo{remote})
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

		err := volume.AddPartitionsToMDDevice(context.Background(), addTestNodeID, addTestMDUUID, addTestMDName, 1, []blkid.DeviceInfo{local}, nil)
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

		err := volume.AddPartitionsToMDDevice(context.Background(), addTestNodeID, addTestMDUUID, addTestMDName, 1, []blkid.DeviceInfo{local}, nil)
		if err != nil {
			t.Fatalf("AddPartitionsToMDDevice() returned error: %v", err)
		}
		want := []addCall{{path: "/dev/nvme1n1p1", reAdd: false, slot: 1}}
		if !slices.Equal(fixture.adds, want) {
			t.Errorf("adds = %+v, want %+v", fixture.adds, want)
		}
	})
}

// TestAddPartitionsToMDDevice_LeavesAFullColumnToTheJoin verifies a full array
// (no free slot anywhere: every rc>=2 relocation stages onto one) adds nothing:
// an unpinned add would leave an idle spare that md seats column-blind on the
// next hole. The partitions stay non-members for the join step's
// `--replace OLD --with NEW`.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestAddPartitionsToMDDevice_LeavesAFullColumnToTheJoin(t *testing.T) {
	local := blkid.DeviceInfo{Name: "nvme1n1p1", PartitionUUID: column1UUID}
	remote := blkid.DeviceInfo{Name: "nvme2n1", PartitionUUID: column2UUID}
	view := stagedArrayView(local, remote)
	view[0].MDMembers["nvme8n1"] = mdraid.MemberStateInSync
	view[0].MDMembers["nvme9n1"] = mdraid.MemberStateInSync
	view[0].MDMemberSlots["nvme8n1"] = 1
	view[0].MDMemberSlots["nvme9n1"] = 3
	fixture := patchSeat(t, view, nil, nil)

	err := volume.AddPartitionsToMDDevice(context.Background(), addTestNodeID, addTestMDUUID, addTestMDName, 1, []blkid.DeviceInfo{local}, []blkid.DeviceInfo{remote})
	if err != nil {
		t.Fatalf("AddPartitionsToMDDevice() returned error: %v", err)
	}

	if len(fixture.adds) != 0 {
		t.Fatalf("adds = %+v; a full column is never added unpinned; the join step takes it", fixture.adds)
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

	err := volume.AddPartitionsToMDDevice(context.Background(), addTestNodeID, addTestMDUUID, addTestMDName, 1, []blkid.DeviceInfo{stale}, []blkid.DeviceInfo{remote})
	if err != nil {
		t.Fatalf("AddPartitionsToMDDevice() returned error: %v", err)
	}

	want := []addCall{{path: "/dev/nvme1n1p1", reAdd: true, slot: -1}, {path: "/dev/nvme2n1", reAdd: false, slot: 3}}
	if !slices.Equal(fixture.adds, want) {
		t.Fatalf("adds = %+v, want %+v (the stale local re-added, the fresh remote pinned)", fixture.adds, want)
	}
}

// TestAddPartitionsToMDDevice_LeavesAPinForLaterOnceTheArraySyncs: a re-add
// whose merged bitmap starts a resync makes mdadm refuse every pin after it,
// and a refused fresh pin fails the call. A pin that finds the md array
// syncing waits for a later call instead.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestAddPartitionsToMDDevice_LeavesAPinForLaterOnceTheArraySyncs(t *testing.T) {
	stale := blkid.DeviceInfo{Name: "nvme1n1p1", PartitionUUID: column1UUID, MDUUID: addTestMDUUID}
	remote := blkid.DeviceInfo{Name: "nvme2n1", PartitionUUID: column2UUID}
	readings := map[string]blkid.MDSuperblock{
		"nvme1n1p1": {Events: 42, Role: "Active device 1", RaidDisks: 4, Copies: 2},
	}
	fixture := patchSeat(t, stagedArrayView(stale, remote), nil, readings)
	patches := gomonkey.ApplyFunc(blkid.GetMDDeviceAction, func(string) string {
		if len(fixture.adds) > 0 {
			return "resync"
		}

		return "idle"
	})
	t.Cleanup(patches.Reset)

	err := volume.AddPartitionsToMDDevice(context.Background(), addTestNodeID, addTestMDUUID, addTestMDName, 1, []blkid.DeviceInfo{stale}, []blkid.DeviceInfo{remote})
	if err != nil {
		t.Fatalf("AddPartitionsToMDDevice() returned error: %v", err)
	}

	want := []addCall{{path: "/dev/nvme1n1p1", reAdd: true, slot: -1}}
	if !slices.Equal(fixture.adds, want) {
		t.Fatalf("adds = %+v, want %+v (the stale local re-added, the fresh pin left for a later call)", fixture.adds, want)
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

	err := volume.AddPartitionsToMDDevice(context.Background(), addTestNodeID, addTestMDUUID, addTestMDName, 1, nil, []blkid.DeviceInfo{remote})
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
	patches := gomonkey.ApplyFuncReturn(blkid.GetMDDeviceAction, mdraid.MDActionResync)
	t.Cleanup(patches.Reset)

	err := volume.AddPartitionsToMDDevice(context.Background(), addTestNodeID, addTestMDUUID, addTestMDName, 1, nil, []blkid.DeviceInfo{remote})
	if err != nil {
		t.Fatalf("AddPartitionsToMDDevice() returned error: %v", err)
	}
	if len(fixture.adds) != 0 {
		t.Fatalf("partition was added into a syncing array: adds=%+v", fixture.adds)
	}
}

// TestAddPartitionsToMDDevice_ReAddsDuringAResync: an md array started
// without a partition after an unclean stop resyncs at once. md keeps a
// re-added partition out of any slot until the resync ends and then catches
// it up by bitmap, so the stale local partition goes back by re-add instead
// of a wipe, while the fresh pin waits for a later call.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestAddPartitionsToMDDevice_ReAddsDuringAResync(t *testing.T) {
	stale := blkid.DeviceInfo{Name: "nvme1n1p1", PartitionUUID: column1UUID, MDUUID: addTestMDUUID}
	remote := blkid.DeviceInfo{Name: "nvme2n1", PartitionUUID: column2UUID}
	readings := map[string]blkid.MDSuperblock{
		"nvme1n1p1": {Events: 42, Role: "Active device 1", RaidDisks: 4, Copies: 2, RecoveryOffset: true, FeatureMap: 0x83},
	}
	view := stagedArrayView(stale, remote)
	view[0].MDAction = mdraid.MDActionResync
	fixture := patchSeat(t, view, nil, readings)
	patches := gomonkey.ApplyFuncReturn(blkid.GetMDDeviceAction, mdraid.MDActionResync)
	t.Cleanup(patches.Reset)

	err := volume.AddPartitionsToMDDevice(context.Background(), addTestNodeID, addTestMDUUID, addTestMDName, 1, []blkid.DeviceInfo{stale}, []blkid.DeviceInfo{remote})
	if err != nil {
		t.Fatalf("AddPartitionsToMDDevice() returned error: %v", err)
	}

	want := []addCall{{path: "/dev/nvme1n1p1", reAdd: true, slot: -1}}
	if !slices.Equal(fixture.adds, want) {
		t.Fatalf("adds = %+v, want %+v (the cut catch-up re-added, the fresh pin left for a later call)", fixture.adds, want)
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

	err := volume.AddPartitionsToMDDevice(context.Background(), addTestNodeID, addTestMDUUID, addTestMDName, 1, nil, []blkid.DeviceInfo{remote})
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

	err := volume.AddPartitionsToMDDevice(context.Background(), addTestNodeID, addTestMDUUID, addTestMDName, 1, nil, []blkid.DeviceInfo{remote})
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

	err := volume.AddPartitionsToMDDevice(context.Background(), addTestNodeID, addTestMDUUID, addTestMDName, 1, nil, []blkid.DeviceInfo{remote})
	if !errors.Is(err, volume.ErrMDDeviceNotFound) {
		t.Fatalf("AddPartitionsToMDDevice() error = %v, want ErrMDDeviceNotFound", err)
	}
	if len(fixture.adds) != 0 {
		t.Fatalf("partition was added although the array was not found: adds=%+v", fixture.adds)
	}
}

// TestReAddPartitionsToMDDevice_ReAddsReconnectedMembers verifies a reconnected
// member with data whose saved slot is free in its column goes back with
// `mdadm --re-add` and is never pinned.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestReAddPartitionsToMDDevice_ReAddsReconnectedMembers(t *testing.T) {
	member := blkid.DeviceInfo{Name: "nvme2n1", PartitionUUID: column2UUID, MDUUID: addTestMDUUID, NVMEoFQualifiedName: addTestRemoteNQN}
	fixture := patchSeat(t, stagedArrayView(member), nil, map[string]blkid.MDSuperblock{"nvme2n1": {Events: 42, Role: "Active device 3", RaidDisks: 4, Copies: 2}})

	err := volume.ReAddPartitionsToMDDevice(context.Background(), addTestNodeID, addTestMDUUID, addTestMDName, []blkid.DeviceInfo{member})
	if err != nil {
		t.Fatalf("ReAddPartitionsToMDDevice() returned error: %v", err)
	}
	want := []addCall{{path: "/dev/nvme2n1", reAdd: true, slot: -1}}
	if !slices.Equal(fixture.adds, want) {
		t.Fatalf("adds = %+v, want only the re-add %+v", fixture.adds, want)
	}
}

// TestReAddPartitionsToMDDevice_PinsMemberIntoItsColumnWhenItsSlotIsUnusable
// verifies a reconnected member that cannot go back to its own saved slot is
// pinned with `mdadm --add --slot` into a free slot of its own column. A plain
// --re-add would let the kernel seat it in the lowest free slot of the whole
// array, slot 1 in column 1 here; any slot other than its saved one is a full
// rebuild either way.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestReAddPartitionsToMDDevice_PinsMemberIntoItsColumnWhenItsSlotIsUnusable(t *testing.T) {
	cases := []struct{ name, role string }{
		{name: "saved slot taken", role: "Active device 2"},             // slot 2 is held by nvme0n1p2
		{name: "saved slot in another column", role: "Active device 1"}, // slot 1 is free, but in column 1
		{name: "no saved slot", role: "spare"},                          // holds no data, so a fresh pinned add
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			member := blkid.DeviceInfo{Name: "nvme2n1", PartitionUUID: column2UUID, MDUUID: addTestMDUUID, NVMEoFQualifiedName: addTestRemoteNQN}
			readings := map[string]blkid.MDSuperblock{"nvme2n1": {Events: 42, Role: testCase.role, RaidDisks: 4, Copies: 2}}
			fixture := patchSeat(t, stagedArrayView(member), nil, readings)

			err := volume.ReAddPartitionsToMDDevice(context.Background(), addTestNodeID, addTestMDUUID, addTestMDName, []blkid.DeviceInfo{member})
			if err != nil {
				t.Fatalf("ReAddPartitionsToMDDevice() returned error: %v", err)
			}
			want := []addCall{{path: "/dev/nvme2n1", reAdd: false, slot: 3}}
			if !slices.Equal(fixture.adds, want) {
				t.Fatalf("adds = %+v; want only %+v (pinned into column 2's free slot)", fixture.adds, want)
			}
		})
	}
}

// TestReAddPartitionsToMDDevice_RefusesSeatBesideItsNodesCopy verifies mirror
// anti-affinity: a reconnected member is neither re-added nor pinned while its
// own node already holds a copy of its column (nvme0n1p2, column 2, here on
// the member's node). Either seat would leave that node holding two copies of
// one mirror, a single point of failure for the column.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestReAddPartitionsToMDDevice_RefusesSeatBesideItsNodesCopy(t *testing.T) {
	cases := []struct{ name, role string }{
		{name: "saved slot free", role: "Active device 3"}, // a --re-add would seat it in slot 3
		{name: "saved slot taken", role: "Active device 2"},
		{name: "saved slot in another column", role: "Active device 1"},
		{name: "no saved slot", role: "spare"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			member := blkid.DeviceInfo{Name: "nvme2n1", PartitionUUID: column2UUID, MDUUID: addTestMDUUID, NVMEoFQualifiedName: addTestRemoteNQN}
			readings := map[string]blkid.MDSuperblock{"nvme2n1": {Events: 42, Role: testCase.role, RaidDisks: 4, Copies: 2}}
			view := stagedArrayView(member)
			view[2].NVMEoFQualifiedName = addTestRemoteNQN // column 2's member nvme0n1p2 is on the member's node
			fixture := patchSeat(t, view, nil, readings)

			err := volume.ReAddPartitionsToMDDevice(context.Background(), addTestNodeID, addTestMDUUID, addTestMDName, []blkid.DeviceInfo{member})
			if err != nil {
				t.Fatalf("ReAddPartitionsToMDDevice() returned error: %v", err)
			}
			if len(fixture.adds) != 0 {
				t.Fatalf("adds = %+v; the member must stay out beside its node's copy", fixture.adds)
			}
		})
	}
}

// TestReAddPartitionsToMDDevice_RefusesMemberItsColumnCannotTake verifies a
// member that cannot go back to its saved slot stays out when its own column
// has no free slot (the kernel would seat it in slot 1, column 1) or no
// in_sync member to rebuild it from.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestReAddPartitionsToMDDevice_RefusesMemberItsColumnCannotTake(t *testing.T) {
	cases := []struct {
		name  string
		setup func(array *blkid.DeviceInfo)
	}{
		{name: "column full", setup: func(array *blkid.DeviceInfo) {
			array.MDMembers["nvme0n1p4"] = mdraid.MemberStateInSync
			array.MDMemberSlots["nvme0n1p4"] = 3
		}},
		{name: "no in_sync member in the column", setup: func(array *blkid.DeviceInfo) {
			array.MDMembers["nvme0n1p2"] = mdraid.MemberStateSpare // column 2's only member is still rebuilding
		}},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			member := blkid.DeviceInfo{Name: "nvme2n1", PartitionUUID: column2UUID, MDUUID: addTestMDUUID, NVMEoFQualifiedName: addTestRemoteNQN}
			readings := map[string]blkid.MDSuperblock{"nvme2n1": {Events: 42, Role: "Active device 2", RaidDisks: 4, Copies: 2}}
			view := stagedArrayView(member)
			testCase.setup(&view[0])
			fixture := patchSeat(t, view, nil, readings)

			err := volume.ReAddPartitionsToMDDevice(context.Background(), addTestNodeID, addTestMDUUID, addTestMDName, []blkid.DeviceInfo{member})
			if err != nil {
				t.Fatalf("ReAddPartitionsToMDDevice() returned error: %v", err)
			}
			if len(fixture.adds) != 0 {
				t.Fatalf("adds = %+v; the member must stay out", fixture.adds)
			}
		})
	}
}

// TestReAddPartitionsToMDDevice_ReAddsButNeverPinsBesideASyncingMember: a
// reconnected member whose column (replicaCount 3) still rebuilds another
// member goes back to its free saved slot by --re-add, which the bitmap
// completes, but is not pinned into the column's other free slot for a full
// rebuild: a column rebuilds one copy at a time.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestReAddPartitionsToMDDevice_ReAddsButNeverPinsBesideASyncingMember(t *testing.T) {
	cases := []struct {
		name string
		role string
		want []addCall
	}{
		{name: "saved slot free", role: "Active device 5", want: []addCall{{path: "/dev/nvme2n1", reAdd: true, slot: -1}}},
		{name: "saved slot taken", role: "Active device 4"}, // slot 4 is held by the rebuilding nvme9n1; slot 5 is free
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			member := blkid.DeviceInfo{Name: "nvme2n1", PartitionUUID: column2UUID, MDUUID: addTestMDUUID, NVMEoFQualifiedName: addTestRemoteNQN}
			readings := map[string]blkid.MDSuperblock{"nvme2n1": {Events: 42, Role: testCase.role, RaidDisks: 6, Copies: 3}}
			view := tripleCopyView("", member)
			view[0].MDAction = mdraid.MDActionRecover
			view[0].MDMembers["nvme9n1"] = mdraid.MemberStateSpare // column 2's second member, still rebuilding
			view[0].MDMemberSlots["nvme9n1"] = 4
			fixture := patchSeat(t, view, nil, readings)

			err := volume.ReAddPartitionsToMDDevice(context.Background(), addTestNodeID, addTestMDUUID, addTestMDName, []blkid.DeviceInfo{member})
			if err != nil {
				t.Fatalf("ReAddPartitionsToMDDevice() returned error: %v", err)
			}
			if !slices.Equal(fixture.adds, testCase.want) {
				t.Fatalf("adds = %+v, want %+v (a --re-add goes through beside a syncing member, a pin waits)", fixture.adds, testCase.want)
			}
		})
	}
}

// TestReAddPartitionsToMDDevice_SkipsBrokenArray verifies nothing is added to
// a broken array. md keeps the in_sync flag on a column's last member when it
// fails, so the column still shows a member to rebuild from, but the array
// serves no I/O: the pin would replace the reconnected member's superblock
// with a spare's while nothing can rebuild it.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestReAddPartitionsToMDDevice_SkipsBrokenArray(t *testing.T) {
	member := blkid.DeviceInfo{Name: "nvme2n1", PartitionUUID: column2UUID, MDUUID: addTestMDUUID, NVMEoFQualifiedName: addTestRemoteNQN}
	readings := map[string]blkid.MDSuperblock{"nvme2n1": {Events: 42, Role: "Active device 2", RaidDisks: 4, Copies: 2}} // slot 2 taken: a pin
	view := stagedArrayView(member)
	view[0].MDState = mdraid.MDArrayStateBroken
	fixture := patchSeat(t, view, nil, readings)

	err := volume.ReAddPartitionsToMDDevice(context.Background(), addTestNodeID, addTestMDUUID, addTestMDName, []blkid.DeviceInfo{member})
	if err != nil {
		t.Fatalf("ReAddPartitionsToMDDevice() returned error: %v", err)
	}
	if len(fixture.adds) != 0 {
		t.Fatalf("adds = %+v although the array is broken", fixture.adds)
	}
}

// TestReAddPartitionsToMDDevice_RefusedAddLeavesOtherMembersGoing verifies an
// add that mdadm refuses (a pin into a sync it cannot freeze, say, or a re-add
// the bitmap cannot complete) is logged and skipped: the next member is still
// tried and the call does not fail.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestReAddPartitionsToMDDevice_RefusedAddLeavesOtherMembersGoing(t *testing.T) {
	pinned := blkid.DeviceInfo{Name: "nvme2n1", PartitionUUID: column2UUID, MDUUID: addTestMDUUID, NVMEoFQualifiedName: addTestRemoteNQN}
	reAdded := blkid.DeviceInfo{Name: "nvme3n1", PartitionUUID: column1UUID, MDUUID: addTestMDUUID, NVMEoFQualifiedName: addTestRemoteNQN}
	readings := map[string]blkid.MDSuperblock{
		"nvme2n1": {Events: 42, Role: "Active device 2", RaidDisks: 4, Copies: 2}, // slot 2 taken: pinned into slot 3
		"nvme3n1": {Events: 42, Role: "Active device 1", RaidDisks: 4, Copies: 2}, // slot 1 free in column 1: re-added
	}
	fixture := patchSeat(t, stagedArrayView(pinned, reAdded), nil, readings)
	fixture.addErr = errors.New("mdadm refused the add") //nolint:err113 // test-only sentinel

	err := volume.ReAddPartitionsToMDDevice(context.Background(), addTestNodeID, addTestMDUUID, addTestMDName, []blkid.DeviceInfo{pinned, reAdded})
	if err != nil {
		t.Fatalf("ReAddPartitionsToMDDevice() returned error %v; a refused add must not fail the call", err)
	}
	wantAdds := []addCall{{path: "/dev/nvme2n1", reAdd: false, slot: 3}, {path: "/dev/nvme3n1", reAdd: true, slot: -1}}
	if !slices.Equal(fixture.adds, wantAdds) {
		t.Fatalf("adds = %+v; want both tried, each refused: %+v", fixture.adds, wantAdds)
	}
}

// TestReAddPartitionsToMDDevice_RefusesReassignedName verifies a member whose
// kernel name now resolves to a device with another partition UUID stays out:
// mdadm would write onto the device the name resolves to now.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestReAddPartitionsToMDDevice_RefusesReassignedName(t *testing.T) {
	member := blkid.DeviceInfo{Name: "nvme2n1", PartitionUUID: column2UUID, MDUUID: addTestMDUUID}
	live := blkid.DeviceInfo{Name: "nvme2n1", PartitionUUID: column1UUID, MDUUID: addTestMDUUID}
	readings := map[string]blkid.MDSuperblock{"nvme2n1": {Events: 42, Role: "Active device 3", RaidDisks: 4, Copies: 2}}
	fixture := patchSeat(t, stagedArrayView(live), nil, readings)

	err := volume.ReAddPartitionsToMDDevice(context.Background(), addTestNodeID, addTestMDUUID, addTestMDName, []blkid.DeviceInfo{member})
	if err != nil {
		t.Fatalf("ReAddPartitionsToMDDevice() returned error: %v", err)
	}
	if len(fixture.adds) != 0 {
		t.Fatalf("added %+v although the name now resolves to another partition", fixture.adds)
	}
}

// TestReAddPartitionsToMDDevice_SkipsWhenGeometryUnreadable verifies an array
// whose geometry cannot be read never turns into a column-blind re-add.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestReAddPartitionsToMDDevice_SkipsWhenGeometryUnreadable(t *testing.T) {
	member := blkid.DeviceInfo{Name: "nvme2n1", PartitionUUID: column2UUID, MDUUID: addTestMDUUID}
	view := stagedArrayView(member)
	view[0].MDCopies = 0
	readings := map[string]blkid.MDSuperblock{"nvme2n1": {Events: 42, Role: "Active device 3", RaidDisks: 4, Copies: 2}}
	fixture := patchSeat(t, view, nil, readings)

	err := volume.ReAddPartitionsToMDDevice(context.Background(), addTestNodeID, addTestMDUUID, addTestMDName, []blkid.DeviceInfo{member})
	if err != nil {
		t.Fatalf("ReAddPartitionsToMDDevice() returned error: %v", err)
	}
	if len(fixture.adds) != 0 {
		t.Fatalf("added %+v although the array geometry was unreadable", fixture.adds)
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

	err := volume.AddPartitionsToMDDevice(context.Background(), addTestNodeID, addTestMDUUID, addTestMDName, 1, nil, []blkid.DeviceInfo{remote})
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

	err := volume.AddPartitionsToMDDevice(context.Background(), addTestNodeID, addTestMDUUID, addTestMDName, 1, nil, []blkid.DeviceInfo{remote})
	if err != nil {
		t.Fatalf("AddPartitionsToMDDevice() returned error: %v", err)
	}

	want := []addCall{{path: "/dev/nvme2n1", reAdd: false, slot: 3}}
	if !slices.Equal(fixture.adds, want) {
		t.Fatalf("adds = %+v, want %+v (a spare-role superblock is added fresh, pinned)", fixture.adds, want)
	}
}

// TestAddPartitionsToMDDevice_PinsStalePartitionIntoItsColumnWhenItsSlotIsUnusable:
// the kernel returns a `--re-add` to its saved slot only when that slot is
// free, and otherwise seats it in the lowest free slot of the array. A stale
// partition whose saved slot is taken, or lies in another column, is pinned
// into a free slot of its own column instead (slot 1); any slot other than its
// saved one is a full rebuild either way. The running array is ahead of it,
// and column 1's member is on another node.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestAddPartitionsToMDDevice_PinsStalePartitionIntoItsColumnWhenItsSlotIsUnusable(t *testing.T) {
	cases := []struct{ name, role string }{
		{name: "saved slot taken", role: "Active device 0"},             // slot 0 is held by nvme0n1p1
		{name: "saved slot in another column", role: "Active device 3"}, // slot 3 is free, but in column 2
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			stale := blkid.DeviceInfo{Name: "nvme1n1p1", PartitionUUID: column1UUID, MDUUID: addTestMDUUID}
			readings := map[string]blkid.MDSuperblock{
				"nvme1n1p1": {Events: 42, Role: testCase.role, RaidDisks: 4, Copies: 2},
				"nvme0n1p1": {Events: 50, Role: "Active device 0", RaidDisks: 4, Copies: 2},
				"nvme0n1p2": {Events: 50, Role: "Active device 2", RaidDisks: 4, Copies: 2},
			}
			view := stagedArrayView(stale)
			view[1].NVMEoFQualifiedName = addTestRemoteNQN // column 1's member nvme0n1p1 is on another node
			fixture := patchSeat(t, view, nil, readings)

			err := volume.AddPartitionsToMDDevice(context.Background(), addTestNodeID, addTestMDUUID, addTestMDName, 1, []blkid.DeviceInfo{stale}, nil)
			if err != nil {
				t.Fatalf("AddPartitionsToMDDevice() returned error: %v", err)
			}
			want := []addCall{{path: "/dev/nvme1n1p1", reAdd: false, slot: 1}}
			if !slices.Equal(fixture.adds, want) {
				t.Fatalf("adds = %+v, want %+v (pinned into column 1's free slot)", fixture.adds, want)
			}
		})
	}
}

// TestAddPartitionsToMDDevice_RefusesStalePinBesideALocalCopy verifies mirror
// anti-affinity: a stale local partition that cannot go back to its saved slot
// is not pinned into a free slot of its column while this node already holds a
// copy of that column (nvme0n1p1, column 1). The pin would leave the node
// holding two copies of one mirror, a single point of failure for the column.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestAddPartitionsToMDDevice_RefusesStalePinBesideALocalCopy(t *testing.T) {
	cases := []struct{ name, role string }{
		{name: "saved slot taken", role: "Active device 0"},
		{name: "saved slot in another column", role: "Active device 3"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			stale := blkid.DeviceInfo{Name: "nvme1n1p1", PartitionUUID: column1UUID, MDUUID: addTestMDUUID}
			readings := map[string]blkid.MDSuperblock{
				"nvme1n1p1": {Events: 42, Role: testCase.role, RaidDisks: 4, Copies: 2},
				"nvme0n1p1": {Events: 50, Role: "Active device 0", RaidDisks: 4, Copies: 2},
				"nvme0n1p2": {Events: 50, Role: "Active device 2", RaidDisks: 4, Copies: 2},
			}
			fixture := patchSeat(t, stagedArrayView(stale), nil, readings)

			err := volume.AddPartitionsToMDDevice(context.Background(), addTestNodeID, addTestMDUUID, addTestMDName, 1, []blkid.DeviceInfo{stale}, nil)
			if err != nil {
				t.Fatalf("AddPartitionsToMDDevice() returned error: %v", err)
			}
			if len(fixture.adds) != 0 {
				t.Fatalf("adds = %+v; the stale partition must stay out beside this node's copy", fixture.adds)
			}
		})
	}
}

// TestAddPartitionsToMDDevice_RefusedStalePinDoesNotFailTheCall: mdadm can refuse
// to pin a stale partition for good (one left over from before an expansion is
// too small to join), and NodeStage fails when this call does. The refusal is
// logged and the partition left to the revive.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestAddPartitionsToMDDevice_RefusedStalePinDoesNotFailTheCall(t *testing.T) {
	stale := blkid.DeviceInfo{Name: "nvme1n1p1", PartitionUUID: column1UUID, MDUUID: addTestMDUUID}
	readings := map[string]blkid.MDSuperblock{
		"nvme1n1p1": {Events: 42, Role: "Active device 0", RaidDisks: 4, Copies: 2}, // slot 0 is held by nvme0n1p1
		"nvme0n1p1": {Events: 50, Role: "Active device 0", RaidDisks: 4, Copies: 2},
		"nvme0n1p2": {Events: 50, Role: "Active device 2", RaidDisks: 4, Copies: 2},
	}
	view := stagedArrayView(stale)
	view[1].NVMEoFQualifiedName = addTestRemoteNQN // column 1's member nvme0n1p1 is on another node
	fixture := patchSeat(t, view, nil, readings)
	fixture.addErr = errors.New("not large enough to join array") //nolint:err113 // test-only sentinel

	err := volume.AddPartitionsToMDDevice(context.Background(), addTestNodeID, addTestMDUUID, addTestMDName, 1, []blkid.DeviceInfo{stale}, nil)
	if err != nil {
		t.Fatalf("AddPartitionsToMDDevice() returned error %v; a refused pin of a stale partition must not fail the call", err)
	}
	want := []addCall{{path: "/dev/nvme1n1p1", reAdd: false, slot: 1}}
	if !slices.Equal(fixture.adds, want) {
		t.Fatalf("adds = %+v, want the one refused pin %+v", fixture.adds, want)
	}
}

// TestAddPartitionsToMDDevice_LeavesStalePartitionTheArrayMayBeBehind: the pin
// rebuilds over the partition, so it is refused when the running array is
// behind it (a stale start: the partition may hold the newest data) or when
// the comparison cannot be made. The revive reclaims it later.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestAddPartitionsToMDDevice_LeavesStalePartitionTheArrayMayBeBehind(t *testing.T) {
	cases := []struct {
		name         string
		memberEvents int
	}{
		{name: "array behind the partition", memberEvents: 30},
		{name: "array events unreadable", memberEvents: 0},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			stale := blkid.DeviceInfo{Name: "nvme1n1p1", PartitionUUID: column1UUID, MDUUID: addTestMDUUID}
			readings := map[string]blkid.MDSuperblock{
				"nvme1n1p1": {Events: 42, Role: "Active device 0", RaidDisks: 4, Copies: 2}, // slot 0 is held by nvme0n1p1
				"nvme0n1p1": {Events: testCase.memberEvents, Role: "Active device 0", RaidDisks: 4, Copies: 2},
				"nvme0n1p2": {Events: testCase.memberEvents, Role: "Active device 2", RaidDisks: 4, Copies: 2},
			}
			fixture := patchSeat(t, stagedArrayView(stale), nil, readings)

			err := volume.AddPartitionsToMDDevice(context.Background(), addTestNodeID, addTestMDUUID, addTestMDName, 1, []blkid.DeviceInfo{stale}, nil)
			if err != nil {
				t.Fatalf("AddPartitionsToMDDevice() returned error: %v", err)
			}
			if len(fixture.adds) != 0 {
				t.Fatalf("adds = %+v; a stale partition the array may be behind must stay out", fixture.adds)
			}
		})
	}
}

// holedColumnView is the fresh scan of a one-column array whose other node's
// member was removed: nvme0n1p1 (column 1, in_sync) holds slot 0 and slot 1 is
// free. memberNQN puts nvme0n1p1 on node ms-03-04; "" keeps it on this node.
func holedColumnView(memberNQN string, candidates ...blkid.DeviceInfo) []blkid.DeviceInfo {
	array := blkid.DeviceInfo{
		Name: addTestMDName, DeviceType: blkid.TypeMD10, MDUUID: addTestMDUUID,
		MDState: mdraid.MDArrayStateActive, MDAction: "idle", MDRaidDisks: 2, MDCopies: 2,
		MDMembers:     map[string]string{"nvme0n1p1": mdraid.MemberStateInSync},
		MDMemberSlots: map[string]int{"nvme0n1p1": 0},
	}
	member := blkid.DeviceInfo{
		Name: "nvme0n1p1", PartitionUUID: column1UUID, MDUUID: addTestMDUUID, MDState: mdraid.MemberStateInSync, Column: 1, Slot: 0,
		Holders: []string{addTestMDName}, NVMEoFQualifiedName: memberNQN,
	}

	return slices.Concat([]blkid.DeviceInfo{array, member}, candidates)
}

// TestAddPartitionsToMDDevice_RefusesFreshPinBesideItsNodesCopy: a resize
// stages a bigger blank partition for the single column on every node that
// holds a copy, beside that node's own member, for a --replace to pair them.
// When another node's member drops out meanwhile, the column has a free slot,
// and from replicaCount 2 the blank partition must not be pinned into it: its
// node would hold both copies of the column, and the slot would be gone for a
// node that lacks one. At replicaCount 1 the resize relies on exactly that
// pin: the bigger partition syncs beside its member, which is then retired.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestAddPartitionsToMDDevice_RefusesFreshPinBesideItsNodesCopy(t *testing.T) {
	pinned := []addCall{{path: "/dev/nvme1n1p1", reAdd: false, slot: 1}}
	cases := []struct {
		name         string
		nqn          string // "" for a copy on this node, else the import from node ms-03-04
		replicaCount int
		want         []addCall
	}{
		{name: "two copies, fresh copy on this node", nqn: "", replicaCount: 2, want: nil},
		{name: "two copies, fresh copy imported from the member's node", nqn: addTestRemoteNQN, replicaCount: 2, want: nil},
		{name: "single copy, fresh copy on this node", nqn: "", replicaCount: 1, want: pinned},
		{name: "single copy, fresh copy imported from the member's node", nqn: addTestRemoteNQN, replicaCount: 1, want: pinned},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			fresh := blkid.DeviceInfo{Name: "nvme1n1p1", PartitionUUID: column1SpareUUID, NVMEoFQualifiedName: testCase.nqn}
			fixture := patchSeat(t, holedColumnView(testCase.nqn, fresh), nil, nil)
			local, remote := []blkid.DeviceInfo{fresh}, []blkid.DeviceInfo(nil)
			if testCase.nqn != "" {
				local, remote = nil, []blkid.DeviceInfo{fresh}
			}

			err := volume.AddPartitionsToMDDevice(context.Background(), addTestNodeID, addTestMDUUID, addTestMDName, testCase.replicaCount, local, remote)
			if err != nil {
				t.Fatalf("AddPartitionsToMDDevice() returned error: %v", err)
			}
			if !slices.Equal(fixture.adds, testCase.want) {
				t.Fatalf("adds = %+v, want %+v (from replicaCount 2 a fresh partition stays out beside its node's copy of the column)", fixture.adds, testCase.want)
			}
		})
	}
}

// tripleCopyView is the fresh scan of a replicaCount=3, stripeWidth=2 array
// (six slots, three per column) whose only members are in_sync: nvme0n1p1 at
// slot 0 (column 1) and nvme0n1p2 at slot 3 (column 2), so slots 1 and 2 are
// column 1's free slots and 4 and 5 column 2's. memberNQN puts both members
// on node ms-03-04; "" keeps them on this node. The candidates follow.
func tripleCopyView(memberNQN string, candidates ...blkid.DeviceInfo) []blkid.DeviceInfo {
	array := blkid.DeviceInfo{
		Name: addTestMDName, DeviceType: blkid.TypeMD10, MDUUID: addTestMDUUID,
		MDState: mdraid.MDArrayStateActive, MDAction: mdraid.MDActionIdle, MDRaidDisks: 6, MDCopies: 3,
		MDMembers:     map[string]string{"nvme0n1p1": mdraid.MemberStateInSync, "nvme0n1p2": mdraid.MemberStateInSync},
		MDMemberSlots: map[string]int{"nvme0n1p1": 0, "nvme0n1p2": 3},
	}
	members := []blkid.DeviceInfo{
		{
			Name: "nvme0n1p1", PartitionUUID: column1UUID, MDUUID: addTestMDUUID, MDState: mdraid.MemberStateInSync, Column: 1, Slot: 0,
			Holders: []string{addTestMDName}, NVMEoFQualifiedName: memberNQN,
		},
		{
			Name: "nvme0n1p2", PartitionUUID: column2UUID, MDUUID: addTestMDUUID, MDState: mdraid.MemberStateInSync, Column: 2, Slot: 3,
			Holders: []string{addTestMDName}, NVMEoFQualifiedName: memberNQN,
		},
	}

	return slices.Concat([]blkid.DeviceInfo{array}, members, candidates)
}

// TestAddPartitionsToMDDevice_PinsOnlyIntoAColumnWithNoMemberSyncing: a
// mirror column rebuilds one copy at a time. Column 1's second member is
// still rebuilding, so column 1's fresh partition waits for a later call,
// while column 2's fresh partition is pinned beside the running recovery.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestAddPartitionsToMDDevice_PinsOnlyIntoAColumnWithNoMemberSyncing(t *testing.T) {
	column1 := blkid.DeviceInfo{Name: "nvme2n1", PartitionUUID: column1UUID, NVMEoFQualifiedName: addTestRemoteNQN}
	column2 := blkid.DeviceInfo{Name: "nvme3n1", PartitionUUID: column2UUID, NVMEoFQualifiedName: addTestRemoteNQN}
	view := tripleCopyView("", column1, column2)
	view[0].MDAction = mdraid.MDActionRecover
	view[0].MDMembers["nvme8n1"] = mdraid.MemberStateSpare // column 1's second member, still rebuilding
	view[0].MDMemberSlots["nvme8n1"] = 1
	fixture := patchSeat(t, view, nil, nil)

	err := volume.AddPartitionsToMDDevice(context.Background(), addTestNodeID, addTestMDUUID, addTestMDName, 3, nil, []blkid.DeviceInfo{column1, column2})
	if err != nil {
		t.Fatalf("AddPartitionsToMDDevice() returned error: %v", err)
	}

	want := []addCall{{path: "/dev/nvme3n1", reAdd: false, slot: 4}}
	if !slices.Equal(fixture.adds, want) {
		t.Fatalf("adds = %+v, want %+v (column 1 still syncs a member; column 2 takes its partition)", fixture.adds, want)
	}
}

// TestAddPartitionsToMDDevice_PinsOneFreshPartitionPerColumnPerCall: two
// fresh partitions of one column, from two nodes, arrive in one call while
// the column has two free slots. Only the first is pinned; the second would
// be a second copy syncing in the column, and waits for a later call.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestAddPartitionsToMDDevice_PinsOneFreshPartitionPerColumnPerCall(t *testing.T) {
	first := blkid.DeviceInfo{Name: "nvme3n1", PartitionUUID: column2UUID, NVMEoFQualifiedName: addTestRemoteNQN}
	second := blkid.DeviceInfo{Name: "nvme4n1", PartitionUUID: column2SecondUUID, NVMEoFQualifiedName: addTestOtherRemoteNQN}
	fixture := patchSeat(t, tripleCopyView("", first, second), nil, nil)

	err := volume.AddPartitionsToMDDevice(context.Background(), addTestNodeID, addTestMDUUID, addTestMDName, 3, nil, []blkid.DeviceInfo{first, second})
	if err != nil {
		t.Fatalf("AddPartitionsToMDDevice() returned error: %v", err)
	}

	want := []addCall{{path: "/dev/nvme3n1", reAdd: false, slot: 4}}
	if !slices.Equal(fixture.adds, want) {
		t.Fatalf("adds = %+v, want %+v (one fresh partition per column per call)", fixture.adds, want)
	}
}

// TestAddPartitionsToMDDevice_ReAddsBesideASyncingMember: a stale partition
// whose saved slot is free in its column goes back by --re-add even while the
// column still syncs another member: the bitmap completes it, and holding it
// would keep data out for nothing.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestAddPartitionsToMDDevice_ReAddsBesideASyncingMember(t *testing.T) {
	stale := blkid.DeviceInfo{Name: "nvme1n1p1", PartitionUUID: column1SpareUUID, MDUUID: addTestMDUUID}
	readings := map[string]blkid.MDSuperblock{"nvme1n1p1": {Events: 42, Role: "Active device 2", RaidDisks: 6, Copies: 3}}
	view := tripleCopyView(addTestRemoteNQN, stale)
	view[0].MDAction = mdraid.MDActionRecover
	view[0].MDMembers["nvme8n1"] = mdraid.MemberStateSpare // column 1's second member, still rebuilding
	view[0].MDMemberSlots["nvme8n1"] = 1
	fixture := patchSeat(t, view, nil, readings)

	err := volume.AddPartitionsToMDDevice(context.Background(), addTestNodeID, addTestMDUUID, addTestMDName, 3, []blkid.DeviceInfo{stale}, nil)
	if err != nil {
		t.Fatalf("AddPartitionsToMDDevice() returned error: %v", err)
	}

	want := []addCall{{path: "/dev/nvme1n1p1", reAdd: true, slot: -1}}
	if !slices.Equal(fixture.adds, want) {
		t.Fatalf("adds = %+v, want %+v (a --re-add is not held by the column's running sync)", fixture.adds, want)
	}
}

// TestAddPartitionsToMDDevice_ReAddCountsForTheFreshPinsAfterIt: the stale
// partition's --re-add starts the column's one sync, so the fresh partition
// of the same column that follows it in the call is not pinned.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestAddPartitionsToMDDevice_ReAddCountsForTheFreshPinsAfterIt(t *testing.T) {
	stale := blkid.DeviceInfo{Name: "nvme1n1p1", PartitionUUID: column1SpareUUID, MDUUID: addTestMDUUID}
	fresh := blkid.DeviceInfo{Name: "nvme2n1", PartitionUUID: column1UUID, NVMEoFQualifiedName: addTestOtherRemoteNQN}
	readings := map[string]blkid.MDSuperblock{"nvme1n1p1": {Events: 42, Role: "Active device 1", RaidDisks: 6, Copies: 3}}
	fixture := patchSeat(t, tripleCopyView(addTestRemoteNQN, stale, fresh), nil, readings)

	err := volume.AddPartitionsToMDDevice(context.Background(), addTestNodeID, addTestMDUUID, addTestMDName, 3, []blkid.DeviceInfo{stale}, []blkid.DeviceInfo{fresh})
	if err != nil {
		t.Fatalf("AddPartitionsToMDDevice() returned error: %v", err)
	}

	want := []addCall{{path: "/dev/nvme1n1p1", reAdd: true, slot: -1}}
	if !slices.Equal(fixture.adds, want) {
		t.Fatalf("adds = %+v, want %+v (the re-add is the column's one sync this call)", fixture.adds, want)
	}
}

// TestAddPartitionsToMDDevice_LeavesAPartitionTooSmallForTheArrayOut: after
// NodeStageVolume assembles a degraded md array, a fresh partition carved
// before the array grew is refused by mdadm, and returning that refusal
// failed NodeStageVolume on every retry. Such a partition is left out; a
// right-sized one is pinned, and its refusal still fails the call.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestAddPartitionsToMDDevice_LeavesAPartitionTooSmallForTheArrayOut(t *testing.T) {
	pinned := []addCall{{path: "/dev/nvme1n1p1", reAdd: false, slot: 1}}
	cases := []struct {
		name          string
		partitionSize uint64
		addErr        error
		want          []addCall
		wantErr       bool
	}{
		{name: "too small", partitionSize: 1073741824, addErr: errors.New("not large enough to join array"), want: nil}, //nolint:err113 // test-only sentinel
		{name: "right-sized", partitionSize: 2147483648, want: pinned},
		{name: "right-sized but refused", partitionSize: 2147483648, addErr: errors.New("busy"), want: pinned, wantErr: true}, //nolint:err113 // test-only sentinel
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			fresh := blkid.DeviceInfo{Name: "nvme1n1p1", PartitionUUID: column1SpareUUID, NVMEoFQualifiedName: addTestOtherRemoteNQN, Size: testCase.partitionSize}
			view := holedColumnView(addTestRemoteNQN, fresh)
			view[0].Size = 2145386496
			fixture := patchSeat(t, view, nil, nil)
			fixture.addErr = testCase.addErr

			err := volume.AddPartitionsToMDDevice(context.Background(), addTestNodeID, addTestMDUUID, addTestMDName, 2, nil, []blkid.DeviceInfo{fresh})
			if (err != nil) != testCase.wantErr {
				t.Fatalf("AddPartitionsToMDDevice() error = %v, wantErr %v", err, testCase.wantErr)
			}
			if !slices.Equal(fixture.adds, testCase.want) {
				t.Fatalf("adds = %+v, want %+v (a partition too small for the array is left out)", fixture.adds, testCase.want)
			}
		})
	}
}

// column1StaleUUID names a returning stale copy of column 1.
const column1StaleUUID = "77777701-cccc-44a4-9b2a-07d927c803a7"

// lostLastCopyCase is one view of the md array as the seat's own scan reads
// it. Column 1's only member is nvme0n1p1 at slot 0, and the stale copy's
// saved slot 1 is free, so only the md array's state can keep it out.
type lostLastCopyCase struct {
	name     string
	view     func(candidate blkid.DeviceInfo) []blkid.DeviceInfo
	wantAdds int
}

// lostLastCopyCases: md accepts a member into a column that has just lost its
// last copy, the recovery copies nothing, and the member's superblock is
// rewritten so that it no longer starts the md array. Member states alone do
// not show either state.
func lostLastCopyCases() []lostLastCopyCase {
	return []lostLastCopyCase{
		{
			// md calls the md array broken at once, and the member keeps its
			// in_sync flag and its device.
			name: "md array broke, its member still in_sync", wantAdds: 0,
			view: func(candidate blkid.DeviceInfo) []blkid.DeviceInfo {
				view := stagedArrayView(candidate)
				view[0].MDState = mdraid.MDArrayStateBroken

				return view
			},
		},
		{
			// The member's device is gone before md failed it: it reads
			// missing and is not in the scan, and column 2 stays in_sync.
			name: "member's device gone, md array unaware", wantAdds: 0,
			view: func(candidate blkid.DeviceInfo) []blkid.DeviceInfo {
				view := stagedArrayView(candidate)
				view[0].MDMembers["nvme0n1p1"] = mdraid.MemberStateMissing

				return slices.Delete(view, 1, 2)
			},
		},
		{
			name: "operational md array takes the stale copy", wantAdds: 1,
			view: func(candidate blkid.DeviceInfo) []blkid.DeviceInfo { return stagedArrayView(candidate) },
		},
	}
}

//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestReAddPartitionsToMDDevice_StaysOutOfAColumnThatLostItsLastCopy(t *testing.T) {
	for _, testCase := range lostLastCopyCases() {
		t.Run(testCase.name, func(t *testing.T) {
			returning := blkid.DeviceInfo{Name: "nvme2n1", PartitionUUID: column1StaleUUID, MDUUID: addTestMDUUID, NVMEoFQualifiedName: addTestRemoteNQN}
			readings := map[string]blkid.MDSuperblock{"nvme2n1": {Events: 42, Role: "Active device 1", RaidDisks: 4, Copies: 2}}
			fixture := patchSeat(t, testCase.view(returning), nil, readings)

			err := volume.ReAddPartitionsToMDDevice(context.Background(), addTestNodeID, addTestMDUUID, addTestMDName, []blkid.DeviceInfo{returning})
			if err != nil {
				t.Fatalf("ReAddPartitionsToMDDevice() returned error: %v", err)
			}
			if len(fixture.adds) != testCase.wantAdds {
				t.Fatalf("adds = %+v, want %d", fixture.adds, testCase.wantAdds)
			}
		})
	}
}

//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestAddPartitionsToMDDevice_StaysOutOfAColumnThatLostItsLastCopy(t *testing.T) {
	for _, testCase := range lostLastCopyCases() {
		t.Run(testCase.name, func(t *testing.T) {
			stale := blkid.DeviceInfo{Name: "nvme1n1p1", PartitionUUID: column1StaleUUID, MDUUID: addTestMDUUID}
			readings := map[string]blkid.MDSuperblock{"nvme1n1p1": {Events: 42, Role: "Active device 1", RaidDisks: 4, Copies: 2}}
			fixture := patchSeat(t, testCase.view(stale), nil, readings)

			err := volume.AddPartitionsToMDDevice(context.Background(), addTestNodeID, addTestMDUUID, addTestMDName, 2, []blkid.DeviceInfo{stale}, nil)
			if err != nil {
				t.Fatalf("AddPartitionsToMDDevice() returned error: %v", err)
			}
			if len(fixture.adds) != testCase.wantAdds {
				t.Fatalf("adds = %+v, want %d", fixture.adds, testCase.wantAdds)
			}
		})
	}
}

var (
	errWipeFailed = errors.New("wipefs: device busy")
	errPinRefused = errors.New("mdadm: cannot pin, array is frozen by another operation")
)

// wipeCall is one superblock wipe and how many mdadm adds ran before it.
type wipeCall struct {
	name       string
	addsBefore int
}

// patchWipe records each superblock wipe and makes the re-read after it read
// blank; wipeErr fails the wipe itself.
func patchWipe(t *testing.T, fixture *seatFixture, wipeErr error) *[]wipeCall {
	t.Helper()
	wipes := &[]wipeCall{}
	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)

	patches.ApplyFunc(goparted.ZeroSuperblock, func(_ context.Context, partitionName string, _ string) error {
		*wipes = append(*wipes, wipeCall{name: partitionName, addsBefore: len(fixture.adds)})

		return wipeErr
	})
	patches.ApplyMethod(reflect.TypeFor[*blkid.DeviceInfo](), "RereadMDSuperblock",
		func(_ *blkid.DeviceInfo, _ context.Context) (blkid.MDSuperblock, error) {
			return blkid.MDSuperblock{Events: blkid.EventsNone}, nil
		})

	return wipes
}

// cutFirstRebuild is the superblock a copy into an empty slot leaves when it
// stops before its end: an active role, a recovery offset, feature bit 0x80 clear.
func cutFirstRebuild(role string, raidDisks int, copies int) blkid.MDSuperblock {
	return blkid.MDSuperblock{Events: 12, Role: role, RecoveryOffset: true, FeatureMap: 0x3, RaidDisks: raidDisks, Copies: copies}
}

// TestAddPartitionsToMDDevice_WipesACutFirstRebuildBeforePinningItIntoItsColumn:
// md keeps no saved slot for a partition whose first rebuild was cut, so a
// --re-add would land in the lowest free slot of the whole array, and an
// unwiped pin can resume at the old offset. The partition is wiped, then
// pinned into a free slot of its own column, wherever its saved slot is.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestAddPartitionsToMDDevice_WipesACutFirstRebuildBeforePinningItIntoItsColumn(t *testing.T) {
	cases := []struct{ name, role string }{
		{name: "saved slot free", role: "Active device 1"},
		{name: "saved slot taken", role: "Active device 0"},
		{name: "saved slot in another column", role: "Active device 3"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			cut := blkid.DeviceInfo{Name: "nvme1n1p1", PartitionUUID: column1UUID, MDUUID: addTestMDUUID}
			view := stagedArrayView(cut)
			view[1].NVMEoFQualifiedName = addTestRemoteNQN // column 1's member nvme0n1p1 is on another node
			fixture := patchSeat(t, view, nil, map[string]blkid.MDSuperblock{"nvme1n1p1": cutFirstRebuild(testCase.role, 4, 2)})
			wipes := patchWipe(t, fixture, nil)

			err := volume.AddPartitionsToMDDevice(context.Background(), addTestNodeID, addTestMDUUID, addTestMDName, 1, []blkid.DeviceInfo{cut}, nil)
			if err != nil {
				t.Fatalf("AddPartitionsToMDDevice() returned error: %v", err)
			}
			wantWipes := []wipeCall{{name: "nvme1n1p1", addsBefore: 0}}
			if !slices.Equal(*wipes, wantWipes) {
				t.Fatalf("wipes = %+v, want %+v (wiped before any add)", *wipes, wantWipes)
			}
			want := []addCall{{path: "/dev/nvme1n1p1", reAdd: false, slot: 1}}
			if !slices.Equal(fixture.adds, want) {
				t.Fatalf("adds = %+v, want %+v (pinned into column 1's free slot, never re-added)", fixture.adds, want)
			}
		})
	}
}

// TestAddPartitionsToMDDevice_PinsAWipedCutFirstRebuildBesideItsNodesCopyAtReplicaCountOne:
// once wiped the partition is a fresh one, so the stricter node rule of a
// stale partition does not hold it: at replicaCount 1 a resize's bigger
// partition, whose rebuild a restage cut, joins beside its node's own copy.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestAddPartitionsToMDDevice_PinsAWipedCutFirstRebuildBesideItsNodesCopyAtReplicaCountOne(t *testing.T) {
	cut := blkid.DeviceInfo{Name: "nvme1n1p1", PartitionUUID: column1SpareUUID, MDUUID: addTestMDUUID}
	fixture := patchSeat(t, stagedArrayView(cut), nil, map[string]blkid.MDSuperblock{"nvme1n1p1": cutFirstRebuild("Active device 0", 4, 2)})
	wipes := patchWipe(t, fixture, nil)

	err := volume.AddPartitionsToMDDevice(context.Background(), addTestNodeID, addTestMDUUID, addTestMDName, 1, []blkid.DeviceInfo{cut}, nil)
	if err != nil {
		t.Fatalf("AddPartitionsToMDDevice() returned error: %v", err)
	}
	want := []addCall{{path: "/dev/nvme1n1p1", reAdd: false, slot: 1}}
	if len(*wipes) != 1 || !slices.Equal(fixture.adds, want) {
		t.Fatalf("wipes = %+v, adds = %+v, want one wipe and %+v", *wipes, fixture.adds, want)
	}
}

// TestAddPartitionsToMDDevice_CutFirstRebuildWaitsWhileItsColumnSyncs: unlike a
// --re-add, the pin of a wiped partition is held by the column's running
// sync, and nothing is wiped for a pin that will not run.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestAddPartitionsToMDDevice_CutFirstRebuildWaitsWhileItsColumnSyncs(t *testing.T) {
	cut := blkid.DeviceInfo{Name: "nvme1n1p1", PartitionUUID: column1SpareUUID, MDUUID: addTestMDUUID}
	view := tripleCopyView(addTestRemoteNQN, cut)
	view[0].MDAction = mdraid.MDActionRecover
	view[0].MDMembers["nvme8n1"] = mdraid.MemberStateSpare // column 1's second member, still rebuilding
	view[0].MDMemberSlots["nvme8n1"] = 1
	fixture := patchSeat(t, view, nil, map[string]blkid.MDSuperblock{"nvme1n1p1": cutFirstRebuild("Active device 2", 6, 3)})
	wipes := patchWipe(t, fixture, nil)

	err := volume.AddPartitionsToMDDevice(context.Background(), addTestNodeID, addTestMDUUID, addTestMDName, 3, []blkid.DeviceInfo{cut}, nil)
	if err != nil {
		t.Fatalf("AddPartitionsToMDDevice() returned error: %v", err)
	}
	if len(*wipes) != 0 || len(fixture.adds) != 0 {
		t.Fatalf("wipes = %+v, adds = %+v, want neither while column 1 syncs", *wipes, fixture.adds)
	}
}

// TestAddPartitionsToMDDevice_CutFirstRebuildIsLeftOutWhenTheWipeFailsOrThePinIsRefused:
// a failed wipe adds nothing, and a refused pin of a wiped partition leaves a
// blank partition for a later call; neither fails the call.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestAddPartitionsToMDDevice_CutFirstRebuildIsLeftOutWhenTheWipeFailsOrThePinIsRefused(t *testing.T) {
	cases := []struct {
		name      string
		wipeErr   error
		addErr    error
		wantAdds  int
		wantWipes int
	}{
		{name: "wipe fails", wipeErr: errWipeFailed, wantAdds: 0, wantWipes: 1},
		{name: "pin refused", addErr: errPinRefused, wantAdds: 1, wantWipes: 1},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			cut := blkid.DeviceInfo{Name: "nvme1n1p1", PartitionUUID: column1UUID, MDUUID: addTestMDUUID}
			view := stagedArrayView(cut)
			view[1].NVMEoFQualifiedName = addTestRemoteNQN
			fixture := patchSeat(t, view, nil, map[string]blkid.MDSuperblock{"nvme1n1p1": cutFirstRebuild("Active device 1", 4, 2)})
			fixture.addErr = testCase.addErr
			wipes := patchWipe(t, fixture, testCase.wipeErr)

			err := volume.AddPartitionsToMDDevice(context.Background(), addTestNodeID, addTestMDUUID, addTestMDName, 1, []blkid.DeviceInfo{cut}, nil)
			if err != nil {
				t.Fatalf("AddPartitionsToMDDevice() returned error: %v, want nil", err)
			}
			if len(*wipes) != testCase.wantWipes || len(fixture.adds) != testCase.wantAdds {
				t.Fatalf("wipes = %+v, adds = %+v, want %d wipes and %d adds", *wipes, fixture.adds, testCase.wantWipes, testCase.wantAdds)
			}
		})
	}
}

// TestReAddPartitionsToMDDevice_WipesACutFirstRebuildBeforePinningItIntoItsColumn:
// a reconnected member whose first rebuild was cut is wiped, then pinned into
// a free slot of its own column, never re-added and never pinned unwiped.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestReAddPartitionsToMDDevice_WipesACutFirstRebuildBeforePinningItIntoItsColumn(t *testing.T) {
	cases := []struct{ name, role string }{
		{name: "saved slot free", role: "Active device 3"},
		{name: "saved slot taken", role: "Active device 2"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			member := blkid.DeviceInfo{Name: "nvme2n1", PartitionUUID: column2UUID, MDUUID: addTestMDUUID, NVMEoFQualifiedName: addTestRemoteNQN}
			fixture := patchSeat(t, stagedArrayView(member), nil, map[string]blkid.MDSuperblock{"nvme2n1": cutFirstRebuild(testCase.role, 4, 2)})
			wipes := patchWipe(t, fixture, nil)

			err := volume.ReAddPartitionsToMDDevice(context.Background(), addTestNodeID, addTestMDUUID, addTestMDName, []blkid.DeviceInfo{member})
			if err != nil {
				t.Fatalf("ReAddPartitionsToMDDevice() returned error: %v", err)
			}
			wantWipes := []wipeCall{{name: "nvme2n1", addsBefore: 0}}
			if !slices.Equal(*wipes, wantWipes) {
				t.Fatalf("wipes = %+v, want %+v (wiped before any add)", *wipes, wantWipes)
			}
			want := []addCall{{path: "/dev/nvme2n1", reAdd: false, slot: 3}}
			if !slices.Equal(fixture.adds, want) {
				t.Fatalf("adds = %+v, want %+v (pinned into column 2's free slot, never re-added)", fixture.adds, want)
			}
		})
	}
}

// TestReAddPartitionsToMDDevice_CutCatchUpIsStillReAdded: a member whose
// catch-up was cut (feature bit 0x80) keeps its saved slot in md and is
// re-added there, unwiped, as before.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestReAddPartitionsToMDDevice_CutCatchUpIsStillReAdded(t *testing.T) {
	member := blkid.DeviceInfo{Name: "nvme2n1", PartitionUUID: column2UUID, MDUUID: addTestMDUUID, NVMEoFQualifiedName: addTestRemoteNQN}
	reading := blkid.MDSuperblock{Events: 42, Role: "Active device 3", RecoveryOffset: true, FeatureMap: 0x83, RaidDisks: 4, Copies: 2}
	fixture := patchSeat(t, stagedArrayView(member), nil, map[string]blkid.MDSuperblock{"nvme2n1": reading})
	wipes := patchWipe(t, fixture, nil)

	err := volume.ReAddPartitionsToMDDevice(context.Background(), addTestNodeID, addTestMDUUID, addTestMDName, []blkid.DeviceInfo{member})
	if err != nil {
		t.Fatalf("ReAddPartitionsToMDDevice() returned error: %v", err)
	}
	want := []addCall{{path: "/dev/nvme2n1", reAdd: true, slot: -1}}
	if len(*wipes) != 0 || !slices.Equal(fixture.adds, want) {
		t.Fatalf("wipes = %+v, adds = %+v, want no wipe and %+v", *wipes, fixture.adds, want)
	}
}

// TestReAddPartitionsToMDDevice_CutFirstRebuildIsLeftOutWhenTheWipeFails: a
// failed wipe adds nothing and the member is tried again on a later call.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestReAddPartitionsToMDDevice_CutFirstRebuildIsLeftOutWhenTheWipeFails(t *testing.T) {
	member := blkid.DeviceInfo{Name: "nvme2n1", PartitionUUID: column2UUID, MDUUID: addTestMDUUID, NVMEoFQualifiedName: addTestRemoteNQN}
	fixture := patchSeat(t, stagedArrayView(member), nil, map[string]blkid.MDSuperblock{"nvme2n1": cutFirstRebuild("Active device 3", 4, 2)})
	wipes := patchWipe(t, fixture, errWipeFailed)

	err := volume.ReAddPartitionsToMDDevice(context.Background(), addTestNodeID, addTestMDUUID, addTestMDName, []blkid.DeviceInfo{member})
	if err != nil {
		t.Fatalf("ReAddPartitionsToMDDevice() returned error: %v", err)
	}
	if len(*wipes) != 1 || len(fixture.adds) != 0 {
		t.Fatalf("wipes = %+v, adds = %+v, want one failed wipe and no add", *wipes, fixture.adds)
	}
}

// TestAddPartitionsToMDDevice_WipesACutCatchUpBeforePinningItIntoAnotherSlot:
// a member whose catch-up was cut keeps its recovery offset, and mdadm re-adds
// it inside an --add --slot, resuming at that offset: it is wiped before it is
// pinned into a slot other than its own.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestAddPartitionsToMDDevice_WipesACutCatchUpBeforePinningItIntoAnotherSlot(t *testing.T) {
	stale := blkid.DeviceInfo{Name: "nvme1n1p1", PartitionUUID: column1UUID, MDUUID: addTestMDUUID}
	reading := blkid.MDSuperblock{Events: 42, Role: "Active device 0", RecoveryOffset: true, FeatureMap: 0x83, RaidDisks: 4, Copies: 2}
	view := stagedArrayView(stale)
	view[1].NVMEoFQualifiedName = addTestRemoteNQN // column 1's member nvme0n1p1 is on another node
	fixture := patchSeat(t, view, nil, map[string]blkid.MDSuperblock{
		"nvme1n1p1": reading,
		"nvme0n1p1": {Events: 50, Role: "Active device 0", RaidDisks: 4, Copies: 2},
		"nvme0n1p2": {Events: 50, Role: "Active device 2", RaidDisks: 4, Copies: 2},
	})
	wipes := patchWipe(t, fixture, nil)

	err := volume.AddPartitionsToMDDevice(context.Background(), addTestNodeID, addTestMDUUID, addTestMDName, 1, []blkid.DeviceInfo{stale}, nil)
	if err != nil {
		t.Fatalf("AddPartitionsToMDDevice() returned error: %v", err)
	}
	wantWipes := []wipeCall{{name: "nvme1n1p1", addsBefore: 0}}
	want := []addCall{{path: "/dev/nvme1n1p1", reAdd: false, slot: 1}}
	if !slices.Equal(*wipes, wantWipes) || !slices.Equal(fixture.adds, want) {
		t.Fatalf("wipes = %+v, adds = %+v, want %+v then %+v", *wipes, fixture.adds, wantWipes, want)
	}
}

// TestReAddPartitionsToMDDevice_WipesACutCatchUpBeforePinningItIntoAnotherSlot:
// the same for a reconnected member whose saved slot is taken.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestReAddPartitionsToMDDevice_WipesACutCatchUpBeforePinningItIntoAnotherSlot(t *testing.T) {
	member := blkid.DeviceInfo{Name: "nvme2n1", PartitionUUID: column2UUID, MDUUID: addTestMDUUID, NVMEoFQualifiedName: addTestRemoteNQN}
	reading := blkid.MDSuperblock{Events: 42, Role: "Active device 2", RecoveryOffset: true, FeatureMap: 0x83, RaidDisks: 4, Copies: 2}
	fixture := patchSeat(t, stagedArrayView(member), nil, map[string]blkid.MDSuperblock{"nvme2n1": reading})
	wipes := patchWipe(t, fixture, nil)

	err := volume.ReAddPartitionsToMDDevice(context.Background(), addTestNodeID, addTestMDUUID, addTestMDName, []blkid.DeviceInfo{member})
	if err != nil {
		t.Fatalf("ReAddPartitionsToMDDevice() returned error: %v", err)
	}
	wantWipes := []wipeCall{{name: "nvme2n1", addsBefore: 0}}
	want := []addCall{{path: "/dev/nvme2n1", reAdd: false, slot: 3}}
	if !slices.Equal(*wipes, wantWipes) || !slices.Equal(fixture.adds, want) {
		t.Fatalf("wipes = %+v, adds = %+v, want %+v then %+v", *wipes, fixture.adds, wantWipes, want)
	}
}
