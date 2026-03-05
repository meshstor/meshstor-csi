// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package csi

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"sigs.k8s.io/controller-runtime/pkg/client"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/internal/volumeid"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

var (
	ErrMDDeviceNotFound     = errors.New("no healthy MD device found")
	ErrGetNodeLabelFromName = errors.New("failed to get node label from name")
	ErrHashVolumeID         = errors.New("failed to hash volume ID")
)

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
		if device.DeviceType != blkid.TypeMD && device.DeviceType != blkid.TypeMD1 && device.DeviceType != blkid.TypeMD10 {
			continue
		}
		if device.MDUUID != mdDeviceUUID {
			continue
		}
		if !hasActiveMembers(device) {
			continue
		}

		return device.Name, nil
	}

	return "", ErrMDDeviceNotFound
}

func calculateMDDeviceName() string {
	globPattern := "/dev/md[0-9][0-9][0-9]*"
	files, err := filepath.Glob(globPattern)
	if err != nil || len(files) == 0 {
		return "md101"
	}

	highestNumber := 100
	for _, file := range files {
		number := strings.TrimPrefix(filepath.Base(file), "md")
		numberInt, err := strconv.Atoi(number)
		if err != nil {
			continue
		}
		if numberInt > highestNumber {
			highestNumber = numberInt
		}
	}

	return fmt.Sprintf("md%d", highestNumber+1)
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

func calculateNVMEoFNamespaceID(ctx context.Context, k8sClient client.Client, volumeID string) (uint16, error) {
	hasher := fnv.New32a()
	_, err := hasher.Write([]byte(volumeID))
	if err != nil {
		return 0, fmt.Errorf("%w: %w", ErrHashVolumeID, err)
	}
	namespaceID := (uint16(hasher.Sum32()) & 0x1FFF) + 1 //nolint:gosec,mnd // it is safe, result should be from 1 to 8192

	volumeCRList := &meshstorv1.MeshStorVolumeList{}
	err = k8sClient.List(ctx, volumeCRList)
	if err != nil {
		return 0, err
	}
	for _, volumeCR := range volumeCRList.Items {
		if volumeCR.Spec.NVMEoFNamespaceID == namespaceID {
			return calculateNVMEoFNamespaceID(ctx, k8sClient, volumeID+"1")
		}
	}

	return namespaceID, nil
}

func getNodeLabelFromName(name string) (string, error) {
	hash := fnv.New64a()
	_, err := hash.Write([]byte(name))
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrGetNodeLabelFromName, err)
	}

	return fmt.Sprintf("%s%x", nodeLabelPrefix, hash.Sum64()), nil
}
