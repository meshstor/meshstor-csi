// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package csi

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/samber/lo"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/internal/volumeid"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/pkg/goparted"
)

var (
	ErrGetMDUUIDFailed          = errors.New("failed to get MD UUID")
	ErrVolumeCRNotFound         = errors.New("volume CR not found")
	ErrNoPartitionsFound        = errors.New("no partitions found")
	ErrGetMDEventsCounterFailed = errors.New("failed to get partition MD events counter")
	ErrMDDeviceMounted          = errors.New("broken MD device is still mounted")
)

const keepAliveTimeout = 1 * time.Second

func createMDDevice(ctx context.Context, volumeID string, partition *blkid.DeviceInfo, connectedPartitions []blkid.DeviceInfo) (string, error) {
	mdDeviceName := calculateMDDeviceName()
	mdDeviceUUID := volumeid.GetMDDeviceUUID(volumeID)
	if mdDeviceUUID == "" {
		return "", ErrGetMDUUIDFailed
	}

	allPartitionPaths := make([]string, 0, len(connectedPartitions)+1)
	for _, partition := range connectedPartitions {
		if strings.HasPrefix(partition.MDUUID, volumeid.MDPrefix) && partition.MDUUID != mdDeviceUUID {
			logErrorS(ctx, nil, "MDUUID mismatch, skipping partition", "partitionMDUUID", partition.MDUUID, "mdDeviceUUID", mdDeviceUUID)
			continue
		}
		allPartitionPaths = append(allPartitionPaths, filepath.Join("/dev", partition.Name))
	}
	if partition != nil {
		if strings.HasPrefix(partition.MDUUID, volumeid.MDPrefix) && partition.MDUUID != mdDeviceUUID {
			logErrorS(ctx, nil, "MDUUID mismatch, skipping partition", "partitionMDUUID", partition.MDUUID, "mdDeviceUUID", mdDeviceUUID)
		} else {
			allPartitionPaths = append(allPartitionPaths, filepath.Join("/dev", partition.Name))
		}
	}
	if len(allPartitionPaths) == 0 {
		return "", ErrNoPartitionsFound
	} else if len(allPartitionPaths) == 1 {
		allPartitionPaths = append(allPartitionPaths, "missing")
	}

	commandArgs := make([]string, 0, 12+len(allPartitionPaths)) //nolint:mnd // it is just 12 arguments cmd line arguments o_O plus partitions
	commandArgs = append(commandArgs, "mdadm", "--verbose", "--create", "--level=1", "--bitmap=internal", "--raid-devices=2", "--metadata=1.2", "--homehost=any", "--assume-clean")
	commandArgs = append(commandArgs, "--uuid", mdDeviceUUID)
	commandArgs = append(commandArgs, filepath.Join("/dev", mdDeviceName))
	commandArgs = append(commandArgs, allPartitionPaths...)

	cmd := exec.CommandContext(ctx, commandArgs[0], commandArgs[1:]...) //nolint:gosec // ignore security risk, no user input
	output, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("mdadm create failed: %s: %w", strings.TrimSuffix(string(output), "\n"), err)
	}

	err = goparted.WaitForMDDevice(ctx, mdDeviceName)
	if err != nil {
		return "", err
	}
	logInfoS(ctx, "created MD device", "mdDeviceName", mdDeviceName)

	return mdDeviceName, nil
}

