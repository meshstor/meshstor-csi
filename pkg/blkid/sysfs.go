// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package blkid

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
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

	// Linux MD RAID devices: use md/level if possible (e.g. "raid1").
	if strings.HasPrefix(deviceName, "md") {
		return getMDDeviceType(deviceName)
	}

	// Fallback: if SCSI type is available, map it to a human-readable string.
	// If not available or unmapped, default to "disk".
	return getSCSIDeviceType(deviceName)
}

func getDMDeviceType(deviceName string) string {
	dmUUIDBytes, err := os.ReadFile(filepath.Join(SysfsClassPath, filepath.Base(deviceName), "dm", "uuid"))
	if err != nil {
		// No UUID or error - just mark it as DM device.
		return "dm"
	}

	dmUUID := strings.TrimSpace(string(dmUUIDBytes))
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
	mdLevelBytes, err := os.ReadFile(filepath.Join(SysfsClassPath, filepath.Base(deviceName), "md", "level"))
	if err == nil {
		mdLevel := strings.TrimSpace(string(mdLevelBytes))
		if mdLevel != "" {
			return strings.ToLower(mdLevel)
		}
	}

	return "md"
}

func getSCSIDeviceType(deviceName string) string {
	scsiTypeBytes, err := os.ReadFile(filepath.Join(SysfsClassPath, filepath.Base(deviceName), "device", "type"))
	if err != nil {
		return TypeDisk
	}

	x, err := strconv.Atoi(strings.TrimSpace(string(scsiTypeBytes)))
	if err != nil {
		return TypeDisk
	}

	if t := scsiTypeNames[x]; t != "" {
		return strings.ToLower(t)
	}

	return TypeDisk
}

func getDeviceSerial(deviceName string) string {
	serialBytes, err := os.ReadFile(filepath.Join(SysfsClassPath, filepath.Base(deviceName), "device", "serial"))
	if err != nil {
		return ""
	}

	return strings.TrimSpace(string(serialBytes))
}

func getDeviceMajMin(deviceName string) string {
	majMinBytes, err := os.ReadFile(filepath.Join(SysfsClassPath, filepath.Base(deviceName), "dev"))
	if err != nil {
		return ""
	}

	return strings.TrimSpace(string(majMinBytes))
}

func getNVMEoFNamespaceID(deviceName string) uint16 {
	nvmeoFNamespaceIDBytes, err := os.ReadFile(filepath.Join(SysfsClassPath, filepath.Base(deviceName), "nsid"))
	if err != nil {
		return 0
	}

	nvmeoFNamespaceID, err := strconv.ParseUint(strings.TrimSpace(string(nvmeoFNamespaceIDBytes)), 10, 16)
	if err != nil {
		return 0
	}

	return uint16(nvmeoFNamespaceID)
}

func getNVMEoFGlobalID(deviceName string) string {
	nvmeoFGlobalIDBytes, err := os.ReadFile(filepath.Join(SysfsClassPath, filepath.Base(deviceName), "nguid"))
	if err != nil {
		return ""
	}

	return strings.ToLower(strings.TrimSpace(string(nvmeoFGlobalIDBytes)))
}

func getNVMEoFQualifiedName(deviceName string) string {
	nvmeoFQualifiedNameBytes, err := os.ReadFile(filepath.Join(SysfsClassPath, filepath.Base(deviceName), "device", "subsysnqn"))
	if err != nil {
		return ""
	}

	return strings.ToLower(strings.TrimSpace(string(nvmeoFQualifiedNameBytes)))
}

func isHidden(deviceName string) bool {
	_, err := os.Stat(filepath.Join("/dev", deviceName))
	if err != nil {
		return true
	}

	hiddenBytes, err := os.ReadFile(filepath.Join(SysfsClassPath, filepath.Base(deviceName), "hidden"))
	if err != nil {
		return false
	}

	return strings.TrimSpace(string(hiddenBytes)) == "1"
}

func getDeviceSize(deviceName string) uint64 {
	sizeBytes, err := os.ReadFile(filepath.Join(SysfsClassPath, filepath.Base(deviceName), "size"))
	if err != nil {
		return 0
	}

	size, err := strconv.ParseUint(strings.TrimSpace(string(sizeBytes)), 10, 64)
	if err != nil {
		return 0
	}

	return size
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
	modelBytes, err := os.ReadFile(filepath.Join(SysfsClassPath, filepath.Base(deviceName), "device", "model"))
	if err != nil {
		return ""
	}

	return strings.TrimSpace(string(modelBytes))
}

