//go:build linux && cgo

package blkidprobe

/*
#cgo linux LDFLAGS: -lblkid -luuid
#include <blkid/blkid.h>
#include <stdlib.h>
*/
import "C"

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unsafe"
)

var (
	ErrUnsupported          = errors.New("blkidprobe unsupported on this platform/build")
	ErrEmptyDevicePath      = errors.New("device path is empty")
	ErrDevicePathNotExist   = errors.New("device path does not exist")
	ErrNotBlockDevice       = errors.New("not a block device")
	ErrStatDevicePathFailed = errors.New("failed to stat device path")
	ErrNoReadWriteAccess    = errors.New("no read/write access to device path")
	ErrInvalidTag           = errors.New("invalid tag")
	ErrCreateProbeFailed    = errors.New("failed to create new blkid probe")
	ErrProbeFailed          = errors.New("blkid probe error")
	ErrTagNotFound          = errors.New("blkid tag not found")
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

// DeviceInfo contains information about a block device.
type DeviceInfo struct {
	Name         string
	DevType      string
	DevTransport string
	UUID         string
	PartUUID     string
	ParentName   string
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
	FSTYPE        = "TYPE"
	UUID          = "UUID"
	PARTUUID      = "PART_ENTRY_UUID"
	TypeDisk      = "disk"
	TypeLoop      = "loop"
	TransportNVME = "nvme"
)

//nolint:revive // it is just long, not complex
func validateLookupValueArgs(devPath string, tag string) error {
	if devPath == "" {
		return ErrEmptyDevicePath
	}

	// Check if device path exists
	fileInfo, err := os.Stat(devPath)
	if err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("%w: %s", ErrDevicePathNotExist, devPath)
		}

		return fmt.Errorf("%w: %s: %w", ErrStatDevicePathFailed, devPath, err)
	}

	// Check if device is a block device
	mode := fileInfo.Mode()
	if mode&os.ModeDevice == 0 || mode&os.ModeCharDevice != 0 {
		return fmt.Errorf("%w: %s", ErrNotBlockDevice, devPath)
	}

	// Check if device is writable
	// this is the most reliable privilege check (permission bits and capabilities differ across setups)
	f, err := os.OpenFile(devPath, os.O_RDWR, 0)
	if err != nil {
		return fmt.Errorf("%w: %s: %w", ErrNoReadWriteAccess, devPath, err)
	}
	err = f.Close()
	if err != nil {
		return fmt.Errorf("%w: %s: %w", ErrNoReadWriteAccess, devPath, err)
	}

	// Check if tag is valid
	if !slices.Contains(validTags, tag) {
		return fmt.Errorf("%w: %q", ErrInvalidTag, tag)
	}

	return nil
}

// LookupValue probes a block device (or image file) and returns a value for the given tag.
// Thanks to libblkid documentation for inspiration:
// https://www.kernel.org/pub/linux/utils/util-linux/v2.41/libblkid-docs/libblkid-Low-level-probing.html#blkid-probe-step-back
// If the probe succeeds but the tag is absent, this returns ErrTagNotFound.
func LookupValue(devPath string, tag string) (string, error) {
	err := validateLookupValueArgs(devPath, tag)
	if err != nil {
		return "", err
	}

	cDevPath := C.CString(devPath)
	defer C.free(unsafe.Pointer(cDevPath))

	blkidProbe := C.blkid_new_probe_from_filename(cDevPath)
	if blkidProbe == nil {
		return "", ErrCreateProbeFailed
	}
	defer C.blkid_free_probe(blkidProbe)

	// Be explicit about what we want from the probe:
	// - superblocks: UUID/LABEL/TYPE, etc.
	// - partitions: PARTUUID/PARTLABEL, etc. (partition-table metadata)
	_ = C.blkid_probe_enable_superblocks(blkidProbe, 1)
	_ = C.blkid_probe_set_superblocks_flags(blkidProbe, C.BLKID_SUBLKS_DEFAULT)
	_ = C.blkid_probe_enable_partitions(blkidProbe, 1)
	_ = C.blkid_probe_set_partitions_flags(blkidProbe, C.BLKID_PARTS_ENTRY_DETAILS)

	rc := C.blkid_do_safeprobe(blkidProbe)
	if rc != C.BLKID_PROBE_OK {
		return "", fmt.Errorf("%w for %s (rc=%d)", ErrProbeFailed, devPath, int(rc))
	}

	var bufPtr *C.char
	cTag := C.CString(tag)
	defer C.free(unsafe.Pointer(cTag))

	cErr := C.blkid_probe_lookup_value(
		blkidProbe, cTag,
		(**C.char)(unsafe.Pointer(&bufPtr)),
		nil, //nolint:gocritic,nlreturn // nil is ok
	)
	if cErr != 0 {
		return "", fmt.Errorf("%w: %q on %s", ErrTagNotFound, tag, devPath)
	}

	return C.GoString(bufPtr), nil
}