//nolint:revive // empty is not control flag
func addPartitionsToMDDevice(ctx context.Context, localNodeID string, mdDeviceUUID string, mdDeviceName string, empty bool, partition *blkid.DeviceInfo, partitions []blkid.DeviceInfo) error {
	allPartitionPaths := make([]string, 0, len(partitions)+1)
	allPartitionUUIDs := make([]string, 0, len(partitions)+1)
	if partition != nil {
		holders := blkid.GetDeviceHolders(partition.Name, true)
		switch {
		case strings.HasPrefix(partition.MDUUID, volumeid.MDPrefix) && partition.MDUUID != mdDeviceUUID:
			logErrorS(ctx, nil, "MDUUID mismatch, skipping partition", "partitionMDUUID", partition.MDUUID, "mdDeviceUUID", mdDeviceUUID)
		case len(holders) > 0:
			logErrorS(ctx, nil, "local partition has holders, skipping", "partitionName", partition.Name, "holders", holders)
		default:
			allPartitionPaths = append(allPartitionPaths, filepath.Join("/dev", partition.Name))
			allPartitionUUIDs = append(allPartitionUUIDs, getNicePartitionName(*partition, localNodeID))
		}
	}
	for _, partition := range partitions {
		holders := blkid.GetDeviceHolders(partition.Name, true)
		if len(holders) > 0 {
			logErrorS(ctx, nil, "remote partition has holders, skipping", "partitionName", partition.Name, "holders", holders)
			continue
		}
		if strings.HasPrefix(partition.MDUUID, volumeid.MDPrefix) && partition.MDUUID != mdDeviceUUID {
			logErrorS(ctx, nil, "MDUUID mismatch, skipping partition", "partitionMDUUID", partition.MDUUID, "mdDeviceUUID", mdDeviceUUID)
			continue
		}
		allPartitionPaths = append(allPartitionPaths, filepath.Join("/dev", partition.Name))
		allPartitionUUIDs = append(allPartitionUUIDs, getNicePartitionName(partition, localNodeID))
	}
	if len(allPartitionPaths) == 0 {
		return nil
	}

	mdDevicePath := filepath.Join("/dev", mdDeviceName)
	commandArgsTemplate := []string{"mdadm", "--verbose", "--manage"}
	if empty {
		commandArgsTemplate = append(commandArgsTemplate, "--add")
	} else {
		commandArgsTemplate = append(commandArgsTemplate, "--re-add")
	}
	commandArgsTemplate = append(commandArgsTemplate, mdDevicePath)
	for _, partitionName := range allPartitionPaths {
		commandArgs := append(slices.Clone(commandArgsTemplate), partitionName)
		cmd := exec.CommandContext(ctx, commandArgs[0], commandArgs[1:]...) //nolint:gosec // ignore security risk, no user input
		output, err := cmd.CombinedOutput()
		if err != nil {
			return fmt.Errorf("mdadm add failed: %s: %w", strings.TrimSuffix(string(output), "\n"), err)
		}
	}
	logInfoS(ctx, "added partitions to MD device", "mdDeviceName", mdDeviceName, "partitions", allPartitionUUIDs)

	return nil
}

func assembleMDDevice(ctx context.Context, localNodeID string, volumeID string, partition *blkid.DeviceInfo, nonEmptyPartitions []blkid.DeviceInfo) (string, error) {
	// stop MD device
	mdDeviceName, err := findMDDeviceByVolumeID(ctx, volumeID)
	if err == nil && mdDeviceName != "" {
		err = unmountMDDevice(ctx, mdDeviceName)
		if err != nil {
			logErrorS(ctx, err, "failed to unmount MD device", "mdDeviceName", mdDeviceName)
			return "", err
		}

		err = stopMDDevice(ctx, mdDeviceName)
		if err != nil {
			return "", err
		}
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
			allPartitionUUIDs = append(allPartitionUUIDs, getNicePartitionName(*partition, localNodeID))
		}
	}

	// add remote partitions to assemble
	mdDeviceUUID := volumeid.GetMDDeviceUUID(volumeID)
	for _, partition := range nonEmptyPartitions {
		if strings.HasPrefix(partition.MDUUID, volumeid.MDPrefix) && partition.MDUUID != mdDeviceUUID {
			logErrorS(ctx, nil, "MDUUID mismatch, skipping partition", "partitionMDUUID", partition.MDUUID, "mdDeviceUUID", mdDeviceUUID)
			continue
		}
		allPartitionPaths = append(allPartitionPaths, filepath.Join("/dev", partition.Name))
		allPartitionUUIDs = append(allPartitionUUIDs, getNicePartitionName(partition, localNodeID))
	}
	if len(allPartitionPaths) == 0 {
		return "", fmt.Errorf("%w: no partitions to assemble", volumeid.ErrInvalidVolumeID)
	}

	// add MD device path to the list of partition paths
	mdDeviceName = calculateMDDeviceName()
	mdDevicePath := filepath.Join("/dev", mdDeviceName)
	allPartitionPaths = append([]string{mdDevicePath}, allPartitionPaths...)

	// assemble MD device
	commandArgs := make([]string, 0, 4+len(allPartitionPaths)) //nolint:mnd // it is just 4 arguments plus partitions
	commandArgs = append(commandArgs, "mdadm", "--verbose", "--assemble", "--run")
	commandArgs = append(commandArgs, allPartitionPaths...)
	cmd := exec.CommandContext(ctx, commandArgs[0], commandArgs[1:]...) //nolint:gosec // ignore security risk, no user input
	output, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("mdadm assemble failed: %s: %w", strings.TrimSuffix(string(output), "\n"), err)
	}
	logInfoS(ctx, "assembled MD device", "mdDeviceName", mdDeviceName, "partitions", allPartitionUUIDs)

	return mdDeviceName, nil
}

