// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package nodeinfo

import (
	"context"
	"errors"
	"math"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/samber/lo"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/nvmeof"
	"github.com/meshstor/meshstor-csi/internal/volumeid"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/pkg/csilog"
	"github.com/meshstor/meshstor-csi/pkg/goparted"
)

//nolint:gochecknoglobals // it is constant, needed for mocking in tests
var (
	AllowedDeviceTypes = []string{blkid.TypeDisk}
	devicePathPrefixes = []string{
		"/dev",
		"/dev/disk/by-id",
		"/dev/disk/by-path",
	}
)

func (n NodeInfo) GetSelectedDevices(ctx context.Context, capacityBytes uint64) ([]meshstorv1.MeshStorNodeDevice, error) {
	if !n.IsLocal {
		return n.PreSelectedDevices, nil
	}

	nodeLabel, err := k8s.GetNodeLabelFromName(n.NodeID)
	if err != nil {
		return nil, err
	}

	preSelectedDeviceNames := lo.Map(n.PreSelectedDevices, func(device meshstorv1.MeshStorNodeDevice, _ int) string {
		if device.Spec.UsedAlias != "" {
			return device.Spec.UsedAlias
		}

		return device.Spec.Device
	})
	selectedBlockDevices, err := getSelectedBlockDevices(ctx, preSelectedDeviceNames, capacityBytes)
	if err != nil {
		return nil, err
	}
	selectedDevices := make([]meshstorv1.MeshStorNodeDevice, 0)
	for deviceAlias, devices := range selectedBlockDevices {
		for _, device := range devices {
			deviceCR := meshstorv1.MeshStorNodeDevice{
				ObjectMeta: metav1.ObjectMeta{
					Name: n.NodeID + "-" + device.Name,
					Labels: map[string]string{
						nodeLabel: n.NodeID,
					},
				},
				Spec: meshstorv1.MeshStorNodeDeviceSpec{
					Node:       n.NodeID,
					Device:     device.Name,
					UsedAlias:  deviceAlias,
					Model:      device.Model,
					Serial:     device.Serial,
					Size:       k8s.GetHumanReadableSize(device.Size),
					MultiQueue: device.MultiQueue,
					SectorSize: device.LogicalSectorSize,
				},
			}
			selectedDevices = append(selectedDevices, deviceCR)
		}
	}

	return selectedDevices, nil
}

func (n NodeInfo) GetSelectedBlockDevicesWithStatus(ctx context.Context, volumeCRs []meshstorv1.MeshStorVolume, capacityBytes uint64) ([]meshstorv1.MeshStorNodeDevice, error) {
	selectedDevices, err := n.GetSelectedDevices(ctx, capacityBytes)
	if err != nil {
		return nil, err
	}
	for index := range selectedDevices {
		deviceCR := &selectedDevices[index]
		biggestUsableFreeSpace, err := goparted.GetBiggestGap(deviceCR.Spec.Device)
		if err != nil {
			return nil, err
		}
		knownCount, unknownCount := countCSIPartitions(ctx, deviceCR.Spec.Device, volumeCRs)
		deviceCR.Status = meshstorv1.MeshStorNodeDeviceStatus{
			BiggestUsableFreeSpace: k8s.GetHumanReadableSize(biggestUsableFreeSpace),
			NumberOfVolumes:        knownCount,
			NumberOfUnknownVolumes: unknownCount,
			UpdatedAt:              &metav1.Time{Time: time.Now()},
		}
	}

	return selectedDevices, nil
}

func (n NodeInfo) GetMultiQueueRatio(ctx context.Context, volumeCRs []meshstorv1.MeshStorVolume, capacityBytes uint64) (float64, error) {
	selectedDevices, err := n.GetSelectedBlockDevicesWithStatus(ctx, volumeCRs, capacityBytes)
	if err != nil {
		return math.MaxFloat64, err
	}
	if len(selectedDevices) == 0 {
		return math.MaxFloat64, nil
	}
	minMultiQueueRatio := slices.MinFunc(selectedDevices, func(a, b meshstorv1.MeshStorNodeDevice) int {
		if a.Status.NumberOfVolumes == 0 {
			return 1
		}
		aMultiQueueRatio := float64(a.Spec.MultiQueue) / float64(a.Status.NumberOfVolumes)
		if b.Status.NumberOfVolumes == 0 {
			return -1
		}
		bMultiQueueRatio := float64(b.Spec.MultiQueue) / float64(b.Status.NumberOfVolumes)
		if aMultiQueueRatio > bMultiQueueRatio {
			return 1
		}
		if aMultiQueueRatio < bMultiQueueRatio {
			return -1
		}

		return 0
	})
	if minMultiQueueRatio.Status.NumberOfVolumes == 0 {
		return math.MaxFloat64, nil
	}

	return float64(minMultiQueueRatio.Spec.MultiQueue) / float64(minMultiQueueRatio.Status.NumberOfVolumes), nil
}

