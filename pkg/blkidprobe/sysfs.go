//go:build linux

package blkidprobe

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

var validTags = []string{ //nolint:gochecknoglobals // constant for validation
	"UUID",
	"UUID_SUB",
	"LABEL",
	"TYPE",
	"PART_ENTRY_SCHEME",
	"PART_ENTRY_NAME",
	"PART_ENTRY_UUID",
	"PART_ENTRY_TYPE",
	"PART_ENTRY_NUMBER",
	"PART_ENTRY_OFFSET",
	"PART_ENTRY_SIZE",
	"PART_ENTRY_DISK",
}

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

//nolint:revive // it is just long, not complex
func validateLookupValueArgs(devicePath string, tag string) error {
	if devicePath == "" {
		return ErrEmptyDevicePath
	}

	// Check if device path exists
	fileInfo, err := os.Stat(devicePath)
	if err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("%w: %s", ErrDevicePathNotExist, devicePath)
		}

		return fmt.Errorf("%w: %s: %w", ErrStatDevicePathFailed, devicePath, err)
	}

	// Check if device is a block device
	mode := fileInfo.Mode()
	if mode&os.ModeDevice == 0 || mode&os.ModeCharDevice != 0 {
		return fmt.Errorf("%w: %s", ErrNotBlockDevice, devicePath)
	}

	// Check if device is writable
	// this is the most reliable privilege check (permission bits and capabilities differ across setups)
	f, err := os.OpenFile(devicePath, os.O_RDWR, 0) //nolint:gosec // yes, it is user input
	if err != nil {
		return fmt.Errorf("%w: %s: %w", ErrNoReadWriteAccess, devicePath, err)
	}
	err = f.Close()
	if err != nil {
		return fmt.Errorf("%w: %s: %w", ErrNoReadWriteAccess, devicePath, err)
	}

	// Check if tag is valid
	if !slices.Contains(validTags, tag) {
		return fmt.Errorf("%w: %q", ErrInvalidTag, tag)
	}

	return nil
}

// GetDeviceTransport returns the transport type of a block device.
// Thanks to util-linux lsblk(8) get_transport() code for inspiration.
// We intentionally skip SCSI host/path detection heuristics to keep it simple,
// but we will need to detect sata in future.
// https://github.com/util-linux/util-linux/blob/v2.41/misc-utils/lsblk.c#L503-L561
func getDeviceTransport(name string) string {
	if strings.HasPrefix(name, "nvme") {
		return TransportNVME
	}
	if strings.HasPrefix(name, "vd") {
		return "virtio"
	}
	if strings.HasPrefix(name, "mmcblk") {
		return "mmc"
	}

	return ""
}

// GetDeviceType returns the type of a block device.
// Thanks to util-linux lsblk(8) get_type() code for inspiration.
// https://github.com/util-linux/util-linux/blob/v2.41/misc-utils/lsblk.c#L447-L501
func GetDeviceType(name string) string {
	// Partition check based on sysfs: existence of "partition" attribute.
	_, err := os.Stat(filepath.Join(SysfsClassPath, filepath.Base(name), "partition"))
	if err == nil {
		return TypePartition
	}

	// DM devices (device-mapper): infer type from dm/uuid prefix.
	if strings.HasPrefix(name, "dm-") {
		return getDMDeviceType(name)
	}

	// Loop devices.
	if strings.HasPrefix(name, TypeLoop) {
		return TypeLoop
	}

	// Linux MD RAID devices: use md/level if possible (e.g. "raid1").
	if strings.HasPrefix(name, "md") {
		return getMDDeviceType(name)
	}

	// Fallback: if SCSI type is available, map it to a human-readable string.
	// If not available or unmapped, default to "disk".
	return getSCSIDeviceType(name)
}

