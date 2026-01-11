package csi

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"math/rand/v2"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/pkg/goparted"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"sigs.k8s.io/controller-runtime/pkg/client"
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

func calculateMDDeviceName() string {
	globPattern := "/dev/md[0-9][0-9][0-9]*"
	files, err := filepath.Glob(globPattern)
	if err != nil || len(files) == 0 {
		return "md101"
	}

	highestNumber := 100
	for _, file := range files {
		number := strings.TrimPrefix(filepath.Base(file), "md")
		numberInt, err := strconv.Atoi(number)
		if err != nil {
			continue
		}
		if numberInt > highestNumber {
			highestNumber = numberInt
		}
	}

	return fmt.Sprintf("md%d", highestNumber+1)
}

// resolveDeviceAlias resolves the device alias to the canonical kernel name (e.g. sda, nvme0n1).
func resolveDeviceAlias(devAlias string) (string, bool) {
	// first, try to resolve the device by name in the /dev directory
	// unfortunately, /dev/disk/... paths are generated by udev
	// and not available inside csi-plugin container
	for _, prefix := range []string{"", "/dev"} {
		filePath := filepath.Join(prefix, devAlias)
		_, err := os.Stat(filePath)
		if err != nil {
			continue
		}

		return filepath.Base(filePath), true
	}

	// we haven't found the device in the /dev directory, so we need to resolve it by serial
	deviceName, err := getDeviceBySerial(devAlias)
	if err == nil {
		return deviceName, true
	}

	// then, try to resolve the device by maj:min
	deviceName, err = getDeviceByMajMin(devAlias)
	if err == nil {
		return deviceName, true
	}

	return devAlias, false
}

func calculateNVMEoFNamespaceID(ctx context.Context, k8sClient client.Client, volumeID string) (uint16, error) {
	hasher := fnv.New32a()
	_, err := hasher.Write([]byte(volumeID))
	if err != nil {
		return 0, status.Errorf(codes.Unavailable, "Failed to hash volume ID: %v", err)
	}
	namespaceID := (uint16(hasher.Sum32()) & 0x1FFF) + 1 //nolint:gosec,mnd // it is safe, result should be from 1 to 8192

	volumeCRList := &meshstorv1.MeshStorVolumeList{}
	err = k8sClient.List(ctx, volumeCRList)
	if err != nil {
		return 0, err
	}
	for _, volumeCR := range volumeCRList.Items {
		if volumeCR.Spec.NVMEoFNamespaceID == namespaceID {
			return calculateNVMEoFNamespaceID(ctx, k8sClient, volumeID+"1")
		}
	}

	return namespaceID, nil
}

func getNodeLabelFromName(name string) (string, error) {
	hash := fnv.New64a()
	_, err := hash.Write([]byte(name))
	if err != nil {
		return "", status.Errorf(codes.Unavailable, "Failed to get node label from name: %v", err)
	}

	return fmt.Sprintf("%s%x", nodeLabelPrefix, hash.Sum64()), nil
}
