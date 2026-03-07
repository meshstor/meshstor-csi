// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package csidriver

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/samber/lo"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/mdraid"
	"github.com/meshstor/meshstor-csi/internal/nodeinfo"
	"github.com/meshstor/meshstor-csi/internal/nvmeof"
	"github.com/meshstor/meshstor-csi/internal/volumeid"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/pkg/csilog"
	"github.com/meshstor/meshstor-csi/pkg/goparted"
)

const keepAliveTimeout = 1 * time.Second

func createMDDevice(ctx context.Context, volumeID string, partition *blkid.DeviceInfo, connectedPartitions []blkid.DeviceInfo) (string, error) {
	mdDeviceName := mdraid.CalculateNextDeviceName()
	mdDeviceUUID := volumeid.GetMDDeviceUUID(volumeID)
	if mdDeviceUUID == "" {
		return "", ErrGetMDUUIDFailed
	}

	allPartitionPaths := make([]string, 0, len(connectedPartitions)+1)
	for _, partition := range connectedPartitions {
		if volumeid.IsMDUUIDMismatch(partition.MDUUID, mdDeviceUUID) {
			csilog.LogErrorS(ctx, nil, "MDUUID mismatch, skipping partition", "partitionMDUUID", partition.MDUUID, "mdDeviceUUID", mdDeviceUUID)
			continue
		}
		allPartitionPaths = append(allPartitionPaths, filepath.Join("/dev", partition.Name))
	}
	if partition != nil {
		if volumeid.IsMDUUIDMismatch(partition.MDUUID, mdDeviceUUID) {
			csilog.LogErrorS(ctx, nil, "MDUUID mismatch, skipping partition", "partitionMDUUID", partition.MDUUID, "mdDeviceUUID", mdDeviceUUID)
		} else {
			allPartitionPaths = append(allPartitionPaths, filepath.Join("/dev", partition.Name))
		}
	}
	if len(allPartitionPaths) == 0 {
		return "", ErrNoPartitionsFound
	} else if len(allPartitionPaths) == 1 {
		allPartitionPaths = append(allPartitionPaths, "missing")
	}

	err := mdraid.Create(ctx, mdDeviceName, mdDeviceUUID, allPartitionPaths)
	if err != nil {
		return "", err
	}

	err = goparted.WaitForMDDevice(ctx, mdDeviceName)
	if err != nil {
		return "", err
	}
	csilog.LogInfoS(ctx, "created MD device", "mdDeviceName", mdDeviceName)

	return mdDeviceName, nil
}

//nolint:revive // empty is not control flag
func addPartitionsToMDDevice(ctx context.Context, localNodeID string, mdDeviceUUID string, mdDeviceName string, empty bool, partition *blkid.DeviceInfo, partitions []blkid.DeviceInfo) error {
	allPartitionPaths := make([]string, 0, len(partitions)+1)
	allPartitionUUIDs := make([]string, 0, len(partitions)+1)
	if partition != nil {
		switch {
		case volumeid.IsMDUUIDMismatch(partition.MDUUID, mdDeviceUUID):
			csilog.LogErrorS(ctx, nil, "MDUUID mismatch, skipping partition", "partitionMDUUID", partition.MDUUID, "mdDeviceUUID", mdDeviceUUID)
		case len(partition.Holders) > 0:
			csilog.LogErrorS(ctx, nil, "local partition has holders, skipping", "partitionName", partition.Name, "holders", partition.Holders)
		default:
			allPartitionPaths = append(allPartitionPaths, filepath.Join("/dev", partition.Name))
			allPartitionUUIDs = append(allPartitionUUIDs, nvmeof.NicePartitionName(*partition, localNodeID))
		}
	}
	for _, partition := range partitions {
		if len(partition.Holders) > 0 {
			csilog.LogErrorS(ctx, nil, "remote partition has holders, skipping", "partitionName", partition.Name, "holders", partition.Holders)
			continue
		}
		if volumeid.IsMDUUIDMismatch(partition.MDUUID, mdDeviceUUID) {
			csilog.LogErrorS(ctx, nil, "MDUUID mismatch, skipping partition", "partitionMDUUID", partition.MDUUID, "mdDeviceUUID", mdDeviceUUID)
			continue
		}
		allPartitionPaths = append(allPartitionPaths, filepath.Join("/dev", partition.Name))
		allPartitionUUIDs = append(allPartitionUUIDs, nvmeof.NicePartitionName(partition, localNodeID))
	}
	if len(allPartitionPaths) == 0 {
		return nil
	}

	reAdd := !empty
	err := mdraid.AddMembers(ctx, mdDeviceName, allPartitionPaths, reAdd)
	if err != nil {
		return err
	}
	csilog.LogInfoS(ctx, "added partitions to MD device", "mdDeviceName", mdDeviceName, "partitions", allPartitionUUIDs)

	return nil
}

