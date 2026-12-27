// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/agiledragon/gomonkey/v2"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/mdraid"
	"github.com/meshstor/meshstor-csi/internal/volume"
	"github.com/meshstor/meshstor-csi/internal/volumelock"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

// runProcessMDDeviceOverMountedVolume runs ProcessMDDevice on the owner for an
// md array mounted at stagingPath and bind-mounted at podPaths, and returns
// the pod paths it asked Kubernetes to evict.
func runProcessMDDeviceOverMountedVolume(t *testing.T, device blkid.DeviceInfo, stagingPath string, podPaths []string) []string {
	t.Helper()

	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	patches.ApplyFunc(volume.IsMountedDevice, func(_ string) (string, error) { return stagingPath, nil })
	patches.ApplyFunc(volume.PodMountPaths, func(_ string) ([]string, error) { return podPaths, nil })
	patches.ApplyFunc(devicecache.GetDevices, func(_ context.Context) ([]blkid.DeviceInfo, error) { return []blkid.DeviceInfo{device}, nil })
	patches.ApplyFunc(mdraid.FailDetachedMembers, func(_ context.Context, _ string) error { return nil })
	patches.ApplyFunc(mdraid.RemoveMember, func(_ context.Context, _ string, _ string) error { return nil })
	patches.ApplyMethodFunc(&k8s.Client{}, "BumpObservedGenerations", func(_ context.Context, _ string, _ string, _ string, _ bool) error { return nil })
	patches.ApplyMethodFunc(&k8s.Client{}, "DemoteNotInSyncPartitions", func(_ context.Context, _ string, _ string, _ string) error { return nil })
	var evicted []string
	patches.ApplyMethodFunc(&k8s.Client{}, "EvictPodByTargetPath", func(_ context.Context, targetPath string, _ string, _ string, _ bool) (string, error) {
		evicted = append(evicted, targetPath)

		return "default/pod", nil
	})

	volumeCR := detachedTestVolume(detachedTestNodeID, 2, k8s.StateSynced, k8s.StateSynced)
	volume.ProcessMDDevice(context.Background(), &k8s.Client{}, &volumelock.Map{}, detachedTestNodeID, device,
		map[string]meshstorv1.MeshStorVolume{device.MDUUID: volumeCR}, map[string]blkid.DeviceInfo{})

	return evicted
}

func requireEmptyDir(t *testing.T, dirPath string) {
	t.Helper()
	entries, err := os.ReadDir(dirPath)
	if err != nil {
		t.Fatalf("read %s: %v", dirPath, err)
	}
	if len(entries) != 0 {
		t.Fatalf("%s holds %s; the driver must write nothing into a volume", dirPath, entries[0].Name())
	}
}

// The volume's filesystem belongs to the pod: removing a lost member writes
// no file of the driver's into it.
//
//nolint:paralleltest // gomonkey patches process-global symbols
func TestProcessMDDevice_WritesNoFileIntoTheVolumeWhenRemovingAMember(t *testing.T) {
	stagingPath := t.TempDir()
	device := detachedTestRaid1(mdraid.MemberStateMissing, mdraid.MemberStateInSync)

	evicted := runProcessMDDeviceOverMountedVolume(t, device, stagingPath, nil)

	if len(evicted) != 0 {
		t.Fatalf("evicted %v; an operational md array keeps its pod", evicted)
	}
	requireEmptyDir(t, stagingPath)
}

// A broken md array's pod is evicted; nothing is written into the pod's
// mount or the staging mount on the way.
//
//nolint:paralleltest // gomonkey patches process-global symbols
func TestProcessMDDevice_WritesNoFileIntoTheVolumeWhenEvictingItsPod(t *testing.T) {
	stagingPath := t.TempDir()
	podPath := filepath.Join(t.TempDir(), "pods", "0f6b0d7c-62aa-4b62-9d62-626262626262", "volumes", "kubernetes.io~csi", detachedTestVolumeID, "mount")
	err := os.MkdirAll(podPath, 0o750)
	if err != nil {
		t.Fatalf("mkdir %s: %v", podPath, err)
	}
	device := detachedTestRaid1(mdraid.MemberStateMissing, mdraid.MemberStateFaulty)

	evicted := runProcessMDDeviceOverMountedVolume(t, device, stagingPath, []string{podPath})

	if !slices.Equal(evicted, []string{podPath}) {
		t.Fatalf("evicted %v, want [%s]", evicted, podPath)
	}
	requireEmptyDir(t, stagingPath)
	requireEmptyDir(t, podPath)
}
