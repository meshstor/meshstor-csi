// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume_test

import (
	"context"
	"testing"

	"github.com/agiledragon/gomonkey/v2"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/mdraid"
	"github.com/meshstor/meshstor-csi/internal/volume"
	"github.com/meshstor/meshstor-csi/internal/volumeid"
	"github.com/meshstor/meshstor-csi/internal/volumelock"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

// A fresh `mdadm --create` array is transiently MDState=inactive with an
// unreadable MD UUID, so mdVolumeCR[device.MDUUID] misses. ProcessMDDevice must
// still resolve the volume (via a member's superblock UUID) so the existing
// non-blocking try-lock guard fires: skip when NodeStage holds the lock,
// otherwise clean up the genuine orphan.
//
//nolint:paralleltest // gomonkey patches process-global symbols
func TestProcessMDDevice_MemberResolvedLockGuard(t *testing.T) {
	ctx := context.Background()
	const nodeID = "ms-01-03"
	const volumeID = "pvc-458809c8-9d47-495f-ba1e-14a844a4b810"

	mdUUID := volumeid.GetMDDeviceUUID(volumeID)
	if mdUUID == "" {
		t.Fatal("GetMDDeviceUUID returned empty")
	}

	device := blkid.DeviceInfo{
		Name:      "ms101",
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
	patches.ApplyFunc(mdraid.HasActiveMembers, func(_ blkid.DeviceInfo) bool { return false })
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
	if len(stopCalls) != 1 || stopCalls[0] != "ms101" {
		t.Fatalf("orphan: expected Stop([ms101]), got %v", stopCalls)
	}

	// Case C (control): the member's UUID is also unreadable -> unresolvable ->
	// behavior unchanged from today (the array is still stopped). Documents that
	// the fallback does not over-reach onto arrays it cannot identify.
	unresolvable := map[string]blkid.DeviceInfo{"nvme3n1": {Name: "nvme3n1", MDUUID: ""}}
	ctrlMap := &volumelock.Map{}
	stopCalls = nil
	volume.ProcessMDDevice(ctx, k8sClient, ctrlMap, nodeID, device, mdVolumeCR, unresolvable)
	if len(stopCalls) != 1 || stopCalls[0] != "ms101" {
		t.Fatalf("control (unresolvable): expected Stop([ms101]), got %v", stopCalls)
	}
}
