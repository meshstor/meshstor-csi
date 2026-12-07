// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume //nolint:testpackage // tests unexported choosePutBackWay and wipeReturningPartition

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"testing"

	"github.com/agiledragon/gomonkey/v2"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/mdraid"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/pkg/goparted"
)

const (
	putBackMDName    = "md101"
	putBackMDUUID    = "test-md-uuid"
	putBackColumn1   = "77777701-aaaa-44a4-9b2a-07d927c803a7"
	putBackColumn2   = "77777702-aaaa-44a4-9b2a-07d927c803a7"
	putBackNewUUID   = "77777701-bbbb-44a4-9b2a-07d927c803a7"
	putBackOtherUUID = "77777701-cccc-44a4-9b2a-07d927c803a7"
	putBackRemote    = blkid.NVMEoFSubsystemPrefix + ":tcp:ms-03-04:ms-01-02"
)

func putBackFullReading() blkid.MDSuperblock {
	return blkid.MDSuperblock{Events: 100, Role: "Active device 1"}
}

// wipeFixture is what the wipe's guards read and what it writes.
type wipeFixture struct {
	devices    []blkid.DeviceInfo
	holders    map[string][]string
	readings   map[string]blkid.MDSuperblock
	examineErr map[string]error
	rereads    map[string]blkid.MDSuperblock // the reading after the wipe; absent = blank
	zeroed     [][2]string
}

// newWipeFixture is a running raid10 (two columns, one in-sync member each)
// and a returning local partition nvme0n1p3 of column 1 with a full superblock.
func newWipeFixture(t *testing.T) *wipeFixture {
	t.Helper()
	fixture := &wipeFixture{
		holders:    map[string][]string{},
		readings:   map[string]blkid.MDSuperblock{"nvme0n1p3": putBackFullReading(), "nvme0n1p1": {Events: 100, Role: "Active device 0"}, "nvme0n1p2": {Events: 100, Role: "Active device 2"}},
		rereads:    map[string]blkid.MDSuperblock{},
		examineErr: map[string]error{},
	}
	fixture.devices = []blkid.DeviceInfo{
		{
			Name: putBackMDName, DeviceType: blkid.TypeMD10, MDUUID: putBackMDUUID, MDRaidDisks: 4, MDCopies: 2,
			MDMembers:     map[string]string{"nvme0n1p1": mdraid.MemberStateInSync, "nvme0n1p2": mdraid.MemberStateInSync},
			MDMemberSlots: map[string]int{"nvme0n1p1": 0, "nvme0n1p2": 2},
		},
		{Name: "nvme0n1p1", PartitionUUID: putBackColumn1, MDUUID: putBackMDUUID, MDState: mdraid.MemberStateInSync, Column: 1, Slot: 0, Holders: []string{putBackMDName}},
		{Name: "nvme0n1p2", PartitionUUID: putBackColumn2, MDUUID: putBackMDUUID, MDState: mdraid.MemberStateInSync, Column: 2, Slot: 2, Holders: []string{putBackMDName}},
		{Name: "nvme0n1p3", ParentName: "nvme0n1", PartitionUUID: putBackNewUUID, MDUUID: putBackMDUUID, Column: 1},
	}

	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	patches.ApplyFunc(blkid.ProcessAllDevices, func(_ context.Context) ([]blkid.DeviceInfo, error) {
		return slices.Clone(fixture.devices), nil
	})
	patches.ApplyFunc(blkid.GetDeviceHolders, func(deviceName string, _ bool) []string {
		return fixture.holders[deviceName]
	})
	patches.ApplyMethod(reflect.TypeFor[*blkid.DeviceInfo](), "ExamineMDSuperblock",
		func(device *blkid.DeviceInfo, _ context.Context) (blkid.MDSuperblock, error) {
			return fixture.readings[device.Name], fixture.examineErr[device.Name]
		})
	patches.ApplyMethod(reflect.TypeFor[*blkid.DeviceInfo](), "RereadMDSuperblock",
		func(device *blkid.DeviceInfo, _ context.Context) (blkid.MDSuperblock, error) {
			reading, found := fixture.rereads[device.Name]
			if !found {
				return blkid.MDSuperblock{Events: blkid.EventsNone}, nil
			}

			return reading, nil
		})
	patches.ApplyFunc(goparted.ZeroSuperblock, func(_ context.Context, partitionName string, parentName string) error {
		fixture.zeroed = append(fixture.zeroed, [2]string{partitionName, parentName})

		return nil
	})

	return fixture
}

