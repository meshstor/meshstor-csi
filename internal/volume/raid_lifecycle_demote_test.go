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
