// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume_test

import (
	"context"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/stretchr/testify/assert"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/mdraid"
	"github.com/meshstor/meshstor-csi/internal/volume"
	"github.com/meshstor/meshstor-csi/internal/volumeid"
	"github.com/meshstor/meshstor-csi/internal/volumelock"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

const evictTestPodPath = "/var/lib/kubelet/pods/0f6b0d7c-62aa-4b62-9d62-626262626262/volumes/kubernetes.io~csi/" + detachedTestVolumeID + "/mount"

// evictTestRaid10 is a raid10 of the test volume with two columns of two
// members, in the given md state and member states, slot by slot.
func evictTestRaid10(mdState string, memberStates [4]string) blkid.DeviceInfo {
	memberNames := [4]string{"nvme1n1", "nvme2n1", "nvme3n1", "nvme4n1"}
	device := blkid.DeviceInfo{
		Name: testMDDeviceName, MDUUID: volumeid.GetMDDeviceUUID(detachedTestVolumeID), MDState: mdState, MDAction: "idle",
		MDRaidDisks: 4, MDCopies: 2, MDMembers: map[string]string{}, MDMemberSlots: map[string]int{},
	}
	for slot, memberName := range memberNames {
		device.MDMembers[memberName] = memberStates[slot]
		device.MDMemberSlots[memberName] = slot
	}

	return device
}

// A pod behind a budget is deleted when its md array is broken, so the pass
// tells the eviction whether it is. A volume that moved to another node does not
// make it broken: the eviction looks at the owner itself.
//
//nolint:paralleltest // gomonkey patches process-global symbols
func TestProcessMDDevice_TellsTheEvictionWhetherTheMDArrayIsBroken(t *testing.T) {
	inSync := mdraid.MemberStateInSync
	cases := map[string]struct {
		device blkid.DeviceInfo
		owner  string
		want   bool
	}{
		"raid1 without an in_sync member": {
			device: detachedTestRaid1(mdraid.MemberStateMissing, mdraid.MemberStateFaulty), owner: detachedTestNodeID, want: true,
		},
		"raid1 without an in_sync member, the volume moved": {
			device: detachedTestRaid1(mdraid.MemberStateMissing, mdraid.MemberStateFaulty), owner: "ms-01-02", want: true,
		},
		"raid1 that works, the volume moved": {
			device: detachedTestRaid1(inSync, inSync), owner: "ms-01-02", want: false,
		},
		"raid10 in md state broken": {
			device: evictTestRaid10(mdraid.MDArrayStateBroken, [4]string{inSync, inSync, inSync, inSync}), owner: detachedTestNodeID, want: true,
		},
		"raid10 whose second column is lost": {
			device: evictTestRaid10(mdraid.MDArrayStateClean, [4]string{inSync, inSync, mdraid.MemberStateMissing, mdraid.MemberStateFaulty}),
			owner:  detachedTestNodeID, want: true,
		},
	}
	for name, testCase := range cases {
		t.Run(name, func(t *testing.T) {
			patches := gomonkey.NewPatches()
			t.Cleanup(patches.Reset)
			patches.ApplyFunc(volume.IsMountedDevice, func(_ string) (string, error) { return "/staging/globalmount", nil })
			patches.ApplyFunc(volume.PodMountPaths, func(_ string) ([]string, error) { return []string{evictTestPodPath}, nil })
			patches.ApplyFunc(devicecache.GetDevices, func(_ context.Context) ([]blkid.DeviceInfo, error) { return []blkid.DeviceInfo{testCase.device}, nil })
			patches.ApplyFunc(mdraid.RemoveMember, func(_ context.Context, _ string, _ string) error { return nil })
			patches.ApplyMethodFunc(&k8s.Client{}, "DemoteNotInSyncPartitions", func(_ context.Context, _ string, _ string, _ string) error { return nil })
			var told []bool
			patches.ApplyMethodFunc(&k8s.Client{}, "EvictPodByTargetPath",
				func(_ context.Context, _ string, volumeID string, _ string, mdBroken bool) (string, error) {
					assert.Equal(t, detachedTestVolumeID, volumeID)
					told = append(told, mdBroken)

					return "default/pod", nil
				})

			volume.ProcessMDDevice(context.Background(), &k8s.Client{}, &volumelock.Map{}, detachedTestNodeID, testCase.device,
				map[string]meshstorv1.MeshStorVolume{testCase.device.MDUUID: detachedTestVolume(testCase.owner, 2)}, map[string]blkid.DeviceInfo{})

			assert.Equal(t, []bool{testCase.want}, told)
		})
	}
}
