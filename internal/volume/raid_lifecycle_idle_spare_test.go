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

// runProcessMDDeviceRecordingRemovals runs ProcessMDDevice on an array kept by
// this node (its CR names the node, so the array is not stopped afterwards) and
// returns the members passed to mdadm --remove.
func runProcessMDDeviceRecordingRemovals(t *testing.T, mdAction string, members map[string]string) []string {
	t.Helper()
	const nodeID = "ms-01-03"
	const volumeID = "pvc-458809c8-9d47-495f-ba1e-14a844a4b810"
	mdUUID := volumeid.GetMDDeviceUUID(volumeID)

	device := blkid.DeviceInfo{
		Name: testMDDeviceName, MDUUID: mdUUID, MDState: mdraid.MDArrayStateClean, MDAction: mdAction, MDMembers: members,
		MDRaidDisks: 2, MDCopies: 2, MDMemberSlots: map[string]int{"nvme1n1": 0},
	}

	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	patches.ApplyFunc(volume.IsMountedDevice, func(_ string) (string, error) { return "", nil })
	patches.ApplyFunc(volume.PodMountPaths, func(_ string) ([]string, error) { return nil, nil })
	patches.ApplyFunc(devicecache.GetDevices, func(_ context.Context) ([]blkid.DeviceInfo, error) { return []blkid.DeviceInfo{device}, nil })
	var removed []string
	patches.ApplyFunc(mdraid.RemoveMember, func(_ context.Context, _ string, member string) error {
		removed = append(removed, member)

		return nil
	})

	cr := meshstorv1.MeshStorVolume{}
	cr.Name = volumeID
	cr.Status.NodeName = nodeID
	volume.ProcessMDDevice(context.Background(), &k8s.Client{}, &volumelock.Map{}, nodeID, device, map[string]meshstorv1.MeshStorVolume{mdUUID: cr}, map[string]blkid.DeviceInfo{})

	return removed
}

// With every Task-6 add pinned or replace-driven, an idle hot spare outside a
// sync is a crash leftover or a stale assembly and holds no data a column
// needs: it is removed.
//
//nolint:paralleltest // gomonkey patches process-global symbols
func TestProcessMDDevice_RemovesAnIdleSpareOutsideASync(t *testing.T) {
	removed := runProcessMDDeviceRecordingRemovals(t, "idle", map[string]string{"nvme1n1": "in_sync", "nvme2n1": mdraid.MemberStateIdleSpare})
	if !slices.Equal(removed, []string{"nvme2n1"}) {
		t.Fatalf("removed = %v, want exactly [nvme2n1]", removed)
	}
}

// During a recovery or resync (the queued re-add), or while the array is frozen
// (a concurrent pin's window), a spare is about to be slotted: it stays.
//
//nolint:paralleltest // gomonkey patches process-global symbols
func TestProcessMDDevice_LeavesAnIdleSpareWhileSyncingOrFrozen(t *testing.T) {
	for _, mdAction := range []string{"resync", "recover", "frozen"} {
		removed := runProcessMDDeviceRecordingRemovals(t, mdAction, map[string]string{"nvme1n1": "in_sync", "nvme2n1": mdraid.MemberStateIdleSpare})
		if len(removed) != 0 {
			t.Errorf("MDAction %s: removed = %v, want nothing removed", mdAction, removed)
		}
	}
}

// A live replacement (old want_replacement, new spare+replacement) is never an
// idle spare: blkid does not collapse a replacement-flagged member.
//
//nolint:paralleltest // gomonkey patches process-global symbols
func TestProcessMDDevice_NeverRemovesALiveReplacement(t *testing.T) {
	removed := runProcessMDDeviceRecordingRemovals(t, "idle", map[string]string{"nvme1n1": "in_sync,want_replacement", "nvme2n1": "spare,replacement"})
	if len(removed) != 0 {
		t.Fatalf("removed = %v, want nothing removed", removed)
	}
}
