// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package blkid

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/diskfs/go-diskfs/partition/gpt"
	"github.com/google/uuid"
)

var (
	ErrUnsupported            = errors.New("blkid unsupported on this platform/build")
	ErrEmptyDevicePath        = errors.New("device path is empty")
	ErrDevicePathNotExist     = errors.New("device path does not exist")
	ErrNotBlockDevice         = errors.New("not a block device")
	ErrStatDevicePathFailed   = errors.New("failed to stat device path")
	ErrNoReadWriteAccess      = errors.New("no read/write access to device path")
	ErrInvalidTag             = errors.New("invalid tag")
	ErrSuperblockUnreadable   = errors.New("MD superblock region unreadable")
	ErrSuperblockMagicPresent = errors.New("mdadm reported no MD superblock but the media carries MD magic")
)

const (
	mdSuperblockOffset    = 4096
	mdSuperblockProbeSize = 4096
	mdSuperblockMagic     = 0xa92b4efc
	xfsSuperblockMagic    = "XFSB"
	xfsUUIDOffset         = 32  // sb_uuid
	xfsInProgressOffset   = 126 // sb_inprogress
	gptProbeSize          = 40 * 1024
	mediaProbeAlignment   = 4096
	mediaProbeTimeout     = 10 * time.Second
	blkidProbeTimeout     = 5 * time.Second
	blkidExitNotFound     = 2
	sysfsSectorBytes      = 512 // sysfs counts sizes and starts in 512-byte sectors
)

//nolint:gochecknoglobals // tunable from tests; bounds the wait for mdadm's read of a member
var examineTimeout = 5 * time.Second

// DeviceInfo contains information about a block device.
//
// MDUUID of a partition or remote namespace comes from blkid's buffered read. nvmet and md write below the page cache,
// which stays while either keeps the device open (nvmet is not in Holders), so MDUUID can lag: "" or the device's earlier
// UUID, which for a MeshStor partition is its own volume's, never another array's. ExamineMDSuperblock reads O_DIRECT.
type DeviceInfo struct {
	Name                   string
	DeviceType             string
	DeviceTransport        string
	DeviceTransportAddress string
	ControllerTransports   []string // whole NVMe disk: each controller's transport ("" if unreadable), every path's for a multipath head disk
	FSUUID                 string
	MDUUID                 string
	PartitionUUID          string
	PartitionLabel         string
	PartitionType          string // GPT type GUID as blkid prints it (lowercase); empty when unknown
	ParentName             string
	Serial                 string
	Size                   uint64
	MultiQueue             uint16
	Model                  string
	MajMin                 string
	NVMEoFNamespaceID      uint32
	NVMEoFQualifiedName    string
	mdSuperblock           *MDSuperblock // memoized ExamineMDSuperblock reading; nil until one succeeds
	MDState                string
	MDAction               string
	MDMembers              map[string]string
	LogicalSectorSize      uint16
	Holders                []string
	Slot                   int
	Column                 int
	MDRaidDisks            int
	MDCopies               int
	MDMemberSlots          map[string]int
	MediaUnreadable        bool
}

const (
	FSUUID                 = "UUID"
	PARTUUID               = "PART_ENTRY_UUID"
	PARTNAME               = "PART_ENTRY_NAME"
	PARTTYPE               = "PART_ENTRY_TYPE"
	CreatingPartitionType  = "4be17215-8f54-4485-b42a-e41c394572e4" // GPT type GUID of a partition created but not yet zeroed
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
	MDMemberStateMissing   = "missing"
	MDMemberStateIdleSpare = "idle-spare"
	MDArrayStateActive     = "active"
	MDArrayStateClean      = "clean"
	MDArrayStateBroken     = "broken" // md's word for an array that lost the last copy of a mirror
)

// ControllerTransportPCIe is the transport sysfs reports for an NVMe controller on the local PCIe bus.
const ControllerTransportPCIe = "pcie"

