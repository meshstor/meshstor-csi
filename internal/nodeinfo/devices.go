// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package nodeinfo

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/samber/lo"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/mdraid"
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
					Node:          n.NodeID,
					Device:        device.Name,
					UsedAlias:     deviceAlias,
					Model:         device.Model,
					Serial:        device.Serial,
					Size:          *resource.NewQuantity(int64(device.Size), resource.BinarySI), //nolint:gosec // device size fits int64
					MultiQueue:    device.MultiQueue,
					SectorSize:    device.LogicalSectorSize,
					ZeroingMethod: blkid.GetDeviceZeroingMethod(ctx, device.Name),
				},
			}
			selectedDevices = append(selectedDevices, deviceCR)
		}
	}

	return selectedDevices, nil
}

func (n NodeInfo) GetSelectedBlockDevicesWithStatus(
	ctx context.Context,
	volumeCRs []meshstorv1.MeshStorVolume,
	capacityBytes uint64,
	lockedSuffixes map[string]struct{},
) ([]meshstorv1.MeshStorNodeDevice, error) {
	selectedDevices, err := n.GetSelectedDevices(ctx, capacityBytes)
	if err != nil {
		return nil, err
	}
	moduleVersion := mdraid.ModuleVersion()
	for index := range selectedDevices {
		deviceCR := &selectedDevices[index]
		biggestUsableFreeSpace, err := goparted.GetBiggestGap(deviceCR.Spec.Device)
		if err != nil && !errors.Is(err, goparted.ErrDiskNotGPT) {
			return nil, err
		}
		local, remote, unknown, splitBrain := countCSIPartitionsByLocality(ctx, deviceCR.Spec.Device, n.NodeID, volumeCRs, lockedSuffixes)
		deviceCR.Status = meshstorv1.MeshStorNodeDeviceStatus{
			BiggestUsableFreeSpace: *resource.NewQuantity(biggestUsableFreeSpace, resource.BinarySI),
			LocalPartitions:        local,
			RemotePartitions:       remote,
			UnknownPartitions:      unknown,
			SplitBrainPartitions:   splitBrain,
			Module:                 moduleVersion,
			UpdatedAt:              &metav1.Time{Time: time.Now()},
		}
	}

	return selectedDevices, nil
}

