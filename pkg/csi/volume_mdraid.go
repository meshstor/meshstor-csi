package csi

import (
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/pkg/goparted"
	"k8s.io/klog"
)

func createMDDevice(ctx context.Context, volumeID string, partition *blkid.DeviceInfo, connectedPartitionNames []string) (string, error) {
	klog.Infof("Volume %s: creating MD device", volumeID)
	mdDeviceName := calculateMDDeviceName()
	mdDevicePath := filepath.Join("/dev", mdDeviceName)
	mdDeviceUUID := getMDDeviceUUID(volumeID)
	if mdDeviceUUID == "" {
		return "", ErrGetMDUUIDFailed
	}

	allPartitionPaths := make([]string, 0, len(connectedPartitionNames)+1)
	for _, partitionName := range connectedPartitionNames {
		allPartitionPaths = append(allPartitionPaths, filepath.Join("/dev", partitionName))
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
	commandArgs = append(commandArgs, "mdadm", "--create", "--level=1", "--bitmap=internal", "--verbose", "--raid-devices=2", "--metadata=1.2", "--homehost=any", "--write-zeroes")
	commandArgs = append(commandArgs, "--uuid", mdDeviceUUID)
	commandArgs = append(commandArgs, mdDevicePath)
	commandArgs = append(commandArgs, allPartitionPaths...)
	klog.Infof("Volume %s: creating MD device: %s", volumeID, strings.Join(commandArgs, " "))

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

func assembleMDDevice(partition *blkid.DeviceInfo, connectedPartitionNames []string) error {
	allPartitionPaths := make([]string, 0)
	for _, partitionName := range connectedPartitionNames {
		allPartitionPaths = append(allPartitionPaths, filepath.Join("/dev", partitionName))
	}
	if partition != nil {
		allPartitionPaths = append(allPartitionPaths, filepath.Join("/dev", partition.Name))
	}
	klog.Infof("All partition paths: %q", allPartitionPaths)

	// TODO
	// mdadm --assemble --scan --config=auto --homehost=any --verbose --run /dev/md444 /dev/nvme0n1p4 /dev/nvme0n1p5

	return nil
}

//nolint:revive // it is readable code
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
		commandArgs := []string{"mdadm", "--stop", device.Name}
		cmd := exec.CommandContext(ctx, commandArgs[0], commandArgs[1:]...) //nolint:gosec // ignore security risk, no user input
		output, err := cmd.CombinedOutput()
		if err != nil {
			klog.Errorf("Failed to stop MD device: %v: %s", err, string(output))
			continue
		}
		klog.Infof("Stopped MD device: %s", device.Name)
	}

	return nil
}
