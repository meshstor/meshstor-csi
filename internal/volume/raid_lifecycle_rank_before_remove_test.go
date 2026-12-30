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

var errRankWriteFailed = errors.New("apiserver unreachable")

// runProcessMDDeviceRecordingRankAndRemovals runs ProcessMDDevice on an array
// with one faulty and one in_sync member and returns, in call order, the
// generation bumps and the members passed to mdadm --remove. bumpErr is what
// the bump returns. ownerNodeID is the node the CR names as the owner.
func runProcessMDDeviceRecordingRankAndRemovals(t *testing.T, ownerNodeID string, bumpErr error) []string {
	t.Helper()
	const nodeID = "ms-01-03"
	const volumeID = "pvc-458809c8-9d47-495f-ba1e-14a844a4b810"
	mdUUID := volumeid.GetMDDeviceUUID(volumeID)

	device := blkid.DeviceInfo{
		Name: testMDDeviceName, MDUUID: mdUUID, MDState: mdraid.MDArrayStateClean, MDAction: "idle",
		MDMembers:   map[string]string{"nvme1n1": "faulty", "nvme2n1": "in_sync"},
		MDRaidDisks: 2, MDCopies: 2, MDMemberSlots: map[string]int{"nvme1n1": 0, "nvme2n1": 1},
	}

	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	patches.ApplyFunc(volume.IsMountedDevice, func(_ string) (string, error) { return "", nil })
	patches.ApplyFunc(volume.PodMountPaths, func(_ string) ([]string, error) { return nil, nil })
	patches.ApplyFunc(devicecache.GetDevices, func(_ context.Context) ([]blkid.DeviceInfo, error) { return []blkid.DeviceInfo{device}, nil })
	patches.ApplyFunc(mdraid.Stop, func(_ context.Context, _ string) error { return nil })
	var calls []string
	patches.ApplyMethodFunc(&k8s.Client{}, "BumpObservedGenerations", func(_ context.Context, volumeName string, localNodeID string, mdDeviceName string, _ bool) error {
		calls = append(calls, "bump "+volumeName+" "+localNodeID+" "+mdDeviceName)

		return bumpErr
	})
	patches.ApplyFunc(mdraid.RemoveMember, func(_ context.Context, _ string, member string) error {
		calls = append(calls, "remove "+member)

		return nil
	})

	cr := meshstorv1.MeshStorVolume{}
	cr.Name = volumeID
	cr.Status.NodeName = ownerNodeID
	volume.ProcessMDDevice(context.Background(), &k8s.Client{}, &volumelock.Map{}, nodeID, device, map[string]meshstorv1.MeshStorVolume{mdUUID: cr}, map[string]blkid.DeviceInfo{})

	return calls
}

// md fails a member and keeps acknowledging writes on the others before the
// reconcile pass sees it. The owner must rank the survivors above the faulty
// member before removing it, so that a second fault before the next stats
// poll cannot leave the CR ranking both copies equally.
//
//nolint:paralleltest // gomonkey patches process-global symbols
func TestProcessMDDevice_RanksTheSurvivorsBeforeRemovingAFaultyMember(t *testing.T) {
	calls := runProcessMDDeviceRecordingRankAndRemovals(t, "ms-01-03", nil)
	want := []string{"bump pvc-458809c8-9d47-495f-ba1e-14a844a4b810 ms-01-03 ms101", "remove nvme1n1"}
	if !slices.Equal(calls, want) {
		t.Fatalf("calls = %v, want %v", calls, want)
	}
}

// A failed rank write keeps the faulty member in the array: it is the trigger
// that makes the next pass try the rank again. Removed without the rank, the
// drop would stay unranked until the next stats poll.
//
//nolint:paralleltest // gomonkey patches process-global symbols
func TestProcessMDDevice_KeepsAFaultyMemberWhenTheRankWriteFails(t *testing.T) {
	calls := runProcessMDDeviceRecordingRankAndRemovals(t, "ms-01-03", errRankWriteFailed)
	want := []string{"bump pvc-458809c8-9d47-495f-ba1e-14a844a4b810 ms-01-03 ms101"}
	if !slices.Equal(calls, want) {
		t.Fatalf("calls = %v, want %v (no --remove after a failed rank write)", calls, want)
	}
}

// An array whose CR names another node is only to be stopped: it gets no rank
// write and no removal. After a takeover md refuses each removal for about nine
// seconds while the volume is idle, and the volume stays locked for that long.
//
//nolint:paralleltest // gomonkey patches process-global symbols
func TestProcessMDDevice_LeavesAFaultyMemberWhenNotTheOwner(t *testing.T) {
	calls := runProcessMDDeviceRecordingRankAndRemovals(t, "ms-01-01", nil)
	if len(calls) != 0 {
		t.Fatalf("calls = %v, want none", calls)
	}
}