func GetDeviceLogicalSectorSize(deviceName string) uint16 {
	logicalSectorSizeBytes, err := os.ReadFile(filepath.Join(SysfsClassPath, filepath.Base(deviceName), "queue", "logical_block_size"))
	if err != nil {
		return 0
	}

	logicalSectorSize, err := strconv.ParseUint(strings.TrimSpace(string(logicalSectorSizeBytes)), 10, 16)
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
	deviceTransportAddressBytes, err := os.ReadFile(filepath.Join(SysfsClassPath, filepath.Base(deviceName), "device", "address"))
	if err != nil {
		return ""
	}

	parts := strings.SplitSeq(strings.TrimSpace(string(deviceTransportAddressBytes)), ",")
	for part := range parts {
		address, found := strings.CutPrefix(part, "traddr=")
		if found {
			return strings.ToLower(address)
		}
	}

	return ""
}

func getMDDeviceUUID(ctx context.Context, mdDeviceName string) string {
	mdUUIDBytes, err := os.ReadFile(filepath.Join(SysfsClassPath, filepath.Base(mdDeviceName), "md", "uuid"))
	if err != nil {
		return ""
	}

	mdUUID := strings.ToLower(strings.TrimSpace(string(mdUUIDBytes)))
	if mdUUID != "" && mdUUID != "00000000-0000-0000-0000-000000000000" {
		return mdUUID
	}

	mdDevicePath := filepath.Join("/dev", filepath.Base(mdDeviceName))
	cmd := exec.CommandContext(ctx, "mdadm", "--detail", "--export", mdDevicePath) //nolint:gosec // it should be safe with filepath.Base
	output, err := cmd.CombinedOutput()
	if err != nil {
		return "" // we intentionally ignore errors here
	}

	for line := range strings.SplitSeq(string(output), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}

		key, value, found := strings.Cut(line, "=")
		if !found {
			continue
		}

		key = strings.TrimSpace(key)
		value = strings.TrimSpace(value)
		if key == "MD_UUID" {
			return value
		}
	}

	return ""
}

func getMDDeviceState(deviceName string, holders []string) string {
	if strings.HasPrefix(deviceName, "md") {
		mdArrayStateBytes, err := os.ReadFile(filepath.Join(SysfsClassPath, filepath.Base(deviceName), "md", "array_state"))
		if err != nil {
			return ""
		}

		return strings.ToLower(strings.TrimSpace(string(mdArrayStateBytes)))
	}

	mdDeviceName := ""
	for _, holder := range holders {
		if strings.HasPrefix(holder, "md") {
			mdDeviceName = holder
			break
		}
	}
	if mdDeviceName == "" {
		return ""
	}

	mdMemberStateBytes, err := os.ReadFile(filepath.Join(SysfsClassPath, filepath.Base(deviceName), "holders", mdDeviceName, "md", "dev-"+filepath.Base(deviceName), "state"))
	if err != nil {
		return ""
	}

	return strings.ToLower(strings.TrimSpace(string(mdMemberStateBytes)))
}

func GetMDDeviceMembers(mdDeviceName string) map[string]string {
	mdMembers := make(map[string]string)
	entries, err := os.ReadDir(filepath.Join(SysfsClassPath, filepath.Base(mdDeviceName), "md"))
	if err != nil {
		return mdMembers
	}
	for _, entry := range entries {
		if !entry.IsDir() || !strings.HasPrefix(entry.Name(), "dev-") {
			continue
		}
		mdMemberStateBytes, err := os.ReadFile(filepath.Join(SysfsClassPath, filepath.Base(mdDeviceName), "md", entry.Name(), "state"))
		if err != nil {
			continue
		}
		mdMemberState := strings.ToLower(strings.TrimSpace(string(mdMemberStateBytes)))
		_, err = os.Stat(filepath.Join(SysfsClassPath, filepath.Base(mdDeviceName), "md", entry.Name(), "block"))
		if err != nil {
			mdMemberState = "missing"
		}
		mdMembers[strings.TrimPrefix(entry.Name(), "dev-")] = mdMemberState
	}

	return mdMembers
}

