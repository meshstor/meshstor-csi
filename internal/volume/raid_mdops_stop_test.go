// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume_test

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/agiledragon/gomonkey/v2"

	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/mdraid"
	"github.com/meshstor/meshstor-csi/internal/volume"
	"github.com/meshstor/meshstor-csi/internal/volumeid"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

const (
	stopTestNodeID   = "ms-01-03"
	stopTestVolumeID = "pvc-458809c8-9d47-495f-ba1e-14a844a4b810"
)

var (
	errStopTestScanFailed     = errors.New("device scan failed")
	errStopTestAPIUnreachable = errors.New("apiserver unreachable")
)

// runStopMDDevicesForVolume runs StopMDDevicesForVolume on a volume whose one
// md array the scan reads in state mdState, and returns the calls in order,
// cache drops included. The demotion returns demoteErr.
func runStopMDDevicesForVolume(t *testing.T, mdState string, demoteErr error) ([]string, error) {
	t.Helper()
	device := blkid.DeviceInfo{
		Name: testMDDeviceName, DeviceType: blkid.TypeMD1, MDUUID: volumeid.GetMDDeviceUUID(stopTestVolumeID), MDState: mdState,
		MDRaidDisks: 2, MDCopies: 2, MDMembers: map[string]string{"nvme1n1": "faulty", "nvme2n1": "in_sync"}, MDMemberSlots: map[string]int{"nvme2n1": 1},
	}

	var order []string
	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	patches.ApplyFunc(devicecache.GetDevices, func(_ context.Context) ([]blkid.DeviceInfo, error) {
		return []blkid.DeviceInfo{device}, nil
	})
	patches.ApplyFunc(devicecache.Invalidate, func(_ context.Context) {
		order = append(order, "invalidate")
	})
	patches.ApplyMethodFunc(&k8s.Client{}, "DemoteNotInSyncPartitions", func(_ context.Context, volumeName string, localNodeID string, mdDeviceName string) error {
		order = append(order, "demote "+volumeName+" "+localNodeID+" "+mdDeviceName)

		return demoteErr
	})
	patches.ApplyFunc(volume.UnmountMDDevice, func(_ context.Context, _ string) error {
		order = append(order, "unmount")

		return nil
	})
	patches.ApplyFunc(mdraid.Stop, func(_ context.Context, _ string) error {
		order = append(order, "stop")

		return nil
	})

	err := volume.StopMDDevicesForVolume(context.Background(), &k8s.Client{}, stopTestNodeID, stopTestVolumeID)

	return order, err
}

