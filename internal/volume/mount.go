// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	mountutils "k8s.io/mount-utils"

	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/pkg/csilog"
)

const (
	unmountForceTimeout = 10 * time.Second
)

// FilesystemTypeXFS is the only filesystem MeshStor formats and mounts. The
// CSI layer rejects any other non-empty fsType (see csidriver validation), and
// an empty fsType from the volume capability is resolved to this value so the
// mount is always issued with an explicit `-t xfs` rather than relying on
// libblkid autodetection.
const FilesystemTypeXFS = "xfs"

// listMountPoints is the indirection used by every mount-table inspector in
// this file. It is var (not const) so unit tests can replace the source of
// mount-point data without monkey-patching k8s.io/mount-utils, which has
// unreliable patching behavior under inlining.
//
//nolint:gochecknoglobals // test seam for mount-table inspection
var listMountPoints = func() ([]mountutils.MountPoint, error) {
	return mountutils.New("").List()
}

// sysfsBlockPath is the directory that holds the sysfs directory of every array of the node.
//
//nolint:gochecknoglobals // make path configurable for testing
var sysfsBlockPath = blkid.SysfsBlockPath

func IsMountedDevice(mdDeviceName string) (string, error) {
	mdDevicePath := filepath.Join("/dev", mdDeviceName)
	mountPoints, mountPointsErr := listMountPoints()
	if mountPointsErr != nil {
		return "", mountPointsErr
	}
	for _, mp := range mountPoints {
		if mp.Device == mdDevicePath {
			return mp.Path, nil
		}
	}

	return "", nil
}

// MountPathsForDevice returns every mount point whose underlying device is
// /dev/<mdDeviceName>. On Linux, bind-mounts inherit the source device name in
// /proc/mounts (mount-utils MountPoint.Device), so this enumerates BOTH the
// original mount (e.g., the staging-target-path) and any per-pod bind-mounts
// derived from it. Slice order matches the mount table — typically chronological,
// with the original mount first and bind-mounts following.
//
// Used to drive a complete unmount/reset of an MD device (UnmountMDDevice) and
// to discover per-pod bind-mount targets for pod eviction.
func MountPathsForDevice(mdDeviceName string) ([]string, error) {
	mdDevicePath := filepath.Join("/dev", mdDeviceName)
	mountPoints, err := listMountPoints()
	if err != nil {
		return nil, err
	}
	var paths []string
	for _, mp := range mountPoints {
		if mp.Device == mdDevicePath {
			paths = append(paths, mp.Path)
		}
	}

	return paths, nil
}

func IsMountedTargetPath(targetPath string) (string, error) {
	cleanTargetPath := filepath.Clean(targetPath)
	mountPoints, mountPointsErr := listMountPoints()
	if mountPointsErr != nil {
		return "", mountPointsErr
	}

	for _, mountPoint := range mountPoints {
		if filepath.Clean(mountPoint.Path) == cleanTargetPath {
			return mountPoint.Device, nil
		}
	}

	return "", nil
}

// IsReadOnlyMountedTargetPath reports whether the mount a process opening
// targetPath reaches is read-only. Mounts stacked on one path are listed in
// mount order, so the last entry for the path is the top one.
func IsReadOnlyMountedTargetPath(targetPath string) (bool, error) {
	cleanTargetPath := filepath.Clean(targetPath)
	mountPoints, err := listMountPoints()
	if err != nil {
		return false, err
	}

	readonly := false
	for _, mountPoint := range mountPoints {
		if filepath.Clean(mountPoint.Path) == cleanTargetPath {
			readonly = slices.Contains(mountPoint.Opts, "ro")
		}
	}

	return readonly, nil
}

// IsMountedDeviceAndPath reports whether the given MD device is mounted at the
// given path with strict equality on both. A partial match (path XOR device)
// returns false with no error: an error there would block legal multi-pod
// publish, where the device is already mounted at another pod's path.
func IsMountedDeviceAndPath(mdDeviceName string, targetPath string) (bool, error) {
	mdDevicePath := filepath.Join("/dev", mdDeviceName)
	cleanTargetPath := filepath.Clean(targetPath)
	mountPoints, err := listMountPoints()
	if err != nil {
		return false, status.Errorf(codes.Unavailable, "Failed to list mount points: %v", err)
	}

	for _, mountPoint := range mountPoints {
		if filepath.Clean(mountPoint.Path) == cleanTargetPath && mountPoint.Device == mdDevicePath {
			return true, nil
		}
	}

	return false, nil
}

