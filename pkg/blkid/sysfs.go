// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package blkid

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"unsafe"
)

// Values are taken from util-linux blkdev_scsi_type_to_name constant.
// https://github.com/util-linux/util-linux/blob/v2.41/lib/blkdev.c#L335-L375
var scsiTypeNames = map[int]string{ //nolint:gochecknoglobals // static lookup table
	0:   "disk",      // SCSI_TYPE_DISK
	1:   "tape",      // SCSI_TYPE_TAPE
	2:   "printer",   // SCSI_TYPE_PRINTER
	3:   "processor", // SCSI_TYPE_PROCESSOR
	4:   "worm",      // SCSI_TYPE_WORM
	5:   "rom",       // SCSI_TYPE_ROM
	6:   "scanner",   // SCSI_TYPE_SCANNER
	7:   "mo-disk",   // SCSI_TYPE_MOD
	8:   "changer",   // SCSI_TYPE_MEDIUM_CHANGER
	9:   "comm",      // SCSI_TYPE_COMM
	12:  "raid",      // SCSI_TYPE_RAID
	13:  "enclosure", // SCSI_TYPE_ENCLOSURE
	14:  "rbc",       // SCSI_TYPE_RBC
	17:  "osd",       // SCSI_TYPE_OSD
	127: "no-lun",    // SCSI_TYPE_NO_LUN
}

const (
	SysfsBlockPath = "/sys/block"
	SysfsClassPath = "/sys/class/block"
)

// readSysfsFile reads a sysfs file and returns its trimmed content.
// Returns an empty string if the file cannot be read.
func readSysfsFile(path string) string {
	data, err := os.ReadFile(path) //nolint:gosec // no user input
	if err != nil {
		return ""
	}

	return strings.ToLower(strings.TrimSpace(string(data)))
}

// getDeviceTransport returns the transport type of a block device.
// Thanks to util-linux lsblk(8) get_transport() code for inspiration.
// We intentionally skip SCSI host/path detection heuristics to keep it simple,
// but we will need to detect sata in future.
// https://github.com/util-linux/util-linux/blob/v2.41/misc-utils/lsblk.c#L503-L561
func getDeviceTransport(deviceName string) string {
	if strings.HasPrefix(deviceName, "nvme") {
		nvmeoFQualifiedName := getNVMEoFQualifiedName(deviceName)
		if strings.HasPrefix(nvmeoFQualifiedName, NVMEoFSubsystemPrefix) {
			return TransportNVMEoF
		}

		return TransportNVME
	}
	if strings.HasPrefix(deviceName, "vd") {
		return "virtio"
	}
	if strings.HasPrefix(deviceName, "mmcblk") {
		return "mmc"
	}

	return ""
}

// GetDeviceType returns the type of a block device.
// Thanks to util-linux lsblk(8) get_type() code for inspiration.
// https://github.com/util-linux/util-linux/blob/v2.41/misc-utils/lsblk.c#L447-L501
func GetDeviceType(deviceName string) string {
	// Partition check based on sysfs: existence of "partition" attribute.
	_, err := os.Stat(filepath.Join(SysfsClassPath, filepath.Base(deviceName), "partition"))
	if err == nil {
		return TypePartition
	}

	// DM devices (device-mapper): infer type from dm/uuid prefix.
	if strings.HasPrefix(deviceName, "dm-") {
		return getDMDeviceType(deviceName)
	}

	// Loop devices.
	if strings.HasPrefix(deviceName, TypeLoop) {
		return TypeLoop
	}

	// Linux MD/MS RAID devices: use md/level (or ms/level) if possible (e.g. "raid1").
	if IsMDArrayName(deviceName) {
		return getMDDeviceType(deviceName)
	}

	// Fallback: if SCSI type is available, map it to a human-readable string.
	// If not available or unmapped, default to "disk".
	return getSCSIDeviceType(deviceName)
}

