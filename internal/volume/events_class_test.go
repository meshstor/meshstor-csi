// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume //nolint:testpackage // patches unexported collaborators

import (
	"context"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/internal/nodeinfo"
	"github.com/meshstor/meshstor-csi/internal/nvmeof"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

// reconnectedRemote is the node-other member of the fixture volume, back on
// the NVMe-oF transport and free of holders.
func reconnectedRemote() blkid.DeviceInfo {
	remote := candidateWithUUID(uuidB)
	remote.Name = "nvme1n1p1"
	remote.NVMEoFQualifiedName = "nqn.2025-12.io.meshstor:tcp:node-other:node-this"

	return remote
}

// memberWithEvents is a complete column-1 superblock at the given events counter.
func memberWithEvents(events int) blkid.MDSuperblock {
	superblock := activeMember(1, 1)
	superblock.Events = events

	return superblock
}

// eventsClasses is the three-way reading of a member: data-bearing, dataless
// (a superblock that never ran, or no superblock at all), and unknown, which
// is neither and must never be treated as fresh.
func eventsClasses() []struct {
	name     string
	events   int
	hasData  bool
	dataless bool
} {
	return []struct {
		name     string
		events   int
		hasData  bool
		dataless bool
	}{
		{name: "data-bearing", events: 42, hasData: true},
		{name: "never ran", events: 0, dataless: true},
		{name: "no superblock", events: blkid.EventsNone, dataless: true},
		{name: "unknown", events: blkid.EventsUnknown},
	}
}

// The transport split routes a connected remote by its events: data-bearing to
// nonEmpty, dataless to empty, unknown to neither (a foreign superblock must
// be neither assembled nor overwritten as a fresh spare).
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestConnectRemotePartitionsSplitsByEvents(t *testing.T) {
	for _, class := range eventsClasses() {
		t.Run(class.name, func(t *testing.T) {
			volumeCR := gateVolumeCR(1, 1)
			remote := reconnectedRemote()
			remote.NVMEoFNamespaceID = 2
			patches := gomonkey.ApplyFunc(ImportPartitions,
				func(_ context.Context, _ []meshstorv1.MeshStorVolume, _ string, _ map[string]nodeinfo.NodeInfo, _ nvmeof.AuthenticationKeys) error {
					return nil
				})
			patches.ApplyFunc(devicecache.GetDevices,
				func(_ context.Context) ([]blkid.DeviceInfo, error) { return []blkid.DeviceInfo{remote}, nil })
			patches.ApplyFunc(nvmeof.MeasureControllerLatency,
				func(_ context.Context, _ string) (time.Duration, error) { return 0, nil })
			t.Cleanup(patches.Reset)
			patchExamine(t, map[string]blkid.MDSuperblock{uuidB: memberWithEvents(class.events)})

			empty, nonEmpty, err := ConnectRemotePartitions(context.Background(), []meshstorv1.MeshStorVolume{*volumeCR}, "node-this", nil, tickKeys)
			if err != nil {
				t.Fatalf("ConnectRemotePartitions() err = %v", err)
			}
			if (len(nonEmpty) == 1) != class.hasData || (len(empty) == 1) != class.dataless {
				t.Fatalf("split for Events %d = empty %d, nonEmpty %d; want dataless %v, data-bearing %v",
					class.events, len(empty), len(nonEmpty), class.dataless, class.hasData)
			}
		})
	}
}

// The NodeStage local check treats a member as empty only when it is
// dataless; an unknown counter keeps the create path closed.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestIsLocalPartitionsMDEventsCounterEmpty(t *testing.T) {
	for _, class := range eventsClasses() {
		t.Run(class.name, func(t *testing.T) {
			volumeCR := gateVolumeCR(1, 1)
			patchExamine(t, map[string]blkid.MDSuperblock{uuidA: memberWithEvents(class.events)})

			empty, err := IsLocalPartitionsMDEventsCounterEmpty(context.Background(), volumeCR, []blkid.DeviceInfo{candidateWithUUID(uuidA)})
			if err != nil {
				t.Fatalf("IsLocalPartitionsMDEventsCounterEmpty() err = %v", err)
			}
			if empty != class.dataless {
				t.Fatalf("empty = %v for Events %d, want %v", empty, class.events, class.dataless)
			}
		})
	}
}

