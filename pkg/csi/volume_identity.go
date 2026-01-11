package csi

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/prometheus/procfs"
	"golang.org/x/sys/unix"
	"k8s.io/klog"

	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/pkg/goparted"
)

var (
	ErrDeviceNotFound          = errors.New("failed to find device by UUID")
	ErrInvalidVolumeID         = errors.New("invalid volume ID")
	ErrGetMDUUIDFailed         = errors.New("failed to get MD UUID")
	ErrGetPartitionUUIDFailed  = errors.New("failed to get partition UUID")
	ErrPartitionNotInSelected  = errors.New("partition is not in the selected block devices")
	ErrPartitionNotFound       = errors.New("partition not found")
	ErrMultiplePartitionsFound = errors.New("multiple partitions found for volume ID")
)

var (
	allowedDeviceTypes = []string{blkid.TypeDisk} //nolint:gochecknoglobals // it is constant, needed for mocking in tests
	volumeIDRegex      = regexp.MustCompile(`^pvc-[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
)

const (
	partitionPrefix = "77777770-"
	mdPrefix        = "77777771-"
	fsPrefix        = "77777772-"
)

// isValidVolumeID checks if volumeID matches Kubernetes PV naming produced by the provisioner:
// pvc-<uuid>, for example: pvc-f8ed0ca4-7ec5-4f9d-a2b2-d0ce6d8497fb.
func isValidVolumeID(volumeID string) bool {
	return volumeIDRegex.MatchString(volumeID)
}

// it is needed for properly mocking volume ID suffix in tests.
func getVolumeIDSuffix(volumeID string, offset int, end int) string {
	return strings.ToLower(volumeID[offset:end])
}

// getFilesystemUUID returns the filesystem UUID for the volume.
// Example: pvc-00b37c01-6223-44a4-9b2a-07d927c803a7 -> 77777772-6223-44a4-9b2a-07d927c803a7.
func getFilesystemUUID(volumeID string) string {
	if !isValidVolumeID(volumeID) {
		return ""
	}
	// "pvc-" (4) + 8 hex chars + "-" (1) = 13 bytes to skip
	return fsPrefix + getVolumeIDSuffix(volumeID, 13, 40) //nolint:mnd // yes, magic numbers
}

// getPartitionUUID returns the partition UUID for the volume.
// Example: pvc-00b37c01-6223-44a4-9b2a-07d927c803a7 -> 77777770-ab73-44a4-9b2a-07d927c803a7.
func getPartitionUUID(volumeID string) string {
	if !isValidVolumeID(volumeID) {
		return ""
	}
	randomHexSegment := fmt.Sprintf("%04x", rand.Uint32()&0xffff) //nolint:gosec,mnd // no safe random needed here

	// "pvc-" (4) + 8 hex chars + "-" (1) + 4 hex chars + "-" (1) = 18 bytes to skip
	return partitionPrefix + randomHexSegment + "-" + getVolumeIDSuffix(volumeID, 18, 40) //nolint:mnd // yes, magic numbers
}

// getPartitionLabel returns the partition label for the volume.
// Example: pvc-00b37c01-6223-44a4-9b2a-07d927c803a7 -> meshstor-pvc-00b37c01-6223-44a4.
func getPartitionLabel(volumeID string) string {
	if !isValidVolumeID(volumeID) {
		return ""
	}

	return "meshstor-" + getVolumeIDSuffix(volumeID, 0, 22) //nolint:mnd // yes, magic numbers
}

// getMDDeviceUUID returns the MD UUID for the software RAID device.
// Example: pvc-00b37c01-6223-44a4-9b2a-07d927c803a7 -> 77777771-622344a49b2a07d927c803a7.
func getMDDeviceUUID(volumeID string) string {
	if !isValidVolumeID(volumeID) {
		return ""
	}
	// "pvc-" (4) + 8 hex chars + "-" (1) = 13 bytes to skip
	return mdPrefix + getVolumeIDSuffix(volumeID, 13, 40) //nolint:mnd // yes, magic numbers
}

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

//nolint:revive // it is just long, not complex
func findPartitionByVolumeID(volumeID string) (*blkid.DeviceInfo, error) {
	devices, err := blkid.ProcessAllDevices()
	if err != nil {
		return nil, err
	}

	var partition *blkid.DeviceInfo
	for _, device := range devices {
		if device.DeviceType != blkid.TypePartition {
			continue
		}
		if !strings.HasPrefix(device.PartitionUUID, partitionPrefix) {
			continue
		}
		if !strings.HasSuffix(device.PartitionUUID, getVolumeIDSuffix(volumeID, 18, 40)) { //nolint:mnd // yes, magic numbers
			continue
		}

		if partition != nil {
			return nil, fmt.Errorf("%w: %s", ErrMultiplePartitionsFound, volumeID)
		}
		partition = &device
	}

	return partition, nil
}

func createPartition(ctx context.Context, selectedBlockDevices []string, volumeID string, capacityBytes uint64) (*blkid.DeviceInfo, error) {
	devicePath := filepath.Join("/dev", selectedBlockDevices[0])
	partitionUUID := getPartitionUUID(volumeID)
	partitionLabel := getPartitionLabel(volumeID)
	if partitionUUID == "" || partitionLabel == "" {
		return nil, fmt.Errorf("%w: %s", ErrInvalidVolumeID, volumeID)
	}

	partitionName, err := goparted.CreatePartition(ctx, devicePath, partitionUUID, partitionLabel, capacityBytes)
	if err != nil {
		return nil, err
	}

	return &blkid.DeviceInfo{
		Name:          partitionName,
		PartitionUUID: partitionUUID,
		ParentName:    devicePath,
		DeviceType:    blkid.TypePartition,
	}, nil
}

// getDeviceByVolumeID finds a block device with the matching filesystem UUID.
// It returns the full device path (e.g. /dev/sda1) or an error if not found.
func getMDDeviceByVolumeID(volumeID string) (string, error) {
	fsUUID := getFilesystemUUID(volumeID)
	if fsUUID == "" {
		return "", ErrInvalidVolumeID
	}

	devices, err := blkid.ProcessAllDevices()
	if err != nil {
		return "", err
	}

	for _, device := range devices {
		if device.UUID == fsUUID {
			return device.Name, nil
		}
	}

	return "", fmt.Errorf("%w: %s", ErrDeviceNotFound, fsUUID)
}

//nolint:revive // it is just long, not complex
func getNvmeDevices() ([]string, error) {
	devices, err := blkid.ProcessAllDevices()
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

func getVolumeUsage(path string) ([]*csi.VolumeUsage, error) {
	var stat unix.Statfs_t
	err := unix.Statfs(path, &stat)
	if err != nil {
		return nil, err
	}

	// Available is blocks available to unprivileged users
	available := int64(stat.Bavail) * int64(stat.Bsize) //nolint:gosec,unconvert // ignoring overflow for now
	// Capacity is total block count
	capacity := int64(stat.Blocks) * int64(stat.Bsize) //nolint:gosec,unconvert // ignoring overflow for now
	// Used is total - free (not available, as free includes reserved blocks)
	used := capacity - (int64(stat.Bfree) * int64(stat.Bsize)) //nolint:gosec,unconvert // ignoring overflow for now

	inodesFree := int64(stat.Ffree) //nolint:gosec,unconvert // ignoring overflow for now
	inodes := int64(stat.Files)     //nolint:gosec,unconvert // ignoring overflow for now
	inodesUsed := inodes - inodesFree

	return []*csi.VolumeUsage{
		{
			Available: available,
			Total:     capacity,
			Used:      used,
			Unit:      csi.VolumeUsage_BYTES,
		},
		{
			Available: inodesFree,
			Total:     inodes,
			Used:      inodesUsed,
			Unit:      csi.VolumeUsage_INODES,
		},
	}, nil
}

func getDeviceBySerial(serial string) (string, error) {
	devices, err := blkid.ProcessAllDevices()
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

func getDeviceByMajMin(majMin string) (string, error) {
	devices, err := blkid.ProcessAllDevices()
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

func formatMDDevice(ctx context.Context, mdDeviceName string, volumeID string) error {
	mdDevicePath := filepath.Join("/dev", mdDeviceName)
	fsUUID := getFilesystemUUID(volumeID)

	return goparted.FormatXFS(ctx, mdDevicePath, fsUUID)
}