func getDMDeviceType(deviceName string) string {
	dmUUID := readSysfsFile(filepath.Join(SysfsClassPath, filepath.Base(deviceName), "dm", "uuid"))
	if dmUUID == "" {
		return "dm"
	}

	prefix, _, found := strings.Cut(dmUUID, "-")
	if !found {
		prefix = dmUUID
	}
	// kpartx hack: remove partition number from "part*" prefix (e.g. "part1" -> "part")
	if len(prefix) >= 4 && strings.EqualFold(prefix[:4], "part") {
		prefix = TypePartition
	}
	if prefix != "" {
		return strings.ToLower(prefix)
	}

	return "dm"
}

func getMDDeviceType(deviceName string) string {
	mdLevel := readSysfsFile(filepath.Join(SysfsClassPath, filepath.Base(deviceName), MDSysfsSubdir(deviceName), "level"))
	if mdLevel != "" {
		return mdLevel
	}

	return "md"
}

func getSCSIDeviceType(deviceName string) string {
	scsiType := readSysfsFile(filepath.Join(SysfsClassPath, filepath.Base(deviceName), "device", "type"))
	x, err := strconv.Atoi(scsiType)
	if err != nil {
		return TypeDisk
	}

	if t := scsiTypeNames[x]; t != "" {
		return strings.ToLower(t)
	}

	return TypeDisk
}

func getDeviceSerial(deviceName string) string {
	data, err := os.ReadFile(filepath.Join(SysfsClassPath, filepath.Base(deviceName), "device", "serial")) //nolint:gosec // no user input
	if err != nil {
		return ""
	}

	// it is case sensitive, so we don't need to lower it (unlike readSysfsFile)
	return strings.TrimSpace(string(data))
}

func getDeviceMajMin(deviceName string) string {
	return readSysfsFile(filepath.Join(SysfsClassPath, filepath.Base(deviceName), "dev"))
}

func getNVMEoFNamespaceID(deviceName string) uint32 {
	nvmeoFNamespaceID, err := strconv.ParseUint(readSysfsFile(filepath.Join(SysfsClassPath, filepath.Base(deviceName), "nsid")), 10, 32)
	if err != nil {
		return 0
	}

	return uint32(nvmeoFNamespaceID)
}

func getNVMEoFGlobalID(deviceName string) string {
	return readSysfsFile(filepath.Join(SysfsClassPath, filepath.Base(deviceName), "nguid"))
}

func getNVMEoFQualifiedName(deviceName string) string {
	return readSysfsFile(filepath.Join(SysfsClassPath, filepath.Base(deviceName), "device", "subsysnqn"))
}

func isHidden(deviceName string) bool {
	_, err := os.Stat(filepath.Join("/dev", deviceName))
	if err != nil {
		return true
	}

	return readSysfsFile(filepath.Join(SysfsClassPath, filepath.Base(deviceName), "hidden")) == "1"
}

// resolvePhysicalParent determines the physical parent disk of a partition
// using the sysfs directory hierarchy. In sysfs, partition entries are nested
// under their parent disk (e.g. /sys/class/block/nvme0n1p4 symlinks to
// .../nvme0n1/nvme0n1p4), so resolving the symlink and taking the parent
// directory gives the actual disk device. Falls back to the caller-provided
// parentName if sysfs resolution fails (e.g. stub builds, missing symlinks).
func resolvePhysicalParent(deviceName string, fallbackParent string) string {
	realPath, err := filepath.EvalSymlinks(filepath.Join(SysfsClassPath, filepath.Base(deviceName)))
	if err != nil {
		return fallbackParent
	}

	parent := filepath.Base(filepath.Dir(realPath))
	if parent == "" || parent == "." || parent == "block" {
		return fallbackParent
	}

	return parent
}

// GetDeviceSize returns the device size in bytes read from sysfs, or 0 if
// the device is not present. The reported size is the usable capacity of
// the block device (e.g. the aggregate capacity exposed by an MD array).
// The sysfs "size" file reports the number of 512-byte sectors, regardless
// of the device's logical or physical sector size.
func GetDeviceSize(deviceName string) uint64 {
	sectorCount, err := strconv.ParseUint(readSysfsFile(filepath.Join(SysfsClassPath, filepath.Base(deviceName), "size")), 10, 64)
	if err != nil {
		return 0
	}

	const sysfsSectorBytes = 512

	return sectorCount * sysfsSectorBytes
}