//nolint:gocognit,funlen // it is still readable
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
		if device.DeviceType != blkid.TypeMD && device.DeviceType != blkid.TypeMD1 && device.DeviceType != blkid.TypeMD10 {
			continue
		}
		if device.MDState != "inactive" && !strings.HasPrefix(device.MDUUID, volumeid.MDPrefix) {
			continue
		}
		mountPath, err := isMountedDevice(device.Name)
		if err != nil {
			logErrorS(ctx, err, "failed to check if MD device is mounted", "mdDeviceName", device.Name)
			continue
		}

		volumeCRName, crAssociated := mdVolumeCR[device.MDUUID]
		if crAssociated {
			err = driver.volumeLock.Lock(volumeCRName)
			if err != nil {
				continue
			}
			defer driver.volumeLock.Unlock(volumeCRName) //nolint:revive // yes, defer here is nighmare
		}

		faultyMembersToRemove := lo.PickBy(device.MDMembers, func(_ string, memberState string) bool {
			return isMemberFaulty(memberState)
		})
		hasActiveMembers := len(faultyMembersToRemove) < len(device.MDMembers)
		// remove faulty members only if there are healthy members left
		if hasActiveMembers {
			for memberName := range faultyMembersToRemove {
				if mountPath != "" {
					writeFakeFile(ctx, mountPath)
				}
				// remove faulty MD device member only if it does not exist
				err = removeMDDeviceMember(ctx, device.Name, memberName)
				if err != nil {
					logErrorS(ctx, err, "failed to remove faulty MD device member", "mdDeviceName", device.Name, "memberName", memberName)
				}
			}
		}

		// stop MD device only if any of the following conditions is true:
		// - MD device have all members in "faulty" or "missing" state
		// - Volume CR is not associated with the this node anymore
		if hasActiveMembers && crAssociated {
			driver.volumeLock.Unlock(volumeCRName)
			continue
		}

		if mountPath != "" {
			writeFakeFile(ctx, mountPath)
			podNameNamespace, err := evictPodByTargetPath(ctx, driver.k8sClient, mountPath, driver.nodeID)
			if err != nil {
				logErrorS(ctx, err, "failed to evict pod", "pod", podNameNamespace)
				driver.volumeLock.Unlock(volumeCRName)

				continue
			}
			driver.volumeLock.Unlock(volumeCRName)

			continue
		}

		err = stopMDDevice(ctx, device.Name)
		if err != nil {
			logErrorS(ctx, err, "failed to stop MD device", "mdDeviceName", device.Name)
		}
		driver.volumeLock.Unlock(volumeCRName)
	}

	return nil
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

func removeMDDeviceMember(ctx context.Context, mdDeviceName string, member string) error {
	mdDevicePath := filepath.Join("/dev", mdDeviceName)
	commandArgs := []string{"mdadm", "--verbose", "--remove", mdDevicePath, member}
	cmd := exec.CommandContext(ctx, commandArgs[0], commandArgs[1:]...) //nolint:gosec // ignore security risk, no user input
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("mdadm remove failed: %s: %w", strings.TrimSuffix(string(output), "\n"), err)
	}
	logInfoS(ctx, "removed faulty MD device member", "mdDeviceName", mdDeviceName, "memberName", member)

	return nil
}