func getMDMembersTotal(mdDeviceName string) uint16 {
	mdMembersTotalBytes, err := os.ReadFile(filepath.Join(SysfsClassPath, filepath.Base(mdDeviceName), "md", "raid_disks"))
	if err != nil {
		return 0
	}

	mdMembersTotal, err := strconv.ParseUint(strings.TrimSpace(string(mdMembersTotalBytes)), 10, 16)
	if err != nil {
		return 0
	}

	return uint16(mdMembersTotal)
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

	devicePath := filepath.Join("/dev", filepath.Base(deviceName))
	cmd := exec.CommandContext(ctx, "blkid", "-o", "export", "-p", devicePath) //nolint:gosec // it should be safe with filepath.Base
	output, err := cmd.CombinedOutput()
	if err == nil { // we intentionally ignore errors here
		for line := range strings.SplitSeq(string(output), "\n") {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}

			key, value, found := strings.Cut(line, "=")
			if !found {
				continue
			}

			key = strings.TrimSpace(key)
			value = strings.TrimSpace(value)
			switch key {
			case FSUUID:
				fsUUID = strings.ToLower(value)
			case PARTUUID:
				partitionUUID = strings.ToLower(value)
			default:
			}

			if fsUUID != "" && partitionUUID != "" {
				break
			}
		}
	}

	mdMembers := make(map[string]string)
	deviceType := GetDeviceType(deviceName)
	deviceTransport := getDeviceTransport(deviceName)
	if deviceTransport == TransportNVMEoF { //nolint:gocritic // it is intentionally if-else for readability
		// remote NVMe-oF device has no PART_ENTRY_UUID in blkid output
		// /dev/nvme2n1: UUID="77777771-3f1b-437d-a954-8235423f6c49"
		// /sys/class/block/nvme2n1/nguid:77777770-f7ff-437d-a954-8235423f6c49
		partitionUUID = getNVMEoFGlobalID(deviceName)
		mdUUID = fsUUID
		fsUUID = ""
	} else if deviceType == TypeMD || deviceType == TypeMD1 {
		// md device has no PART_ENTRY_UUID in blkid output
		// /dev/md101: UUID="77777772-3f1b-437d-a954-8235423f6c49"
		// /sys/class/block/md101/md/uuid:77777771-3f1b-437d-a954-8235423f6c49
		partitionUUID = ""
		mdUUID = getMDDeviceUUID(ctx, deviceName)
		// fsUUID = fsUUID
		mdMembers = GetMDDeviceMembers(deviceName)
	} else {
		// regular partition
		// /dev/nvme1n1p1: UUID="77777771-3f1b-437d-a954-8235423f6c49" PART_ENTRY_UUID="77777770-f9ea-437d-a954-8235423f6c49"
		// /sys/class/block/nvme1n1p1/uevent:PARTUUID=77777770-f9ea-437d-a954-8235423f6c49
		// partitionUUID = partitionUUID
		mdUUID = fsUUID
		fsUUID = ""
	}
	holders := GetDeviceHolders(deviceName, false)

	return DeviceInfo{
		Name:                   deviceName,
		ParentName:             parentName,
		FSUUID:                 fsUUID,
		MDUUID:                 mdUUID,
		PartitionUUID:          partitionUUID,
		DeviceTransport:        deviceTransport,
		DeviceType:             deviceType,
		MDMembers:              mdMembers,
		Holders:                holders,
		Size:                   getDeviceSize(deviceName),
		Model:                  getDeviceModel(deviceName),
		Serial:                 getDeviceSerial(deviceName),
		MajMin:                 getDeviceMajMin(deviceName), // we use sysfs for MajMin because PART_ENTRY_DISK returns parent MajMin
		MultiQueue:             getDeviceMultiQueue(deviceName),
		NVMEoFNamespaceID:      getNVMEoFNamespaceID(deviceName),
		NVMEoFQualifiedName:    getNVMEoFQualifiedName(deviceName),
		MDState:                getMDDeviceState(deviceName, holders),
		DeviceTransportAddress: getDeviceTransportAddress(deviceName),
		LogicalSectorSize:      GetDeviceLogicalSectorSize(deviceName),
		MDMembersTotal:         getMDMembersTotal(deviceName),
		mdEventsCounter:        MDEventsCounterUnknown,
	}
}