// Thanks to util-linux lsblk(8) process_mq() code for inspiration.
// https://github.com/util-linux/util-linux/blob/v2.41/misc-utils/lsblk.c#L801-L816
func getDeviceMultiQueue(deviceName string) uint16 {
	entries, err := os.ReadDir(filepath.Join(SysfsClassPath, filepath.Base(deviceName), "mq"))
	if err != nil {
		return 0
	}

	multiQueue := uint16(0)
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		multiQueue++
	}

	return multiQueue
}

func getDeviceModel(deviceName string) string {
	data, err := os.ReadFile(filepath.Join(SysfsClassPath, filepath.Base(deviceName), "device", "model")) //nolint:gosec // no user input
	if err != nil {
		return ""
	}

	// it is case sensitive, so we don't need to lower it (unlike readSysfsFile)
	return strings.TrimSpace(string(data))
}

func GetDeviceLogicalSectorSize(deviceName string) uint16 {
	logicalSectorSize, err := strconv.ParseUint(readSysfsFile(filepath.Join(SysfsClassPath, filepath.Base(deviceName), "queue", "logical_block_size")), 10, 16)
	if err != nil {
		return 0
	}

	return uint16(logicalSectorSize)
}

// ProcessAllDevices probes all block devices in /sys/block and returns their information.
// Similar to process_all_devices() in lsblk.c.
// https://github.com/util-linux/util-linux/blob/v2.41/misc-utils/lsblk.c#L1934-L1990
func ProcessAllDevices(ctx context.Context) ([]DeviceInfo, error) {
	entries, err := os.ReadDir(SysfsBlockPath)
	if err != nil {
		return nil, fmt.Errorf("failed to read /sys/block: %w", err)
	}

	processed := make(map[string]struct{})
	devices := make([]DeviceInfo, 0, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		if _, ok := processed[name]; ok {
			continue
		}

		devices = append(devices, processDependencies(ctx, name, processed)...)
		if isHidden(name) {
			continue
		}

		_, isProcessed := processed[name]
		if isProcessed {
			continue
		}
		processed[name] = struct{}{}

		devices = append(devices, getDeviceInfo(ctx, name, ""))
	}

	return devices, nil
}

// ProcessDependencies returns a list of dependent device names (partitions and holders).
// Similar to process_dependencies() in lsblk.c.
// https://github.com/util-linux/util-linux/blob/v2.41/misc-utils/lsblk.c#L1682-L1778
func ProcessDependencies(ctx context.Context, parentName string) []DeviceInfo {
	return processDependencies(ctx, parentName, make(map[string]struct{}))
}

//nolint:revive // false positive
func processDependencies(ctx context.Context, parentName string, processed map[string]struct{}) []DeviceInfo {
	sysPath := filepath.Join(SysfsBlockPath, filepath.Base(parentName))
	deps := make([]DeviceInfo, 0)

	// 1. Process partitions
	entries, err := os.ReadDir(sysPath)
	if err != nil {
		return deps
	}

	for _, entry := range entries {
		subName := entry.Name()

		// We look for subdirectories that are partitions.
		if !entry.IsDir() {
			continue
		}

		// Check if it is a partition.
		_, err := os.Stat(filepath.Join(sysPath, subName, "partition"))
		if err != nil {
			continue
		}

		if isHidden(subName) {
			continue
		}

		_, isProcessed := processed[subName]
		if isProcessed {
			continue
		}
		processed[subName] = struct{}{}

		// Collect device information.
		deps = append(deps, getDeviceInfo(ctx, subName, parentName))
	}

	// 2. Process holders
	holders := GetDeviceHolders(parentName, false)
	for _, holder := range holders {
		_, isProcessed := processed[holder]
		if isProcessed {
			continue
		}
		processed[holder] = struct{}{}
		deps = append(deps, getDeviceInfo(ctx, holder, parentName))
	}

	// 3. Process dependencies
	dependencies := getDeviceDependencies(parentName, false)
	for _, dependency := range dependencies {
		_, isProcessed := processed[dependency]
		if isProcessed {
			continue
		}
		processed[dependency] = struct{}{}
		deps = append(deps, getDeviceInfo(ctx, dependency, parentName))
	}

	return deps
}

