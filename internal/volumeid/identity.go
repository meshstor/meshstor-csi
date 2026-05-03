// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volumeid

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"regexp"
	"strconv"
	"strings"

	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

var (
	ErrInvalidVolumeID = errors.New("invalid volume ID")
	ErrDeviceNotFound  = errors.New("failed to find device by UUID")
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

// GetPartitionLabel returns a unique partition label for the volume.
// It scans existingLabels for sequence numbers already in use and returns
// the label with the minimal unused number (starting at 1).
// Example: pvc-00b37c01-6223-44a4-9b2a-07d927c803a7 -> meshstor-0001-pvc-00b37c01-6223.
// Format: "meshstor-" (9) + "NNNN-" (5) + 17 bytes (volume ID prefix) = 31 bytes length.
func GetPartitionLabel(volumeID string, existingLabels []string) string {
	if !IsValidVolumeID(volumeID) {
		return ""
	}

	// "meshstor-" (9) + "NNNN-" (5) + 17 bytes (volume ID prefix) = 31 bytes length
	volumeSuffix := GetVolumeIDSuffix(volumeID, 0, 17) //nolint:mnd // yes, magic numbers

	// Collect used sequence numbers from existing labels matching this volume.
	usedNumbers := make(map[int]bool)
	for _, label := range existingLabels {
		num := parsePartitionLabelNumber(label, volumeSuffix)
		if num > 0 {
			usedNumbers[num] = true
		}
	}

	// Find the minimal unused sequence number starting at 1.
	seqNum := 1
	for usedNumbers[seqNum] {
		seqNum++
	}

	return fmt.Sprintf("meshstor-%04d-%s", seqNum, volumeSuffix) //nolint:mnd // yes, magic numbers
}

// parsePartitionLabelNumber extracts the sequence number from a partition label
// if it matches the format "meshstor-NNNN-<volumeSuffix>". Returns 0 if no match.
func parsePartitionLabelNumber(label string, volumeSuffix string) int {
	// Expected format: "meshstor-NNNN-<volumeSuffix>"
	prefix := "meshstor-"
	if !strings.HasPrefix(label, prefix) {
		return 0
	}

	rest := label[len(prefix):]
	// rest should be "NNNN-<volumeSuffix>"
	if len(rest) < 5 || rest[4] != '-' { //nolint:mnd // "NNNN-" is 5 chars
		return 0
	}

	numStr := rest[:4] //nolint:mnd // 4-digit sequence number
	if !strings.HasSuffix(rest, volumeSuffix) {
		return 0
	}

	num, err := strconv.Atoi(numStr)
	if err != nil || num <= 0 {
		return 0
	}

	return num
}

// ParseLabelVolumePrefix extracts the 17-byte volume-ID prefix
// (e.g. "pvc-00b37c01-6223") from a partition label produced by
// GetPartitionLabel. Returns ok=false if the label does not match the
// "meshstor-NNNN-<17-byte prefix starting with pvc->" shape.
func ParseLabelVolumePrefix(label string) (string, bool) {
	prefix := "meshstor-"
	if !strings.HasPrefix(label, prefix) {
		return "", false
	}

	rest := label[len(prefix):]
	// rest should be "NNNN-<17-byte prefix>"
	if len(rest) < 5 || rest[4] != '-' { //nolint:mnd // "NNNN-" is 5 chars
		return "", false
	}

	numStr := rest[:4] //nolint:mnd // 4-digit sequence
	num, err := strconv.Atoi(numStr)
	if err != nil || num <= 0 {
		return "", false
	}

	volumePrefix := rest[5:]
	if len(volumePrefix) != 17 { //nolint:mnd // 17-byte volume prefix
		return "", false
	}
	if !strings.HasPrefix(volumePrefix, "pvc-") {
		return "", false
	}

	return volumePrefix, true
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

// PartitionUUIDSuffix returns the 22-character volume tail embedded in a
// meshstor partition UUID. A meshstor partition UUID has the form
// "77777770-XXXX-<22 chars derived from the volume ID>". Returns "" if
// the UUID is not a meshstor partition UUID.
func PartitionUUIDSuffix(partitionUUID string) string {
	if len(partitionUUID) != 36 { //nolint:mnd // 36 = full UUID length
		return ""
	}
	if !strings.HasPrefix(partitionUUID, PartitionPrefix) {
		return ""
	}

	return partitionUUID[14:36] //nolint:mnd // 14 = len("77777770-XXXX-"), 36 = full UUID length
}

// LockedSuffixSet maps each valid volume ID in ids to the suffix that
// appears in its partition UUIDs (GetVolumeIDSuffix(id, 18, 40)). Invalid
// volume IDs are silently skipped. Always returns a non-nil map.
func LockedSuffixSet(ids []string) map[string]struct{} {
	set := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		if !IsValidVolumeID(id) {
			continue
		}
		set[GetVolumeIDSuffix(id, 18, 40)] = struct{}{} //nolint:mnd // matches GetPartitionUUID encoding
	}

	return set
}
