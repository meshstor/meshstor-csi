// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volumeid

import (
	"context"
	"fmt"
	"strings"

	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

// IsMeshstorPartition returns true if the device is a partition managed by meshstor.
func IsMeshstorPartition(device blkid.DeviceInfo) bool {
	return device.DeviceType == blkid.TypePartition && strings.HasPrefix(device.PartitionUUID, PartitionPrefix)
}

func FindPartitionByVolumeID(ctx context.Context, volumeID string) (*blkid.DeviceInfo, error) {
	devices, err := devicecache.GetDevices(ctx)
	if err != nil {
		return nil, err
	}

	suffix := GetVolumeIDSuffix(volumeID, 18, 40) //nolint:mnd // "pvc-" (4) + 8 hex + "-" (1) + 4 random hex + "-" (1) = 18 bytes to skip
	var partition *blkid.DeviceInfo
	for _, device := range devices {
		if !IsMeshstorPartition(device) || !strings.HasSuffix(device.PartitionUUID, suffix) {
			continue
		}
		if partition != nil {
			return nil, fmt.Errorf("%w: %s", ErrMultiplePartitionsFound, volumeID)
		}
		partition = &device
	}

	return partition, nil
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
		if strings.HasPrefix(device.NVMEoFQualifiedName, blkid.NVMEoFSubsystemPrefix) {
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