// BuildMountOptions returns the XFS mount options MeshStor applies to the
// MD RAID device. Identical for RAID1 and RAID10. Rationale for every
// Rationale for every option (and every explicitly-rejected option):
//
//nolint:revive // readonly is not control flag
func BuildMountOptions(readonly bool, mountFlags []string) []string {
	options := []string{
		// noatime,nodiratime — XFS relatime (default since 2006) is near
		// zero-overhead, but noatime eliminates every inode-dirty event
		// under read fan-out (index scans, file walks, backup tools).
		// No application in this stack reads st_atime.
		"noatime",
		"nodiratime",
		// logbufs=8,logbsize=256k — Red Hat RHEL7 Performance Tuning Guide
		// §8.4 recommends 256 KiB for heavy-modification filesystems. With
		// 8 × 256 KiB = 2 MiB of in-memory log, commit-path metadata bursts
		// (WAL segment rename/link/unlink, inode timestamp churn) coalesce
		// into one journal I/O rather than many — critical because each
		// metadata journal I/O costs a full NVMe/TCP fabric round-trip
		// (~30–100 µs) versus microseconds on local PCIe.
		"logbufs=8",
		"logbsize=256k",
		// inode64 — default since kernel 3.7 on 64-bit; specify
		// explicitly for self-documentation. Distributes per-directory
		// inode allocations across all AGs rather than cramming them
		// into AG0 (which inode32 does).
		"inode64",
		// noquota — explicit default; eliminates per-allocation quota
		// accounting overhead.
		"noquota",
	}
	// Options intentionally NOT set:
	//   largeio      — inflates st_blksize to stripe-width, misleading
	//                  userspace into issuing larger reads than the
	//                  application record size → read amplification
	//                  over NVMe/TCP.
	//   swalloc      — rounds every file extension to stripe-width,
	//                  wasting space on small catalog/temp files.
	//   allocsize=…  — disables XFS's dynamic speculative preallocation
	//                  heuristic. Large values (256m–1g) cause up to
	//                  45 GB df bloat because long-open segment FDs
	//                  retain post-EOF preallocation until close.
	//                  Default is tuned for mixed concurrent writers.
	//   filestreams  — spreads one-file-per-AG; wrong direction for
	//                  workloads with many concurrent files.
	//   wsync        — forces synchronous metadata (every create /
	//                  unlink / rename). One fabric RTT per namespace
	//                  op → 5–20× regression on OLTP-shaped workloads.
	//   nobarrier    — REMOVED in kernel 4.19; mount now fails.
	//                  Cache-flush policy is controlled via
	//                  /sys/block/<dev>/queue/write_cache.
	//   attr2, ikeep — deprecated 5.10, removed 6.18. attr2 is the
	//                  immutable default; specifying produces noise.
	//   discard      — xfs(5) recommends periodic fstrim instead.
	//                  Inline discard queues one NVMe Deallocate per
	//                  fabric round-trip → tail-latency spikes under
	//                  checkpoint-style bursts.
	//   norecovery   — never on live filesystems; skips log replay.
	//   nouuid       — only for mounting LVM snapshot clones.
	if readonly {
		options = append(options, "ro")
	}

	if len(mountFlags) > 0 {
		options = append(options, mountFlags...)
	}

	return options
}

// MountMDDevice mounts /dev/<mdDeviceName> at targetPath with the XFS options
// produced by BuildMountOptions. It is idempotent: if the exact (device, path)
// pair is already mounted, it returns nil without taking action. stableWrites
// is the volume's spec.stableWrites; without the setting it asks for, the mount
// is refused.
//
// NodeStageVolume passes staging_target_path; the previous signature took a
// *csi.NodePublishVolumeRequest, which Stage does not have.
//
//nolint:revive // stableWrites is the volume's setting, not a control flag
func MountMDDevice(ctx context.Context, mdDeviceName string, targetPath string, fsType string, readonly bool, mountFlags []string, stableWrites bool) error {
	mounted, wrappedErr := IsMountedDeviceAndPath(mdDeviceName, targetPath)
	if wrappedErr != nil {
		return wrappedErr
	}
	if mounted {
		return nil
	}

	// The volume capability may omit fsType; MeshStor only supports XFS, so
	// default it here and mount with an explicit type rather than relying on
	// libblkid autodetection.
	if fsType == "" {
		fsType = FilesystemTypeXFS
	}

	// XFS reads stable_writes only at mount, and md starts an array without it
	// unless a member needs it. For that member's sake off is never written.
	if stableWrites {
		stableWritesPath := filepath.Join(sysfsBlockPath, mdDeviceName, "queue", "stable_writes")
		err := os.WriteFile(stableWritesPath, []byte("1"), 0o644) //nolint:gosec,mnd // a sysfs attribute, never created
		if err != nil {
			return status.Errorf(codes.Internal, "Failed to set stable_writes of device %s: %v", mdDeviceName, err)
		}
	}

	mdDevicePath := filepath.Join("/dev", mdDeviceName)
	options := BuildMountOptions(readonly, mountFlags)

	err := mountutils.New("").Mount(mdDevicePath, targetPath, fsType, options)
	if err != nil {
		// The kernel gives its reason to its log only; mount(8) prints the errno.
		return status.Errorf(codes.Internal, "Failed to mount device %s (the kernel log of this node, dmesg, may name the reason): %v", mdDeviceName, err)
	}
	csilog.LogInfoS(ctx, "mounted MD device", "device", mdDeviceName, "targetPath", targetPath)

	return nil
}