func assembleMDDevice(ctx context.Context, localNodeID string, volumeID string, partition *blkid.DeviceInfo, nonEmptyPartitions []blkid.DeviceInfo) (string, error) {
	// stop MD device
	mdDeviceName, err := findMDDeviceByVolumeID(ctx, volumeID)
	if err == nil && mdDeviceName != "" {
		err = unmountMDDevice(ctx, mdDeviceName)
		if err != nil {
			csilog.LogErrorS(ctx, err, "failed to unmount MD device", "mdDeviceName", mdDeviceName)
			return "", err
		}

		err = mdraid.Stop(ctx, mdDeviceName)
		if err != nil {
			return "", err
		}
		csilog.LogInfoS(ctx, "stopped MD device", "mdDeviceName", mdDeviceName)
	}

	// add non-empty local partition to assemble previously formatted MD device
	allPartitionPaths := make([]string, 0)
	allPartitionUUIDs := make([]string, 0)
	if partition != nil {
		eventsCounter, err := partition.GetMDEventsCounter(ctx)
		if err != nil {
			return "", fmt.Errorf("%w: %w", ErrGetMDEventsCounterFailed, err)
		}
		if eventsCounter != blkid.MDEventsCounterEmpty {
			allPartitionPaths = append(allPartitionPaths, filepath.Join("/dev", partition.Name))
			allPartitionUUIDs = append(allPartitionUUIDs, nvmeof.NicePartitionName(*partition, localNodeID))
		}
	}

	// add remote partitions to assemble
	mdDeviceUUID := volumeid.GetMDDeviceUUID(volumeID)
	for _, partition := range nonEmptyPartitions {
		if volumeid.IsMDUUIDMismatch(partition.MDUUID, mdDeviceUUID) {
			csilog.LogErrorS(ctx, nil, "MDUUID mismatch, skipping partition", "partitionMDUUID", partition.MDUUID, "mdDeviceUUID", mdDeviceUUID)
			continue
		}
		allPartitionPaths = append(allPartitionPaths, filepath.Join("/dev", partition.Name))
		allPartitionUUIDs = append(allPartitionUUIDs, nvmeof.NicePartitionName(partition, localNodeID))
	}
	if len(allPartitionPaths) == 0 {
		return "", fmt.Errorf("%w: no partitions to assemble", volumeid.ErrInvalidVolumeID)
	}

	mdDeviceName = mdraid.CalculateNextDeviceName()
	err = mdraid.Assemble(ctx, mdDeviceName, allPartitionPaths)
	if err != nil {
		return "", err
	}
	csilog.LogInfoS(ctx, "assembled MD device", "mdDeviceName", mdDeviceName, "partitions", allPartitionUUIDs)

	return mdDeviceName, nil
}

func stopMDDevices(ctx context.Context, driver *Driver, volumeCRs []meshstorv1.MeshStorVolume) error {
	mdVolumeCR := make(map[string]string, 0)
	for _, volumeCR := range volumeCRs {
		if volumeCR.Status.NodeName != driver.nodeID {
			continue
		}
		mdVolumeCR[volumeid.GetMDDeviceUUID(volumeCR.GetName())] = volumeCR.GetName()
	}

	devices, err := devicecache.GetDevices(ctx)
	if err != nil {
		return err
	}

	for _, device := range devices {
		if !device.IsMDDevice() {
			continue
		}
		if device.MDState != "inactive" && !volumeid.IsMeshstorMDUUID(device.MDUUID) {
			continue
		}
		processMDDevice(ctx, driver, device, mdVolumeCR)
	}

	return nil
}