//nolint:paralleltest // gomonkey patches process-global symbols
func TestStopMDDevicesForVolume_DemotesANonOperationalArrayBeforeItsStop(t *testing.T) {
	order, err := runStopMDDevicesForVolume(t, mdraid.MDArrayStateBroken, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := []string{"demote " + stopTestVolumeID + " " + stopTestNodeID + " " + testMDDeviceName, "unmount", "stop", "invalidate"}
	if !slices.Equal(order, want) {
		t.Fatalf("order = %v, want %v", order, want)
	}
}

//nolint:paralleltest // gomonkey patches process-global symbols
func TestStopMDDevicesForVolume_KeepsTheArrayWhenTheDemotionFails(t *testing.T) {
	order, err := runStopMDDevicesForVolume(t, mdraid.MDArrayStateBroken, errStopTestAPIUnreachable)
	if !errors.Is(err, volume.ErrDemotionFailed) {
		t.Fatalf("err = %v, want ErrDemotionFailed", err)
	}
	want := []string{"demote " + stopTestVolumeID + " " + stopTestNodeID + " " + testMDDeviceName}
	if !slices.Equal(order, want) {
		t.Fatalf("order = %v, want %v (no stop after a failed demotion)", order, want)
	}
}

//nolint:paralleltest // gomonkey patches process-global symbols
func TestStopMDDevicesForVolume_StopsWithoutAWriteWhenNotTheOwner(t *testing.T) {
	order, err := runStopMDDevicesForVolume(t, mdraid.MDArrayStateBroken, k8s.ErrNotVolumeOwner)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := []string{"demote " + stopTestVolumeID + " " + stopTestNodeID + " " + testMDDeviceName, "unmount", "stop", "invalidate"}
	if !slices.Equal(order, want) {
		t.Fatalf("order = %v, want %v", order, want)
	}
}

//nolint:paralleltest // gomonkey patches process-global symbols
func TestStopMDDevicesForVolume_StopsAnOperationalArrayWithoutADemotion(t *testing.T) {
	order, err := runStopMDDevicesForVolume(t, mdraid.MDArrayStateClean, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := []string{"unmount", "stop", "invalidate"}
	if !slices.Equal(order, want) {
		t.Fatalf("order = %v, want %v", order, want)
	}
}

// A scan that failed says nothing of the md array: nothing is demoted or stopped.
//
//nolint:paralleltest // gomonkey patches process-global symbols
func TestStopMDDevicesForVolume_StopsNothingWhenTheScanFails(t *testing.T) {
	stopped := false
	patches := gomonkey.ApplyFunc(devicecache.GetDevices, func(_ context.Context) ([]blkid.DeviceInfo, error) {
		return nil, errStopTestScanFailed
	})
	patches.ApplyFunc(mdraid.Stop, func(_ context.Context, _ string) error {
		stopped = true

		return nil
	})
	t.Cleanup(patches.Reset)

	err := volume.StopMDDevicesForVolume(context.Background(), &k8s.Client{}, stopTestNodeID, stopTestVolumeID)
	if !errors.Is(err, errStopTestScanFailed) || stopped {
		t.Fatalf("err = %v, stopped = %v; want the scan error and no stop", err, stopped)
	}
}

var errStopTestMountTable = errors.New("mount table unreadable")

// runStopUnservedMDDevicesForVolume runs StopUnservedMDDevicesForVolume on a
// volume with one md array and returns the demote, unmount and stop calls in
// order. The scan reads the md array in state mdState; mountPaths and mountErr
// are what the mount table says about it.
func runStopUnservedMDDevicesForVolume(t *testing.T, mdState string, mountPaths []string, mountErr error) ([]string, error) {
	t.Helper()
	device := blkid.DeviceInfo{
		Name: testMDDeviceName, DeviceType: blkid.TypeMD1, MDUUID: volumeid.GetMDDeviceUUID(stopTestVolumeID), MDRaidDisks: 2, MDCopies: 2,
		MDState: mdState, MDMembers: map[string]string{"nvme2n1": "in_sync"}, MDMemberSlots: map[string]int{"nvme2n1": 1},
	}

	var order []string
	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	patches.ApplyFunc(devicecache.GetDevices, func(_ context.Context) ([]blkid.DeviceInfo, error) {
		return []blkid.DeviceInfo{device}, nil
	})
	patches.ApplyFunc(volume.MountPathsForDevice, func(_ string) ([]string, error) { return mountPaths, mountErr })
	patches.ApplyMethodFunc(&k8s.Client{}, "DemoteNotInSyncPartitions", func(_ context.Context, _ string, _ string, _ string) error {
		order = append(order, "demote")

		return nil
	})
	patches.ApplyFunc(volume.UnmountMDDevice, func(_ context.Context, _ string) error {
		order = append(order, "unmount")

		return nil
	})
	patches.ApplyFunc(mdraid.Stop, func(_ context.Context, _ string) error {
		order = append(order, "stop")

		return nil
	})

	err := volume.StopUnservedMDDevicesForVolume(context.Background(), &k8s.Client{}, stopTestNodeID, stopTestVolumeID)

	return order, err
}

// An md array serves no pod when it is not operational, whatever is mounted
// from it, or when it is operational and has no mount. An operational md
// array with a mount may serve a pod and is left running.
//
//nolint:paralleltest // gomonkey patches process-global symbols
func TestStopUnservedMDDevicesForVolume(t *testing.T) {
	podMount := []string{"/var/lib/kubelet/pods/pod-a/volumes/kubernetes.io~csi/pvc/mount"}
	cases := []struct {
		name       string
		mdState    string
		mountPaths []string
		want       []string
	}{
		{name: "not operational, mounted", mdState: mdraid.MDArrayStateBroken, mountPaths: podMount, want: []string{"demote", "unmount", "stop"}},
		{name: "not operational, no mount", mdState: mdraid.MDArrayStateBroken, want: []string{"demote", "unmount", "stop"}},
		{name: "operational, no mount", mdState: mdraid.MDArrayStateClean, want: []string{"stop"}},
		{name: "operational, mounted", mdState: mdraid.MDArrayStateClean, mountPaths: podMount, want: nil},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			order, err := runStopUnservedMDDevicesForVolume(t, testCase.mdState, testCase.mountPaths, nil)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !slices.Equal(order, testCase.want) {
				t.Fatalf("order = %v, want %v", order, testCase.want)
			}
		})
	}
}

// An operational md array whose mounts cannot be read may serve a pod: it is
// not stopped and the error is returned.
//
//nolint:paralleltest // gomonkey patches process-global symbols
func TestStopUnservedMDDevicesForVolume_ReturnsTheMountTableError(t *testing.T) {
	order, err := runStopUnservedMDDevicesForVolume(t, mdraid.MDArrayStateClean, nil, errStopTestMountTable)
	if !errors.Is(err, errStopTestMountTable) {
		t.Fatalf("err = %v, want the mount table error", err)
	}
	if len(order) != 0 {
		t.Fatalf("order = %v, want no call", order)
	}
}