func getDeviceTransportAddress(deviceName string) string {
	address := readSysfsFile(filepath.Join(SysfsClassPath, filepath.Base(deviceName), "device", "address"))
	if address == "" {
		return ""
	}

	parts := strings.SplitSeq(address, ",")
	for part := range parts {
		address, found := strings.CutPrefix(part, "traddr=")
		if found {
			return strings.ToLower(address)
		}
	}

	return ""
}

func getMDDeviceUUID(ctx context.Context, mdDeviceName string) string {
	mdUUID := readSysfsFile(filepath.Join(SysfsClassPath, filepath.Base(mdDeviceName), MDSysfsSubdir(mdDeviceName), "uuid"))
	if mdUUID != "" && mdUUID != "00000000-0000-0000-0000-000000000000" {
		return mdUUID
	}

	mdDevicePath := filepath.Join("/dev", filepath.Base(mdDeviceName))
	cmd := exec.CommandContext(ctx, "mdadm", "--detail", "--export", mdDevicePath) //nolint:gosec // it should be safe with filepath.Base
	output, err := cmd.CombinedOutput()
	if err != nil {
		return "" // we intentionally ignore errors here
	}

	return NormalizeMDUUID(findKeyValue(output, "MD_UUID"))
}

// readMemberState computes one MD member's effective state from its sysfs
// dev-<member> directory. It returns "" when the member has no readable state
// attribute, MDMemberStateMissing when the backing "block" symlink is gone (the
// rdev was kicked but its dev-<member> directory lingers until mddev_unlock, or
// the bind-time link creation failed), and otherwise the kernel state string
// with a genuinely idle hot-spare (spare flag + slot=none) collapsed to
// MDMemberStateIdleSpare.
//
// The kernel marks all non-in_sync, non-faulty members "spare", but only those
// with slot=none are genuine idle hot-spares; a numeric slot means the member is
// rebuilding to fill that position. A replacement-flagged member is never a
// genuine idle hot-spare, even at slot=none: `mdadm --add` re-adds an
// interrupted relocation's abandoned replacement as "spare,replacement" with
// slot=none; collapsing it to idle-spare would hide the replacement flag, so
// FindIdleSpareMember would pick it as a `--replace --with` target (mdadm EEXIST
// spin) and IsUnsyncedReplacementMember would miss it.
func readMemberState(memberDir string) string {
	state := readSysfsFile(filepath.Join(memberDir, "state"))
	if state == "" {
		return ""
	}
	_, err := os.Stat(filepath.Join(memberDir, "block"))
	if err != nil {
		return MDMemberStateMissing
	}
	if !strings.Contains(state, "spare") {
		return state
	}
	if strings.Contains(state, "replacement") {
		return state
	}
	slot := readSysfsFile(filepath.Join(memberDir, "slot"))
	if slot == "none" {
		return MDMemberStateIdleSpare
	}

	return state
}

// memberSysfsDir returns the sysfs dev-<member> directory for deviceName as a
// member of its MD holder array, or "" if deviceName is an array itself or has
// no MD holder. Pure string construction shared by getMDDeviceState and
// getMDMemberSlot; locked by an exact-path unit test.
func memberSysfsDir(deviceName string, holders []string) string {
	if IsMDArrayName(deviceName) {
		return ""
	}

	mdDeviceName := ""
	for _, holder := range holders {
		if IsMDArrayName(holder) {
			mdDeviceName = holder
			break
		}
	}
	if mdDeviceName == "" {
		return ""
	}

	return filepath.Join(SysfsClassPath, filepath.Base(deviceName), "holders", mdDeviceName, MDSysfsSubdir(mdDeviceName), "dev-"+filepath.Base(deviceName))
}

