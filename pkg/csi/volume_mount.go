// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package csi

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	mountutils "k8s.io/mount-utils"
)

const (
	unmountForceTimeout = 10 * time.Second
)

var (
	ErrForceUnmountNotSupported = errors.New("force unmount is not supported")
	ErrUnmountMDDeviceFailed    = errors.New("failed to unmount MD device")
)

func isMountedDevice(mdDeviceName string) (string, error) {
	mdDevicePath := filepath.Join("/dev", mdDeviceName)
	mountPoints, mountPointsErr := mountutils.New("").List()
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

func isMountedTargetPath(targetPath string) (string, error) {
	cleanTargetPath := filepath.Clean(targetPath)
	mountPoints, mountPointsErr := mountutils.New("").List()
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

func isMountedDeviceAndPath(mdDeviceName string, targetPath string) (bool, error) {
	mdDevicePath := filepath.Join("/dev", mdDeviceName)
	cleanTargetPath := filepath.Clean(targetPath)
	mountPoints, err := mountutils.New("").List()
	if err != nil {
		return false, status.Errorf(codes.Unavailable, "Failed to list mount points: %v", err)
	}

	for _, mountPoint := range mountPoints { // short-circuit if already mounted
		if filepath.Clean(mountPoint.Path) == cleanTargetPath && mountPoint.Device == mdDevicePath {
			return true, nil
		}
		if filepath.Clean(mountPoint.Path) == cleanTargetPath || mountPoint.Device == mdDevicePath {
			return false, status.Errorf(codes.NotFound, "Target path %s already mounted by %s", targetPath, mountPoint.Device)
		}
	}

	return false, nil
}

//nolint:revive // readonly is not control flag
func buildMountOptions(readonly bool, mountFlags []string) []string {
	// https://doc.beegfs.io/latest/advanced_topics/storage_tuning.html#mount-options
	options := []string{"noatime", "nodiratime", "logbufs=8", "logbsize=256k", "largeio", "inode64", "swalloc", "allocsize=131072k"}
	if readonly {
		options = append(options, "ro")
	}

	if len(mountFlags) > 0 {
		options = append(options, mountFlags...)
	}

	return options
}

func mountMDDevice(ctx context.Context, req *csi.NodePublishVolumeRequest) error {
	volumeID := req.GetVolumeId()
	targetPath := req.GetTargetPath()
	fsType := req.GetVolumeCapability().GetMount().GetFsType()
	readonly := req.GetReadonly()
	mountFlags := req.GetVolumeCapability().GetMount().GetMountFlags()

	mdDeviceName, err := getFilesystemDeviceByVolumeID(ctx, volumeID)
	if err != nil {
		return status.Errorf(codes.NotFound, "Failed to get device by volume ID: %v", err)
	}

	mounted, wrappedErr := isMountedDeviceAndPath(mdDeviceName, targetPath)
	if wrappedErr != nil {
		return wrappedErr
	}
	if !mounted {
		mdDevicePath := filepath.Join("/dev", mdDeviceName)
		options := buildMountOptions(readonly, mountFlags)

		err = mountutils.New("").Mount(mdDevicePath, targetPath, fsType, options)
		if err != nil {
			return status.Errorf(codes.Internal, "Failed to mount device %s: %v", mdDeviceName, err)
		}
		logInfoS(ctx, "mounted MD device", "mdDeviceName", mdDeviceName)
	}

	return nil
}

func unmountMDDevice(ctx context.Context, mdDeviceName string) error {
	mountPath, err := isMountedDevice(mdDeviceName)
	if err != nil {
		return err
	}
	if mountPath == "" {
		return nil // not mounted, nothing to do
	}

	mounter := mountutils.New("")
	forceUnmounter, isForceUnmountSupported := mounter.(mountutils.MounterForceUnmounter)
	if !isForceUnmountSupported {
		return ErrForceUnmountNotSupported
	}

	err = forceUnmounter.UnmountWithForce(mountPath, unmountForceTimeout)
	if err != nil {
		logErrorS(ctx, err, "failed to unmount MD device", "mdDeviceName", mdDeviceName, "mountPath", mountPath)
		return fmt.Errorf("%w: %w", ErrUnmountMDDeviceFailed, err)
	}
	logInfoS(ctx, "unmounted MD device", "mdDeviceName", mdDeviceName)

	return nil
}