// processMDDevice handles a single MD device: removes faulty members, stops
// or evicts pods as needed. Extracted from the loop in stopMDDevices so that
// defer correctly scopes the volume lock to one device iteration.
func processMDDevice(ctx context.Context, driver *Driver, device blkid.DeviceInfo, mdVolumeCR map[string]string) {
	mountPath, err := isMountedDevice(device.Name)
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to check if MD device is mounted", "mdDeviceName", device.Name)
		return
	}

	volumeCRName, crAssociated := mdVolumeCR[device.MDUUID]
	if crAssociated {
		err = driver.volumeLock.Lock(volumeCRName)
		if err != nil {
			return
		}
		defer driver.volumeLock.Unlock(volumeCRName)
	}

	faultyMembersToRemove := lo.PickBy(device.MDMembers, func(_ string, memberState string) bool {
		return mdraid.IsMemberFaulty(memberState)
	})
	hasActiveMembers := len(faultyMembersToRemove) < len(device.MDMembers)
	// remove faulty members only if there are healthy members left
	if hasActiveMembers {
		for memberName := range faultyMembersToRemove {
			if mountPath != "" {
				writeFakeFile(ctx, mountPath)
			}
			err = mdraid.RemoveMember(ctx, device.Name, memberName)
			if err != nil {
				csilog.LogErrorS(ctx, err, "failed to remove faulty MD device member", "mdDeviceName", device.Name, "memberName", memberName)
			} else {
				csilog.LogInfoS(ctx, "removed faulty MD device member", "mdDeviceName", device.Name, "memberName", memberName)
			}
		}
	}

	// stop MD device only if any of the following conditions is true:
	// - MD device have all members in "faulty" or "missing" state
	// - Volume CR is not associated with this node anymore
	if hasActiveMembers && crAssociated {
		return
	}

	if mountPath != "" {
		writeFakeFile(ctx, mountPath)
		podNameNamespace, err := driver.k8sClient.EvictPodByTargetPath(ctx, mountPath, driver.nodeID)
		if err != nil {
			csilog.LogErrorS(ctx, err, "failed to evict pod", "pod", podNameNamespace)
		}

		return
	}

	err = mdraid.Stop(ctx, device.Name)
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to stop MD device", "mdDeviceName", device.Name)
	} else {
		csilog.LogInfoS(ctx, "stopped MD device", "mdDeviceName", device.Name)
	}
}

func writeFakeFile(ctx context.Context, mountPath string) {
	ctx, cancel := context.WithTimeout(ctx, keepAliveTimeout)
	defer cancel()

	done := make(chan struct{})
	go func() {
		defer close(done)
		filePath := filepath.Join(mountPath, ".meshstor_keep_alive")
		file, err := os.OpenFile(filePath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644) //nolint:gosec,mnd // ignore security risk, no user input
		if err != nil {
			return
		}
		defer file.Close() //nolint:errcheck // ignore errors here
		_, _ = file.WriteString(time.Now().Format(time.RFC3339))
	}()

	select {
	case <-ctx.Done():
		return
	case <-done:
		return
	}
}

func stopBrokenUnmountedMDDeviceByVolumeID(ctx context.Context, driver *Driver, volumeID string) error {
	mdDeviceUUID := volumeid.GetMDDeviceUUID(volumeID)
	if mdDeviceUUID == "" {
		return ErrGetMDUUIDFailed
	}

	devices, err := devicecache.GetDevices(ctx)
	if err != nil {
		return err
	}

	for _, device := range devices {
		if !device.IsMDDevice() {
			continue
		}
		if device.MDUUID != mdDeviceUUID {
			continue
		}
		if mdraid.HasActiveMembers(device) {
			continue
		}

		mountPath, err := isMountedDevice(device.Name)
		if err != nil {
			return err
		}
		if mountPath != "" {
			return ErrMDDeviceMounted
		}

		err = driver.volumeLock.Lock(volumeID)
		if err != nil {
			return err
		}

		err = mdraid.Stop(ctx, device.Name)
		if err == nil {
			csilog.LogInfoS(ctx, "stopped MD device", "mdDeviceName", device.Name)
		}
		driver.volumeLock.Unlock(volumeID)
		if err != nil {
			return err
		}
	}

	return nil
}

