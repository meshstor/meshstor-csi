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
	ErrInvalidVolumeID     = errors.New("invalid volume ID")
	ErrDeviceNotFound      = errors.New("failed to find device by UUID")
	ErrNoFreePartitionSlot = errors.New("no free partition slot index")
	// ErrPartitionIdentityTaken: every draw rebuilt a UUID the caller must avoid.
	ErrPartitionIdentityTaken = errors.New("partition identity taken")
)

//nolint:gochecknoglobals // constants, kept as vars for test overrides
var (
	VolumeIDRegex   = regexp.MustCompile(`^pvc-[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	labelRegex      = regexp.MustCompile(`^meshstor-[0-9]{2}-[0-9a-f]{4}-(pvc-[0-9a-f]{8}-[0-9a-f]{4})$`)
	PartitionPrefix = "777777"    // 6-char partition family; full first group is PartitionPrefix+YY
	MDPrefix        = "77777801-" // MD UUID family (index 5 == '8')
	FSPrefix        = "77777901-" // filesystem UUID family (index 5 == '9')
)

const (
	minPartitionSeq = 1
	maxPartitionSeq = 99
	// maxIdentityDraws bounds the redraws of XXXX: a volume holds few quarantined
	// partitions, so 16 taken draws in a row mean a broken random source.
	maxIdentityDraws = 16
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
// Example: pvc-00b37c01-6223-44a4-9b2a-07d927c803a7 -> 77777901-6223-44a4-9b2a-07d927c803a7.
func GetFilesystemUUID(volumeID string) string {
	if !IsValidVolumeID(volumeID) {
		return ""
	}
	// "pvc-" (4) + 8 hex chars + "-" (1) = 13 bytes to skip
	return FSPrefix + GetVolumeIDSuffix(volumeID, 13, 40) //nolint:mnd // yes, magic numbers
}

// buildPartitionIdentity builds the partition UUID and GPT label for per-node
// slot index yy, sharing one freshly generated random XXXX. The callers check
// volumeID and yy. XXXX is drawn again while the UUID is in avoidUUIDs: on a
// same-drive collision goparted's ensurePartitionVisible takes the first
// partition with that UUID and wipes the quarantined copy's md superblock.
//
//	UUID:  <PartitionPrefix><YY>-<XXXX>-<volumeID[18:40]>
//	Label: meshstor-<YY>-<XXXX>-<volumeID[0:17]>
func buildPartitionIdentity(volumeID string, yy int, avoidUUIDs map[string]bool) (string, string, error) {
	for range maxIdentityDraws {
		randomHexSegment := fmt.Sprintf("%04x", rand.Uint32()&0xffff) //nolint:gosec,mnd // no safe random needed here

		uuid := fmt.Sprintf("%s%02d-%s-%s", PartitionPrefix, yy, randomHexSegment, GetVolumeIDSuffix(volumeID, 18, 40)) //nolint:mnd // 18,40 per scheme
		if avoidUUIDs[uuid] {
			continue
		}
		label := fmt.Sprintf("meshstor-%02d-%s-%s", yy, randomHexSegment, GetVolumeIDSuffix(volumeID, 0, 17)) //nolint:mnd // 0,17 per scheme

		return uuid, label, nil
	}

	return "", "", fmt.Errorf("%w: %d draws for slot %02d of %s", ErrPartitionIdentityTaken, maxIdentityDraws, yy, volumeID)
}

// NewPartitionIdentity returns the UUID + label for a freshly created local
// partition, choosing the minimal-unused per-node slot index by scanning the YY
// of existing local partitions (gap-fill from 1) and avoiding avoidUUIDs. Errors
// on invalid volumeID, when no free slot index <= 99 remains, or with
// ErrPartitionIdentityTaken.
func NewPartitionIdentity(volumeID string, existing []blkid.DeviceInfo, avoidUUIDs map[string]bool) (string, string, error) {
	if !IsValidVolumeID(volumeID) {
		return "", "", fmt.Errorf("%w: %s", ErrInvalidVolumeID, volumeID)
	}

	used := make(map[int]bool, len(existing))
	for _, device := range existing {
		seq, ok := PartitionUUIDSeq(device.PartitionUUID)
		if ok {
			used[seq] = true
		}
	}

	yy := minPartitionSeq
	for used[yy] {
		yy++
	}
	if yy > maxPartitionSeq {
		return "", "", fmt.Errorf("%w for %s", ErrNoFreePartitionSlot, volumeID)
	}

	return buildPartitionIdentity(volumeID, yy, avoidUUIDs)
}

// NewReplacementPartitionIdentity returns the UUID + label for a same-node
// expansion replacement that must preserve the superseded member's slot index
// yy (with a fresh XXXX, avoiding avoidUUIDs). Errors on invalid volumeID, yy
// outside [1,99], or with ErrPartitionIdentityTaken.
func NewReplacementPartitionIdentity(volumeID string, yy int, avoidUUIDs map[string]bool) (string, string, error) {
	if !IsValidVolumeID(volumeID) {
		return "", "", fmt.Errorf("%w: %s", ErrInvalidVolumeID, volumeID)
	}
	if yy < minPartitionSeq || yy > maxPartitionSeq {
		return "", "", fmt.Errorf("%w: slot index %d out of range", ErrInvalidVolumeID, yy)
	}

	return buildPartitionIdentity(volumeID, yy, avoidUUIDs)
}

// ParseLabelVolumePrefix extracts the 17-char volume-ID prefix
// (e.g. "pvc-00b37c01-6223") from a partition label produced by
// buildPartitionIdentity: "meshstor-YY-XXXX-<pvc-XXXXXXXX-YYYY>". Returns
// ok=false if the label does not match that shape.
func ParseLabelVolumePrefix(label string) (string, bool) {
	matches := labelRegex.FindStringSubmatch(label)
	if matches == nil {
		return "", false
	}

	return matches[1], true
}

// GetMDDeviceUUID returns the MD UUID for the software RAID device.
// Example: pvc-00b37c01-6223-44a4-9b2a-07d927c803a7 -> 77777801-6223-44a4-9b2a-07d927c803a7.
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

// IsMDUUIDMatch reports whether two MD UUIDs identify the same array. The same
// array can surface in two representations — mdadm's colon-separated form
// ("77777801:ddf34198:b1486db2:53f5016e") and the dash-separated 8-4-4-4-12 form
// sysfs and volumeid use ("77777801-ddf3-4198-b148-6db253f5016e") — so both
// operands are canonicalized via blkid.NormalizeMDUUID before comparison; a
// caller need not know which form a device reported.
//
// This is strict equality: a foreign (non-meshstor) UUID matches only another
// equal foreign UUID, never a meshstor one. Callers that must additionally treat
// an empty or foreign MDUUID as "not yet ours" (e.g. a fresh partition with no
// superblock, which must still be assembled) gate on IsMeshstorMDUUID first.
func IsMDUUIDMatch(mdUUIDA string, mdUUIDB string) bool {
	return blkid.NormalizeMDUUID(mdUUIDA) == blkid.NormalizeMDUUID(mdUUIDB)
}

// PartitionUUIDSeq extracts the per-node slot index YY from a meshstor partition
// UUID "<PartitionPrefix>YY-XXXX-...". Returns (yy, true) for a well-formed
// meshstor partition UUID with yy in [1,99]; (0, false) otherwise.
func PartitionUUIDSeq(partitionUUID string) (int, bool) {
	if len(partitionUUID) != 36 { //nolint:mnd // 36 = full UUID length
		return 0, false
	}
	if !strings.HasPrefix(partitionUUID, PartitionPrefix) {
		return 0, false
	}
	yyStart := len(PartitionPrefix)
	if partitionUUID[yyStart+2] != '-' { //nolint:mnd // YY occupies 2 chars
		return 0, false
	}
	yy, err := strconv.Atoi(partitionUUID[yyStart : yyStart+2]) //nolint:mnd // YY occupies 2 chars
	if err != nil || yy < minPartitionSeq || yy > maxPartitionSeq {
		return 0, false
	}

	return yy, true
}

// MirrorColumn returns the 1-based mirror column of a device, preferring the
// PHYSICAL in-array Column (where the kernel actually mirrors this member) over
// the INTENDED UUID-encoded YY. Use it only for a single-node decision made from
// live state; cross-node (expansion) and identity-assignment sites must stay on
// PartitionUUIDSeq: the UUID-encoded YY is fixed when the partition is created
// and reads the same on every node, while Column exists only once the member
// is positioned in a live array.
//
//   - device.Column >= 1 (a live, positioned MD member): return Column.
//   - device.Column < 1 (not in any live array): fall back to PartitionUUIDSeq.
//   - neither yields a column: ok=false (fail closed).
//
// diverged is true only for a positioned member whose UUID fails to decode OR
// decodes to a YY that disagrees with Column (GPT-UUID corruption or misassembly).
func MirrorColumn(device blkid.DeviceInfo) (int, bool, bool) {
	uuidYY, uuidOK := PartitionUUIDSeq(device.PartitionUUID)
	if device.Column >= 1 {
		return device.Column, !uuidOK || uuidYY != device.Column, true
	}
	if uuidOK {
		return uuidYY, false, true
	}

	return 0, false, false
}

// IsMeshstorPartition returns true if the device is a partition managed by meshstor.
func IsMeshstorPartition(device blkid.DeviceInfo) bool {
	if device.DeviceType != blkid.TypePartition {
		return false
	}
	_, ok := PartitionUUIDSeq(device.PartitionUUID)

	return ok
}

func IsMeshstorRemotePartition(partition blkid.DeviceInfo) bool {
	return strings.HasPrefix(partition.NVMEoFQualifiedName, blkid.NVMEoFSubsystemPrefix)
}

// PartitionUUIDSuffix returns the 22-character volume tail embedded in a
// meshstor partition UUID. A meshstor partition UUID has the form
// "777777YY-XXXX-<22 chars derived from the volume ID>". Returns "" if
// the UUID is not a meshstor partition UUID.
func PartitionUUIDSuffix(partitionUUID string) string {
	if _, ok := PartitionUUIDSeq(partitionUUID); !ok {
		return ""
	}
	suffixStart := len(PartitionPrefix) + 8 //nolint:mnd // YY(2)+"-"(1)+XXXX(4)+"-"(1)

	return partitionUUID[suffixStart:36] //nolint:mnd // 36 = full UUID length
}

// PartitionUUIDFragment returns the 4-character random XXXX segment embedded in
// a meshstor partition UUID "777777YY-XXXX-<22 chars from volume ID>". Two
// partitions sharing a node and volume differ in this segment (and in YY), so it
// is a compact, label-safe identifier. Returns "" if the UUID is not a meshstor
// partition UUID.
func PartitionUUIDFragment(partitionUUID string) string {
	if _, ok := PartitionUUIDSeq(partitionUUID); !ok {
		return ""
	}
	fragmentStart := len(PartitionPrefix) + 3 //nolint:mnd // YY(2)+"-"(1)

	return partitionUUID[fragmentStart : fragmentStart+4] //nolint:mnd // XXXX occupies 4 chars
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
		set[GetVolumeIDSuffix(id, 18, 40)] = struct{}{} //nolint:mnd // matches partition UUID suffix encoding
	}

	return set
}