// blkidVerdict classifies one bounded `blkid -o export -p` run.
type blkidVerdict int

const (
	blkidTagsFound blkidVerdict = iota
	blkidNothingFound
	blkidFailed
)

// blockIdentity is what `blkid -o export -p` established for one device.
type blockIdentity struct {
	fsUUID         string
	partitionUUID  string
	partitionLabel string
	partitionType  string
	verdict        blkidVerdict
}

func probeBlockIdentity(ctx context.Context, devicePath string) blockIdentity {
	if ctx.Err() != nil {
		return blockIdentity{verdict: blkidFailed}
	}
	probeCtx, cancel := context.WithTimeout(ctx, blkidProbeTimeout)
	defer cancel()

	type probeResult struct {
		output []byte
		err    error
	}
	results := make(chan probeResult, 1)
	go func() {
		cmd := exec.CommandContext(probeCtx, "blkid", "-o", "export", "-p", devicePath) //nolint:gosec // path is /dev/<Base(name)>
		output, err := cmd.CombinedOutput()
		results <- probeResult{output: output, err: err}
	}()

	var result probeResult
	select {
	case result = <-results:
	case <-probeCtx.Done():
		return blockIdentity{verdict: blkidFailed}
	}
	if result.err == nil {
		return blockIdentity{
			fsUUID:         findKeyValue(result.output, FSUUID),
			partitionUUID:  findKeyValue(result.output, PARTUUID),
			partitionLabel: findKeyValue(result.output, PARTNAME),
			partitionType:  findKeyValue(result.output, PARTTYPE),
			verdict:        blkidTagsFound,
		}
	}
	var exitErr *exec.ExitError
	if errors.As(result.err, &exitErr) && exitErr.ExitCode() == blkidExitNotFound {
		return blockIdentity{verdict: blkidNothingFound}
	}

	return blockIdentity{verdict: blkidFailed}
}

// scanState is the bookkeeping of one device scan (ProcessAllDevices or
// ProcessDependencies): which devices were already emitted, and the primary
// GPT region each parent disk read back (nil when it did not). The GPT
// sentinel is probed once per parent per scan, so a hung disk costs one probe
// timeout for all of its partitions instead of one each, and never carries
// over to the next scan — the disk may be back.
type scanState struct {
	processed         map[string]struct{}
	gptRegionByParent map[string][]byte
}

func newScanState() *scanState {
	return &scanState{
		processed:         make(map[string]struct{}),
		gptRegionByParent: make(map[string][]byte),
	}
}

// parentGPTReadable reports whether parentName's primary GPT region could be
// read off the media this scan (memoized per scan).
func (scan *scanState) parentGPTReadable(ctx context.Context, parentName string) bool {
	region, probed := scan.gptRegionByParent[parentName]
	if probed {
		return region != nil
	}
	region, err := readMediaRegion(ctx, filepath.Join("/dev", filepath.Base(parentName)), 0, gptProbeSize)
	if err != nil {
		region = nil
	}
	scan.gptRegionByParent[parentName] = region

	return region != nil
}

