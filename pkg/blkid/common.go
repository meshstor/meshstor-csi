// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package blkid

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
)

var (
	ErrUnsupported          = errors.New("blkid unsupported on this platform/build")
	ErrEmptyDevicePath      = errors.New("device path is empty")
	ErrDevicePathNotExist   = errors.New("device path does not exist")
	ErrNotBlockDevice       = errors.New("not a block device")
	ErrStatDevicePathFailed = errors.New("failed to stat device path")
	ErrNoReadWriteAccess    = errors.New("no read/write access to device path")
	ErrInvalidTag           = errors.New("invalid tag")
)

// DeviceInfo contains information about a block device.
type DeviceInfo struct {
	Name                   string
	DeviceType             string
	DeviceTransport        string
	DeviceTransportAddress string
	FSUUID                 string
	MDUUID                 string
	PartitionUUID          string
	PartitionLabel         string
	ParentName             string
	Serial                 string
	Size                   uint64
	MultiQueue             uint16
	Model                  string
	MajMin                 string
	NVMEoFNamespaceID      uint32
	NVMEoFQualifiedName    string
	mdEventsCounter        string
	MDState                string
	MDAction               string
	MDMembers              map[string]string
	LogicalSectorSize      uint16
	Holders                []string
	Slot                   int
	Stripe                 int
	MDRaidDisks            int
	MDCopies               int
}

const (
	FSUUID                 = "UUID"
	PARTUUID               = "PART_ENTRY_UUID"
	PARTNAME               = "PART_ENTRY_NAME"
	TypeDisk               = "disk"
	TypeMD                 = "md"
	TypeMD0                = "raid0"
	TypeMD1                = "raid1"
	TypeMD10               = "raid10"
	TypeLoop               = "loop"
	TypePartition          = "part"
	TransportNVME          = "nvme"
	TransportNVMEoF        = "nvmeof"
	NVMEoFSubsystemPrefix  = "nqn.2025-12.io.meshstor"
	MDEventsCounterUnknown = "unknown"
	MDEventsCounterEmpty   = "empty"
	MDMemberStateMissing   = "missing"
	MDMemberStateIdleSpare = "idle-spare"
)

// decodeRAID10 returns the number of data copies (near*far) encoded in an MD
// RAID10 layout integer, and whether MeshStor's contiguous-set column formula
// (slot/copies) is valid for it. The layout decodes as near = layout & 0xFF,
// far = (layout>>8) & 0xFF, and a far-set mode = layout>>17 (0 = whole array,
// 1 = raid_disks/far [old buggy], 2 = far*near [fixed sets]). The formula holds
// only for near layouts (far == 1) and fixed far-sets (mode 2). copies >= 1 is
// required so callers never divide by zero on a structurally invalid but nonzero
// layout (e.g. 256 → near=0, far=1). Legacy far encodings and copies==0 fail closed.
// layout==0 (RAID1) is NOT handled here; callers special-case it.
func decodeRAID10(layout int) (int, bool) {
	near := layout & 0xFF       //nolint:mnd // low byte of the layout int is the near-copy count
	far := (layout >> 8) & 0xFF //nolint:mnd // next byte up is the far-copy count
	copies := near * far
	ok := copies >= 1 && (far == 1 || layout>>17 == 2)

	return copies, ok
}

// stripeForSlot maps a member's raw RAID slot to its 1-based mirror column
// [1, stripeWidth], given the array's role count (raidDisks) and copies-per-column
// from decodeRAID10. RAID1 callers pass copies == raidDisks, so every in-range slot
// lands in column 1. Returns -1 (fail closed) when the geometry is invalid
// (ok==false or copies < 1), the slot is unpositioned (< 0), or the slot is outside
// the array's role space (>= raidDisks). The copies < 1 guard prevents a divide by zero.
func stripeForSlot(slot, raidDisks, copies int, ok bool) int { //nolint:revive // ok is decodeRAID10's validity gate, not a mode switch; fail-closed geometry requires it
	if !ok || copies < 1 || slot < 0 || slot >= raidDisks {
		return -1
	}

	return slot/copies + 1
}

// findKeyValue searches "key=value" lines for the given key and returns its value.
// Returns an empty string if the key is not found.
func findKeyValue(output []byte, key string) string {
	for line := range strings.SplitSeq(string(output), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}

		rawKey, rawValue, found := strings.Cut(line, "=")
		if !found {
			continue
		}

		if strings.TrimSpace(rawKey) == key {
			return strings.ToLower(strings.TrimSpace(rawValue))
		}
	}

	return ""
}

// NormalizeMDUUID rewrites mdadm's colon-separated MD_UUID
// ("77777801:ddf34198:b1486db2:53f5016e") into the dash-separated 8-4-4-4-12
// form sysfs and volumeid use ("77777801-ddf3-4198-b148-6db253f5016e"), so
// callers can compare a fallback-derived MDUUID against
// volumeid.GetMDDeviceUUID(volumeName) without a format mismatch. Without
// this, a transient empty md/uuid sysfs read after mdadm Create makes the
// reconciler's mdVolumeCR map miss the volume, skip the volume lock, and
// stop the freshly-assembled MD out from under NodeStageVolume. It is also the
// canonicalizer behind volumeid.IsMDUUIDMatch, letting any MD-UUID comparison
// stay representation-agnostic. Inputs already in dash form (or any string that
// is not four 8-hex colon groups) are returned unchanged.
func NormalizeMDUUID(mdUUID string) string {
	parts := strings.Split(mdUUID, ":")
	if len(parts) != 4 { //nolint:mnd // mdadm's MD_UUID is always four 8-hex groups
		return mdUUID
	}
	for _, part := range parts {
		if len(part) != 8 { //nolint:mnd // each colon-separated group is 8 hex chars
			return mdUUID
		}
	}

	return parts[0] + "-" + parts[1][:4] + "-" + parts[1][4:] + "-" + parts[2][:4] + "-" + parts[2][4:] + parts[3]
}

