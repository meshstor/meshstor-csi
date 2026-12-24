// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume //nolint:testpackage // tests unexported functions

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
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

//nolint:funlen,paralleltest // table-driven test with shared package-level mount-table seam
func TestMountPathsForDevice(t *testing.T) {
	tests := []struct {
		name         string
		mountPoints  []mountutils.MountPoint
		mdDeviceName string
		want         []string
	}{
		{
			name: "single staging mount",
			mountPoints: []mountutils.MountPoint{
				{Device: "/dev/md777", Path: "/var/lib/kubelet/plugins/kubernetes.io/csi/csi.meshstor/pvc-1/globalmount"},
			},
			mdDeviceName: "md777",
			want:         []string{"/var/lib/kubelet/plugins/kubernetes.io/csi/csi.meshstor/pvc-1/globalmount"},
		},
		{
			name: "staging plus per-pod bind-mounts",
			mountPoints: []mountutils.MountPoint{
				{Device: "/dev/md777", Path: "/staging/pvc-1"},
				{Device: "/dev/md777", Path: "/var/lib/kubelet/pods/UID-A/volumes/kubernetes.io~csi/pvc-1/mount"},
				{Device: "/dev/md777", Path: "/var/lib/kubelet/pods/UID-B/volumes/kubernetes.io~csi/pvc-1/mount"},
			},
			mdDeviceName: "md777",
			want: []string{
				"/staging/pvc-1",
				"/var/lib/kubelet/pods/UID-A/volumes/kubernetes.io~csi/pvc-1/mount",
				"/var/lib/kubelet/pods/UID-B/volumes/kubernetes.io~csi/pvc-1/mount",
			},
		},
		{
			name: "ignores other devices",
			mountPoints: []mountutils.MountPoint{
				{Device: "/dev/md777", Path: "/staging/pvc-1"},
				{Device: "/dev/md999", Path: "/staging/pvc-2"},
				{Device: "/dev/sda1", Path: "/"},
			},
			mdDeviceName: "md777",
			want:         []string{"/staging/pvc-1"},
		},
		{
			name:         "no mounts returns nil",
			mountPoints:  nil,
			mdDeviceName: "md777",
			want:         nil,
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			withFakeMountPoints(t, testCase.mountPoints)

			got, err := MountPathsForDevice(testCase.mdDeviceName)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !slicesEqual(got, testCase.want) {
				t.Fatalf("MountPathsForDevice = %v, want %v", got, testCase.want)
			}
		})
	}
}

//nolint:paralleltest // shares package-level listMountPoints seam
func TestPodMountPaths_FiltersToPodPathsOnly(t *testing.T) {
	withFakeMountPoints(t, []mountutils.MountPoint{
		{Device: "/dev/md777", Path: "/var/lib/kubelet/plugins/kubernetes.io/csi/csi.meshstor/pvc-1/globalmount"},
		{Device: "/dev/md777", Path: "/var/lib/kubelet/pods/UID-A/volumes/kubernetes.io~csi/pvc-1/mount"},
		{Device: "/dev/md777", Path: "/var/lib/kubelet/pods/UID-B/volumes/kubernetes.io~csi/pvc-1/mount"},
		{Device: "/dev/md999", Path: "/var/lib/kubelet/pods/UID-X/volumes/kubernetes.io~csi/pvc-other/mount"},
	})

	got, err := PodMountPaths("md777")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	want := []string{
		"/var/lib/kubelet/pods/UID-A/volumes/kubernetes.io~csi/pvc-1/mount",
		"/var/lib/kubelet/pods/UID-B/volumes/kubernetes.io~csi/pvc-1/mount",
	}
	if !slicesEqual(got, want) {
		t.Fatalf("PodMountPaths = %v, want %v", got, want)
	}
}

//nolint:paralleltest // shares package-level listMountPoints seam
func TestPodMountPaths_StagingOnlyReturnsEmpty(t *testing.T) {
	withFakeMountPoints(t, []mountutils.MountPoint{
		{Device: "/dev/md777", Path: "/var/lib/kubelet/plugins/kubernetes.io/csi/csi.meshstor/pvc-1/globalmount"},
	})

	got, err := PodMountPaths("md777")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("expected no pod paths when only staging mount exists, got %v", got)
	}
}