func newReturningPartition() *blkid.DeviceInfo {
	return &blkid.DeviceInfo{Name: "nvme0n1p3", ParentName: "nvme0n1", PartitionUUID: putBackNewUUID, Column: 1}
}

//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestWipeReturningPartition_RefusesWhenTheIdentityChanged(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(device *blkid.DeviceInfo)
	}{
		{"another partition uuid", func(device *blkid.DeviceInfo) { device.PartitionUUID = putBackOtherUUID }},
		{"empty partition uuid", func(device *blkid.DeviceInfo) { device.PartitionUUID = "" }},
		{"foreign md uuid", func(device *blkid.DeviceInfo) { device.MDUUID = "other-md-uuid" }},
		{"no md uuid read beside a superblock with data", func(device *blkid.DeviceInfo) { device.MDUUID = "" }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fixture := newWipeFixture(t)
			test.mutate(&fixture.devices[3])

			err := wipeReturningPartition(context.Background(), "ms-01-02", putBackMDName, putBackMDUUID, newReturningPartition(), 1)
			if !errors.Is(err, ErrWipeRefused) {
				t.Fatalf("error = %v, want ErrWipeRefused", err)
			}
			if len(fixture.zeroed) != 0 {
				t.Fatalf("ZeroSuperblock called: %v", fixture.zeroed)
			}
		})
	}
}

//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestWipeReturningPartition_Refuses(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(fixture *wipeFixture)
	}{
		{"md array the scan reads broken", func(fixture *wipeFixture) {
			fixture.devices[0].MDState = mdraid.MDArrayStateBroken
		}},
		{"no in-sync member in the column", func(fixture *wipeFixture) {
			fixture.devices[0].MDMembers["nvme0n1p1"] = "spare"
		}},
		{"the scan lists a holder of the partition", func(fixture *wipeFixture) {
			fixture.devices[3].Holders = []string{putBackMDName}
		}},
		{"the partition has a holder", func(fixture *wipeFixture) {
			fixture.holders["nvme0n1p3"] = []string{putBackMDName}
		}},
		{"a full partition with more events than the md array", func(fixture *wipeFixture) {
			fixture.readings["nvme0n1p3"] = blkid.MDSuperblock{Events: 101, Role: "Active device 1"}
		}},
		{"an unreadable events counter", func(fixture *wipeFixture) {
			fixture.readings["nvme0n1p3"] = blkid.MDSuperblock{Events: blkid.EventsUnknown}
		}},
		{"the partition superblock cannot be examined", func(fixture *wipeFixture) {
			fixture.examineErr["nvme0n1p3"] = ErrExamineMDSuperblockFailed
		}},
		{"the running md array has no readable events counter", func(fixture *wipeFixture) {
			fixture.readings["nvme0n1p1"] = blkid.MDSuperblock{}
			fixture.readings["nvme0n1p2"] = blkid.MDSuperblock{}
		}},
		{"the md array is gone", func(fixture *wipeFixture) {
			fixture.devices = fixture.devices[1:]
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fixture := newWipeFixture(t)
			fixture.devices[0].MDState = mdraid.MDArrayStateActive
			test.mutate(fixture)

			err := wipeReturningPartition(context.Background(), "ms-01-02", putBackMDName, putBackMDUUID, newReturningPartition(), 1)
			if !errors.Is(err, ErrWipeRefused) {
				t.Fatalf("error = %v, want ErrWipeRefused", err)
			}
			if len(fixture.zeroed) != 0 {
				t.Fatalf("ZeroSuperblock called: %v", fixture.zeroed)
			}
		})
	}
}

//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestWipeReturningPartition_RefusesAnEmptyMDUUID(t *testing.T) {
	fixture := newWipeFixture(t)
	fixture.devices[0].MDUUID = ""
	fixture.devices[3].MDUUID = ""

	err := wipeReturningPartition(context.Background(), "ms-01-02", putBackMDName, "", newReturningPartition(), 1)
	if !errors.Is(err, ErrWipeRefused) || len(fixture.zeroed) != 0 {
		t.Fatalf("error = %v, zeroed = %v, want ErrWipeRefused and no wipe", err, fixture.zeroed)
	}
}