// mdArrayGeometryFromDir reads an MD array's raid_disks and layout from the given
// sysfs md directory and returns (raidDisks, copies, ok). It fails closed
// (0, 0, false) when either attribute is unreadable or reshaping — the kernel then
// prints "N (M)", which strconv.Atoi rejects. RAID1 reports layout == 0 and is a
// single mirror column (copies == raidDisks). Otherwise copies/validity come from
// decodeRAID10; a legacy-far or copies==0 layout fails closed.
func mdArrayGeometryFromDir(mdDir string) (int, int, bool) {
	raidDisks, err := strconv.Atoi(readSysfsFile(filepath.Join(mdDir, "raid_disks")))
	if err != nil {
		return 0, 0, false
	}

	layout, err := strconv.Atoi(readSysfsFile(filepath.Join(mdDir, "layout")))
	if err != nil {
		return 0, 0, false
	}

	if layout == 0 { // RAID1: whole array is one mirror column
		return raidDisks, raidDisks, true
	}

	copies, ok := decodeRAID10(layout)
	if !ok {
		return 0, 0, false
	}

	return raidDisks, copies, true
}

func getMDDeviceState(deviceName string, holders []string) string {
	if IsMDArrayName(deviceName) {
		return readSysfsFile(filepath.Join(SysfsClassPath, filepath.Base(deviceName), MDSysfsSubdir(deviceName), "array_state"))
	}

	memberDir := memberSysfsDir(deviceName, holders)
	if memberDir == "" {
		return ""
	}

	return readMemberState(memberDir)
}

// getMDMemberSlot returns deviceName's slot within its MD holder array, or -1
// when it has no positioned slot (array itself, no MD holder, or absent/none
// slot). Path-builder paralleling getMDDeviceState.
func getMDMemberSlot(deviceName string, holders []string) int {
	memberDir := memberSysfsDir(deviceName, holders)
	if memberDir == "" {
		return -1
	}

	slot, err := strconv.Atoi(readSysfsFile(filepath.Join(memberDir, "slot")))
	if err != nil {
		return -1
	}

	return slot
}

// getMDMemberStripe returns deviceName's 1-based mirror column within its MD holder
// array, or -1 when it has no positioned column (array itself, no MD holder, or an
// unreadable/reshaping/legacy layout). Reads the member's raw slot and the holder
// array's raid_disks/layout, then applies stripeForSlot. Parallels getMDMemberSlot.
func getMDMemberStripe(deviceName string, holders []string) int {
	memberDir := memberSysfsDir(deviceName, holders)
	if memberDir == "" {
		return -1
	}

	slot, err := strconv.Atoi(readSysfsFile(filepath.Join(memberDir, "slot")))
	if err != nil {
		return -1
	}

	raidDisks, copies, ok := mdArrayGeometryFromDir(filepath.Dir(memberDir))

	return stripeForSlot(slot, raidDisks, copies, ok)
}

func getMDDeviceAction(mdDeviceName string) string {
	return readSysfsFile(filepath.Join(SysfsClassPath, filepath.Base(mdDeviceName), MDSysfsSubdir(mdDeviceName), "sync_action"))
}

func getMDDeviceMembers(mdDeviceName string) map[string]string {
	mdMembers := make(map[string]string)
	subdir := MDSysfsSubdir(mdDeviceName)
	entries, err := os.ReadDir(filepath.Join(SysfsClassPath, filepath.Base(mdDeviceName), subdir))
	if err != nil {
		return mdMembers
	}
	for _, entry := range entries {
		if !entry.IsDir() || !strings.HasPrefix(entry.Name(), "dev-") {
			continue
		}
		memberDir := filepath.Join(SysfsClassPath, filepath.Base(mdDeviceName), subdir, entry.Name())
		mdMemberState := readMemberState(memberDir)
		if mdMemberState == "" {
			continue
		}
		mdMembers[strings.TrimPrefix(entry.Name(), "dev-")] = mdMemberState
	}

	return mdMembers
}

