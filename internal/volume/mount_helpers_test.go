// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume //nolint:testpackage // tests unexported functions

import (
	"testing"

	mountutils "k8s.io/mount-utils"
)

// withFakeMountPoints replaces the package-level mount-table source for the
// duration of the test, restoring it on cleanup.
//
// NOTE: this mutates a package-level var, so callers MUST NOT call t.Parallel()
// on tests that use this helper — concurrent tests would race on the var.
func withFakeMountPoints(t *testing.T, points []mountutils.MountPoint) {
	t.Helper()
	prev := listMountPoints
	listMountPoints = func() ([]mountutils.MountPoint, error) {
		return points, nil
	}
	t.Cleanup(func() { listMountPoints = prev })
}

//nolint:paralleltest // shares package-level listMountPoints seam
func TestIsBindMountedFromSource(t *testing.T) {
	tests := []struct {
		name        string
		mountPoints []mountutils.MountPoint
		source      string
		target      string
		want        bool
	}{
		{
			name: "bind-mount with same underlying device returns true",
			mountPoints: []mountutils.MountPoint{
				{Device: "/dev/md777", Path: "/staging/v1"},
				{Device: "/dev/md777", Path: "/pod/abc/mount"},
			},
			source: "/staging/v1",
			target: "/pod/abc/mount",
			want:   true,
		},
		{
			name: "different devices at the two paths returns false",
			mountPoints: []mountutils.MountPoint{
				{Device: "/dev/md777", Path: "/staging/v1"},
				{Device: "/dev/md999", Path: "/pod/abc/mount"},
			},
			source: "/staging/v1",
			target: "/pod/abc/mount",
			want:   false,
		},
		{
			name: "target not mounted returns false",
			mountPoints: []mountutils.MountPoint{
				{Device: "/dev/md777", Path: "/staging/v1"},
			},
			source: "/staging/v1",
			target: "/pod/abc/mount",
			want:   false,
		},
		{
			name:        "neither path mounted returns false",
			mountPoints: nil,
			source:      "/staging/v1",
			target:      "/pod/abc/mount",
			want:        false,
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			withFakeMountPoints(t, testCase.mountPoints)

			got, err := IsBindMountedFromSource(testCase.source, testCase.target)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != testCase.want {
				t.Fatalf("IsBindMountedFromSource = %v, want %v", got, testCase.want)
			}
		})
	}
}

//nolint:funlen,paralleltest // table-driven test with shared package-level mount-table seam
func TestIsMountedDeviceAndPath_StrictEquality(t *testing.T) {
	tests := []struct {
		name         string
		mountPoints  []mountutils.MountPoint
		mdDeviceName string
		targetPath   string
		want         bool
		wantErr      bool
	}{
		{
			name: "exact path and device match returns true",
			mountPoints: []mountutils.MountPoint{
				{Device: "/dev/md777", Path: "/staging/v1"},
			},
			mdDeviceName: "md777",
			targetPath:   "/staging/v1",
			want:         true,
		},
		{
			name: "device mounted at different path returns false (no error)",
			mountPoints: []mountutils.MountPoint{
				{Device: "/dev/md777", Path: "/some/other/path"},
			},
			mdDeviceName: "md777",
			targetPath:   "/staging/v1",
			want:         false,
		},
		{
			name: "different device at requested path returns false (no error)",
			mountPoints: []mountutils.MountPoint{
				{Device: "/dev/md999", Path: "/staging/v1"},
			},
			mdDeviceName: "md777",
			targetPath:   "/staging/v1",
			want:         false,
		},
		{
			name:         "nothing mounted returns false (no error)",
			mountPoints:  nil,
			mdDeviceName: "md777",
			targetPath:   "/staging/v1",
			want:         false,
		},
		{
			name: "trailing slash on target path matches",
			mountPoints: []mountutils.MountPoint{
				{Device: "/dev/md777", Path: "/staging/v1"},
			},
			mdDeviceName: "md777",
			targetPath:   "/staging/v1/",
			want:         true,
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			withFakeMountPoints(t, testCase.mountPoints)

			got, err := IsMountedDeviceAndPath(testCase.mdDeviceName, testCase.targetPath)
			if (err != nil) != testCase.wantErr {
				t.Fatalf("err = %v, wantErr = %v", err, testCase.wantErr)
			}
			if got != testCase.want {
				t.Fatalf("IsMountedDeviceAndPath = %v, want %v", got, testCase.want)
			}
		})
	}
}