//nolint:paralleltest // shares package-level listMountPoints seam
func TestIsReadOnlyMountedTargetPath(t *testing.T) {
	tests := []struct {
		name        string
		mountPoints []mountutils.MountPoint
		want        bool
	}{
		{
			name:        "read-only bind",
			mountPoints: []mountutils.MountPoint{{Device: "/dev/md777", Path: "/pod/abc/mount", Opts: []string{"ro", "noatime"}}},
			want:        true,
		},
		{
			name:        "read-write bind",
			mountPoints: []mountutils.MountPoint{{Device: "/dev/md777", Path: "/pod/abc/mount", Opts: []string{"rw", "noatime"}}},
			want:        false,
		},
		{
			name: "read-only bind stacked on a read-write one",
			mountPoints: []mountutils.MountPoint{
				{Device: "/dev/md777", Path: "/pod/abc/mount", Opts: []string{"rw"}},
				{Device: "/dev/md777", Path: "/pod/abc/mount", Opts: []string{"ro"}},
			},
			want: true,
		},
		{
			name: "read-write bind stacked on a read-only one",
			mountPoints: []mountutils.MountPoint{
				{Device: "/dev/md777", Path: "/pod/abc/mount", Opts: []string{"ro"}},
				{Device: "/dev/md777", Path: "/pod/abc/mount", Opts: []string{"rw"}},
			},
			want: false,
		},
		{
			name:        "only another path is read-only",
			mountPoints: []mountutils.MountPoint{{Device: "/dev/md777", Path: "/pod/other/mount", Opts: []string{"ro"}}},
			want:        false,
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			withFakeMountPoints(t, testCase.mountPoints)

			got, err := IsReadOnlyMountedTargetPath("/pod/abc/mount/")
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != testCase.want {
				t.Fatalf("IsReadOnlyMountedTargetPath = %v, want %v", got, testCase.want)
			}
		})
	}
}

// A publish leaves exactly one mount at its target. Binding and then remounting
// read-only as two mount-utils calls stacked a second bind on the first (each
// call binds again), so a readonly unpublish removed only the top mount and
// failed with EBUSY on the read-write one left underneath.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestBindMount_LeavesOneMountAtTarget(t *testing.T) {
	testCases := []struct {
		name     string
		readonly bool
	}{
		{name: "read-write", readonly: false},
		{name: "readonly", readonly: true},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			fakeMounter := mountutils.NewFakeMounter(nil)
			patches := gomonkey.ApplyFunc(mountutils.New, func(string) mountutils.Interface { return fakeMounter })
			t.Cleanup(patches.Reset)

			err := BindMount(context.Background(), "/staging/v1", "/pod/abc/mount", testCase.readonly)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			var targetMounts []mountutils.MountPoint
			for _, mountPoint := range fakeMounter.MountPoints {
				if mountPoint.Path == "/pod/abc/mount" {
					targetMounts = append(targetMounts, mountPoint)
				}
			}
			if len(targetMounts) != 1 {
				t.Fatalf("expected one mount at the target, got %d: %v", len(targetMounts), targetMounts)
			}
			if slices.Contains(targetMounts[0].Opts, "ro") != testCase.readonly {
				t.Fatalf("mount options %v, want ro=%v", targetMounts[0].Opts, testCase.readonly)
			}
		})
	}
}

// withFakeSysfsBlockPath points the block sysfs directory at an empty one for the test.
func withFakeSysfsBlockPath(t *testing.T) {
	t.Helper()
	prev := sysfsBlockPath
	sysfsBlockPath = t.TempDir()
	t.Cleanup(func() { sysfsBlockPath = prev })
}

// stableWritesMounter records what queue/stable_writes held when the mount came.
type stableWritesMounter struct {
	*mountutils.FakeMounter

	stableWritesPath    string
	stableWritesAtMount string
}