// probeIdentity establishes the blkid-derived identity of the device at
// devicePath and whether that identity is unknown this scan (the
// DeviceInfo.MediaUnreadable verdict), given its type, transport and physical
// parent (see resolvePhysicalParent).
//
// The verdict is decided per device class, because "blkid reported nothing"
// and "blkid failed" have no fixed meaning:
//   - a local partition's PARTUUID/PARTNAME come from the parent disk's GPT
//     (libblkid opens the whole disk for them) and its MDUUID from the body,
//     so the parent's primary GPT is read first: if that fails the identity is
//     unknown whatever the body says — and libblkid would still exit 0 with
//     UUID= but no PART_ENTRY_UUID when only the GPT sectors fail — so blkid is
//     not run at all, sparing the budget on a dead disk. Otherwise anything
//     short of tags is unknown: the partition is listed in a GPT that read
//     back, so libblkid always reports its PART_ENTRY_* tags, and an empty
//     report means the probe aborted on an I/O error at one of the offsets it
//     reads (out to 4 MiB in and 1 MiB before the end) — libblkid exits 2 for
//     that exactly as for no signature (lowprobe_device, misc-utils/blkid.c).
//     The exception is a partition whose GPT entry is CREATING, named from that
//     entry in the GPT region read above, with no MDUUID (partitionTableIdentity).
//   - a remote NVMe-oF namespace's MDUUID is blkid's UUID= off the body (its
//     PartitionUUID is the sysfs nguid, always known) and a blank one reports
//     nothing, so a failed blkid is unknown and an empty report is trusted as
//     blank only after the MD superblock region reads back without MD magic:
//     magic there contradicts blkid, whose v0.90/v1.0 tail probes run first
//     and abort it on an I/O error.
//   - everything else (MD arrays: MDUUID from sysfs; whole local disks: GPT read
//     by goparted; loop, dm, optical, ...) is identified from sysfs, so blkid's
//     tags are informational and its failures — an inactive array reads EIO, a
//     drive without a medium ENOMEDIUM — must not raise the flag.
func (scan *scanState) probeIdentity(ctx context.Context, devicePath string, deviceType string, deviceTransport string, parentName string) (blockIdentity, bool) {
	remote := deviceTransport == TransportNVMEoF

	// local partition with unreadable parent
	if !remote && deviceType == TypePartition && !scan.parentGPTReadable(ctx, parentName) {
		return blockIdentity{}, true
	}

	// local disk whose GPT did not read this scan: blkid on it would only wait out its own timeout
	gptRegion, gptProbed := scan.gptRegionByParent[filepath.Base(devicePath)]
	if !remote && deviceType == TypeDisk && gptProbed && gptRegion == nil {
		return blockIdentity{verdict: blkidFailed}, false
	}

	// local disk, md raid, dm, etc
	identity := probeBlockIdentity(ctx, devicePath)
	if !remote && deviceType != TypePartition {
		return identity, false
	}

	// local partition with no tags: one being zeroed names itself from its GPT entry
	if !remote && identity.verdict != blkidTagsFound {
		tableIdentity, found := partitionTableIdentity(scan.gptRegionByParent[parentName], filepath.Base(devicePath))
		if found {
			return tableIdentity, false
		}
	}

	// local and remote partitions if read or failed
	if identity.verdict != blkidNothingFound {
		return identity, identity.verdict == blkidFailed
	}

	// local partition in a readable GPT: nothing found is a probe aborted on an I/O error
	if !remote {
		return identity, true
	}

	// remote namespace: blank only if the MD superblock region reads back without MD magic
	region, err := readMediaRegion(ctx, devicePath, mdSuperblockOffset, mdSuperblockProbeSize)

	return identity, err != nil || hasMDSuperblockMagic(region)
}

// partitionTableIdentity returns the partition UUID, label and type of
// partitionName from its entry in gptRegion, the start of the parent that the
// scan read off the media, when that entry is CREATING: blkid on a partition
// waits behind its zero writes and times out. Parsing the scan's own read adds
// no device I/O, so a drive that slowed since cannot stall the scan here. The
// entry must start where sysfs says the partition starts, and the table's
// checksums must hold.
//
// The header sits one logical block in, so the block size comes from the
// region, not from sysfs, whose queue attributes wait out a queue freeze. 4096
// goes first, so a header that an earlier 512 format left at byte 512 of a 4096
// drive is never parsed; byte 4096 of a 512 drive lies inside its entry array.
func partitionTableIdentity(gptRegion []byte, partitionName string) (blockIdentity, bool) {
	partitionStart, err := strconv.ParseUint(readSysfsFile(filepath.Join(SysfsClassPath, partitionName, "start")), 10, 64)
	if err != nil {
		return blockIdentity{}, false
	}
	for _, logicalBlockSize := range []uint64{4096, sysfsSectorBytes} {
		table, err := gpt.Read(mediaRegionFile{bytes.NewReader(gptRegion)}, int(logicalBlockSize), int(logicalBlockSize)) //nolint:gosec // 512 or 4096
		if err != nil {
			continue
		}
		for _, entry := range table.Partitions {
			if entry.Start*(logicalBlockSize/sysfsSectorBytes) == partitionStart && strings.EqualFold(string(entry.Type), CreatingPartitionType) {
				return blockIdentity{partitionUUID: strings.ToLower(entry.GUID), partitionLabel: entry.Name, partitionType: CreatingPartitionType, verdict: blkidTagsFound}, true
			}
		}

		return blockIdentity{}, false
	}

	return blockIdentity{}, false
}

