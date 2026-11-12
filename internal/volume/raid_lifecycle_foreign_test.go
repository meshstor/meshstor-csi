// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume_test

import (
	"context"
	"reflect"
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

// An inactive array that no volume claims is stopped by the pass, so the pass
// must leave alone one that belongs to another program: an imsm container, or
// a foreign array in the inactive window of its create or assembly. An array
// is foreign when a UUID read from it, its own or a member's superblock UUID,
// is readable and none of them carries the MeshStor prefix. An array with no
// readable UUID at all (a MeshStor create before its superblocks are written)
// and an array with any MeshStor UUID still go through the pass. A running
// array stays judged by its own UUID alone.
//
//nolint:paralleltest // gomonkey patches process-global symbols
func TestStopMDDevices_LeavesForeignInactiveArrays(t *testing.T) {
	const foreignUUID = "5d3f0a1c-7e2b-4c9d-8a6f-1b2c3d4e5f60"
	meshstorUUID := volumeid.GetMDDeviceUUID("pvc-458809c8-9d47-495f-ba1e-14a844a4b810")

	tests := []struct {
		name       string
		mdState    string
		memberRole string
		mdUUID     string
		memberUUID string
		wantStop   bool
	}{
		{"inactive, own UUID foreign", "inactive", "spare", foreignUUID, "", false},
		{"inactive, member superblock foreign", "inactive", "spare", "", foreignUUID, false},
		{"inactive, own and member UUID foreign", "inactive", "spare", foreignUUID, foreignUUID, false},
		{"inactive, nothing readable", "inactive", "spare", "", "", true},
		{"inactive, member superblock MeshStor", "inactive", "spare", "", meshstorUUID, true},
		{"inactive, own UUID foreign, member superblock MeshStor", "inactive", "spare", foreignUUID, meshstorUUID, true},
		{"inactive, own UUID MeshStor, member superblock foreign", "inactive", "spare", meshstorUUID, foreignUUID, true},
		{"running, own UUID foreign", mdraid.MDArrayStateClean, "in_sync", foreignUUID, foreignUUID, false},
		{"running, own UUID unreadable", mdraid.MDArrayStateClean, "in_sync", "", meshstorUUID, false},
	}

	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	patches.ApplyMethod(reflect.TypeFor[*k8s.Client](), "ListVolumes", func(_ *k8s.Client, _ context.Context) ([]meshstorv1.MeshStorVolume, error) {
		return nil, nil
	})
	patches.ApplyFunc(volume.IsMountedDevice, func(_ string) (string, error) { return "", nil })
	patches.ApplyFunc(volume.PodMountPaths, func(_ string) ([]string, error) { return nil, nil })
	var devices []blkid.DeviceInfo
	patches.ApplyFunc(devicecache.GetDevices, func(_ context.Context) ([]blkid.DeviceInfo, error) { return devices, nil })
	var stopped []string
	patches.ApplyFunc(mdraid.Stop, func(_ context.Context, deviceName string) error {
		stopped = append(stopped, deviceName)

		return nil
	})

	for _, test := range tests {
		devices = []blkid.DeviceInfo{
			{
				Name: "md127", DeviceType: blkid.TypeMD, MDUUID: test.mdUUID, MDState: test.mdState,
				MDMembers: map[string]string{"sdb": test.memberRole},
			},
			{Name: "sdb", DeviceType: blkid.TypeDisk, MDUUID: test.memberUUID, Holders: []string{"md127"}},
		}
		stopped = nil
		err := volume.StopMDDevices(context.Background(), "ms-01-03", &k8s.Client{}, &volumelock.Map{})
		if err != nil {
			t.Fatalf("%s: StopMDDevices: %v", test.name, err)
		}
		var wantStopped []string
		if test.wantStop {
			wantStopped = []string{"md127"}
		}
		if !slices.Equal(stopped, wantStopped) {
			t.Errorf("%s: stopped = %v, want %v", test.name, stopped, wantStopped)
		}
	}
}