// IsBindMountedFromSource reports whether targetPath is bind-mounted such that
// it shares its underlying device with sourcePath. /proc/mounts shows the
// underlying block device for both the original mount and any bind-mounts of
// it, so equal non-empty Devices at both paths is the bind-mount signature.
func IsBindMountedFromSource(sourcePath string, targetPath string) (bool, error) {
	sourceDevice, err := IsMountedTargetPath(sourcePath)
	if err != nil {
		return false, err
	}
	if sourceDevice == "" {
		return false, nil
	}
	targetDevice, err := IsMountedTargetPath(targetPath)
	if err != nil {
		return false, err
	}

	return targetDevice == sourceDevice, nil
}

// BindMount creates a bind-mount from sourcePath to targetPath. When readonly
// is true, the bind-mount is then remounted with bind,remount,ro so the
// per-pod read-only constraint is applied without affecting the staged mount.
//
//nolint:revive // readonly is not a control flag
func BindMount(ctx context.Context, sourcePath string, targetPath string, readonly bool) error {
	// One call: mount-utils binds and then remounts with the extra options
	// itself, and a second call with "bind" would stack another bind mount.
	options := []string{"bind"}
	if readonly {
		options = append(options, "ro")
	}
	err := mountutils.New("").Mount(sourcePath, targetPath, "", options)
	if err != nil {
		return status.Errorf(codes.Internal, "Failed to bind-mount %s to %s: %v", sourcePath, targetPath, err)
	}
	csilog.LogInfoS(ctx, "bind-mounted", "source", sourcePath, "target", targetPath, "readonly", readonly)

	return nil
}

// UnmountPath idempotently unmounts whatever is at targetPath. Returns nil if
// nothing is mounted there. Use this for path-based unmount (Publish/Unstage);
// UnmountMDDevice is the device-name-keyed counterpart used by sweep/cleanup
// flows that don't know the path.
func UnmountPath(ctx context.Context, targetPath string) error {
	device, err := IsMountedTargetPath(targetPath)
	if err != nil {
		return err
	}
	if device == "" {
		return nil
	}

	mounter := mountutils.New("")
	forceUnmounter, ok := mounter.(mountutils.MounterForceUnmounter)
	if !ok {
		return ErrForceUnmountNotSupported
	}
	err = forceUnmounter.UnmountWithForce(targetPath, unmountForceTimeout)
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to unmount path", "targetPath", targetPath)
		return fmt.Errorf("%w: %w", ErrUnmountMDDeviceFailed, err)
	}
	csilog.LogInfoS(ctx, "unmounted path", "targetPath", targetPath, "device", device)

	return nil
}

// UnmountMDDevice force-unmounts every mount point backed by /dev/<mdDeviceName>,
// in LIFO order. After the stage/publish split, an MD device can carry both an
// original mount at the staging-target-path AND multiple per-pod bind-mounts.
// Linux bind-mounts hold an extra reference on the underlying filesystem, so a
// subsequent mdraid.Stop returns EBUSY unless every mount is gone. Unmounting
// the bind-mounts first (later entries) and the original mount last drops all
// references cleanly. Idempotent: returns nil when nothing is mounted.
func UnmountMDDevice(ctx context.Context, mdDeviceName string) error {
	paths, err := MountPathsForDevice(mdDeviceName)
	if err != nil {
		return err
	}
	if len(paths) == 0 {
		return nil // not mounted, nothing to do
	}

	mounter := mountutils.New("")
	forceUnmounter, isForceUnmountSupported := mounter.(mountutils.MounterForceUnmounter)
	if !isForceUnmountSupported {
		return ErrForceUnmountNotSupported
	}

	for index := len(paths) - 1; index >= 0; index-- {
		path := paths[index]
		err = forceUnmounter.UnmountWithForce(path, unmountForceTimeout)
		if err != nil {
			csilog.LogErrorS(ctx, err, "failed to unmount MD device", "mountPath", path)
			return fmt.Errorf("%w: %s: %w", ErrUnmountMDDeviceFailed, path, err)
		}
		csilog.LogInfoS(ctx, "unmounted MD device", "mountPath", path)
	}

	return nil
}