// getSelectedBlockDevices gets the selected block devices for the node.
// If no selected block devices are found, we should fallback to remote block devices.
//
//nolint:funlen,gocognit // one pass over the drives, one skip reason per check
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

		// A namespace reached over a network, MeshStor's own imports included, is
		// another node's or another system's disk. Checked before the GPT so it
		// gets no table advice.
		device := cachedDevices[deviceIndex]
		isNVMe := device.DeviceTransport == blkid.TransportNVME || device.DeviceTransport == blkid.TransportNVMEoF
		if isNVMe && !blkid.HasOnlyPCIeControllers(device) {
			csilog.LogErrorS(ctx, nil, "device is not a local PCIe NVMe drive, so it gets no new partitions", "device", deviceName, "controllerTransports", device.ControllerTransports)
			continue
		}

		// A drive that refuses writes would fail every partition create, zero
		// and table edit placed on it, so it leaves the selection, and with it
		// placement, until it accepts writes again. Checked before the GPT so
		// the operator is not told to write a table the drive will refuse.
		readOnlyReason := blkid.GetDeviceReadOnlyReason(deviceName)
		if readOnlyReason != "" {
			csilog.LogWarningS(ctx, "device is read-only, so it gets no new partitions", "device", deviceName, "reason", readOnlyReason)
			continue
		}

		// check if it has enough space
		freeSpaceBytes, err := goparted.GetBiggestGap(deviceName)
		hasPartitions := slices.ContainsFunc(cachedDevices, func(d blkid.DeviceInfo) bool {
			return d.ParentName == deviceName && d.DeviceType == blkid.TypePartition
		})
		// The scan's raw read of the disk's first sectors failed: the drive
		// hangs or the kernel gave up on it, so no table advice applies.
		mediaUnreadable := slices.ContainsFunc(cachedDevices, func(d blkid.DeviceInfo) bool {
			return d.ParentName == deviceName && d.DeviceType == blkid.TypePartition && d.MediaUnreadable
		})
		if errors.Is(err, goparted.ErrDiskNotGPT) && mediaUnreadable {
			csilog.LogWarningS(ctx, "device does not answer reads (check dmesg), so it gets no new partitions", "device", deviceName)

			continue
		}
		if errors.Is(err, goparted.ErrDiskNotGPT) && hasPartitions {
			// The kernel still has partitions on a disk whose GPT cannot be read
			// here: it keeps the ones it read before the main table was damaged
			// (or the disk carries another kind of table). A new table would
			// erase them, and the copies on them, at the next reboot; `sgdisk -e`
			// rebuilds the main table from the backup at the end of the disk.
			csilog.LogWarningS(ctx, "device has partitions but no readable GPT; check: `sgdisk -v /dev/"+deviceName+"`, fix: `sgdisk -e /dev/"+deviceName+"`", "device", deviceName)

			continue
		}
		if errors.Is(err, goparted.ErrDiskNotGPT) {
			// The disk is usable but carries no GPT partition table, so it has no usable free
			// region yet. The driver never initializes a GPT itself (to avoid wiping a disk that
			// may hold data); the operator must create one first. Report that distinctly instead
			// of the misleading "not enough space" (the disk may be entirely empty and large).
			csilog.LogWarningS(ctx, "device has no GPT partition table; initialize one (e.g. `sgdisk -o /dev/"+deviceName+"`) to make it usable", "device", deviceName)
			continue
		}
		if errors.Is(err, goparted.ErrPartitionBesideTable) {
			csilog.LogWarningS(ctx, "device is not used until that partition starts and ends on a full MiB", "device", deviceName, "reason", err)
			continue
		}
		if err != nil {
			csilog.LogErrorS(ctx, err, "failed to get free space on device", "devicePath", deviceName)
			continue
		}
		// -1: the table did not read in time. With no size asked (the
		// heartbeat) the drive stays listed, so its CR is kept.
		if freeSpaceBytes < 0 && capacityBytes > 0 {
			csilog.LogWarningS(ctx, "device's partition table did not read in time, so it gets no new partitions", "device", deviceName)

			continue
		}
		if freeSpaceBytes >= 0 && uint64(freeSpaceBytes) < capacityBytes {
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

// findVolumeByPartitionUUID returns the MeshStorVolume CR whose entry or
// quarantine record names the partition UUID on nodeID, or nil if none does.
// Returns a pointer into the slice; callers must not mutate the result. Two
// nodes can draw one UUID for a volume: another node's claim says nothing
// about the copy on this node.
func findVolumeByPartitionUUID(nodeID string, partitionUUID string, volumeCRs []meshstorv1.MeshStorVolume) *meshstorv1.MeshStorVolume {
	claims := func(crPartition meshstorv1.MeshStorVolumePartition) bool {
		return crPartition.NodeID == nodeID && crPartition.PartitionUUID == partitionUUID
	}
	for index := range volumeCRs {
		if slices.ContainsFunc(volumeCRs[index].Status.Partitions, claims) || slices.ContainsFunc(volumeCRs[index].Status.QuarantinedPartitions, claims) {
			return &volumeCRs[index]
		}
	}

	return nil
}

// countCSIPartitionsByLocality scans MeshStor-owned partitions on deviceName
// and classifies each as split-brain (a quarantine record of nodeID names it),
// local (its owning volume's MD is on nodeID), remote (owned by a volume whose
// MD is on a different node, or pre-assembly with empty NodeName), or unknown
// (no entry or record of nodeID names it).
//
// lockedSuffixes is the set of partition-UUID suffixes derived from volume
// IDs whose volumeLock is currently held on this node. A partition that has
// no CR claim but whose UUID suffix is in lockedSuffixes is treated as
// in-flight (NodeStage or reconciler is mid-update) and skipped from all
// four counters; the next reconciler tick will count it correctly once
// the CR Apply-patch lands. lockedSuffixes may be nil — equivalent to an
// empty set.
//
//nolint:revive // function-result-limit: one counter per msnd column
func countCSIPartitionsByLocality(
	ctx context.Context,
	deviceName string,
	nodeID string,
	volumeCRs []meshstorv1.MeshStorVolume,
	lockedSuffixes map[string]struct{},
) (uint16, uint16, uint16, uint16) {
	devices, err := devicecache.GetDevices(ctx)
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to get devices for partition count")
		return 0, 0, 0, 0
	}

	quarantinedUUIDs := make(map[string]struct{})
	for index := range volumeCRs {
		for _, record := range volumeCRs[index].Status.QuarantinedPartitions {
			// Two nodes can draw one UUID for a volume: another node's record
			// says nothing about the copy on this node.
			if record.NodeID != nodeID {
				continue
			}
			quarantinedUUIDs[record.PartitionUUID] = struct{}{}
		}
	}

	local := uint16(0)
	remote := uint16(0)
	unknown := uint16(0)
	splitBrain := uint16(0)
	for _, partition := range devices {
		if partition.ParentName != deviceName || !volumeid.IsMeshstorPartition(partition) {
			continue
		}
		if _, held := quarantinedUUIDs[partition.PartitionUUID]; held {
			splitBrain++

			continue
		}
		owningVolume := findVolumeByPartitionUUID(nodeID, partition.PartitionUUID, volumeCRs)
		if owningVolume != nil {
			if owningVolume.Status.NodeName == nodeID {
				local++

				continue
			}
			remote++

			continue
		}
		if _, inflight := lockedSuffixes[volumeid.PartitionUUIDSuffix(partition.PartitionUUID)]; inflight {
			continue
		}
		unknown++
	}

	return local, remote, unknown, splitBrain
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
		if findVolumeByPartitionUUID(localNodeID, partition.PartitionUUID, volumeCRs) != nil {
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
