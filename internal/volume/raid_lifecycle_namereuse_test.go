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

// The pass's scan is older than the volume lock: by the time the pass holds
// it, the md array may be stopped and its name given to another volume's md
// array. The pass acts only on the md array its scan showed.
//
//nolint:paralleltest // gomonkey patches process-global symbols
func TestProcessMDDevice_LeavesAnMDArrayItsScanDidNotShow(t *testing.T) {
	const nodeID = "ms-01-03"
	const scannedVolumeID = "pvc-458809c8-9d47-495f-ba1e-14a844a4b810"
	scanned := blkid.DeviceInfo{
		Name: testMDDeviceName, MDUUID: volumeid.GetMDDeviceUUID(scannedVolumeID), MDState: mdraid.MDArrayStateClean, MDAction: "idle", MDRaidDisks: 2, MDCopies: 2,
		MDMembers: map[string]string{"nvme2n1": "in_sync"}, MDMemberSlots: map[string]int{"nvme2n1": 0},
	}
	anotherVolumes := scanned
	anotherVolumes.MDUUID = volumeid.GetMDDeviceUUID("pvc-11111111-2222-4333-8444-555555555555")

	testCases := []struct {
		name  string
		fresh []blkid.DeviceInfo
	}{
		{name: "the name belongs to another volume's md array now", fresh: []blkid.DeviceInfo{anotherVolumes}},
		{name: "the md array is gone", fresh: nil},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			patches := gomonkey.NewPatches()
			t.Cleanup(patches.Reset)
			patches.ApplyFunc(volume.IsMountedDevice, func(_ string) (string, error) { return "", nil })
			patches.ApplyFunc(volume.PodMountPaths, func(_ string) ([]string, error) { return nil, nil })
			patches.ApplyFunc(devicecache.GetDevices, func(_ context.Context) ([]blkid.DeviceInfo, error) { return testCase.fresh, nil })
			var calls []string
			patches.ApplyMethodFunc(&k8s.Client{}, "DemoteNotInSyncPartitions", func(_ context.Context, _ string, _ string, _ string) error {
				calls = append(calls, "demote")

				return nil
			})
			patches.ApplyFunc(mdraid.Stop, func(_ context.Context, _ string) error {
				calls = append(calls, "stop")

				return nil
			})

			// Another node owns the scanned volume, so this node would stop its md array.
			volumeCR := meshstorv1.MeshStorVolume{}
			volumeCR.Name = scannedVolumeID
			volumeCR.Status.NodeName = "ms-01-02"
			volume.ProcessMDDevice(context.Background(), &k8s.Client{}, &volumelock.Map{}, nodeID, scanned,
				map[string]meshstorv1.MeshStorVolume{scanned.MDUUID: volumeCR}, map[string]blkid.DeviceInfo{})

			if len(calls) != 0 {
				t.Fatalf("calls = %v, want none: the md array under this name is not the one the pass scanned", calls)
			}
		})
	}
}
