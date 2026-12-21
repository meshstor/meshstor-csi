// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume_test

import (
	"context"
	"slices"
	"testing"

	"github.com/agiledragon/gomonkey/v2"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/mdraid"
	"github.com/meshstor/meshstor-csi/internal/volume"
	"github.com/meshstor/meshstor-csi/internal/volumeid"
	"github.com/meshstor/meshstor-csi/internal/volumelock"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

const (
	settleNodeID   = "ms-01-03"
	settleVolumeID = "pvc-458809c8-9d47-495f-ba1e-14a844a4b810"
)

// degradedRaid1 is an idle md array of one column with slot 0 empty.
func degradedRaid1(mdState string) blkid.DeviceInfo {
	return blkid.DeviceInfo{
		Name: testMDDeviceName, MDUUID: volumeid.GetMDDeviceUUID(settleVolumeID), MDState: mdState, MDAction: mdraid.MDActionIdle, MDRaidDisks: 2, MDCopies: 2,
		MDMembers: map[string]string{"nvme2n1": "in_sync"}, MDMemberSlots: map[string]int{"nvme2n1": 1},
	}
}

func settleVolumeCR(ownerNodeID string) meshstorv1.MeshStorVolume {
	volumeCR := meshstorv1.MeshStorVolume{}
	volumeCR.Name = settleVolumeID
	volumeCR.Spec.ReplicaCount = 2
	volumeCR.Spec.StripeWidth = 1
	volumeCR.Status.NodeName = ownerNodeID

	return volumeCR
}

// runProcessMDDeviceSettling runs ProcessMDDevice on device, with a staging
// mount and no pods. A write of clean reads back settled, and the scan made
// under the volume lock reads freshDevice. It returns the calls in order.
func runProcessMDDeviceSettling(t *testing.T, device blkid.DeviceInfo, freshDevice blkid.DeviceInfo, volumeCR meshstorv1.MeshStorVolume, settled string) []string {
	t.Helper()
	calls := []string{}

	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	patches.ApplyFunc(volume.IsMountedDevice, func(_ string) (string, error) { return "/staging", nil })
	patches.ApplyFunc(volume.PodMountPaths, func(_ string) ([]string, error) { return nil, nil })
	patches.ApplyFunc(blkid.SettleMDDeviceState, func(_ context.Context, mdDeviceName string) string {
		if mdDeviceName != device.Name {
			t.Errorf("clean written to %q, want %q", mdDeviceName, device.Name)
		}
		calls = append(calls, "settle")

		return settled
	})
	patches.ApplyFunc(devicecache.GetDevices, func(_ context.Context) ([]blkid.DeviceInfo, error) {
		calls = append(calls, "scan")

		return []blkid.DeviceInfo{freshDevice}, nil
	})
	patches.ApplyMethodFunc(&k8s.Client{}, "BumpObservedGenerations", func(_ context.Context, _ string, _ string, _ string, _ bool) error { return nil })
	patches.ApplyMethodFunc(&k8s.Client{}, "DemoteNotInSyncPartitions", func(_ context.Context, _ string, _ string, _ string) error {
		calls = append(calls, "demote")

		return nil
	})
	patches.ApplyFunc(mdraid.RemoveMember, func(_ context.Context, _ string, memberName string) error {
		calls = append(calls, "remove "+memberName)

		return nil
	})
	patches.ApplyFunc(volume.UnmountMDDevice, func(_ context.Context, _ string) error {
		calls = append(calls, "unmount")

		return nil
	})
	patches.ApplyFunc(mdraid.Stop, func(_ context.Context, _ string) error {
		calls = append(calls, "stop")

		return nil
	})

	volume.ProcessMDDevice(context.Background(), &k8s.Client{}, &volumelock.Map{}, settleNodeID, device,
		map[string]meshstorv1.MeshStorVolume{device.MDUUID: volumeCR}, map[string]blkid.DeviceInfo{})

	return calls
}

// A broken md array can go on reading active. The owner's pass brings the
// break out and takes the path of any broken md array at once.
//
//nolint:paralleltest // gomonkey patches process-global symbols
func TestProcessMDDevice_StopsAnArrayWhoseBreakWasHidden(t *testing.T) {
	calls := runProcessMDDeviceSettling(t, degradedRaid1(mdraid.MDArrayStateActive), degradedRaid1(mdraid.MDArrayStateBroken), settleVolumeCR(settleNodeID), mdraid.MDArrayStateBroken)
	want := []string{"settle", "scan", "demote", "unmount", "stop"}
	if !slices.Equal(calls, want) {
		t.Fatalf("calls = %v, want %v", calls, want)
	}
}

// Every answer but broken leaves a degraded md array as it is: clean, a write
// md refused as busy, and a state that could not be read.
//
//nolint:paralleltest // gomonkey patches process-global symbols
func TestProcessMDDevice_LeavesADegradedArrayThatSettles(t *testing.T) {
	for _, settled := range []string{mdraid.MDArrayStateClean, mdraid.MDArrayStateActive, ""} {
		t.Run("settles to "+settled, func(t *testing.T) {
			device := degradedRaid1(mdraid.MDArrayStateActive)
			calls := runProcessMDDeviceSettling(t, device, device, settleVolumeCR(settleNodeID), settled)
			if !slices.Equal(calls, []string{"settle"}) {
				t.Fatalf("calls = %v, want the settle alone", calls)
			}
		})
	}
}

// A volume of one copy is built with an empty second slot, so its healthy md
// array is asked in every pass that finds it active. It is never stopped.
//
//nolint:paralleltest // gomonkey patches process-global symbols
func TestProcessMDDevice_LeavesAHealthySingleCopyArray(t *testing.T) {
	device := degradedRaid1(mdraid.MDArrayStateActive)
	device.MDMembers = map[string]string{"nvme1n1": "in_sync"}
	device.MDMemberSlots = map[string]int{"nvme1n1": 0}
	volumeCR := settleVolumeCR(settleNodeID)
	volumeCR.Spec.ReplicaCount = 1

	calls := runProcessMDDeviceSettling(t, device, device, volumeCR, mdraid.MDArrayStateClean)
	if !slices.Equal(calls, []string{"settle"}) {
		t.Fatalf("calls = %v, want the settle alone", calls)
	}
}

// Only the owner's md array that reads active and lacks an in-sync member can
// hide a break; clean is written to no other.
//
//nolint:paralleltest // gomonkey patches process-global symbols
func TestProcessMDDevice_DoesNotSettle(t *testing.T) {
	fullArray := degradedRaid1(mdraid.MDArrayStateActive)
	fullArray.MDMembers = map[string]string{"nvme1n1": "in_sync", "nvme2n1": "in_sync"}
	fullArray.MDMemberSlots = map[string]int{"nvme1n1": 0, "nvme2n1": 1}

	testCases := []struct {
		name        string
		device      blkid.DeviceInfo
		ownerNodeID string
	}{
		{name: "every slot in sync", device: fullArray, ownerNodeID: settleNodeID},
		{name: "clean and degraded", device: degradedRaid1(mdraid.MDArrayStateClean), ownerNodeID: settleNodeID},
		{name: "another node owns the volume", device: degradedRaid1(mdraid.MDArrayStateActive), ownerNodeID: "ms-01-01"},
		{name: "already broken", device: degradedRaid1(mdraid.MDArrayStateBroken), ownerNodeID: settleNodeID},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			calls := runProcessMDDeviceSettling(t, testCase.device, testCase.device, settleVolumeCR(testCase.ownerNodeID), mdraid.MDArrayStateClean)
			if slices.Contains(calls, "settle") {
				t.Fatalf("calls = %v, want no settle", calls)
			}
		})
	}
}

