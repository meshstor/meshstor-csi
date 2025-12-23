package csi

import (
	"errors"
	"fmt"
	"path/filepath"
	"regexp"

	"github.com/meshstor/meshstor-csi/pkg/blkidprobe"
)

var (
	ErrDeviceNotFound  = errors.New("failed to find device by filesystem UUID")
	ErrInvalidVolumeID = errors.New("invalid volume ID")
)

var volumeIDRegex = regexp.MustCompile(`^pvc-[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// isValidVolumeID checks if volumeID matches Kubernetes PV naming produced by the provisioner:
// pvc-<uuid>, for example: pvc-f8ed0ca4-7ec5-4f9d-a2b2-d0ce6d8497fb.
func isValidVolumeID(volumeID string) bool {
	return volumeIDRegex.MatchString(volumeID)
}

// getFilesystemUUID returns the filesystem UUID for the volume.
// Example: pvc-00b37c01-6223-44a4-9b2a-07d927c803a7 -> 77777777-6223-44a4-9b2a-07d927c803a7.
func getFilesystemUUID(volumeID string) string {
	if !isValidVolumeID(volumeID) {
		return ""
	}
	// "pvc-" (4) + 8 hex chars + "-" (1) = 13 bytes to skip
	return "77777777-" + volumeID[13:]
}

// getDeviceByVolumeID finds a block device with the matching filesystem UUID.
// It returns the full device path (e.g. /dev/sda1) or an error if not found.
func getDeviceByVolumeID(volumeID string) (string, error) {
	fsUUID := getFilesystemUUID(volumeID)
	if fsUUID == "" {
		return "", ErrInvalidVolumeID
	}

	devices, err := blkidprobe.ProbeAllDevices()
	if err != nil {
		return "", err
	}

	for _, device := range devices {
		if device.UUID == fsUUID {
			return filepath.Join("/dev", device.Name), nil
		}
	}

	return "", fmt.Errorf("%w: %s", ErrDeviceNotFound, fsUUID)
}
