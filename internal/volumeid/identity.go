// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volumeid

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"regexp"
	"strings"

	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

var (
	ErrInvalidVolumeID         = errors.New("invalid volume ID")
	ErrMultiplePartitionsFound = errors.New("multiple partitions found for volume ID")
	ErrDeviceNotFound          = errors.New("failed to find device by UUID")
)

//nolint:gochecknoglobals // it is constant, needed for mocking in tests
var (
	VolumeIDRegex   = regexp.MustCompile(`^pvc-[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	PartitionPrefix = "77777770-"
	MDPrefix        = "77777771-"
	FSPrefix        = "77777772-"
)

// IsValidVolumeID checks if volumeID matches Kubernetes PV naming produced by the provisioner:
// pvc-<uuid>, for example: pvc-f8ed0ca4-7ec5-4f9d-a2b2-d0ce6d8497fb.
func IsValidVolumeID(volumeID string) bool {
	return VolumeIDRegex.MatchString(volumeID)
}

// GetVolumeIDSuffix is needed for properly mocking volume ID suffix in tests.
func GetVolumeIDSuffix(volumeID string, offset int, end int) string {
	return strings.ToLower(volumeID[offset:end])
}

// GetFilesystemUUID returns the filesystem UUID for the volume.
// Example: pvc-00b37c01-6223-44a4-9b2a-07d927c803a7 -> 77777772-6223-44a4-9b2a-07d927c803a7.
func GetFilesystemUUID(volumeID string) string {
	if !IsValidVolumeID(volumeID) {
		return ""
	}
	// "pvc-" (4) + 8 hex chars + "-" (1) = 13 bytes to skip
	return FSPrefix + GetVolumeIDSuffix(volumeID, 13, 40) //nolint:mnd // yes, magic numbers
}

// GetPartitionUUID returns the partition UUID for the volume.
// Example: pvc-00b37c01-6223-44a4-9b2a-07d927c803a7 -> 77777770-ab73-44a4-9b2a-07d927c803a7.
func GetPartitionUUID(volumeID string) string {
	if !IsValidVolumeID(volumeID) {
		return ""
	}
	randomHexSegment := fmt.Sprintf("%04x", rand.Uint32()&0xffff) //nolint:gosec,mnd // no safe random needed here

	// "pvc-" (4) + 8 hex chars + "-" (1) + 4 hex chars + "-" (1) = 18 bytes to skip
	return PartitionPrefix + randomHexSegment + "-" + GetVolumeIDSuffix(volumeID, 18, 40) //nolint:mnd // yes, magic numbers
}

// GetPartitionLabel returns the partition label for the volume.
// Example: pvc-00b37c01-6223-44a4-9b2a-07d927c803a7 -> meshstor-pvc-00b37c01-6223-44a4.
func GetPartitionLabel(volumeID string) string {
	if !IsValidVolumeID(volumeID) {
		return ""
	}

	// "meshstor-" (9) + 22 bytes (volume ID prefix) = 31 bytes length
	// not a 32, becase we don't want to add "-" (dash) at the end of the label
	return "meshstor-" + GetVolumeIDSuffix(volumeID, 0, 22) //nolint:mnd // yes, magic numbers
}

// GetMDDeviceUUID returns the MD UUID for the software RAID device.
// Example: pvc-00b37c01-6223-44a4-9b2a-07d927c803a7 -> 77777771-622344a49b2a07d927c803a7.
func GetMDDeviceUUID(volumeID string) string {
	if !IsValidVolumeID(volumeID) {
		return ""
	}
	// "pvc-" (4) + 8 hex chars + "-" (1) = 13 bytes to skip
	return MDPrefix + GetVolumeIDSuffix(volumeID, 13, 40) //nolint:mnd // yes, magic numbers
}

// IsMeshstorMDUUID returns true if the given MD UUID belongs to a meshstor-managed RAID device.
func IsMeshstorMDUUID(mdUUID string) bool {
	return strings.HasPrefix(mdUUID, MDPrefix)
}

// IsMDUUIDMismatch returns true if the partition's MD UUID belongs to meshstor but does not match
// the expected UUID, indicating the partition was part of a different meshstor volume.
func IsMDUUIDMismatch(partitionMDUUID string, expectedMDUUID string) bool {
	return IsMeshstorMDUUID(partitionMDUUID) && partitionMDUUID != expectedMDUUID
}

// IsMeshstorPartition returns true if the device is a partition managed by meshstor.
func IsMeshstorPartition(device blkid.DeviceInfo) bool {
	return device.DeviceType == blkid.TypePartition && strings.HasPrefix(device.PartitionUUID, PartitionPrefix)
}

func IsMeshstorRemotePartition(partition blkid.DeviceInfo) bool {
	return strings.HasPrefix(partition.NVMEoFQualifiedName, blkid.NVMEoFSubsystemPrefix)
}