// A faulty member whose entry waits for a replacement stays in the md array,
// possibly for long, so the pass must not wait for an empty list of members to
// remove before it asks.
//
//nolint:paralleltest // gomonkey patches process-global symbols
func TestProcessMDDevice_SettlesWithAReplacedMemberStillInTheArray(t *testing.T) {
	stripedArray := func(mdState string) blkid.DeviceInfo {
		return blkid.DeviceInfo{
			Name: testMDDeviceName, MDUUID: volumeid.GetMDDeviceUUID(settleVolumeID), MDState: mdState, MDAction: mdraid.MDActionIdle, MDRaidDisks: 4, MDCopies: 2,
			MDMembers:     map[string]string{"nvme1n1": "in_sync", "nvme3n1": "in_sync", "nvme4n1": "faulty"},
			MDMemberSlots: map[string]int{"nvme1n1": 0, "nvme3n1": 2},
		}
	}
	volumeCR := settleVolumeCR(settleNodeID)
	volumeCR.Spec.StripeWidth = 2
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: "ms-01-01", PartitionUUID: "11111111-1111-4111-8111-111111111111", State: k8s.StateWantReplacement},
	}

	calls := runProcessMDDeviceSettling(t, stripedArray(mdraid.MDArrayStateActive), stripedArray(mdraid.MDArrayStateBroken), volumeCR, mdraid.MDArrayStateBroken)
	want := []string{"settle", "scan", "demote", "unmount", "stop"}
	if !slices.Equal(calls, want) {
		t.Fatalf("calls = %v, want %v", calls, want)
	}
}

// A column without an in-sync member is dead whatever the state reads. Such an
// md array is stopped as before: asked, it could answer clean and pass for alive.
//
//nolint:paralleltest // gomonkey patches process-global symbols
func TestProcessMDDevice_StopsAnArrayWithADeadColumnWithoutASettle(t *testing.T) {
	device := degradedRaid1(mdraid.MDArrayStateActive)
	device.MDRaidDisks = 4 // two columns; both members of the second one are gone
	device.MDMembers = map[string]string{"nvme1n1": "in_sync", "nvme2n1": "in_sync"}
	device.MDMemberSlots = map[string]int{"nvme1n1": 0, "nvme2n1": 1}
	volumeCR := settleVolumeCR(settleNodeID)
	volumeCR.Spec.StripeWidth = 2

	calls := runProcessMDDeviceSettling(t, device, device, volumeCR, mdraid.MDArrayStateClean)
	want := []string{"scan", "demote", "unmount", "stop"}
	if !slices.Equal(calls, want) {
		t.Fatalf("calls = %v, want %v", calls, want)
	}
}

// The pass's scan is older than the volume lock: when the name belongs to
// another md array by now, nothing is demoted or stopped, also when that one
// reads broken.
//
//nolint:paralleltest // gomonkey patches process-global symbols
func TestProcessMDDevice_LeavesAnArrayWhoseNameWasReused(t *testing.T) {
	otherArray := degradedRaid1(mdraid.MDArrayStateBroken)
	otherArray.MDUUID = volumeid.GetMDDeviceUUID("pvc-00000000-0000-4000-8000-000000000000")

	calls := runProcessMDDeviceSettling(t, degradedRaid1(mdraid.MDArrayStateActive), otherArray, settleVolumeCR(settleNodeID), mdraid.MDArrayStateBroken)
	want := []string{"settle", "scan"}
	if !slices.Equal(calls, want) {
		t.Fatalf("calls = %v, want %v", calls, want)
	}
}