func (m *stableWritesMounter) Mount(source string, target string, fsType string, options []string) error {
	data, err := os.ReadFile(m.stableWritesPath)
	if err != nil {
		return err
	}
	m.stableWritesAtMount = string(data)

	return m.FakeMounter.Mount(source, target, fsType, options)
}

// XFS reads queue/stable_writes once, at mount, and md starts every array with
// it off: a value set after the mount protects nothing. With the option off the
// array keeps what the kernel chose.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestMountMDDevice_SetsStableWritesBeforeTheMount(t *testing.T) {
	testCases := []struct {
		name         string
		stableWrites bool
		want         string
	}{
		{name: "on", stableWrites: true, want: "1"},
		{name: "off", stableWrites: false, want: "0"},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			withFakeMountPoints(t, nil)
			withFakeSysfsBlockPath(t)
			stableWritesPath := filepath.Join(sysfsBlockPath, "md100", "queue", "stable_writes")
			err := os.MkdirAll(filepath.Dir(stableWritesPath), 0o750)
			if err != nil {
				t.Fatal(err)
			}
			err = os.WriteFile(stableWritesPath, []byte("0"), 0o600)
			if err != nil {
				t.Fatal(err)
			}
			mounter := &stableWritesMounter{FakeMounter: mountutils.NewFakeMounter(nil), stableWritesPath: stableWritesPath}
			patches := gomonkey.ApplyFunc(mountutils.New, func(string) mountutils.Interface { return mounter })
			t.Cleanup(patches.Reset)

			err = MountMDDevice(context.Background(), "md100", "/staging/v1", "", false, nil, testCase.stableWrites)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(mounter.MountPoints) != 1 {
				t.Fatalf("expected one mount, got %v", mounter.MountPoints)
			}
			if mounter.stableWritesAtMount != testCase.want {
				t.Fatalf("stable_writes was %q at the mount, want %q", mounter.stableWritesAtMount, testCase.want)
			}
		})
	}
}

// Mounted without the setting the volume asks for, the partitions of a mirror
// could differ with no error anywhere, so a failed write refuses the mount.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestMountMDDevice_RefusesTheMountWithoutStableWrites(t *testing.T) {
	withFakeMountPoints(t, nil)
	withFakeSysfsBlockPath(t)
	fakeMounter := mountutils.NewFakeMounter(nil)
	patches := gomonkey.ApplyFunc(mountutils.New, func(string) mountutils.Interface { return fakeMounter })
	t.Cleanup(patches.Reset)

	err := MountMDDevice(context.Background(), "md100", "/staging/v1", "", false, nil, true)
	if status.Code(err) != codes.Internal {
		t.Fatalf("got %v, want Internal", err)
	}
	if len(fakeMounter.MountPoints) != 0 {
		t.Fatalf("mounted without stable_writes: %v", fakeMounter.MountPoints)
	}
}

// mount(8) reports a refused filesystem as "Invalid argument" only, so the error
// names the place of the reason, ahead of mount's own text of several lines.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestMountMDDevice_PointsToTheKernelLogWhenTheMountFails(t *testing.T) {
	withFakeMountPoints(t, nil)
	fakeMounter := mountutils.NewFakeMounter(nil)
	patches := gomonkey.ApplyFunc(mountutils.New, func(string) mountutils.Interface { return fakeMounter })
	t.Cleanup(patches.Reset)
	patches.ApplyMethodReturn(fakeMounter, "Mount", errors.New("mount failed: exit status 255\nOutput: Invalid argument")) //nolint:err113 // test-only error

	err := MountMDDevice(context.Background(), "md100", "/staging/v1", "", false, nil, false)
	if status.Code(err) != codes.Internal {
		t.Fatalf("got %v, want Internal", err)
	}
	firstLine, _, _ := strings.Cut(err.Error(), "\n")
	for _, want := range []string{"md100", "dmesg", "mount failed: exit status 255"} {
		if !strings.Contains(firstLine, want) {
			t.Errorf("first line %q does not name %q", firstLine, want)
		}
	}
	if !strings.Contains(err.Error(), "Invalid argument") {
		t.Errorf("error %q lost mount's own text", err)
	}
}

func slicesEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}

	return true
}