// TestWipeReturningPartition_ReadsTheLiveScanNotTheCachedOne: the cache holds
// a scan in which the name still carries the partition uuid; the live scan has
// another partition behind that name.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestWipeReturningPartition_ReadsTheLiveScanNotTheCachedOne(t *testing.T) {
	fixture := newWipeFixture(t)
	stale := slices.Clone(fixture.devices)
	fixture.devices[3].PartitionUUID = putBackOtherUUID
	ctx := devicecache.NewContext(context.Background())
	devicecache.Preload(ctx, stale)

	err := wipeReturningPartition(ctx, "ms-01-02", putBackMDName, putBackMDUUID, newReturningPartition(), 1)
	if !errors.Is(err, ErrWipeRefused) || len(fixture.zeroed) != 0 {
		t.Fatalf("error = %v, zeroed = %v, want ErrWipeRefused and no wipe", err, fixture.zeroed)
	}
}

//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestWipeReturningPartition_RefusesAColumnWithoutAnInSyncMember(t *testing.T) {
	fixture := newWipeFixture(t)

	err := wipeReturningPartition(context.Background(), "ms-01-02", putBackMDName, putBackMDUUID, newReturningPartition(), 3)
	if !errors.Is(err, ErrWipeRefused) || len(fixture.zeroed) != 0 {
		t.Fatalf("error = %v, zeroed = %v, want ErrWipeRefused and no wipe", err, fixture.zeroed)
	}
}

//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestWipeReturningPartition_RefusesAnEmptyPartitionUUIDOnBothSides(t *testing.T) {
	fixture := newWipeFixture(t)
	fixture.devices[3].PartitionUUID = ""
	partition := newReturningPartition()
	partition.PartitionUUID = ""

	err := wipeReturningPartition(context.Background(), "ms-01-02", putBackMDName, putBackMDUUID, partition, 1)
	if !errors.Is(err, ErrWipeRefused) || len(fixture.zeroed) != 0 {
		t.Fatalf("error = %v, zeroed = %v, want ErrWipeRefused and no wipe", err, fixture.zeroed)
	}
}

//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestWipeReturningPartition_WipesAHalfRebuiltPartitionWithMoreEvents(t *testing.T) {
	fixture := newWipeFixture(t)
	fixture.readings["nvme0n1p3"] = blkid.MDSuperblock{Events: 500, Role: "Active device 1", RecoveryOffset: true, FeatureMap: 0x3}

	err := wipeReturningPartition(context.Background(), "ms-01-02", putBackMDName, putBackMDUUID, newReturningPartition(), 1)
	if err != nil {
		t.Fatalf("error = %v", err)
	}
	if len(fixture.zeroed) != 1 {
		t.Fatalf("zeroed = %v, want one wipe", fixture.zeroed)
	}
}

//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestWipeReturningPartition_FlushesTheNamespaceOfARemotePartition(t *testing.T) {
	tests := []struct {
		name      string
		partition blkid.DeviceInfo
		want      [2]string
	}{
		{
			"remote",
			blkid.DeviceInfo{Name: "nvme3n1", ParentName: "nvme3", NVMEoFQualifiedName: putBackRemote, PartitionUUID: putBackNewUUID, MDUUID: putBackMDUUID, Column: 1},
			[2]string{"nvme3n1", "nvme3n1"},
		},
		{"local", blkid.DeviceInfo{Name: "nvme0n1p3", ParentName: "nvme0n1", PartitionUUID: putBackNewUUID, MDUUID: putBackMDUUID, Column: 1}, [2]string{"nvme0n1p3", "nvme0n1"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fixture := newWipeFixture(t)
			fixture.devices[3] = test.partition
			fixture.readings[test.partition.Name] = putBackFullReading()

			err := wipeReturningPartition(context.Background(), "ms-03-04", putBackMDName, putBackMDUUID, &test.partition, 1)
			if err != nil {
				t.Fatalf("error = %v", err)
			}
			if !slices.Equal(fixture.zeroed, [][2]string{test.want}) {
				t.Fatalf("zeroed = %v, want %v", fixture.zeroed, test.want)
			}
		})
	}
}

