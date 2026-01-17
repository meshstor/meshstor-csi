package csi

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/samber/lo"
	"k8s.io/klog"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/pkg/goparted"
)

var (
	ErrGetMDUUIDFailed  = errors.New("failed to get MD UUID")
	ErrMDDeviceNotFound = errors.New("MD device not found")
	ErrVolumeCRNotFound = errors.New("volume CR not found")
)

func createMDDevice(ctx context.Context, volumeID string, partition *blkid.DeviceInfo, connectedPartitions []blkid.DeviceInfo) (string, error) {
	klog.Infof("Volume %s: creating MD device", volumeID)
	mdDeviceName := calculateMDDeviceName()
	mdDevicePath := filepath.Join("/dev", mdDeviceName)
	mdDeviceUUID := getMDDeviceUUID(volumeID)
	if mdDeviceUUID == "" {
		return "", ErrGetMDUUIDFailed
	}

	allPartitionPaths := make([]string, 0, len(connectedPartitions)+1)
	for _, partition := range connectedPartitions {
		allPartitionPaths = append(allPartitionPaths, filepath.Join("/dev", partition.Name))
	}
	if partition != nil {
		allPartitionPaths = append(allPartitionPaths, filepath.Join("/dev", partition.Name))
	}
	if len(allPartitionPaths) == 0 {
		return "", fmt.Errorf("%w: no partitions found", ErrInvalidVolumeID)
	} else if len(allPartitionPaths) == 1 {
		allPartitionPaths = append(allPartitionPaths, "missing")
	}

	commandArgs := make([]string, 0, 12+len(allPartitionPaths)) //nolint:mnd // yes, magic numbers
	commandArgs = append(commandArgs, "mdadm", "--verbose", "--create", "--level=1", "--bitmap=internal", "--raid-devices=2", "--metadata=1.2", "--homehost=any", "--write-zeroes")
	commandArgs = append(commandArgs, "--uuid", mdDeviceUUID)
	commandArgs = append(commandArgs, mdDevicePath)
	commandArgs = append(commandArgs, allPartitionPaths...)

	cmd := exec.CommandContext(ctx, commandArgs[0], commandArgs[1:]...) //nolint:gosec // ignore security risk, no user input
	output, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("mdadm create failed: %s: %w", string(output), err)
	}

	err = goparted.WaitForDevice(mdDevicePath)
	if err != nil {
		return "", err
	}

	return mdDeviceName, nil
}

//nolint:revive // empty is not control flag
func addPartitionsToMDDevice(ctx context.Context, volumeID string, mdDeviceName string, empty bool, partition *blkid.DeviceInfo, partitions []blkid.DeviceInfo) error {
	klog.Infof("Volume %s: adding partitions to MD device %s", volumeID, mdDeviceName)
	var allPartitionPaths []string
	if partition != nil && partition.MDEventsCounter == "-1" {
		allPartitionPaths = append(allPartitionPaths, filepath.Join("/dev", partition.Name))
	}
	for _, partition := range partitions {
		allPartitionPaths = append(allPartitionPaths, filepath.Join("/dev", partition.Name))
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
			return fmt.Errorf("mdadm add failed: %s: %w", string(output), err)
		}
	}

	return nil
}

func assembleMDDevice(ctx context.Context, volumeID string, partition *blkid.DeviceInfo, connectedPartitions []blkid.DeviceInfo) (string, error) {
	klog.Infof("Volume %s: assembling MD device", volumeID)

	// stop MD device
	mdDeviceName, err := findMDDeviceByUUID(volumeID)
	if err == nil && mdDeviceName != "" {
		err = stopMDDevice(ctx, mdDeviceName)
		if err != nil {
			return "", err
		}
	}

	// add local partition to assemble
	allPartitionPaths := make([]string, 0)
	if partition != nil {
		if partition.MDEventsCounter == "" {
			partition.MDEventsCounter = getMDPartitionEventsCounter(ctx, partition.Name)
		}
		if partition.MDEventsCounter != "-1" {
			allPartitionPaths = append(allPartitionPaths, filepath.Join("/dev", partition.Name))
		}
	}

	// add remote partitions to assemble
	for _, partition := range connectedPartitions {
		allPartitionPaths = append(allPartitionPaths, filepath.Join("/dev", partition.Name))
	}
	if len(allPartitionPaths) == 0 {
		return "", fmt.Errorf("%w: no partitions to assemble", ErrInvalidVolumeID)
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
		return "", fmt.Errorf("mdadm assemble failed: %s: %w", string(output), err)
	}

	return mdDeviceName, nil
}

func stopMDDevices(ctx context.Context, volumeCRs []meshstorv1.MeshStorVolume, nodeID string) error {
	klog.Infof("Stopping MD devices")
	mdDeviceUUIDs := make([]string, 0, len(volumeCRs))
	for _, volumeCR := range volumeCRs {
		if volumeCR.Status.NodeName != nodeID {
			continue
		}
		mdDeviceUUIDs = append(mdDeviceUUIDs, getMDDeviceUUID(volumeCR.GetName()))
	}

	devices, err := blkid.ProcessAllDevices()
	if err != nil {
		return err
	}

	for _, device := range devices {
		if device.DeviceType != blkid.TypeMD && device.DeviceType != blkid.TypeMD1 {
			continue
		}
		if slices.Contains(mdDeviceUUIDs, device.PartitionUUID) {
			continue
		}
		err = stopMDDevice(ctx, device.Name)
		if err != nil {
			klog.Error(err.Error())
			continue
		}
	}

	return nil
}