// readSymlinkDir reads a sysfs directory and returns the names of symlink entries,
// optionally filtering out hidden devices.
//
//nolint:revive // yes, includeHidden is control flag
func readSymlinkDir(dirPath string, includeHidden bool) []string {
	entries, err := os.ReadDir(dirPath)
	if err != nil {
		return []string{}
	}

	names := make([]string, 0)
	for _, entry := range entries {
		if entry.Type()&os.ModeSymlink == 0 {
			continue
		}
		if !includeHidden && isHidden(entry.Name()) {
			continue
		}
		names = append(names, entry.Name())
	}

	return names
}

//nolint:revive // yes, includeHidden is control flag
func GetDeviceHolders(deviceName string, includeHidden bool) []string {
	return readSymlinkDir(filepath.Join(SysfsClassPath, filepath.Base(deviceName), "holders"), includeHidden)
}

//nolint:revive // yes, includeHidden is control flag
func getDeviceDependencies(deviceName string, includeHidden bool) []string {
	return readSymlinkDir(filepath.Join(SysfsClassPath, filepath.Base(deviceName), "slaves"), includeHidden)
}

// Run blkid -o export -p <device> to get the device information.
// parses result into DeviceInfo.
//
//nolint:funlen // it is just long, not complex
func getDeviceInfo(ctx context.Context, deviceName string, parentName string) DeviceInfo {
	var fsUUID string
	var mdUUID string
	var partitionUUID string
	var partitionLabel string

	devicePath := filepath.Join("/dev", filepath.Base(deviceName))
	cmd := exec.CommandContext(ctx, "blkid", "-o", "export", "-p", devicePath) //nolint:gosec // it should be safe with filepath.Base
	output, err := cmd.CombinedOutput()
	if err == nil { // we intentionally ignore errors here
		fsUUID = findKeyValue(output, FSUUID)
		partitionUUID = findKeyValue(output, PARTUUID)
		partitionLabel = findKeyValue(output, PARTNAME)
	}

	mdMembers := make(map[string]string)
	mdAction := ""
	mdRaidDisks := 0
	mdCopies := 0
	deviceType := GetDeviceType(deviceName)
	deviceTransport := getDeviceTransport(deviceName)
	if deviceTransport == TransportNVMEoF { //nolint:gocritic // it is intentionally if-else for readability
		// remote NVMe-oF device has no PART_ENTRY_UUID in blkid output
		// /dev/nvme2n1: UUID="77777801-3f1b-437d-a954-8235423f6c49"
		// /sys/class/block/nvme2n1/nguid:77777701-f7ff-437d-a954-8235423f6c49
		partitionUUID = getNVMEoFGlobalID(deviceName)
		mdUUID = fsUUID
		fsUUID = ""
	} else if deviceType == TypeMD || deviceType == TypeMD0 || deviceType == TypeMD1 || deviceType == TypeMD10 {
		// md device has no PART_ENTRY_UUID in blkid output
		// /dev/md101: UUID="77777901-3f1b-437d-a954-8235423f6c49"
		// /sys/class/block/md101/md/uuid:77777801-3f1b-437d-a954-8235423f6c49
		partitionUUID = ""
		mdUUID = getMDDeviceUUID(ctx, deviceName)
		// fsUUID = fsUUID
		mdMembers = getMDDeviceMembers(deviceName)
		mdAction = getMDDeviceAction(deviceName)
		mdRaidDisks, mdCopies, _ = mdArrayGeometryFromDir(filepath.Join(SysfsClassPath, filepath.Base(deviceName), MDSysfsSubdir(deviceName)))
	} else {
		// regular partition
		// /dev/nvme1n1p1: UUID="77777801-3f1b-437d-a954-8235423f6c49" PART_ENTRY_UUID="77777701-f9ea-437d-a954-8235423f6c49"
		// /sys/class/block/nvme1n1p1/uevent:PARTUUID=77777701-f9ea-437d-a954-8235423f6c49
		// partitionUUID = partitionUUID
		mdUUID = fsUUID
		fsUUID = ""
	}
	holders := GetDeviceHolders(deviceName, false)

	return DeviceInfo{
		Name:                   deviceName,
		ParentName:             resolvePhysicalParent(deviceName, parentName),
		FSUUID:                 fsUUID,
		MDUUID:                 mdUUID,
		PartitionUUID:          partitionUUID,
		PartitionLabel:         partitionLabel,
		DeviceTransport:        deviceTransport,
		DeviceType:             deviceType,
		MDMembers:              mdMembers,
		Holders:                holders,
		Slot:                   getMDMemberSlot(deviceName, holders),
		Stripe:                 getMDMemberStripe(deviceName, holders),
		MDRaidDisks:            mdRaidDisks,
		MDCopies:               mdCopies,
		Size:                   GetDeviceSize(deviceName),
		Model:                  getDeviceModel(deviceName),
		Serial:                 getDeviceSerial(deviceName),
		MajMin:                 getDeviceMajMin(deviceName), // we use sysfs for MajMin because PART_ENTRY_DISK returns parent MajMin
		MultiQueue:             getDeviceMultiQueue(deviceName),
		NVMEoFNamespaceID:      getNVMEoFNamespaceID(deviceName),
		NVMEoFQualifiedName:    getNVMEoFQualifiedName(deviceName),
		MDState:                getMDDeviceState(deviceName, holders),
		MDAction:               mdAction,
		DeviceTransportAddress: getDeviceTransportAddress(deviceName),
		LogicalSectorSize:      GetDeviceLogicalSectorSize(deviceName),
		mdEventsCounter:        MDEventsCounterUnknown,
	}
}