func addImportedPartitions(
	ctx context.Context,
	volumeCRs []meshstorv1.MeshStorVolume,
	localNodeID string,
	nodes map[string]nodeinfo.NodeInfo,
) error {
	emptyPartitions, nonEmptyPartitions, err := connectRemotePartitions(ctx, volumeCRs, localNodeID, nodes)
	if err != nil {
		return err
	}
	emptyPartitionNames := lo.Map(emptyPartitions, func(p blkid.DeviceInfo, _ int) string { return nvmeof.NicePartitionName(p, localNodeID) })
	if len(emptyPartitionNames) > 0 {
		csilog.LogInfoS(ctx, "empty remote partitions", "partitions", emptyPartitionNames)
	}
	nonEmptyPartitionNames := lo.Map(nonEmptyPartitions, func(p blkid.DeviceInfo, _ int) string { return nvmeof.NicePartitionName(p, localNodeID) })
	if len(nonEmptyPartitionNames) > 0 {
		csilog.LogInfoS(ctx, "non-empty remote partitions", "partitions", nonEmptyPartitionNames)
	}

	devices, err := devicecache.GetDevices(ctx)
	if err != nil {
		return err
	}

	healthyMDDevices, unhealthyMDDevices := classifyMDDevices(ctx, devices)
	assembleMDDevices := integrateNonEmptyPartitions(ctx, nonEmptyPartitions, localNodeID, volumeCRs, healthyMDDevices, unhealthyMDDevices)
	integrateEmptyPartitions(ctx, emptyPartitions, localNodeID, volumeCRs, healthyMDDevices)

	for volumeID, partitions := range assembleMDDevices {
		partition, err := volumeid.FindPartitionByVolumeID(ctx, volumeID)
		if err != nil {
			csilog.LogErrorS(ctx, err, "failed to find partition by volume ID", "pvc", volumeID)
			continue
		}
		_, err = assembleMDDevice(ctx, localNodeID, volumeID, partition, partitions)
		if err != nil {
			csilog.LogErrorS(ctx, err, "failed to assemble MD device", "pvc", volumeID)
			continue
		}
	}

	return nil
}

// classifyMDDevices separates MD devices into healthy (active members) and
// unhealthy (no active members) maps, keyed by MDUUID.
func classifyMDDevices(ctx context.Context, devices []blkid.DeviceInfo) (map[string]blkid.DeviceInfo, map[string][]blkid.DeviceInfo) {
	healthyMDDevices := make(map[string]blkid.DeviceInfo, 0)
	unhealthyMDDevices := make(map[string][]blkid.DeviceInfo, 0)
	for _, device := range devices {
		if !device.IsMDDevice() {
			continue
		}
		if mdraid.HasActiveMembers(device) {
			duplicateMD, duplicateFound := healthyMDDevices[device.MDUUID]
			if duplicateFound {
				csilog.LogErrorS(
					ctx,
					nil,
					"multiple healthy MD devices found with the same MDUUID, manual MD device stop is necessary",
					"mdDevices",
					[]string{duplicateMD.Name, device.Name},
					"mdDeviceUUID",
					device.MDUUID,
				)

				continue
			}
			healthyMDDevices[device.MDUUID] = device

			continue
		}
		unhealthyMDDevices[device.MDUUID] = append(unhealthyMDDevices[device.MDUUID], device)
	}

	return healthyMDDevices, unhealthyMDDevices
}

// integrateNonEmptyPartitions adds non-empty remote partitions to existing
// healthy MD devices or queues them for assembly. Returns a map of volume IDs
// to partitions that need new MD device assembly.
func integrateNonEmptyPartitions(
	ctx context.Context,
	nonEmptyPartitions []blkid.DeviceInfo,
	localNodeID string,
	volumeCRs []meshstorv1.MeshStorVolume,
	healthyMDDevices map[string]blkid.DeviceInfo,
	unhealthyMDDevices map[string][]blkid.DeviceInfo,
) map[string][]blkid.DeviceInfo {
	assembleMDDevices := make(map[string][]blkid.DeviceInfo, 0)
	for _, partition := range nonEmptyPartitions {
		volumeCR, err := findVolumeCRByPartitionUUID(partition, localNodeID, volumeCRs)
		if err != nil {
			csilog.LogErrorS(ctx, err, "failed to find volume CR by partition UUID", "partition", nvmeof.NicePartitionName(partition, localNodeID))
			continue
		}
		mdDeviceUUID := volumeid.GetMDDeviceUUID(volumeCR.GetName())
		mdDevice, healthyFound := healthyMDDevices[mdDeviceUUID]
		if !healthyFound {
			_, unhealthyFound := unhealthyMDDevices[mdDeviceUUID]
			if unhealthyFound {
				csilog.LogErrorS(ctx, nil, "unhealthy MD device found", "pvc", volumeCR.GetName(), "mdDeviceName", mdDeviceUUID, "partition", nvmeof.NicePartitionName(partition, localNodeID))
				continue
			}
			assembleMDDevices[volumeCR.GetName()] = append(assembleMDDevices[volumeCR.GetName()], partition)

			continue
		}
		if mdraid.HasAllMembers(mdDevice) && len(volumeCR.Status.Partitions) > int(mdDevice.MDMembersTotal) {
			// TODO: implement partition migration
			csilog.LogInfoS(ctx, "partition migration detected, but not implemented yet", "pvc", volumeCR.GetName(), "partition", nvmeof.NicePartitionName(partition, localNodeID))

			continue
		}
		err = addPartitionsToMDDevice(ctx, localNodeID, mdDeviceUUID, mdDevice.Name, false, nil, []blkid.DeviceInfo{partition})
		if err != nil {
			csilog.LogErrorS(ctx, err, "failed to add partitions to MD device", "pvc", volumeCR.GetName(), "mdDeviceName", mdDevice.Name, "partition", nvmeof.NicePartitionName(partition, localNodeID))
			continue
		}
	}

	return assembleMDDevices
}

