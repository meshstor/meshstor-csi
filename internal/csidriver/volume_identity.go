// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package csidriver

import (
	"context"

	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/internal/mdraid"
	"github.com/meshstor/meshstor-csi/internal/volumeid"
)

func findMDDeviceByVolumeID(ctx context.Context, volumeID string) (string, error) {
	mdDeviceUUID := volumeid.GetMDDeviceUUID(volumeID)
	if mdDeviceUUID == "" {
		return "", ErrGetMDUUIDFailed
	}

	devices, err := devicecache.GetDevices(ctx)
	if err != nil {
		return "", err
	}

	for _, device := range devices {
		if !device.IsMDDevice() {
			continue
		}
		if device.MDUUID != mdDeviceUUID {
			continue
		}
		if !mdraid.HasActiveMembers(device) {
			continue
		}

		return device.Name, nil
	}

	return "", ErrMDDeviceNotFound
}

// getMDMembers looks up the MD device in the cache and returns its MDMembers.
func getMDMembers(ctx context.Context, mdDeviceName string) map[string]string {
	devices, err := devicecache.GetDevices(ctx)
	if err != nil {
		return nil
	}
	for _, device := range devices {
		if device.Name == mdDeviceName {
			return device.MDMembers
		}
	}

	return nil
}
