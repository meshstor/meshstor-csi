// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume

import (
	"context"

	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/internal/mdraid"
	"github.com/meshstor/meshstor-csi/internal/volumeid"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

func FindMDDeviceByVolumeID(ctx context.Context, volumeID string) (*blkid.DeviceInfo, error) {
	mdDeviceUUID := volumeid.GetMDDeviceUUID(volumeID)
	if mdDeviceUUID == "" {
		return nil, ErrGetMDUUIDFailed
	}

	devices, err := devicecache.GetDevices(ctx)
	if err != nil {
		return nil, err
	}

	for _, device := range devices {
		if !device.IsMDDevice() {
			continue
		}
		if !volumeid.IsMDUUIDMatch(device.MDUUID, mdDeviceUUID) {
			continue
		}
		if !mdraid.IsMDDeviceOperational(device) {
			continue
		}

		return &device, nil
	}

	return nil, ErrMDDeviceNotFound
}