// integrateEmptyPartitions adds empty (fresh) remote partitions to existing
// healthy MD devices.
func integrateEmptyPartitions(
	ctx context.Context,
	emptyPartitions []blkid.DeviceInfo,
	localNodeID string,
	volumeCRs []meshstorv1.MeshStorVolume,
	healthyMDDevices map[string]blkid.DeviceInfo,
) {
	for _, partition := range emptyPartitions {
		volumeCR, err := findVolumeCRByPartitionUUID(partition, localNodeID, volumeCRs)
		if err != nil {
			csilog.LogErrorS(ctx, err, "failed to find volume CR by partition UUID", "partition", nvmeof.NicePartitionName(partition, localNodeID))
			continue
		}
		if volumeCR.Spec.FormattedAt.IsZero() {
			csilog.LogWarningS(ctx, "PVC is not formatted, formatted MD device should be created by NodeStageVolume event", "pvc", volumeCR.GetName())
			continue
		}
		mdDeviceUUID := volumeid.GetMDDeviceUUID(volumeCR.GetName())
		mdDevice, found := healthyMDDevices[mdDeviceUUID]
		if !found {
			csilog.LogErrorS(ctx, nil, "no healthy MD device found", "pvc", volumeCR.GetName(), "mdDeviceName", mdDeviceUUID, "partition", nvmeof.NicePartitionName(partition, localNodeID))
			continue
		}
		if mdraid.HasAllMembers(mdDevice) && len(volumeCR.Status.Partitions) > int(mdDevice.MDMembersTotal) {
			// TODO: implement partition migration
			csilog.LogInfoS(ctx, "partition migration detected, but not implemented yet", "pvc", volumeCR.GetName(), "partitionUUID", partition.PartitionUUID)

			continue
		}
		err = addPartitionsToMDDevice(ctx, localNodeID, mdDeviceUUID, mdDevice.Name, true, nil, []blkid.DeviceInfo{partition})
		if err != nil {
			csilog.LogErrorS(ctx, err, "failed to add partitions to MD device", "pvc", volumeCR.GetName(), "mdDeviceName", mdDevice.Name, "partition", nvmeof.NicePartitionName(partition, localNodeID))
			continue
		}
	}
}

func findVolumeCRByPartitionUUID(partition blkid.DeviceInfo, nodeID string, volumeCRs []meshstorv1.MeshStorVolume) (*meshstorv1.MeshStorVolume, error) {
	for _, volumeCR := range volumeCRs {
		if volumeCR.Status.NodeName != nodeID || volumeCR.Spec.NVMEoFNamespaceID != partition.NVMEoFNamespaceID {
			continue
		}
		remoteNodeID := nvmeof.ParseRemoteNodeIDFromNQN(partition.NVMEoFQualifiedName)
		for _, remotePartition := range volumeCR.Status.Partitions {
			if remotePartition.NodeID != remoteNodeID {
				continue
			}
			if remotePartition.PartitionUUID != partition.PartitionUUID {
				continue
			}
			if !slices.Contains(k8s.MountablePartitionStates, remotePartition.State) {
				continue
			}

			return &volumeCR, nil
		}
	}

	return nil, ErrVolumeCRNotFound
}
