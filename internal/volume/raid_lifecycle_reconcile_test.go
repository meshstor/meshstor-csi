// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume_test

import (
	"context"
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

// testMDDeviceName is the MD device the ProcessMDDevice tests operate on.
const testMDDeviceName = "ms101"

// A fresh `mdadm --create` array is transiently MDState=inactive with an
// unreadable MD UUID, so mdVolumeCR[device.MDUUID] misses. ProcessMDDevice must
// still resolve the volume (via a member's superblock UUID) so the existing
// non-blocking try-lock guard fires: skip when NodeStage holds the lock,
// otherwise clean up the genuine orphan.
//
//nolint:paralleltest,funlen // gomonkey patches process-global symbols; one fixture, three passes
func TestProcessMDDevice_MemberResolvedLockGuard(t *testing.T) {
	ctx := context.Background()
	const nodeID = "ms-01-03"
	const volumeID = "pvc-458809c8-9d47-495f-ba1e-14a844a4b810"

	mdUUID := volumeid.GetMDDeviceUUID(volumeID)
	if mdUUID == "" {
		t.Fatal("GetMDDeviceUUID returned empty")
	}

	device := blkid.DeviceInfo{
		Name:      testMDDeviceName,
		MDUUID:    "", // array UUID not yet readable during bringup
		MDState:   "inactive",
		MDMembers: map[string]string{"nvme3n1": "spare"},
	}
	deviceByName := map[string]blkid.DeviceInfo{
		"nvme3n1": {Name: "nvme3n1", MDUUID: mdUUID}, // member carries the superblock UUID
	}
	cr := meshstorv1.MeshStorVolume{}
	cr.Name = volumeID
	cr.Status.NodeName = nodeID
	mdVolumeCR := map[string]meshstorv1.MeshStorVolume{mdUUID: cr}

	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	patches.ApplyFunc(volume.IsMountedDevice, func(_ string) (string, error) { return "", nil })
	patches.ApplyFunc(volume.PodMountPaths, func(_ string) ([]string, error) { return nil, nil })
	patches.ApplyFunc(mdraid.IsMDDeviceOperational, func(_ blkid.DeviceInfo) bool { return false })
	patches.ApplyFunc(devicecache.GetDevices, func(_ context.Context) ([]blkid.DeviceInfo, error) { return []blkid.DeviceInfo{device}, nil })
	patches.ApplyMethodFunc(&k8s.Client{}, "DemoteNotInSyncPartitions", func(_ context.Context, _ string, _ string, _ string) error { return nil })
	var stopCalls []string
	patches.ApplyFunc(mdraid.Stop, func(_ context.Context, name string) error {
		stopCalls = append(stopCalls, name)

		return nil
	})
	k8sClient := &k8s.Client{}

	// Case A: an in-flight NodeStage holds the volume lock -> must skip (no Stop).
	lockedMap := &volumelock.Map{}
	err := lockedMap.Lock(volumeID)
	if err != nil {
		t.Fatalf("precondition Lock failed: %v", err)
	}
	stopCalls = nil
	volume.ProcessMDDevice(ctx, k8sClient, lockedMap, nodeID, device, mdVolumeCR, deviceByName)
	if len(stopCalls) != 0 {
		t.Fatalf("in-flight create: expected no Stop, got %v", stopCalls)
	}

	// Case B: lock free (genuine orphan) -> resolve via member and stop it.
	freeMap := &volumelock.Map{}
	stopCalls = nil
	volume.ProcessMDDevice(ctx, k8sClient, freeMap, nodeID, device, mdVolumeCR, deviceByName)
	if len(stopCalls) != 1 || stopCalls[0] != testMDDeviceName {
		t.Fatalf("orphan: expected Stop([ms101]), got %v", stopCalls)
	}

	// Case C (control): the member's UUID is also unreadable -> unresolvable ->
	// behavior unchanged from today (the array is still stopped). Documents that
	// the fallback does not over-reach onto arrays it cannot identify.
	unresolvable := map[string]blkid.DeviceInfo{"nvme3n1": {Name: "nvme3n1", MDUUID: ""}}
	ctrlMap := &volumelock.Map{}
	stopCalls = nil
	volume.ProcessMDDevice(ctx, k8sClient, ctrlMap, nodeID, device, mdVolumeCR, unresolvable)
	if len(stopCalls) != 1 || stopCalls[0] != testMDDeviceName {
		t.Fatalf("control (unresolvable): expected Stop([ms101]), got %v", stopCalls)
	}
}

// An array the kernel has marked MD_BROKEN (array_state "broken": raid1/raid10
// were asked to fail the last in_sync copy of a mirror, refused, and now reject
// every write) keeps its members in_sync, so member-state alone calls it alive:
// the dead FS would stay mounted and NodeStage's already-staged early exit would
// hand it to new pods. ProcessMDDevice must instead take the tear-down path —
// unmount the staging mount and stop the array (evicting pods first when any are
// attached) — so the next stage reassembles it clean; and it must not spend the
// tick on the faulty-member --remove loop, which only makes sense on a live array.
//
//nolint:paralleltest // gomonkey patches process-global symbols
func TestProcessMDDevice_BrokenArrayIsTornDownForReassembly(t *testing.T) {
	ctx := context.Background()
	const nodeID = "ms-01-03"
	const volumeID = "pvc-458809c8-9d47-495f-ba1e-14a844a4b810"
	mdUUID := volumeid.GetMDDeviceUUID(volumeID)

	device := blkid.DeviceInfo{
		Name:      testMDDeviceName,
		MDUUID:    mdUUID,
		MDState:   mdraid.MDArrayStateBroken,
		MDAction:  "idle",
		MDMembers: map[string]string{"nvme0n1p1": "in_sync", "nvme1n1p1": "in_sync"},
		// Every column has an in_sync member: only the broken state calls it dead.
		MDRaidDisks: 2, MDCopies: 2, MDMemberSlots: map[string]int{"nvme0n1p1": 0, "nvme1n1p1": 1},
	}
	cr := meshstorv1.MeshStorVolume{}
	cr.Name = volumeID
	cr.Status.NodeName = nodeID // staged here: only the broken state can justify a stop
	mdVolumeCR := map[string]meshstorv1.MeshStorVolume{mdUUID: cr}

	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	patches.ApplyFunc(volume.IsMountedDevice, func(_ string) (string, error) { return "/var/lib/kubelet/staging/ms101", nil })
	patches.ApplyFunc(volume.PodMountPaths, func(_ string) ([]string, error) { return nil, nil })
	patches.ApplyMethodFunc(&k8s.Client{}, "DemoteNotInSyncPartitions", func(_ context.Context, _ string, _ string, _ string) error { return nil })
	// The pass reads the md array again under the volume lock: the scan follows the device.
	patches.ApplyFunc(devicecache.GetDevices, func(_ context.Context) ([]blkid.DeviceInfo, error) { return []blkid.DeviceInfo{device}, nil })
	var unmounted, stopped, removed []string
	patches.ApplyFunc(volume.UnmountMDDevice, func(_ context.Context, name string) error {
		unmounted = append(unmounted, name)

		return nil
	})
	patches.ApplyFunc(mdraid.Stop, func(_ context.Context, name string) error {
		stopped = append(stopped, name)

		return nil
	})
	patches.ApplyFunc(mdraid.RemoveMember, func(_ context.Context, _ string, member string) error {
		removed = append(removed, member)

		return nil
	})

	volume.ProcessMDDevice(ctx, &k8s.Client{}, &volumelock.Map{}, nodeID, device, mdVolumeCR, map[string]blkid.DeviceInfo{})
	if len(unmounted) != 1 || len(stopped) != 1 || stopped[0] != testMDDeviceName {
		t.Fatalf("broken array: unmounted=%v stopped=%v; want the staging mount torn down and Stop([ms101])", unmounted, stopped)
	}
	if len(removed) != 0 {
		t.Fatalf("broken array: RemoveMember called for %v; want no member operations on a broken array", removed)
	}

	// Control: the same array reporting "clean" is alive and staged here — kept.
	device.MDState = mdraid.MDArrayStateClean
	unmounted, stopped = nil, nil
	volume.ProcessMDDevice(ctx, &k8s.Client{}, &volumelock.Map{}, nodeID, device, mdVolumeCR, map[string]blkid.DeviceInfo{})
	if len(unmounted) != 0 || len(stopped) != 0 {
		t.Fatalf("clean array staged here: unmounted=%v stopped=%v; want it left running", unmounted, stopped)
	}
}
