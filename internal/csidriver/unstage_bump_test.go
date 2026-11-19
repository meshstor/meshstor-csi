// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package csidriver //nolint:testpackage // it tests internal functions

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/mdraid"
	"github.com/meshstor/meshstor-csi/internal/volume"
	"github.com/meshstor/meshstor-csi/internal/volumeid"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

const (
	unstageVolumeID = "pvc-00b37c01-6223-44a4-9b2a-07d927c803a7"
	unstageNodeID   = "node-this"
	unstageMDDevice = "ms200"
)

var errAPIUnavailable = errors.New("api unavailable")

// patchUnstagePath stubs the CR-present unstage path around a running array
// owned by this node and returns the order in which the bump and the stop
// were reached. bump receives the handler's context and the retry flag.
func patchUnstagePath(t *testing.T, bump func(ctx context.Context, retryOnConflict bool) error) *[]string {
	t.Helper()
	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Name = unstageVolumeID
	volumeCR.Status.NodeName = unstageNodeID
	mdDevice := blkid.DeviceInfo{Name: unstageMDDevice}
	order := &[]string{}

	patches := gomonkey.ApplyMethodFunc(&k8s.Client{}, "GetVolume",
		func(_ context.Context, _ string) (*meshstorv1.MeshStorVolume, error) { return volumeCR, nil })
	patches.ApplyFunc(volume.UnmountPath, func(_ context.Context, _ string) error { return nil })
	patches.ApplyFunc(volume.FindMDDeviceByVolumeID,
		func(_ context.Context, _ string) (*blkid.DeviceInfo, error) { return &mdDevice, nil })
	patches.ApplyFunc(volume.UnmountMDDevice, func(_ context.Context, _ string) error { return nil })
	patches.ApplyMethodFunc(&k8s.Client{}, "BumpObservedGenerations",
		func(ctx context.Context, volumeName string, localNodeID string, mdDeviceName string, retryOnConflict bool) error {
			if volumeName != unstageVolumeID || localNodeID != unstageNodeID || mdDeviceName != unstageMDDevice {
				t.Errorf("bump(%q, %q, %q), want (%q, %q, %q)", volumeName, localNodeID, mdDeviceName, unstageVolumeID, unstageNodeID, unstageMDDevice)
			}
			*order = append(*order, "bump")

			return bump(ctx, retryOnConflict)
		})
	patches.ApplyFunc(volume.StopMDDevicesForVolume,
		func(_ context.Context, _ *k8s.Client, _ string, _ string) error {
			*order = append(*order, "stop")

			return nil
		})
	patches.ApplyMethodFunc(&k8s.Client{}, "ClearVolumeNodeName",
		func(_ context.Context, _ string, _ string) error { return nil })
	t.Cleanup(patches.Reset)

	return order
}

// patchBrokenUnstagePath stubs the CR-present unstage of a broken array owned by
// this node, which the lookup skips, with the real StopMDDevicesForVolume, and
// returns the order of the demotion, the stop and the owner clear.
func patchBrokenUnstagePath(t *testing.T, demoteErr error) *[]string {
	t.Helper()
	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Name = unstageVolumeID
	volumeCR.Status.NodeName = unstageNodeID
	mdDevice := blkid.DeviceInfo{
		Name: unstageMDDevice, DeviceType: blkid.TypeMD10, MDUUID: volumeid.GetMDDeviceUUID(unstageVolumeID), MDState: mdraid.MDArrayStateBroken,
	}
	order := &[]string{}

	patches := gomonkey.ApplyMethodFunc(&k8s.Client{}, "GetVolume",
		func(_ context.Context, _ string) (*meshstorv1.MeshStorVolume, error) { return volumeCR, nil })
	patches.ApplyFunc(volume.UnmountPath, func(_ context.Context, _ string) error { return nil })
	patches.ApplyFunc(volume.FindMDDeviceByVolumeID,
		func(_ context.Context, _ string) (*blkid.DeviceInfo, error) { return nil, volume.ErrMDDeviceNotFound })
	patches.ApplyFunc(devicecache.GetDevices,
		func(_ context.Context) ([]blkid.DeviceInfo, error) { return []blkid.DeviceInfo{mdDevice}, nil })
	patches.ApplyFunc(volume.UnmountMDDevice, func(_ context.Context, _ string) error { return nil })
	patches.ApplyFunc(mdraid.Stop, func(_ context.Context, _ string) error {
		*order = append(*order, "stop")

		return nil
	})
	patches.ApplyMethodFunc(&k8s.Client{}, "DemoteNotInSyncPartitions",
		func(_ context.Context, volumeName string, localNodeID string, mdDeviceName string) error {
			if volumeName != unstageVolumeID || localNodeID != unstageNodeID || mdDeviceName != unstageMDDevice {
				t.Errorf("demote(%q, %q, %q), want (%q, %q, %q)", volumeName, localNodeID, mdDeviceName, unstageVolumeID, unstageNodeID, unstageMDDevice)
			}
			*order = append(*order, "demote")

			return demoteErr
		})
	patches.ApplyMethodFunc(&k8s.Client{}, "ClearVolumeNodeName",
		func(_ context.Context, _ string, _ string) error {
			*order = append(*order, "clear")

			return nil
		})
	t.Cleanup(patches.Reset)

	return order
}

