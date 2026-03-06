// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package csi

import (
	"context"
	"errors"
	"os"
	"path/filepath"

	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/internal/mdraid"
	"github.com/meshstor/meshstor-csi/internal/volumeid"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

var ErrMDDeviceNotFound = errors.New("no healthy MD device found")

//nolint:gochecknoglobals // it is constant, needed for mocking in tests
var (
	allowedDeviceTypes = []string{blkid.TypeDisk}
	devicePathPrefixes = []string{
		"/dev",
		"/dev/disk/by-id",
		"/dev/disk/by-path",
	}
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

// resolveDeviceAlias resolves the device alias to the canonical kernel name (e.g. sda, nvme0n1).
func resolveDeviceAlias(ctx context.Context, deviceAlias string) (string, bool) {
	// try to resolve the device by name in the /dev directory
	for _, prefix := range devicePathPrefixes {
		filePath := filepath.Join(prefix, deviceAlias)
		_, err := os.Stat(filePath)
		if err != nil {
			continue
		}

		resolvedPath, err := filepath.EvalSymlinks(filePath)
		if err != nil {
			continue
		}

		return filepath.Base(resolvedPath), true
	}

	// we haven't found the device in the /dev directory, so we need to resolve it by serial
	deviceName, err := volumeid.FindDeviceBySerial(ctx, deviceAlias)
	if err == nil {
		return deviceName, true
	}

	// then, try to resolve the device by maj:min
	deviceName, err = volumeid.FindDeviceByMajMin(ctx, deviceAlias)
	if err == nil {
		return deviceName, true
	}

	// no log entry here, because lack of device is should be logged on upper level
	return deviceAlias, false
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