// readMDSuperblockRegion reads mdSuperblockProbeSize bytes at
// mdSuperblockOffset (the MD v1.2 superblock) from devicePath straight off the
// media — O_DIRECT, like mdadm's own dev_open, so a page-cache hit cannot mask
// a dead path — and returns them (short at end of device) or the I/O error.
// It exists because `mdadm --examine` reports an unreadable superblock with
// the same "No md superblock detected" message it uses for a blank device;
// see GetMDEventsCounter.
//
// The read runs in its own goroutine, bounded by ctx and
// mdSuperblockProbeTimeout: a read stuck in the block layer cannot be
// interrupted, only abandoned, so on expiry the caller gets the context error
// and the goroutine finishes (or fails) on its own later. Block devices always
// accept O_DIRECT; filesystems that reject it (EINVAL, e.g. tmpfs before Linux
// 6.6) fall back to a buffered read so the unit tests run anywhere.
func readMDSuperblockRegion(ctx context.Context, devicePath string) ([]byte, error) {
	err := ctx.Err()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, mdSuperblockProbeTimeout)
	defer cancel()

	type probeResult struct {
		region []byte
		err    error
	}
	results := make(chan probeResult, 1)
	go func() {
		file, openErr := os.OpenFile(devicePath, os.O_RDONLY|syscall.O_DIRECT, 0) //nolint:gosec // path is /dev/<Base(name)>
		if errors.Is(openErr, syscall.EINVAL) {
			file, openErr = os.OpenFile(devicePath, os.O_RDONLY, 0) //nolint:gosec // path is /dev/<Base(name)>
		}
		if openErr != nil {
			results <- probeResult{err: openErr}

			return
		}
		defer file.Close() //nolint:errcheck // read-only probe

		// O_DIRECT needs a block-aligned buffer: over-allocate and slice to alignment.
		raw := make([]byte, 2*mdSuperblockProbeSize)                                                  //nolint:mnd // one extra block guarantees an aligned window
		offset := mdSuperblockProbeSize - int(uintptr(unsafe.Pointer(&raw[0]))%mdSuperblockProbeSize) //nolint:gosec // pointer arithmetic only for alignment
		region := raw[offset : offset+mdSuperblockProbeSize]
		read, readErr := file.ReadAt(region, mdSuperblockOffset)
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			results <- probeResult{err: readErr}

			return
		}
		results <- probeResult{region: region[:read]}
	}()

	select {
	case result := <-results:
		return result.region, result.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}
