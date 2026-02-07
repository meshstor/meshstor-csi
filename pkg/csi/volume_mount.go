// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package csi

import (
	"context"
	"path/filepath"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	mountutils "k8s.io/mount-utils"
)

func isMounted(mdDeviceName, target string) (bool, error) {
	mountPoints, err := mountutils.New("").List()
	if err != nil {
		return false, status.Errorf(codes.Internal, "Failed to list mount points: %v", err)
	}

	for _, mountPoint := range mountPoints { // short-circuit if already mounted
		if mountPoint.Path != target {
			continue
		}

		if mountPoint.Device == filepath.Join("/dev", mdDeviceName) {
			return true, nil
		}

		return false, status.Errorf(codes.FailedPrecondition, "Target path %s already mounted by %s", target, mountPoint.Device)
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

	mounted, wrappedErr := isMounted(mdDeviceName, targetPath)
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
	}

	return nil
}