func getDMDeviceType(name string) string {
	dmUUIDBytes, err := os.ReadFile(filepath.Join(SysfsClassPath, filepath.Base(name), "dm", "uuid"))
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

func getMDDeviceType(name string) string {
	mdLevelBytes, err := os.ReadFile(filepath.Join(SysfsClassPath, filepath.Base(name), "md", "level"))
	if err == nil {
		mdLevel := strings.TrimSpace(string(mdLevelBytes))
		if mdLevel != "" {
			return strings.ToLower(mdLevel)
		}
	}

	return "md"
}

func getSCSIDeviceType(name string) string {
	scsiTypeBytes, err := os.ReadFile(filepath.Join(SysfsClassPath, filepath.Base(name), "device", "type"))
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

func getDeviceSerial(name string) string {
	serialBytes, err := os.ReadFile(filepath.Join(SysfsClassPath, filepath.Base(name), "device", "serial"))
	if err != nil {
		return ""
	}

	return strings.TrimSpace(string(serialBytes))
}

func getDeviceStartSector(name string) uint64 {
	startBytes, err := os.ReadFile(filepath.Join(SysfsClassPath, filepath.Base(name), "start"))
	if err != nil {
		return 0
	}

	start, err := strconv.ParseUint(strings.TrimSpace(string(startBytes)), 10, 64)
	if err != nil {
		return 0
	}

	// sysfs start is in legacy 512 bytes sectors
	return start * 512 / getDeviceLogicalSectorSize(name)
}

func getDeviceSizeSector(name string) uint64 {
	sizeBytes, err := os.ReadFile(filepath.Join(SysfsClassPath, filepath.Base(name), "size"))
	if err != nil {
		return 0
	}

	size, err := strconv.ParseUint(strings.TrimSpace(string(sizeBytes)), 10, 64)
	if err != nil {
		return 0
	}

	// sysfs size is in legacy 512 bytes sectors
	return size * 512 / getDeviceLogicalSectorSize(name)
}

func getDeviceLogicalSectorSize(name string) uint64 {
	sectorSizeBytes, err := os.ReadFile(filepath.Join(SysfsClassPath, filepath.Base(name), "queue", "logical_sector_size"))
	if err != nil {
		return 0
	}

	sectorSize, err := strconv.ParseUint(strings.TrimSpace(string(sectorSizeBytes)), 10, 64)
	if err != nil {
		return 0
	}

	return sectorSize
}

func getDeviceMajMin(name string) string {
	majMinBytes, err := os.ReadFile(filepath.Join(SysfsClassPath, filepath.Base(name), "dev"))
	if err != nil {
		return ""
	}

	return strings.TrimSpace(string(majMinBytes))
}

// ProcessAllDevices probes all block devices in /sys/block and returns their information.
// Similar to process_all_devices() in lsblk.c.
// https://github.com/util-linux/util-linux/blob/v2.41/misc-utils/lsblk.c#L1934-L1990
func ProcessAllDevices() ([]DeviceInfo, error) {
	entries, err := os.ReadDir(SysfsBlockPath)
	if err != nil {
		return nil, fmt.Errorf("failed to read /sys/block: %w", err)
	}

	devices := make([]DeviceInfo, 0, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		devices = append(devices, getDeviceInfo(name, ""))
		devices = append(devices, ProcessDependencies(name)...)
	}

	return devices, nil
}

// ProcessDependencies returns a list of dependent device names (partitions and holders).
// Similar to process_dependencies() in lsblk.c.
// https://github.com/util-linux/util-linux/blob/v2.41/misc-utils/lsblk.c#L1682-L1778
//
//nolint:revive // it is just long, not complex
func ProcessDependencies(name string) []DeviceInfo {
	sysPath := filepath.Join(SysfsBlockPath, name)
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

		// Collect device information.
		deps = append(deps, getDeviceInfo(subName, name))
	}

	// 2. Process holders
	holdersPath := filepath.Join(sysPath, "holders")
	holderEntries, err := os.ReadDir(holdersPath)
	if err != nil {
		// It is ok if there are no holders - just return the already collected dependencies.
		return deps
	}

	for _, holder := range holderEntries {
		holderName := holder.Name()
		deps = append(deps, getDeviceInfo(holderName, name))
	}

	return deps
}

func getDeviceInfo(name string, parentName string) DeviceInfo {
	// We ignore errors here to ensure we return all devices found.
	// Devices that fail to probe will have empty UUID/PartUUID.
	devType := GetDeviceType(name)
	devSerial := getDeviceSerial(name)
	devTransport := getDeviceTransport(name)
	devStartSector := getDeviceStartSector(name)
	devSizeSector := getDeviceSizeSector(name)
	devMajMin := getDeviceMajMin(name)
	uuid, _ := LookupValue(name, UUID)
	partitionUUID, _ := LookupValue(name, PARTUUID)

	return DeviceInfo{
		Name:         name,
		DevType:      devType,
		DevTransport: devTransport,
		UUID:         strings.ToLower(uuid),
		PartUUID:     strings.ToLower(partitionUUID),
		ParentName:   parentName,
		Serial:       devSerial,
		MajMin:       devMajMin,
		StartSector:  devStartSector,
		SizeSectors:  devSizeSector,
	}
}
