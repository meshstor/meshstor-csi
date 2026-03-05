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

func FindPartitionByVolumeID(ctx context.Context, volumeID string) (*blkid.DeviceInfo, error) {
	devices, err := devicecache.GetDevices(ctx)
	if err != nil {
		return nil, err
	}

	var partition *blkid.DeviceInfo
	for _, device := range devices {
		if device.DeviceType != blkid.TypePartition {
			continue
		}
		if !strings.HasPrefix(device.PartitionUUID, PartitionPrefix) {
			continue
		}
		// "pvc-" (4) + 8 hex chars of partitionPrefix + "-" (1) + 4 random hex chars + "-" (1) = 18 bytes to skip
		if !strings.HasSuffix(device.PartitionUUID, GetVolumeIDSuffix(volumeID, 18, 40)) { //nolint:mnd // yes, magic numbers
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