// IsMDDevice returns true if the device is an MD (software RAID) device of any level.
func (di *DeviceInfo) IsMDDevice() bool {
	return di.DeviceType == TypeMD || di.DeviceType == TypeMD0 || di.DeviceType == TypeMD1 || di.DeviceType == TypeMD10
}

// IsMDArrayName reports whether the device name belongs to an MD or MS
// RAID array, by name prefix only. Use this at every callsite that
// previously branched on strings.HasPrefix(name, "md").
func IsMDArrayName(name string) bool {
	return strings.HasPrefix(name, "md") || strings.HasPrefix(name, "ms")
}

// SectorSizeMatches reports whether a device's actual logical_block_size
// satisfies a volume's wanted one. want == 0 (the volume is unconstrained — a
// legacy/manual CR with no declared size) matches any device. Otherwise the
// device must report exactly that size; a device whose LBS is 0/unknown (a
// legacy device CR not yet republished, or an unreadable sysfs read) is NOT
// accepted for a constrained volume. Declared sectorSize is authoritative —
// there is no runtime LBS re-check downstream.
func SectorSizeMatches(want, actual uint16) bool {
	return want == 0 || want == actual
}

// MDSysfsSubdir returns the kobject subdirectory the MD/MS subsystem
// publishes under /sys/block/<name>/ ("md" or "ms"). The kernel ms
// subsystem renames its attribute group to "ms" so /sys/block/msX/ms/...
// mirrors /sys/block/mdX/md/... structurally. Defaults to "md" for
// names that don't start with "ms".
func MDSysfsSubdir(name string) string {
	if strings.HasPrefix(name, "ms") {
		return "ms"
	}

	return "md"
}

func (di *DeviceInfo) GetMDEventsCounter(ctx context.Context) (string, error) {
	if di.mdEventsCounter != MDEventsCounterUnknown {
		return di.mdEventsCounter, nil
	}

	devicePath := filepath.Join("/dev", filepath.Base(di.Name))
	cmd := exec.CommandContext(ctx, "mdadm", "--examine", "--export", devicePath) //nolint:gosec // it should be safe with filepath.Base
	output, err := cmd.CombinedOutput()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
			expectedMsg := fmt.Sprintf("mdadm: No md superblock detected on %s.", devicePath)
			if strings.Contains(string(output), expectedMsg) {
				// device is not an MD device, treat as empty
				di.mdEventsCounter = MDEventsCounterEmpty
				return di.mdEventsCounter, nil
			}
		}

		return MDEventsCounterUnknown, err
	}

	mdEvents := findKeyValue(output, "MD_EVENTS")
	if mdEvents == "" || mdEvents == "0" {
		// if MD_EVENTS is missing or 0, device has no valid data written
		di.mdEventsCounter = MDEventsCounterEmpty
		return di.mdEventsCounter, nil //nolint:nlreturn
	}

	di.mdEventsCounter = mdEvents
	return di.mdEventsCounter, nil //nolint:nlreturn
}

// parseIncompleteReplacement reports whether `mdadm --examine` output describes
// a member carrying the replacement role (the "Device Role : Replacement ..."
// line) with its copy still INCOMPLETE (a "Recovery Offset" line is present).
//
// The kernel writes MD_FEATURE_RECOVERY_OFFSET only while the member's In_sync
// flag is clear, and sets In_sync only once recovery_offset reaches MaxSector
// (super_1_sync / raid10_spare_active). A replacement-role member WITHOUT a
// Recovery Offset line therefore holds a complete copy — it is a finished
// --replace target whose kernel-side promotion never ran (the array was
// stopped, or the replaced member's device vanished before `mdadm --remove`),
// not an abandoned partial copy. Such a member is safe to re-add.
func parseIncompleteReplacement(examineOutput []byte) bool {
	hasReplacementRole := false
	hasRecoveryOffset := false
	for line := range strings.SplitSeq(string(examineOutput), "\n") {
		key, value, found := strings.Cut(line, ":")
		if !found {
			continue
		}
		switch strings.TrimSpace(key) {
		case "Device Role":
			hasReplacementRole = strings.Contains(strings.ToLower(value), "replacement")
		case "Recovery Offset":
			hasRecoveryOffset = true
		default:
		}
	}

	return hasReplacementRole && hasRecoveryOffset
}

// IsIncompleteReplacement reports whether this partition's on-disk MD
// superblock carries the replacement role with a partial recovery offset —
// i.e. it is an interrupted relocation's abandoned replacement target, holding
// only a subset of its source's data. Such a member must not be
// re-incorporated as a replacement (a re-add restores the replacement role and
// recreates the relocation wedge); it is retired once the array holds its full
// in_sync complement. A replacement-role member with a COMPLETE copy (no
// recovery offset recorded) is not flagged: refusing it would leave the volume
// degraded for the whole MemberMissingTimeout when a bitmap re-add heals it in
// seconds. Returns false on any examine error (fail open to "not a
// replacement" so a transient error never causes a member to be wrongly
// dropped).
func (di *DeviceInfo) IsIncompleteReplacement(ctx context.Context) bool {
	devicePath := filepath.Join("/dev", filepath.Base(di.Name))
	cmd := exec.CommandContext(ctx, "mdadm", "--examine", devicePath) //nolint:gosec // path is filepath.Base of a sysfs device name
	output, err := cmd.CombinedOutput()
	if err != nil {
		return false
	}

	return parseIncompleteReplacement(output)
}