// mediaRegionFile hands bytes read off the media to go-diskfs's GPT parser,
// which reads them with ReadAt only.
type mediaRegionFile struct{ *bytes.Reader }

func (mediaRegionFile) Stat() (fs.FileInfo, error) { return nil, errors.ErrUnsupported }

func (mediaRegionFile) Close() error { return nil }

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

// columnForSlot maps a member's raw RAID slot to its 1-based mirror column
// [1, stripeWidth], given the array's role count (raidDisks) and copies-per-column
// from decodeRAID10. RAID1 callers pass copies == raidDisks, so every in-range slot
// lands in column 1. Returns -1 (fail closed) when the geometry is invalid
// (ok==false or copies < 1), the slot is unpositioned (< 0), or the slot is outside
// the array's role space (>= raidDisks). The copies < 1 guard prevents a divide by zero.
func columnForSlot(slot, raidDisks, copies int, ok bool) int { //nolint:revive // ok is decodeRAID10's validity gate, not a mode switch; fail-closed geometry requires it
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

// IsCreating reports whether the media marks the partition as created but not
// yet zeroed. An unknown type (blkid failed or printed none) is not creating.
func (di *DeviceInfo) IsCreating() bool {
	return strings.EqualFold(di.PartitionType, CreatingPartitionType)
}

// IsZeroed reports whether the media positively marks the partition as
// zeroed: a known type other than CREATING. It is not the complement of
// IsCreating: an unknown type is neither, so a decision that makes a
// partition usable (recorded ready, exported, added) must ask this one, and
// a read that failed cannot make a partition that may still be half zeroed
// look ready.
func (di *DeviceInfo) IsZeroed() bool {
	return di.PartitionType != "" && !di.IsCreating()
}

// HasOnlyPCIeControllers reports whether a whole NVMe disk is a local drive: a
// namespace reached over a network (another system's, or one MeshStor imported)
// has a non-PCIe controller. No controller found, or an unreadable one, is not local.
func HasOnlyPCIeControllers(device DeviceInfo) bool {
	if len(device.ControllerTransports) == 0 {
		return false
	}

	return !slices.ContainsFunc(device.ControllerTransports, func(transport string) bool {
		return transport != ControllerTransportPCIe
	})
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

// mdFeatureCutCatchUp is the feature-map bit of a catch-up cut short.
const mdFeatureCutCatchUp = 0x80

type MDSuperblock struct {
	Events         int // the events counter as printed; 0 never ran, EventsNone no superblock, EventsUnknown an absent or non-decimal line
	RecoveryOffset bool
	FeatureMap     uint64 // the superblock feature bits; 0x80 marks a rebuild cut short
	BadBlockLog    bool   // the superblock carries a bad-block log
	Role           string
	ArrayState     string // the first word of Array State: one char per role, A active, R replacing, . missing
	RaidDisks      int
	Copies         int
}

const (
	ColumnNone    = -1
	EventsUnknown = -1
	EventsNone    = -2
)

// IsEmpty reports a member with no data on it: no superblock on the media, or
// one that never ran. An unknown counter is neither and never reads as fresh.
func (superblock MDSuperblock) IsEmpty() bool {
	return superblock.Events == 0 || superblock.Events == EventsNone
}

// ExamineMDSuperblock reads the member's superblock with `mdadm --examine` and
// returns the events counter, the recovery offset and the device role from
// that one reading. The reading is memoized on the DeviceInfo; a failed read
// memoizes nothing, so the next call retries. An mdadm that does not finish
// within examineTimeout (a drive that does not answer) is an unreadable
// superblock.
//
// mdadm --examine cannot be trusted to tell "blank" from "unreadable": its
// Examine.c calls guess_super(), which invokes every load_super with devname
// NULL — muting the "Cannot read superblock" diagnostics — and prints the one
// "No md superblock detected" message whenever no supertype loads. Worse,
// load_super1's guess loop tries minor version 0 (superblock at the device
// tail) FIRST and aborts the whole v1 probe on a read error there ("case 1:
// return 1 /* bad device */"), before minor version 2 (4 KiB in) is even
// attempted. So a member with an intact v1.2 superblock, on a path that
// returned an I/O error to mdadm's read of its tail or head, is reported
// exactly like a blank device. Trusting that verdict excludes the member from
// --assemble or hands it to `mdadm --add` as a blank spare, which overwrites
// its superblock — a data-loss path.
//
// Therefore the "No md superblock" verdict is only accepted as Empty after an
// independent O_DIRECT read of the v1.2 superblock region succeeds AND shows
// no MD magic. A failed read means Unknown (ErrSuperblockUnreadable); a read
// that finds MD magic means Unknown (ErrSuperblockMagicPresent) — mdadm's
// verdict is contradicted by the media, and only a human (or a successful
// later --examine) can settle it. The probe certifies the 4 KiB region only:
// it does not re-validate the superblock, and it says nothing about v0.90 or
// v1.0/1.1 layouts, which MeshStor never creates.
func (di *DeviceInfo) ExamineMDSuperblock(ctx context.Context) (MDSuperblock, error) {
	if di.mdSuperblock != nil {
		return *di.mdSuperblock, nil
	}
	unknown := MDSuperblock{Events: EventsUnknown}

	devicePath := filepath.Join("/dev", filepath.Base(di.Name))
	// A child stuck in a D-state read outlives its SIGKILL (Wait blocks until the
	// I/O ends), so at the bound the call returns and leaves the wait behind.
	examineCtx, cancel := context.WithTimeout(ctx, examineTimeout)
	defer cancel()
	type examineResult struct {
		output []byte
		err    error
	}
	results := make(chan examineResult, 1)
	go func() {
		cmd := exec.CommandContext(examineCtx, "mdadm", "--examine", devicePath) //nolint:gosec // it should be safe with filepath.Base
		output, err := cmd.CombinedOutput()
		results <- examineResult{output: output, err: err}
	}()
	var result examineResult
	select {
	case result = <-results:
	case <-examineCtx.Done():
		return unknown, fmt.Errorf("%w: mdadm --examine %s did not finish: %w", ErrSuperblockUnreadable, devicePath, examineCtx.Err())
	}
	output, err := result.output, result.err
	if err == nil {
		superblock := parseMDExamine(output)
		di.mdSuperblock = &superblock

		return superblock, nil
	}

	var exitErr *exec.ExitError
	noSuperblockMsg := fmt.Sprintf("mdadm: No md superblock detected on %s.", devicePath)
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 || !strings.Contains(string(output), noSuperblockMsg) {
		return unknown, err
	}

	region, probeErr := readMediaRegion(ctx, devicePath, mdSuperblockOffset, mdSuperblockProbeSize)
	if probeErr != nil {
		return unknown, fmt.Errorf("%w: %w", ErrSuperblockUnreadable, probeErr)
	}
	if hasMDSuperblockMagic(region) {
		return unknown, fmt.Errorf("%w: %s", ErrSuperblockMagicPresent, devicePath)
	}
	di.mdSuperblock = &MDSuperblock{Events: EventsNone}

	return *di.mdSuperblock, nil
}

func parseMDExamine(examineOutput []byte) MDSuperblock {
	superblock := MDSuperblock{Events: EventsUnknown}
	var level, layout string
	for line := range strings.SplitSeq(string(examineOutput), "\n") {
		key, value, found := strings.Cut(line, ":")
		if !found {
			continue
		}
		value = strings.TrimSpace(value)
		switch strings.TrimSpace(key) {
		case "Events":
			events, atoiErr := strconv.Atoi(value)
			if atoiErr == nil && events >= 0 {
				superblock.Events = events
			}
		case "Recovery Offset":
			superblock.RecoveryOffset = true
		case "Feature Map":
			superblock.FeatureMap, _ = strconv.ParseUint(value, 0, 64)
		case "Bad Block Log":
			superblock.BadBlockLog = true
		case "Device Role":
			superblock.Role = value
		case "Array State":
			superblock.ArrayState, _, _ = strings.Cut(value, " ")
		case "Raid Level":
			level = value
		case "Raid Devices":
			superblock.RaidDisks, _ = strconv.Atoi(value)
		case "Layout":
			layout = value
		default:
		}
	}
	// the mirror depth columnForSlot divides by: raid1 mirrors every device,
	// raid10 only in the near=N layout (far and offset do not stripe that way)
	switch level {
	case "raid1":
		superblock.Copies = superblock.RaidDisks
	case "raid10":
		near, found := strings.CutPrefix(layout, "near=")
		copies, err := strconv.Atoi(near)
		if found && err == nil {
			superblock.Copies = copies
		}
	default:
	}

	return superblock
}

// GetSuperblockColumn returns the 1-based mirror column the
// superblock's Device Role places the member in under the spec's geometry, or
// ColumnNone: a blank device, a spare, a Journal, a role outside the array, or
// a superblock of another geometry, whose role is only meaningful under that
// geometry. A complete replacement is a full copy of its column and maps like an
// active member.
func (superblock MDSuperblock) GetSuperblockColumn(raidDisks, copies int) int {
	slot := superblock.GetSuperblockSlot()
	if slot < 0 || superblock.RaidDisks != raidDisks || superblock.Copies != copies {
		return ColumnNone
	}

	return columnForSlot(slot, raidDisks, copies, true)
}

// GetSuperblockSlot returns the raid slot an "Active device N" or "Replacement
// device N" role names, or -1 for a spare, faulty or journal role and a blank
// device.
func (superblock MDSuperblock) GetSuperblockSlot() int {
	number, found := strings.CutPrefix(superblock.Role, "Active device ")
	if !found {
		number, found = strings.CutPrefix(superblock.Role, "Replacement device ")
	}
	slot, err := strconv.Atoi(number)
	if !found || err != nil || slot < 0 {
		return -1
	}

	return slot
}

// LastOfColumn reports whether this copy is the only whole copy of its mirror
// column by its own Array State (facts F2, F12; a completed replacement reads
// as an active role, F14; a copy reading A or R in its own role is whole, F13).
// It returns (last, decided); decided is false for a reading the rule cannot
// judge, and callers then hold.
func (superblock MDSuperblock) LastOfColumn() (bool, bool) {
	slot := superblock.GetSuperblockSlot()
	if slot < 0 || superblock.RecoveryOffset {
		return false, true
	}
	if superblock.Copies < 1 || len(superblock.ArrayState) != superblock.RaidDisks || slot >= superblock.RaidDisks || strings.Trim(superblock.ArrayState, "AR.") != "" {
		return false, false
	}
	if superblock.ArrayState[slot] == '.' {
		return false, false
	}
	for role := range len(superblock.ArrayState) {
		if role != slot && role/superblock.Copies == slot/superblock.Copies && superblock.ArrayState[role] != '.' {
			return false, true
		}
	}

	return true, true
}

// hasMDSuperblockMagic reports whether region (the bytes at the v1.2
// superblock offset) starts with MD_SB_MAGIC. A region shorter than the magic
// cannot hold a superblock.
func hasMDSuperblockMagic(region []byte) bool {
	if len(region) < 4 { //nolint:mnd // width of the magic field
		return false
	}

	return binary.LittleEndian.Uint32(region[:4]) == mdSuperblockMagic
}

// GetXFSUUID returns the UUID of the XFS filesystem whose primary superblock
// starts the device at devicePath, read off the media, or "" when there is
// none. A superblock still flagged sb_inprogress counts as none: mkfs.xfs
// clears the flag last and the kernel refuses to mount until it does, so such a
// filesystem never held data. A failed read is an error, never "".
func GetXFSUUID(ctx context.Context, devicePath string) (string, error) {
	region, err := readMediaRegion(ctx, devicePath, 0, mediaProbeAlignment)
	if err != nil {
		return "", err
	}
	if len(region) <= xfsInProgressOffset || string(region[:len(xfsSuperblockMagic)]) != xfsSuperblockMagic || region[xfsInProgressOffset] != 0 {
		return "", nil
	}

	return uuid.UUID(region[xfsUUIDOffset : xfsUUIDOffset+len(uuid.UUID{})]).String(), nil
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
//
// It always re-reads the media: the caller is about to `mdadm --add` the
// member, and zeroAndPinPartition wipes the superblock before re-adding the same
// DeviceInfo value, so a memoized reading may predate the wipe.
func (di *DeviceInfo) IsIncompleteReplacement(ctx context.Context) bool {
	di.mdSuperblock = nil
	superblock, err := di.ExamineMDSuperblock(ctx)
	if err != nil {
		return false
	}

	return superblock.IsIncompleteReplacement()
}

// IsIncompleteReplacement reports a reading that records a replacement role
// with a recovery offset still outstanding. Callers that already hold a
// superblock use this directly; DeviceInfo.IsIncompleteReplacement re-reads the
// media first and documents when that matters.
func (superblock MDSuperblock) IsIncompleteReplacement() bool {
	return superblock.RecoveryOffset && strings.Contains(strings.ToLower(superblock.Role), "replacement")
}

// RereadMDSuperblock drops the memoized reading and examines the media again,
// for a reading taken after a stop, which the memo may predate.
func (di *DeviceInfo) RereadMDSuperblock(ctx context.Context) (MDSuperblock, error) {
	di.mdSuperblock = nil

	return di.ExamineMDSuperblock(ctx)
}

// IsFull reports a reading that has run (events above 0), names a raid slot and
// records no recovery offset: the member holds a complete copy.
func (superblock MDSuperblock) IsFull() bool {
	return superblock.Events > 0 && superblock.GetSuperblockSlot() >= 0 && !superblock.RecoveryOffset
}

// IsCutCatchUp reports a recovery offset with feature bit 0x80 set: a member
// whose catch-up was cut short, not one on its first rebuild.
func (superblock MDSuperblock) IsCutCatchUp() bool {
	return superblock.RecoveryOffset && superblock.FeatureMap&mdFeatureCutCatchUp != 0
}

// IsCutFirstRebuild reports an active slot with a recovery offset and feature
// bit 0x80 clear: a copy into an empty slot that stopped before its end. md
// keeps no saved slot for such a member and may resume it at that offset.
func (superblock MDSuperblock) IsCutFirstRebuild() bool {
	return superblock.Events > 0 && strings.HasPrefix(superblock.Role, "Active device ") && superblock.RecoveryOffset && !superblock.IsCutCatchUp()
}
