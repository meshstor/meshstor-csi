// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume_test

import (
	"context"
	"errors"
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

var errDemoteWriteFailed = errors.New("apiserver unreachable")

// runProcessMDDeviceRecordingTheStop runs ProcessMDDevice on a one-column md
// array that every scan reads in state mdState, with a staging mount and no
// pods, and returns the demote, unmount and stop calls in order.
func runProcessMDDeviceRecordingTheStop(t *testing.T, mdState string, ownerNodeID string, demoteErr error) []string {
	t.Helper()
	const nodeID = "ms-01-03"
	const volumeID = "pvc-458809c8-9d47-495f-ba1e-14a844a4b810"
	mdUUID := volumeid.GetMDDeviceUUID(volumeID)

	device := blkid.DeviceInfo{
		Name: testMDDeviceName, MDUUID: mdUUID, MDState: mdState, MDAction: "idle", MDRaidDisks: 2, MDCopies: 2,
		MDMembers: map[string]string{"nvme1n1": "faulty", "nvme2n1": "in_sync"}, MDMemberSlots: map[string]int{"nvme2n1": 1},
	}

	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	patches.ApplyFunc(volume.IsMountedDevice, func(_ string) (string, error) { return "/var/lib/kubelet/staging/ms101", nil })
	patches.ApplyFunc(volume.PodMountPaths, func(_ string) ([]string, error) { return nil, nil })
	patches.ApplyFunc(devicecache.GetDevices, func(_ context.Context) ([]blkid.DeviceInfo, error) { return []blkid.DeviceInfo{device}, nil })
	// A refused rank write keeps the faulty member, as on a non-operational md array.
	patches.ApplyMethodFunc(&k8s.Client{}, "BumpObservedGenerations", func(_ context.Context, _ string, _ string, _ string, _ bool) error { return errRankWriteFailed })
	var calls []string
	patches.ApplyMethodFunc(&k8s.Client{}, "DemoteNotInSyncPartitions", func(_ context.Context, volumeName string, localNodeID string, mdDeviceName string) error {
		calls = append(calls, "demote "+volumeName+" "+localNodeID+" "+mdDeviceName)

		return demoteErr
	})
	patches.ApplyFunc(volume.UnmountMDDevice, func(_ context.Context, _ string) error {
		calls = append(calls, "unmount")

		return nil
	})
	patches.ApplyFunc(mdraid.Stop, func(_ context.Context, _ string) error {
		calls = append(calls, "stop")

		return nil
	})

	cr := meshstorv1.MeshStorVolume{}
	cr.Name = volumeID
	cr.Status.NodeName = ownerNodeID
	volume.ProcessMDDevice(context.Background(), &k8s.Client{}, &volumelock.Map{}, nodeID, device, map[string]meshstorv1.MeshStorVolume{mdUUID: cr}, map[string]blkid.DeviceInfo{})

	return calls
}

// The owner records md's failure record in the CR before the stop destroys it.
//
//nolint:paralleltest // gomonkey patches process-global symbols
func TestProcessMDDevice_DemotesABrokenArrayBeforeItsStop(t *testing.T) {
	calls := runProcessMDDeviceRecordingTheStop(t, mdraid.MDArrayStateBroken, "ms-01-03", nil)
	want := []string{"demote pvc-458809c8-9d47-495f-ba1e-14a844a4b810 ms-01-03 " + testMDDeviceName, "unmount", "stop"}
	if !slices.Equal(calls, want) {
		t.Fatalf("calls = %v, want %v", calls, want)
	}
}

// A failed demotion keeps the md array running so the next pass retries it.
//
//nolint:paralleltest // gomonkey patches process-global symbols
func TestProcessMDDevice_KeepsABrokenArrayWhenTheDemotionFails(t *testing.T) {
	calls := runProcessMDDeviceRecordingTheStop(t, mdraid.MDArrayStateBroken, "ms-01-03", errDemoteWriteFailed)
	want := []string{"demote pvc-458809c8-9d47-495f-ba1e-14a844a4b810 ms-01-03 " + testMDDeviceName}
	if !slices.Equal(calls, want) {
		t.Fatalf("calls = %v, want %v (no stop after a failed demotion)", calls, want)
	}
}

// Only the owner writes a demotion; another node stops its md array as before.
//
//nolint:paralleltest // gomonkey patches process-global symbols
func TestProcessMDDevice_StopsAnotherOwnersBrokenArrayWithoutADemotion(t *testing.T) {
	calls := runProcessMDDeviceRecordingTheStop(t, mdraid.MDArrayStateBroken, "ms-01-01", nil)
	want := []string{"unmount", "stop"}
	if !slices.Equal(calls, want) {
		t.Fatalf("calls = %v, want %v", calls, want)
	}
}

var errArrayStateUnreadable = errors.New("device scan failed")

// The pass's scan may be older than the break and still read alive. The owner
// acts on the verdict of the scan it makes under the volume lock: it demotes
// and stops the md array in the same pass.
//
//nolint:paralleltest // gomonkey patches process-global symbols
func TestProcessMDDevice_DemotesAndStopsAJustBrokenArray(t *testing.T) {
	// Alive in the pass's scan, the first one judged; not operational in the next.
	verdicts := 0
	patches := gomonkey.ApplyFunc(mdraid.IsMDDeviceOperational, func(_ blkid.DeviceInfo) bool {
		verdicts++

		return verdicts == 1
	})
	t.Cleanup(patches.Reset)

	calls := runProcessMDDeviceRecordingTheStop(t, mdraid.MDArrayStateClean, "ms-01-03", nil)
	want := []string{"demote pvc-458809c8-9d47-495f-ba1e-14a844a4b810 ms-01-03 " + testMDDeviceName, "unmount", "stop"}
	if !slices.Equal(calls, want) {
		t.Fatalf("calls = %v, want %v", calls, want)
	}
}

// An operational md array keeps running, with no demotion.
//
//nolint:paralleltest // gomonkey patches process-global symbols
func TestProcessMDDevice_LeavesAnOperationalArrayRunningWithoutADemotion(t *testing.T) {
	calls := runProcessMDDeviceRecordingTheStop(t, mdraid.MDArrayStateClean, "ms-01-03", nil)
	if len(calls) != 0 {
		t.Fatalf("calls = %v, want none", calls)
	}
}

// An md array that cannot be read again under the lock, because the scan
// failed, is left alone for this pass.
//
//nolint:paralleltest // gomonkey patches process-global symbols
func TestProcessMDDevice_LeavesAnArrayWhoseStateCannotBeRead(t *testing.T) {
	const nodeID = "ms-01-03"
	const volumeID = "pvc-458809c8-9d47-495f-ba1e-14a844a4b810"
	mdUUID := volumeid.GetMDDeviceUUID(volumeID)
	stopped := false

	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	patches.ApplyFunc(volume.IsMountedDevice, func(_ string) (string, error) { return "", nil })
	patches.ApplyFunc(devicecache.GetDevices, func(_ context.Context) ([]blkid.DeviceInfo, error) { return nil, errArrayStateUnreadable })
	patches.ApplyFunc(mdraid.Stop, func(_ context.Context, _ string) error {
		stopped = true

		return nil
	})

	// Another node owns the volume, so this node would stop the md array.
	volumeCR := meshstorv1.MeshStorVolume{}
	volumeCR.Name = volumeID
	volumeCR.Status.NodeName = "ms-01-01"
	device := blkid.DeviceInfo{Name: testMDDeviceName, MDUUID: mdUUID, MDState: mdraid.MDArrayStateBroken, MDAction: "idle"}
	volume.ProcessMDDevice(context.Background(), &k8s.Client{}, &volumelock.Map{}, nodeID, device, map[string]meshstorv1.MeshStorVolume{mdUUID: volumeCR}, map[string]blkid.DeviceInfo{})

	if stopped {
		t.Fatal("the md array was stopped although the scan under the lock failed")
	}
}

// The md array is read again after the volume lock is taken: the pass's scan
// is older than a stage or an unstage that held the lock a moment ago.
//
//nolint:paralleltest // gomonkey patches process-global symbols
func TestProcessMDDevice_ReadsTheStateUnderTheVolumeLock(t *testing.T) {
	const nodeID = "ms-01-03"
	const volumeID = "pvc-458809c8-9d47-495f-ba1e-14a844a4b810"
	mdUUID := volumeid.GetMDDeviceUUID(volumeID)
	volumeLock := &volumelock.Map{}
	lockedAtTheRead := false

	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	patches.ApplyFunc(volume.IsMountedDevice, func(_ string) (string, error) { return "", nil })
	patches.ApplyFunc(devicecache.GetDevices, func(_ context.Context) ([]blkid.DeviceInfo, error) {
		lockedAtTheRead = volumeLock.IsLocked(volumeID)

		return nil, nil
	})
	patches.ApplyFunc(volume.PodMountPaths, func(_ string) ([]string, error) { return nil, nil })
	patches.ApplyFunc(mdraid.Stop, func(_ context.Context, _ string) error { return nil })

	cr := meshstorv1.MeshStorVolume{}
	cr.Name = volumeID
	cr.Status.NodeName = "ms-01-01" // not this node's volume: the pass goes on to the scan and the stop
	device := blkid.DeviceInfo{Name: testMDDeviceName, MDUUID: mdUUID, MDState: mdraid.MDArrayStateClean, MDAction: "idle"}
	volume.ProcessMDDevice(context.Background(), &k8s.Client{}, volumeLock, nodeID, device, map[string]meshstorv1.MeshStorVolume{mdUUID: cr}, map[string]blkid.DeviceInfo{})

	if !lockedAtTheRead {
		t.Fatal("the md array's state was read before the volume lock was taken")
	}
}

// The owner's md array that the pass's scan shows alive, with nothing to
// remove, is left as it is without a fresh read: that read is a device scan,
// and the pass would make one for every md array.
//
//nolint:paralleltest // gomonkey patches process-global symbols
func TestProcessMDDevice_LeavesAHealthyArrayWithoutAFreshRead(t *testing.T) {
	const nodeID = "ms-01-03"
	const volumeID = "pvc-458809c8-9d47-495f-ba1e-14a844a4b810"
	mdUUID := volumeid.GetMDDeviceUUID(volumeID)

	testCases := []struct {
		name     string
		mdAction string
		members  map[string]string
	}{
		{name: "every member in_sync", mdAction: "idle", members: map[string]string{"nvme1n1": "in_sync", "nvme2n1": "in_sync"}},
		{
			// An idle spare is kept while a sync runs: it may be the queued re-add.
			name: "an idle spare waits while a recovery runs", mdAction: mdraid.MDActionRecover,
			members: map[string]string{"nvme1n1": "in_sync", "nvme2n1": "in_sync", "nvme3n1": mdraid.MemberStateIdleSpare},
		},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			freshReads := 0
			patches := gomonkey.NewPatches()
			t.Cleanup(patches.Reset)
			patches.ApplyFunc(volume.IsMountedDevice, func(_ string) (string, error) { return "", nil })
			patches.ApplyFunc(devicecache.GetDevices, func(_ context.Context) ([]blkid.DeviceInfo, error) {
				freshReads++

				return nil, nil
			})

			volumeCR := meshstorv1.MeshStorVolume{}
			volumeCR.Name = volumeID
			volumeCR.Status.NodeName = nodeID
			device := blkid.DeviceInfo{
				Name: testMDDeviceName, MDUUID: mdUUID, MDState: mdraid.MDArrayStateClean, MDAction: testCase.mdAction, MDMembers: testCase.members,
				MDRaidDisks: 2, MDCopies: 2, MDMemberSlots: map[string]int{"nvme1n1": 0, "nvme2n1": 1},
			}
			volume.ProcessMDDevice(context.Background(), &k8s.Client{}, &volumelock.Map{}, nodeID, device, map[string]meshstorv1.MeshStorVolume{mdUUID: volumeCR}, map[string]blkid.DeviceInfo{})

			if freshReads != 0 {
				t.Fatalf("fresh reads = %d, want none for a healthy md array with nothing to remove", freshReads)
			}
		})
	}
}