// Thanks to util-linux lsblk(8) get_transport() code for inspiration.
// We intentionally skip SCSI host/path detection heuristics to keep it simple,
// but we will need to detect sata in future.
// https://github.com/util-linux/util-linux/blob/v2.41/misc-utils/lsblk.c#L503-L561
func GetDeviceTransport(name string) string {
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

// Thanks to util-linux lsblk(8) get_type() code for inspiration.
// https://github.com/util-linux/util-linux/blob/v2.41/misc-utils/lsblk.c#L447-L501
func GetDeviceType(name string) string {
	// Partition check based on sysfs: existence of "partition" attribute.
	_, err := os.Stat(filepath.Join("/sys/class/block", name, "partition"))
	if err == nil {
		return "part"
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
	dmUUIDBytes, err := os.ReadFile(filepath.Join("/sys/class/block", name, "dm", "uuid"))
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
		prefix = "part"
	}
	if prefix != "" {
		return strings.ToLower(prefix)
	}

	return "dm"
}

func getMDDeviceType(name string) string {
	mdLevelBytes, err := os.ReadFile(filepath.Join("/sys/class/block", name, "md", "level"))
	if err == nil {
		mdLevel := strings.TrimSpace(string(mdLevelBytes))
		if mdLevel != "" {
			return strings.ToLower(mdLevel)
		}
	}

	return "md"
}

func getSCSIDeviceType(name string) string {
	scsiTypeBytes, err := os.ReadFile(filepath.Join("/sys/class/block", name, "device", "type"))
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

// ProcessAllDevices probes all block devices in /sys/block and returns their information.
// similar to process_all_devices() in lsblk.c but without partitions processing.
// https://github.com/util-linux/util-linux/blob/v2.41/misc-utils/lsblk.c#L1934-L1990
func ProcessAllDevices() ([]DeviceInfo, error) {
	entries, err := os.ReadDir("/sys/block")
	if err != nil {
		return nil, fmt.Errorf("failed to read /sys/block: %w", err)
	}

	devices := make([]DeviceInfo, 0, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		devPath := filepath.Join("/dev", name)

		// We ignore errors here to ensure we return all devices found.
		// Devices that fail to probe will have empty UUID/PartUUID.
		devType := GetDeviceType(name)
		devTransport := GetDeviceTransport(name)
		uuid, _ := LookupValue(devPath, UUID)
		partUUID, _ := LookupValue(devPath, PARTUUID)

		devices = append(devices, DeviceInfo{
			Name:         name,
			DevType:      devType,
			DevTransport: devTransport,
			UUID:         uuid,
			PartUUID:     partUUID,
			ParentName:   "",
		})
		dependencies, err := ProcessDependencies(name)
		if err != nil {
			return nil, fmt.Errorf("failed to process dependencies for %s: %w", name, err)
		}
		devices = append(devices, dependencies...)
	}

	return devices, nil
}

// ProcessDependencies mimics util-linux lsblk process_dependencies() logic.
// It returns a list of dependent device names (partitions and holders).
// https://github.com/util-linux/util-linux/blob/v2.41/misc-utils/lsblk.c#L1682-L1778
func ProcessDependencies(name string) ([]DeviceInfo, error) {
	sysPath := filepath.Join("/sys/block", name)
	deps := make([]DeviceInfo, 0)

	// 1. Process partitions
	// Iterate over entries in /sys/block/<name>
	entries, err := os.ReadDir(sysPath)
	if err != nil {
		return nil, fmt.Errorf("failed to read %s: %w", sysPath, err)
	}

	for _, entry := range entries {
		// We look for subdirectories that are partitions.
		// A common heuristic is checking for the "partition" attribute file.
		if !entry.IsDir() {
			continue
		}
		subName := entry.Name()
		// Check if it is a partition
		_, err := os.Stat(filepath.Join(sysPath, subName, "partition"))
		if err == nil {
			devType := GetDeviceType(subName)
			devTransport := GetDeviceTransport(subName)
			uuid, _ := LookupValue(filepath.Join("/dev", subName), UUID)
			partUUID, _ := LookupValue(filepath.Join("/dev", subName), PARTUUID)
			deps = append(deps, DeviceInfo{
				Name:         subName,
				DevType:      devType,
				DevTransport: devTransport,
				UUID:         uuid,
				PartUUID:     partUUID,
				ParentName:   name,
			})
		}
	}

	// 2. Process holders
	// util-linux iterates over the "holders" subdirectory.
	holdersPath := filepath.Join(sysPath, "holders")
	holderEntries, err := os.ReadDir(holdersPath)
	if err == nil {
		for _, holder := range holderEntries {
			holderName := holder.Name()
			devType := GetDeviceType(holderName)
			devTransport := GetDeviceTransport(holderName)
			uuid, _ := LookupValue(filepath.Join("/dev", holderName), UUID)
			partUUID, _ := LookupValue(filepath.Join("/dev", holderName), PARTUUID)
			deps = append(deps, DeviceInfo{
				Name:         holderName,
				DevType:      devType,
				DevTransport: devTransport,
				UUID:         uuid,
				PartUUID:     partUUID,
				ParentName:   name,
			})
		}
	}

	return deps, nil
}
