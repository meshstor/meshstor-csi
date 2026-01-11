package csi

import (
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/container-storage-interface/spec/lib/go/csi"
	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/pkg/goparted"
	"github.com/prometheus/procfs"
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

//nolint:revive,cyclop // it is just long, not complex
func getVolumeConditionFromMDStat(volumeID string, mdDeviceName string) (*csi.VolumeCondition, error) {
	fs, err := procfs.NewFS("/proc")
	if err != nil {
		return nil, err
	}

	mdStats, err := fs.MDStat()
	if err != nil {
		return nil, err
	}

	abnormal := true
	message := "Volume is not found in mdstat"

	for _, stat := range mdStats {
		if stat.Name == mdDeviceName {
			abnormal = false
			message = fmt.Sprintf("State: %s, Partitions: %d/%d", stat.ActivityState, stat.DisksActive, stat.DisksTotal)
			if stat.ActivityState != "active" && stat.ActivityState != "clean" {
				abnormal = true
			}
			if stat.DisksFailed > 0 || stat.DisksDown > 0 {
				abnormal = true
				message += fmt.Sprintf(", Failed: %d, Down: %d", stat.DisksFailed, stat.DisksDown)
			}
			klog.Infof("Volume %s: volume condition: %s", volumeID, message)

			break
		}
	}

	return &csi.VolumeCondition{
		Abnormal: abnormal,
		Message:  message,
	}, nil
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

func zeroMDSuperblock(ctx context.Context, partitionName string) error {
	// commandArgs := []string{"mdadm", "--zero-superblock", "--metadata=1.2", filepath.Join("/dev", partitionName)}
	commandArgs := []string{"wipefs", "--all", filepath.Join("/dev", partitionName)}
	cmd := exec.CommandContext(ctx, commandArgs[0], commandArgs[1:]...) //nolint:gosec // ignore security risk, no user input
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("mdadm zero-superblock failed: %s: %w", strings.TrimSuffix(string(output), "\n"), err)
	}

	return nil
}