// getSelectedBlockDevices gets the selected block devices for the node.
// If no selected block devices are found, we should fallback to remote block devices.
func getSelectedBlockDevices(ctx context.Context, preSelectedBlockDevices []string, capacityBytes uint64) (map[string][]blkid.DeviceInfo, error) {
	if len(preSelectedBlockDevices) == 0 {
		// no log entry here, because lack of devices is should be logged on upper level
		return map[string][]blkid.DeviceInfo{}, nil
	}

	isAny := len(preSelectedBlockDevices) == 1 && preSelectedBlockDevices[0] == "any"
	if isAny {
		nvmeDevices, err := volumeid.GetNvmeDevices(ctx)
		if err != nil {
			return map[string][]blkid.DeviceInfo{}, err
		}
		preSelectedBlockDevices = nvmeDevices
	}

	if len(preSelectedBlockDevices) == 0 {
		// no log entry here, because lack of devices is should be logged on upper level
		return map[string][]blkid.DeviceInfo{}, nil
	}

	cachedDevices, err := devicecache.GetDevices(ctx)
	if err != nil {
		return map[string][]blkid.DeviceInfo{}, err
	}

	selectedBlockDevices := make(map[string][]blkid.DeviceInfo)
	for _, deviceAlias := range preSelectedBlockDevices {
		// try to find the device in /dev directory
		deviceName, found := ResolveDeviceAlias(ctx, deviceAlias)
		if !found {
			csilog.LogErrorS(ctx, nil, "failed to access device", "device", deviceAlias)
			continue
		}

		// when found, check if the device type is allowed (use cached device info)
		deviceIndex := slices.IndexFunc(cachedDevices, func(d blkid.DeviceInfo) bool {
			return d.Name == deviceName
		})
		deviceType := ""
		if deviceIndex != -1 {
			deviceType = cachedDevices[deviceIndex].DeviceType
		}
		if !slices.Contains(AllowedDeviceTypes, deviceType) {
			csilog.LogErrorS(ctx, nil, "device type is not allowed", "deviceType", deviceType, "device", deviceAlias)
			continue
		}

		// check if it has enough space
		freeSpaceBytes, err := goparted.GetBiggestGap(deviceName)
		if err != nil && !errors.Is(err, goparted.ErrDiskNotGPT) {
			csilog.LogErrorS(ctx, err, "failed to get free space on device", "devicePath", deviceName)
			continue
		}
		if freeSpaceBytes < capacityBytes {
			csilog.LogWarningS(ctx, "device has not enough space", "device", deviceName, "freeSpaceBytes", freeSpaceBytes, "capacityBytes", capacityBytes)
			continue
		}

		// add the device to the selected block devices
		key := deviceAlias
		if isAny {
			key = "any"
		}
		selectedBlockDevices[key] = append(selectedBlockDevices[key], cachedDevices[deviceIndex])
	}

	return selectedBlockDevices, nil
}

// findVolumeByPartitionUUID returns the MeshStorVolume CR that owns the given
// partition UUID, or nil if no volume in volumeCRs claims it. Returns a pointer
// into the slice; callers must not mutate the result.
func findVolumeByPartitionUUID(partitionUUID string, volumeCRs []meshstorv1.MeshStorVolume) *meshstorv1.MeshStorVolume {
	for index := range volumeCRs {
		for _, crPartition := range volumeCRs[index].Status.Partitions {
			if crPartition.PartitionUUID == partitionUUID {
				return &volumeCRs[index]
			}
		}
	}

	return nil
}

func isPartitionKnown(localPartition blkid.DeviceInfo, volumeCRs []meshstorv1.MeshStorVolume) bool {
	for _, volumeCR := range volumeCRs {
		for _, crPartition := range volumeCR.Status.Partitions {
			if crPartition.PartitionUUID == localPartition.PartitionUUID {
				return true
			}
		}
	}

	return false
}

// countCSIPartitionsByLocality scans MeshStor-owned partitions on deviceName
// and classifies each as local (its owning volume's MD is on nodeID), remote
// (owned by a volume whose MD is on a different node, or pre-assembly with
// empty NodeName), or unknown (no matching volume CR).
func countCSIPartitionsByLocality(
	ctx context.Context,
	deviceName string,
	nodeID string,
	volumeCRs []meshstorv1.MeshStorVolume,
) (uint16, uint16, uint16) {
	devices, err := devicecache.GetDevices(ctx)
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to get devices for partition count")
		return 0, 0, 0
	}

	local := uint16(0)
	remote := uint16(0)
	unknown := uint16(0)
	for _, partition := range devices {
		if partition.ParentName != deviceName || !volumeid.IsMeshstorPartition(partition) {
			continue
		}
		owningVolume := findVolumeByPartitionUUID(partition.PartitionUUID, volumeCRs)
		if owningVolume == nil {
			unknown++
			continue
		}
		if owningVolume.Status.NodeName == nodeID {
			local++
			continue
		}
		remote++
	}

	return local, remote, unknown
}

func countCSIPartitions(ctx context.Context, deviceName string, volumeCRs []meshstorv1.MeshStorVolume) (uint16, uint16) {
	devices, err := devicecache.GetDevices(ctx)
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to get devices for partition count")
		return 0, 0
	}

	knownCount := uint16(0)
	unknownCount := uint16(0)
	for _, partition := range devices {
		if partition.ParentName != deviceName || !volumeid.IsMeshstorPartition(partition) {
			continue
		}
		if isPartitionKnown(partition, volumeCRs) {
			knownCount++
			continue
		}
		unknownCount++
	}

	return knownCount, unknownCount
}

// LogOrphanPartitions logs each MeshStor-owned partition on deviceName that has no corresponding MeshStorVolume CR.
func LogOrphanPartitions(ctx context.Context, localNodeID string, deviceName string, volumeCRs []meshstorv1.MeshStorVolume) {
	devices, err := devicecache.GetDevices(ctx)
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to get devices for orphan partition log")
		return
	}

	for _, partition := range devices {
		if partition.ParentName != deviceName || !volumeid.IsMeshstorPartition(partition) {
			continue
		}
		if isPartitionKnown(partition, volumeCRs) {
			continue
		}
		csilog.LogInfoS(ctx, "found partition without corresponding MeshStorVolume CR", "deviceName", partition.Name, "partition", nvmeof.NicePartitionName(partition, localNodeID))
	}
}

// ResolveDeviceAlias resolves the device alias to the canonical kernel name (e.g. sda, nvme0n1).
func ResolveDeviceAlias(ctx context.Context, deviceAlias string) (string, bool) {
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
