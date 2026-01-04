package csi

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/prometheus/procfs"
	"golang.org/x/sys/unix"
	"k8s.io/klog"

	"github.com/meshstor/meshstor-csi/pkg/blkidprobe"
	"github.com/meshstor/meshstor-csi/pkg/goparted"
)

var (
	ErrDeviceNotFound          = errors.New("failed to find device by filesystem UUID")
	ErrInvalidVolumeID         = errors.New("invalid volume ID")
	ErrGetMDUUIDFailed         = errors.New("failed to get MD UUID")
	ErrGetPartitionUUIDFailed  = errors.New("failed to get partition UUID")
	ErrPartitionNotInSelected  = errors.New("partition is not in the selected block devices")
	ErrPartitionNotFound       = errors.New("partition not found")
	ErrMultiplePartitionsFound = errors.New("multiple partitions found for volume ID")
)

var (
	allowedDeviceTypes = []string{blkidprobe.TypeDisk} //nolint:gochecknoglobals // it is constant, needed for mocking in tests
	volumeIDRegex      = regexp.MustCompile(`^pvc-[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
)

const partitionPrefix = "77777777-"

// isValidVolumeID checks if volumeID matches Kubernetes PV naming produced by the provisioner:
// pvc-<uuid>, for example: pvc-f8ed0ca4-7ec5-4f9d-a2b2-d0ce6d8497fb.
func isValidVolumeID(volumeID string) bool {
	return volumeIDRegex.MatchString(volumeID)
}

// it is needed for properly mocking volume ID suffix in tests.
func getVolumeIDSuffix(volumeID string, offset int, end int) string {
	return volumeID[offset:end]
}

// getFilesystemUUID returns the filesystem UUID for the volume.
// Example: pvc-00b37c01-6223-44a4-9b2a-07d927c803a7 -> 77777777-6223-44a4-9b2a-07d927c803a7.
func getFilesystemUUID(volumeID string) string {
	if !isValidVolumeID(volumeID) {
		return ""
	}
	// "pvc-" (4) + 8 hex chars + "-" (1) = 13 bytes to skip
	return partitionPrefix + getVolumeIDSuffix(volumeID, 13, 40) //nolint:mnd // yes, magic numbers
}

// getPartitionUUID returns the partition UUID for the volume.
// Example: pvc-00b37c01-6223-44a4-9b2a-07d927c803a7 -> 77777777-ab73-44a4-9b2a-07d927c803a7.
func getPartitionUUID(volumeID string) string {
	if !isValidVolumeID(volumeID) {
		return ""
	}
	randomHexSegment := fmt.Sprintf("%04x", rand.Uint32()&0xffff) //nolint:gosec,mnd // no safe random needed here

	// "pvc-" (4) + 8 hex chars + "-" (1) + 4 hex chars + "-" (1) = 18 bytes to skip
	return partitionPrefix + randomHexSegment + "-" + getVolumeIDSuffix(volumeID, 18, 40) //nolint:mnd // yes, magic numbers
}

// getPartitionName returns the partition name for the volume.
// Example: pvc-00b37c01-6223-44a4-9b2a-07d927c803a7 -> meshstor-pvc-00b37c01-6223-44a4-9b2.
func getPartitionName(volumeID string) string {
	if !isValidVolumeID(volumeID) {
		return ""
	}

	return "meshstor-" + getVolumeIDSuffix(volumeID, 0, 26) //nolint:mnd // yes, magic numbers
}

// getMDUUID returns the MD UUID for the software RAID device.
// Example: pvc-00b37c01-6223-44a4-9b2a-07d927c803a7 -> 77777777:622344a4:9b2a07d9:27c803a7.
func getMDUUID(volumeID string) string {
	if !isValidVolumeID(volumeID) {
		return ""
	}

	return partitionPrefix[0:8] + ":" + //nolint:mnd // yes, magic numbers
		getVolumeIDSuffix(volumeID, 13, 17) + //nolint:mnd // yes, magic numbers
		getVolumeIDSuffix(volumeID, 18, 22) + ":" + //nolint:mnd // yes, magic numbers
		getVolumeIDSuffix(volumeID, 23, 27) + //nolint:mnd // yes, magic numbers
		getVolumeIDSuffix(volumeID, 28, 32) + ":" + //nolint:mnd // yes, magic numbers
		getVolumeIDSuffix(volumeID, 32, 40) //nolint:mnd // yes, magic numbers
}

func createMDDevice(selectedBlockDevices []string, volumeID string, capacityBytes uint64) (string, error) {
	klog.Infof("Creating MD device for volume %s", volumeID)
	mdUUID := getMDUUID(volumeID)
	if mdUUID == "" {
		return "", ErrGetMDUUIDFailed
	}

	partitionUUID, err := createPartition(selectedBlockDevices, volumeID, capacityBytes)
	if err != nil {
		return "", err
	}

	deviceName, err := getDeviceByPartitionUUID(partitionUUID)
	if err != nil {
		return "", err
	}
	devicePath := filepath.Join("/dev", deviceName)
	err = goparted.WaitForPartition(devicePath)
	if err != nil {
		return "", err
	}

	err = goparted.FormatXFS(devicePath, getFilesystemUUID(volumeID))
	if err != nil {
		return "", err
	}

	deviceName, err = getDeviceByUUID(getFilesystemUUID(volumeID))
	if err != nil {
		return "", err
	}

	devicePath = filepath.Join("/dev", deviceName)
	err = goparted.WaitForPartition(devicePath)
	if err != nil {
		return "", err
	}

	return partitionUUID, nil
}

//nolint:revive // it is just long, not complex
func findPartitionByVolumeID(selectedBlockDevices []string, volumeID string) (string, error) {
	devices, err := blkidprobe.ProcessAllDevices()
	if err != nil {
		return "", err
	}

	var partitionUUID string
	for _, device := range devices {
		if device.DevType != blkidprobe.TypePartition {
			continue
		}
		if !strings.HasPrefix(device.PartUUID, partitionPrefix) {
			continue
		}
		if !strings.HasSuffix(device.PartUUID, getVolumeIDSuffix(volumeID, 18, 40)) { //nolint:mnd // yes, magic numbers
			continue
		}

		if slices.Contains(selectedBlockDevices, device.ParentName) {
			if partitionUUID != "" {
				return "", fmt.Errorf("%w: %s", ErrMultiplePartitionsFound, volumeID)
			}
			partitionUUID = device.PartUUID
		} else {
			return "", fmt.Errorf("%w: %s", ErrPartitionNotInSelected, device.UUID)
		}
	}

	return partitionUUID, nil
}

func createPartition(selectedBlockDevices []string, volumeID string, capacityBytes uint64) (string, error) {
	// Check if partition already exists
	partitionUUID, err := findPartitionByVolumeID(selectedBlockDevices, volumeID)
	if err != nil {
		return "", err
	}
	if partitionUUID == "" {
		devicePath := filepath.Join("/dev", selectedBlockDevices[0])
		partitionUUID = getPartitionUUID(volumeID)
		partitionName := getPartitionName(volumeID)
		err = goparted.CreatePartition(devicePath, partitionUUID, partitionName, capacityBytes)
		if err != nil {
			return "", err
		}
	}
	if partitionUUID == "" {
		return "", ErrGetPartitionUUIDFailed
	}

	return partitionUUID, nil
}

// getDeviceByVolumeID finds a block device with the matching filesystem UUID.
// It returns the full device path (e.g. /dev/sda1) or an error if not found.
func getDeviceByVolumeID(volumeID string) (string, error) {
	fsUUID := getFilesystemUUID(volumeID)
	if fsUUID == "" {
		return "", ErrInvalidVolumeID
	}

	devices, err := blkidprobe.ProcessAllDevices()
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

func getParentByPartitionUUID(partitionUUID string) (string, error) {
	devices, err := blkidprobe.ProcessAllDevices()
	if err != nil {
		return "", err
	}
	for _, device := range devices {
		if device.PartUUID == partitionUUID {
			return device.ParentName, nil
		}
	}

	return "", fmt.Errorf("%w: %s", ErrPartitionNotFound, partitionUUID)
}

func getNvmeDevices() ([]string, error) {
	devices, err := blkidprobe.ProcessAllDevices()
	if err != nil {
		return nil, err
	}

	nvmeDevices := make([]string, 0)
	for _, device := range devices {
		if device.DevTransport == blkidprobe.TransportNVME && device.DevType == blkidprobe.TypeDisk {
			nvmeDevices = append(nvmeDevices, device.Name)
		}
	}

	return nvmeDevices, nil
}

//nolint:revive,cyclop // it is just long, not complex
func getVolumeConditionFromMDStat(devName string) (*csi.VolumeCondition, error) {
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
		if stat.Name == devName {
			abnormal = false
			message = fmt.Sprintf("State: %s, Disks: %d/%d", stat.ActivityState, stat.DisksActive, stat.DisksTotal)
			if stat.ActivityState != "active" && stat.ActivityState != "clean" {
				abnormal = true
			}
			if stat.DisksFailed > 0 || stat.DisksDown > 0 {
				abnormal = true
				message += fmt.Sprintf(", Failed: %d, Down: %d", stat.DisksFailed, stat.DisksDown)
			}
			klog.Infof("Volume condition: State: %s, Disks: %d/%d, Failed: %d, Down: %d", stat.ActivityState, stat.DisksActive, stat.DisksTotal, stat.DisksFailed, stat.DisksDown)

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
	devices, err := blkidprobe.ProcessAllDevices()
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
	devices, err := blkidprobe.ProcessAllDevices()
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

func getDeviceByPartitionUUID(partitionUUID string) (string, error) {
	devices, err := blkidprobe.ProcessAllDevices()
	if err != nil {
		return "", err
	}
	for _, device := range devices {
		if device.PartUUID == partitionUUID {
			return device.Name, nil
		}
	}

	return "", fmt.Errorf("%w: %s", ErrDeviceNotFound, partitionUUID)
}

func getDeviceByUUID(uuid string) (string, error) {
	devices, err := blkidprobe.ProcessAllDevices()
	if err != nil {
		return "", err
	}
	for _, device := range devices {
		if device.UUID == uuid {
			return device.Name, nil
		}
	}

	return "", fmt.Errorf("%w: %s", ErrDeviceNotFound, uuid)
}
