// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volumeid

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

// FindPartitionsByVolumeID returns all local partitions that belong to the given volume.
// With StripeWidth > 1, a single node can host multiple partitions for the same volume
// on different physical drives. Results are sorted by PartitionUUID to ensure stable
// positional indexing into Spec.NVMEoFNamespaceIDs across reboots, regardless of
// device enumeration order in /sys/block.
func FindPartitionsByVolumeID(ctx context.Context, volumeID string) ([]blkid.DeviceInfo, error) {
	devices, err := devicecache.GetDevices(ctx)
	if err != nil {
		return nil, err
	}

	suffix := GetVolumeIDSuffix(volumeID, 18, 40) //nolint:mnd // "pvc-" (4) + 8 hex + "-" (1) + 4 random hex + "-" (1) = 18 bytes to skip
	var partitions []blkid.DeviceInfo
	for _, device := range devices {
		if !IsMeshstorPartition(device) {
			continue
		}
		if !strings.HasSuffix(device.PartitionUUID, suffix) {
			continue
		}
		if IsMeshstorRemotePartition(device) {
			continue
		}
		partitions = append(partitions, device)
	}

	slices.SortFunc(partitions, func(a, b blkid.DeviceInfo) int {
		return strings.Compare(a.PartitionUUID, b.PartitionUUID)
	})

	return partitions, nil
}

func GetNvmeDevices(ctx context.Context) ([]string, error) {
	devices, err := devicecache.GetDevices(ctx)
	if err != nil {
		return nil, err
	}

	nvmeDevices := make([]string, 0)
	for _, device := range devices {
		if device.DeviceTransport != blkid.TransportNVME {
			continue
		}
		if device.DeviceType != blkid.TypeDisk {
			continue
		}
		// A namespace reached over a network is another node's or another
		// system's disk, however its subsystem is named.
		if !blkid.HasOnlyPCIeControllers(device) {
			continue
		}
		if IsMeshstorRemotePartition(device) {
			continue
		}
		nvmeDevices = append(nvmeDevices, device.Name)
	}

	return nvmeDevices, nil
}

func FindDeviceBySerial(ctx context.Context, serial string) (string, error) {
	devices, err := devicecache.GetDevices(ctx)
	if err != nil {
		return "", err
	}
	for _, device := range devices {
		if device.Serial == serial {
			return device.Name, nil
		}
	}

	return "", fmt.Errorf("%w: %s", ErrDeviceNotFound, serial)
}

func FindDeviceByMajMin(ctx context.Context, majMin string) (string, error) {
	devices, err := devicecache.GetDevices(ctx)
	if err != nil {
		return "", err
	}
	for _, device := range devices {
		if device.MajMin == majMin {
			return device.Name, nil
		}
	}

	return "", fmt.Errorf("%w: %s", ErrDeviceNotFound, majMin)
}

func FindPartitionByDeviceName(ctx context.Context, deviceName string) (*blkid.DeviceInfo, error) {
	devices, err := devicecache.GetDevices(ctx)
	if err != nil {
		return nil, err
	}
	for _, device := range devices {
		if device.Name == deviceName {
			return &device, nil
		}
	}

	return nil, fmt.Errorf("%w: %s", ErrDeviceNotFound, deviceName)
}