// A broken array the lookup skips is stopped, after its demotion is written
// and before the owner is cleared.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestUnstageDemotesThenStopsABrokenArray(t *testing.T) {
	order := patchBrokenUnstagePath(t, nil)

	server := &nodeServer{k8sClient: &k8s.Client{}, nodeID: unstageNodeID}
	_, err := server.NodeUnstageVolume(context.Background(), &csi.NodeUnstageVolumeRequest{
		VolumeId: unstageVolumeID, StagingTargetPath: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("unstage failed: %v", err)
	}
	if !slices.Equal(*order, []string{"demote", "stop", "clear"}) {
		t.Fatalf("order = %v, want [demote stop clear]", *order)
	}
}

// A failed demotion keeps the broken array running and the owner set.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestUnstageKeepsABrokenArrayAndItsOwnerWhenTheDemotionFails(t *testing.T) {
	order := patchBrokenUnstagePath(t, errAPIUnavailable)

	server := &nodeServer{k8sClient: &k8s.Client{}, nodeID: unstageNodeID}
	_, err := server.NodeUnstageVolume(context.Background(), &csi.NodeUnstageVolumeRequest{
		VolumeId: unstageVolumeID, StagingTargetPath: t.TempDir(),
	})
	if status.Code(err) != codes.Unavailable {
		t.Fatalf("code = %v (%v), want Unavailable", status.Code(err), err)
	}
	if !slices.Equal(*order, []string{"demote"}) {
		t.Fatalf("order = %v, want [demote]", *order)
	}
}

// The bump runs after the unmounts and before mdraid.Stop, retries a lost
// race, and a refused bump does not fail the unstage.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestUnstageBumpsBeforeStopAndToleratesRefusal(t *testing.T) {
	order := patchUnstagePath(t, func(_ context.Context, retryOnConflict bool) error {
		if !retryOnConflict {
			t.Error("the unstage bump must retry a lost resourceVersion race")
		}

		return k8s.ErrNotVolumeOwner
	})

	server := &nodeServer{k8sClient: &k8s.Client{}, nodeID: unstageNodeID}
	_, err := server.NodeUnstageVolume(context.Background(), &csi.NodeUnstageVolumeRequest{
		VolumeId: unstageVolumeID, StagingTargetPath: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("unstage must tolerate a refused bump: %v", err)
	}
	if !slices.Equal(*order, []string{"bump", "stop"}) {
		t.Fatalf("order = %v, want [bump stop]", *order)
	}
}

// The bump ranks the array as the unmounts left it, not as the scan that
// found the array saw it before them.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestUnstageBumpReadsTheArrayAfterTheUnmounts(t *testing.T) {
	var ranked string
	patchUnstagePath(t, func(ctx context.Context, _ bool) error {
		devices, err := devicecache.GetDevices(ctx)
		if err != nil {
			return err
		}
		ranked = devices[0].Name

		return nil
	})
	patches := gomonkey.ApplyFunc(blkid.ProcessAllDevices, func(_ context.Context) ([]blkid.DeviceInfo, error) {
		return []blkid.DeviceInfo{{Name: "rescanned"}}, nil
	})
	t.Cleanup(patches.Reset)
	ctx := devicecache.NewContext(context.Background())
	devicecache.Preload(ctx, []blkid.DeviceInfo{{Name: "scanned-before-the-unmounts"}})

	server := &nodeServer{k8sClient: &k8s.Client{}, nodeID: unstageNodeID}
	_, err := server.NodeUnstageVolume(ctx, &csi.NodeUnstageVolumeRequest{
		VolumeId: unstageVolumeID, StagingTargetPath: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("unstage failed: %v", err)
	}
	if ranked != "rescanned" {
		t.Fatalf("the bump ranked the %q device list, want the rescan after the unmounts", ranked)
	}
}