// A resize makes a bigger blank partition beside a column's partition with data
// before the md array takes it in. A NodeStage in between has all the data; one
// that lacks a column's data does not, however many partitions it finds.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestIsLocalPartitionsMDEventsCounterEmpty_BlankPartitionOfAResize(t *testing.T) {
	const (
		blankColumn1 = "77777701-dddd-44a4-9b2a-07d927c803a7"
		blankColumn2 = "77777702-dddd-44a4-9b2a-07d927c803a7"
	)
	blank := blkid.MDSuperblock{Events: blkid.EventsNone}
	readings := map[string]blkid.MDSuperblock{
		uuidA: activeMember(1, 1), uuidC: activeMember(2, 2), blankColumn1: blank, blankColumn2: blank,
	}
	cases := []struct {
		name           string
		stripeWidth    int
		partitionUUIDs []string
		want           bool
	}{
		{name: "one column, data and blank", stripeWidth: 1, partitionUUIDs: []string{uuidA, blankColumn1}, want: false},
		{name: "one column, blank only", stripeWidth: 1, partitionUUIDs: []string{blankColumn1}, want: true},
		{name: "two columns with data, column 1 also blank", stripeWidth: 2, partitionUUIDs: []string{uuidA, blankColumn1, uuidC}, want: false},
		{name: "two columns with data, column 2 also blank", stripeWidth: 2, partitionUUIDs: []string{uuidA, uuidC, blankColumn2}, want: false},
		{name: "two columns, column 2 blank only", stripeWidth: 2, partitionUUIDs: []string{uuidA, blankColumn2}, want: true},
		{name: "two columns, column 2 gone, column 1 twice", stripeWidth: 2, partitionUUIDs: []string{uuidA, blankColumn1}, want: true},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			patchExamine(t, readings)
			volumeCR := gateVolumeCR(1, 1)
			volumeCR.Spec.StripeWidth = testCase.stripeWidth
			partitions := make([]blkid.DeviceInfo, 0, len(testCase.partitionUUIDs))
			for _, partitionUUID := range testCase.partitionUUIDs {
				partitions = append(partitions, candidateWithUUID(partitionUUID))
			}

			empty, err := IsLocalPartitionsMDEventsCounterEmpty(context.Background(), volumeCR, partitions)
			if err != nil {
				t.Fatalf("IsLocalPartitionsMDEventsCounterEmpty() err = %v", err)
			}
			if empty != testCase.want {
				t.Fatalf("empty = %v for partitions %v at stripeWidth %d, want %v", empty, testCase.partitionUUIDs, testCase.stripeWidth, testCase.want)
			}
		})
	}
}

// A remote carrying this array's superblock with the spare role and a live
// events counter (a failed pin's leftover) holds no data: it is routed to
// empty, so the pinned add overwrites it, never to nonEmpty, where `--re-add`
// is "not possible" and `--assemble` lets the kernel seat it column-blind.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestConnectRemotePartitionsSpareRoleIsEmpty(t *testing.T) {
	volumeCR := gateVolumeCR(1, 1)
	remote := reconnectedRemote()
	remote.NVMEoFNamespaceID = 2
	patches := gomonkey.ApplyFunc(ImportPartitions,
		func(_ context.Context, _ []meshstorv1.MeshStorVolume, _ string, _ map[string]nodeinfo.NodeInfo, _ nvmeof.AuthenticationKeys) error {
			return nil
		})
	patches.ApplyFunc(devicecache.GetDevices,
		func(_ context.Context) ([]blkid.DeviceInfo, error) { return []blkid.DeviceInfo{remote}, nil })
	patches.ApplyFunc(nvmeof.MeasureControllerLatency,
		func(_ context.Context, _ string) (time.Duration, error) { return 0, nil })
	t.Cleanup(patches.Reset)
	patchExamine(t, map[string]blkid.MDSuperblock{uuidB: {Events: 42, Role: "spare", RaidDisks: 2, Copies: 2}})

	empty, nonEmpty, err := ConnectRemotePartitions(context.Background(), []meshstorv1.MeshStorVolume{*volumeCR}, "node-this", nil, tickKeys)
	if err != nil {
		t.Fatalf("ConnectRemotePartitions() err = %v", err)
	}
	if len(empty) != 1 || len(nonEmpty) != 0 {
		t.Fatalf("split = empty %d, nonEmpty %d; want the spare-role remote in empty only", len(empty), len(nonEmpty))
	}
}
