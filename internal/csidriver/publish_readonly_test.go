// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package csidriver //nolint:testpackage // it tests internal functions

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/container-storage-interface/spec/lib/go/csi"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/volume"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

// patchPublishedTarget stands in for a target that is already bind-mounted from
// a healthy staged array of a volume the publishing node owns, whose top mount
// is read-only when targetReadonly is set, and records every unmount and bind
// NodePublishVolume asks for.
func patchPublishedTarget(t *testing.T, targetReadonly bool) *[]string {
	t.Helper()
	steps := &[]string{}
	patches := gomonkey.ApplyFunc(volume.IsBindMountedFromSource, func(string, string) (bool, error) { return true, nil })
	// These tests' servers have an empty node ID, which the empty owner matches.
	patches.ApplyMethodFunc(&k8s.Client{}, "GetVolume", func(context.Context, string) (*meshstorv1.MeshStorVolume, error) {
		return &meshstorv1.MeshStorVolume{}, nil
	})
	patches.ApplyFunc(volume.IsReadOnlyMountedTargetPath, func(string) (bool, error) { return targetReadonly, nil })
	patches.ApplyFunc(volume.IsMountedTargetPath, func(string) (string, error) { return "/dev/md101", nil })
	patches.ApplyFunc(volume.FindMDDeviceByVolumeID, func(context.Context, string) (*blkid.DeviceInfo, error) {
		return &blkid.DeviceInfo{Name: "md101"}, nil
	})
	patches.ApplyFunc(volume.UnmountPath, func(context.Context, string) error {
		*steps = append(*steps, "unmount")

		return nil
	})
	patches.ApplyFunc(volume.BindMount, func(_ context.Context, _ string, _ string, readonly bool) error {
		*steps = append(*steps, fmt.Sprintf("bind ro=%v", readonly))

		return nil
	})
	t.Cleanup(patches.Reset)

	return steps
}

func publishRequest(t *testing.T, readonly bool) *csi.NodePublishVolumeRequest {
	t.Helper()

	return &csi.NodePublishVolumeRequest{
		VolumeId:          "pvc-1",
		StagingTargetPath: "/staging/pvc-1/globalmount",
		TargetPath:        filepath.Join(t.TempDir(), "mount"),
		VolumeCapability: &csi.VolumeCapability{
			AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER},
			AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{}},
		},
		Readonly: readonly,
	}
}

// A readonly publish retried after its bind landed but its read-only remount
// did not (or the plugin restarted in between) finds a read-write bind at the
// target. Answering "already published" would hand the pod a writable volume,
// so the bind is dropped and published again read-only.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestPublishReplacesReadWriteBindForReadonlyRequest(t *testing.T) {
	steps := patchPublishedTarget(t, false)

	_, err := (&nodeServer{}).NodePublishVolume(context.Background(), publishRequest(t, true))
	if err != nil {
		t.Fatalf("publish failed: %v", err)
	}
	if !slices.Equal(*steps, []string{"unmount", "bind ro=true"}) {
		t.Fatalf("steps = %v, want the read-write bind unmounted and the target bound read-only", *steps)
	}
}

// A target already published the way the request asks is left alone.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestPublishKeepsMatchingBind(t *testing.T) {
	testCases := []struct {
		name           string
		readonly       bool
		targetReadonly bool
	}{
		{name: "readonly request, read-only bind", readonly: true, targetReadonly: true},
		{name: "read-write request, read-write bind", readonly: false, targetReadonly: false},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			steps := patchPublishedTarget(t, testCase.targetReadonly)

			_, err := (&nodeServer{}).NodePublishVolume(context.Background(), publishRequest(t, testCase.readonly))
			if err != nil {
				t.Fatalf("publish failed: %v", err)
			}
			if len(*steps) != 0 {
				t.Fatalf("steps = %v, want the published target left alone", *steps)
			}
		})
	}
}