//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestWipeReturningPartition_FailsWhenTheSuperblockDoesNotReadBlank(t *testing.T) {
	fixture := newWipeFixture(t)
	fixture.rereads["nvme0n1p3"] = putBackFullReading()

	err := wipeReturningPartition(context.Background(), "ms-01-02", putBackMDName, putBackMDUUID, newReturningPartition(), 1)
	if err == nil {
		t.Fatal("error = nil, want a failure: the superblock still reads events")
	}
	if !errors.Is(err, ErrWipeNotBlank) {
		t.Fatalf("error = %v, want ErrWipeNotBlank: the wipe ran", err)
	}
	if len(fixture.zeroed) != 1 {
		t.Fatalf("zeroed = %v, want one wipe", fixture.zeroed)
	}
}

// A local partition whose copy md cut short, which the add left out, is wiped
// and only then recorded Created, so the join step pins it as a fresh copy and
// its entry does not expire. A complete partition may hold writes, and a
// seated one is the md array's.
//
//nolint:paralleltest,funlen // gomonkey rewrites process-global symbols; a table of cases
func TestWipeCutCopies(t *testing.T) {
	cutFirstRebuild := blkid.MDSuperblock{Events: 100, Role: "Active device 1", RecoveryOffset: true, FeatureMap: 0x3}
	tests := []struct {
		name        string
		mutate      func(fixture *wipeFixture)
		wantWipes   int
		wantCreated bool
	}{
		{name: "a first rebuild cut short outside the md array", wantWipes: 1, wantCreated: true},
		{name: "a catch-up cut short outside the md array", mutate: func(fixture *wipeFixture) {
			fixture.readings["nvme0n1p3"] = blkid.MDSuperblock{Events: 100, Role: "Active device 1", RecoveryOffset: true, FeatureMap: 0x83}
		}, wantWipes: 1, wantCreated: true},
		{name: "a complete partition", mutate: func(fixture *wipeFixture) {
			fixture.readings["nvme0n1p3"] = putBackFullReading()
		}},
		{name: "a first rebuild the add seated", mutate: func(fixture *wipeFixture) {
			fixture.devices[3].Holders = []string{putBackMDName}
			fixture.holders["nvme0n1p3"] = []string{putBackMDName}
		}},
		{name: "a wipe the guards refuse", mutate: func(fixture *wipeFixture) {
			fixture.devices[0].MDMembers["nvme0n1p1"] = mdraid.MemberStateSpare
		}},
		{name: "a superblock that does not read blank after the wipe", mutate: func(fixture *wipeFixture) {
			fixture.rereads["nvme0n1p3"] = cutFirstRebuild
		}, wantWipes: 1},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fixture := newWipeFixture(t)
			fixture.readings["nvme0n1p3"] = cutFirstRebuild
			if test.mutate != nil {
				test.mutate(fixture)
			}
			var created []string // per state write: the partition UUID, the state and the wipes done by then
			patches := gomonkey.ApplyMethodFunc(&k8s.Client{}, "RequestVolumePartitionStateUpdate",
				func(_ context.Context, _ *meshstorv1.MeshStorVolume, partitionUUID string, state string) error {
					created = append(created, fmt.Sprintf("%s %s after %d wipes", partitionUUID, state, len(fixture.zeroed)))

					return nil
				})
			t.Cleanup(patches.Reset)
			localPartitions := slices.Clone(fixture.devices[1:])

			WipeCutCopies(context.Background(), &k8s.Client{}, &meshstorv1.MeshStorVolume{}, "ms-01-02", putBackMDName, putBackMDUUID, localPartitions)

			if len(fixture.zeroed) != test.wantWipes {
				t.Fatalf("zeroed = %v, want %d wipes", fixture.zeroed, test.wantWipes)
			}
			var want []string
			if test.wantCreated {
				want = []string{putBackNewUUID + " " + k8s.StateCreated + " after 1 wipes"}
			}
			if !slices.Equal(created, want) {
				t.Fatalf("state writes %q, want %q", created, want)
			}
		})
	}
}