func stopMDDevice(ctx context.Context, mdDeviceName string) error {
	devicePath := filepath.Join("/dev", mdDeviceName)
	commandArgs := []string{"mdadm", "--verbose", "--stop", devicePath}
	cmd := exec.CommandContext(ctx, commandArgs[0], commandArgs[1:]...) //nolint:gosec // ignore security risk, no user input
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("mdadm stop failed: %s: %w", strings.TrimSuffix(string(output), "\n"), err)
	}
	logInfoS(ctx, "stopped MD device", "mdDeviceName", mdDeviceName)

	return nil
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
		if device.DeviceType != blkid.TypeMD && device.DeviceType != blkid.TypeMD1 && device.DeviceType != blkid.TypeMD10 {
			continue
		}
		if device.MDUUID != mdDeviceUUID {
			continue
		}
		if hasActiveMembers(device) {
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

		err = stopMDDevice(ctx, device.Name)
		driver.volumeLock.Unlock(volumeID)
		if err != nil {
			return err
		}
	}

	return nil
}

//nolint:funlen, gocognit // TODO: refactor this function
func addImportedPartitions(
	ctx context.Context,
	volumeCRs []meshstorv1.MeshStorVolume,
	localNodeID string,
	nodes map[string]NodeInfo,
) error {
	emptyPartitions, nonEmptyPartitions, err := connectRemotePartitions(ctx, volumeCRs, localNodeID, nodes)
	if err != nil {
		return err
	}
	emptyPartitionNames := lo.Map(emptyPartitions, func(p blkid.DeviceInfo, _ int) string { return getNicePartitionName(p, localNodeID) })
	if len(emptyPartitionNames) > 0 {
		logInfoS(ctx, "empty remote partitions", "partitions", emptyPartitionNames)
	}
	nonEmptyPartitionNames := lo.Map(nonEmptyPartitions, func(p blkid.DeviceInfo, _ int) string { return getNicePartitionName(p, localNodeID) })
	if len(nonEmptyPartitionNames) > 0 {
		logInfoS(ctx, "non-empty remote partitions", "partitions", nonEmptyPartitionNames)
	}

	devices, err := devicecache.GetDevices(ctx)
	if err != nil {
		return err
	}

	healthyMDDevicesByMDUUID := make(map[string]blkid.DeviceInfo, 0)
	unhealthyMDDevices := make(map[string][]blkid.DeviceInfo, 0)
	for _, device := range devices {
		if device.DeviceType != blkid.TypeMD && device.DeviceType != blkid.TypeMD1 && device.DeviceType != blkid.TypeMD10 {
			continue
		}
		if hasActiveMembers(device) {
			duplicateMD, duplicateFound := healthyMDDevicesByMDUUID[device.MDUUID]
			if duplicateFound {
				logErrorS(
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
			healthyMDDevicesByMDUUID[device.MDUUID] = device

			continue
		}
		unhealthyMDDevices[device.MDUUID] = append(unhealthyMDDevices[device.MDUUID], device)
	}

	assembleMDDevices := make(map[string][]blkid.DeviceInfo, 0)
	for _, partition := range nonEmptyPartitions {
		volumeCR, err := findVolumeCRByPartitionUUID(partition, localNodeID, volumeCRs)
		if err != nil {
			logErrorS(ctx, err, "failed to find volume CR by partition UUID", "partition", getNicePartitionName(partition, localNodeID))
			continue
		}
		mdDeviceUUID := volumeid.GetMDDeviceUUID(volumeCR.GetName())
		mdDevice, healthyFound := healthyMDDevicesByMDUUID[mdDeviceUUID]
		if !healthyFound {
			_, unhealthyFound := unhealthyMDDevices[mdDeviceUUID]
			if unhealthyFound {
				logErrorS(ctx, nil, "unhealthy MD device found", "pvc", volumeCR.GetName(), "mdDeviceName", mdDeviceUUID, "partition", getNicePartitionName(partition, localNodeID))
				continue
			}
			assembleMDDevices[volumeCR.GetName()] = append(assembleMDDevices[volumeCR.GetName()], partition)

			continue
		}
		if hasAllMembers(mdDevice) && len(volumeCR.Status.Partitions) > int(mdDevice.MDMembersTotal) {
			// TODO: implement partition migration
			logInfoS(ctx, "partition migration detected, but not implemented yet", "pvc", volumeCR.GetName(), "mdDeviceName", mdDevice.Name, "partition", getNicePartitionName(partition, localNodeID))

			continue
		}
		err = addPartitionsToMDDevice(ctx, localNodeID, mdDeviceUUID, mdDevice.Name, false, nil, []blkid.DeviceInfo{partition})
		if err != nil {
			logErrorS(ctx, err, "failed to add partitions to MD device", "pvc", volumeCR.GetName(), "mdDeviceName", mdDevice.Name, "partition", getNicePartitionName(partition, localNodeID))
			continue
		}
	}

	for _, partition := range emptyPartitions {
		volumeCR, err := findVolumeCRByPartitionUUID(partition, localNodeID, volumeCRs)
		if err != nil {
			logErrorS(ctx, err, "failed to find volume CR by partition UUID", "partition", getNicePartitionName(partition, localNodeID))
			continue
		}
		if volumeCR.Spec.FormattedAt.IsZero() {
			logWarningS(ctx, "PVC is not formatted, formatted MD device should be created by NodeStageVolume event", "pvc", volumeCR.GetName())
			continue
		}
		mdDeviceUUID := volumeid.GetMDDeviceUUID(volumeCR.GetName())
		mdDevice, found := healthyMDDevicesByMDUUID[mdDeviceUUID]
		if !found {
			logErrorS(ctx, nil, "no healthy MD device found", "pvc", volumeCR.GetName(), "mdDeviceName", mdDeviceUUID, "partition", getNicePartitionName(partition, localNodeID))
			continue
		}
		if hasAllMembers(mdDevice) && len(volumeCR.Status.Partitions) > int(mdDevice.MDMembersTotal) {
			// TODO: implement partition migration
			logInfoS(ctx, "partition migration detected, but not implemented yet", "pvc", volumeCR.GetName(), "partitionUUID", partition.PartitionUUID)

			continue
		}
		err = addPartitionsToMDDevice(ctx, localNodeID, mdDeviceUUID, mdDevice.Name, true, nil, []blkid.DeviceInfo{partition})
		if err != nil {
			logErrorS(ctx, err, "failed to add partitions to MD device", "pvc", volumeCR.GetName(), "mdDeviceName", mdDevice.Name, "partition", getNicePartitionName(partition, localNodeID))
			continue
		}
	}

	for volumeID, partitions := range assembleMDDevices {
		partition, err := volumeid.FindPartitionByVolumeID(ctx, volumeID)
		if err != nil {
			logErrorS(ctx, err, "failed to find partition by volume ID", "pvc", volumeID)
			continue
		}
		_, err = assembleMDDevice(ctx, localNodeID, volumeID, partition, partitions)
		if err != nil {
			logErrorS(ctx, err, "failed to assemble MD device", "pvc", volumeID)
			continue
		}
	}

	return nil
}

func findVolumeCRByPartitionUUID(partition blkid.DeviceInfo, nodeID string, volumeCRs []meshstorv1.MeshStorVolume) (*meshstorv1.MeshStorVolume, error) {
	for _, volumeCR := range volumeCRs {
		if volumeCR.Status.NodeName != nodeID || volumeCR.Spec.NVMEoFNamespaceID != partition.NVMEoFNamespaceID {
			continue
		}
		remoteNodeID := parseRemoteNodeIDFromNQN(partition.NVMEoFQualifiedName)
		for _, remotePartition := range volumeCR.Status.Partitions {
			if remotePartition.NodeID != remoteNodeID {
				continue
			}
			if remotePartition.PartitionUUID != partition.PartitionUUID {
				continue
			}
			if !slices.Contains(mountablePartitionStates, remotePartition.State) {
				continue
			}

			return &volumeCR, nil
		}
	}

	return nil, ErrVolumeCRNotFound
}

func isMemberFaulty(memberState string) bool {
	return memberState == "faulty" || memberState == "missing"
}

func hasActiveMembers(mdDevice blkid.DeviceInfo) bool {
	faultyMembers := lo.PickBy(mdDevice.MDMembers, func(_ string, memberState string) bool {
		return isMemberFaulty(memberState)
	})

	return len(faultyMembers) < len(mdDevice.MDMembers)
}

func hasAllMembers(mdDevice blkid.DeviceInfo) bool {
	return len(mdDevice.MDMembers) == int(mdDevice.MDMembersTotal)
}