func stopMDDevice(ctx context.Context, mdDeviceName string) error {
	devicePath := filepath.Join("/dev", mdDeviceName)
	commandArgs := []string{"mdadm", "--verbose", "--stop", devicePath}
	cmd := exec.CommandContext(ctx, commandArgs[0], commandArgs[1:]...) //nolint:gosec // ignore security risk, no user input
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("mdadm stop failed: %s: %w", string(output), err)
	}
	klog.Infof("Stopped MD device: %s", mdDeviceName)

	return nil
}

func findMDDeviceByUUID(volumeID string) (string, error) {
	mdDeviceUUID := getMDDeviceUUID(volumeID)
	if mdDeviceUUID == "" {
		return "", ErrGetMDUUIDFailed
	}

	devices, err := blkid.ProcessAllDevices()
	if err != nil {
		return "", err
	}

	for _, device := range devices {
		if device.DeviceType != blkid.TypeMD && device.DeviceType != blkid.TypeMD1 {
			continue
		}
		if device.PartitionUUID != mdDeviceUUID {
			continue
		}

		return device.Name, nil
	}

	return "", ErrMDDeviceNotFound
}

// magic string "" means that partition is not examined yet.
// magic number -1 means that partition is not a member of any MD device.
func getMDPartitionEventsCounter(ctx context.Context, name string) string {
	devicePath := filepath.Join("/dev", filepath.Base(name))
	cmd := exec.CommandContext(ctx, "mdadm", "--examine", "--export", devicePath) //nolint:gosec // it should be safe with filepath.Base
	output, err := cmd.CombinedOutput()
	if err != nil {
		return "-1"
	}

	for line := range strings.SplitSeq(string(output), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}

		key, value, found := strings.Cut(line, "=")
		if !found {
			continue
		}

		key = strings.TrimSpace(key)
		value = strings.TrimSpace(value)
		if key == "MD_EVENTS" {
			return value
		}
	}

	return "-1"
}

func addImportedPartitions(ctx context.Context, volumeCRs []meshstorv1.MeshStorVolume, nodeID string, networkAddresses map[string]string) error {
	klog.Infof("Adding imported partitions")
	emptyPartitions, connectedPartitions, err := connectRemotePartitions(ctx, volumeCRs, nodeID, networkAddresses)
	if err != nil {
		return err
	}
	emptyPartitionNames := lo.Map(emptyPartitions, func(p blkid.DeviceInfo, _ int) string { return p.Name })
	klog.Infof("Empty remote partitions: %q", emptyPartitionNames)
	connectedPartitionNames := lo.Map(connectedPartitions, func(p blkid.DeviceInfo, _ int) string { return p.Name })
	klog.Infof("Connected remote partitions: %q", connectedPartitionNames)

	devices, err := blkid.ProcessAllDevices()
	if err != nil {
		return err
	}

	mdDeviceNameByMDUUID := make(map[string]string, 0)
	for _, device := range devices {
		if device.DeviceType != blkid.TypeMD && device.DeviceType != blkid.TypeMD1 {
			continue
		}
		mdDeviceNameByMDUUID[device.PartitionUUID] = device.Name
	}

	for _, partition := range connectedPartitions {
		volumeCR, err := getVolumeCRByPartitionUUID(partition, nodeID, volumeCRs)
		if err != nil {
			return err
		}
		mdDeviceUUID := getMDDeviceUUID(volumeCR.GetName())
		mdDeviceName, found := mdDeviceNameByMDUUID[mdDeviceUUID]
		if !found {
			return ErrMDDeviceNotFound
		}
		err = addPartitionsToMDDevice(ctx, volumeCR.GetName(), mdDeviceName, false, nil, []blkid.DeviceInfo{partition})
		if err != nil {
			return err
		}
	}

	for _, partition := range emptyPartitions {
		volumeCR, err := getVolumeCRByPartitionUUID(partition, nodeID, volumeCRs)
		if err != nil {
			return err
		}
		mdDeviceUUID := getMDDeviceUUID(volumeCR.GetName())
		mdDeviceName, found := mdDeviceNameByMDUUID[mdDeviceUUID]
		if !found {
			return ErrMDDeviceNotFound
		}
		err = addPartitionsToMDDevice(ctx, volumeCR.GetName(), mdDeviceName, true, nil, []blkid.DeviceInfo{partition})
		if err != nil {
			return err
		}
	}

	return nil
}

func getVolumeCRByPartitionUUID(partition blkid.DeviceInfo, nodeID string, volumeCRs []meshstorv1.MeshStorVolume) (*meshstorv1.MeshStorVolume, error) {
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
			if remotePartition.State != partitionStateCreated && remotePartition.State != partitionStateSyncing && remotePartition.State != partitionStateSynced {
				continue
			}

			return &volumeCR, nil
		}
	}

	return nil, ErrVolumeCRNotFound
}
