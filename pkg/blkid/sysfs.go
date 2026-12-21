// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package blkid

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"github.com/meshstor/meshstor-csi/pkg/csilog"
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
// It takes one read() of a page, a sysfs attribute's limit: md renders some
// attributes anew on every read(), so a second read() can append a newer text.
func readSysfsFile(path string) string {
	file, err := os.Open(path) //nolint:gosec // no user input
	if err != nil {
		return ""
	}
	defer file.Close() //nolint:errcheck // read-only

	buffer := make([]byte, os.Getpagesize())
	length, err := file.Read(buffer)
	if err != nil {
		return ""
	}

	return strings.ToLower(strings.TrimSpace(string(buffer[:length])))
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

// How the kernel zeroes a range of a drive, from its Write Zeroes queue limits.
const (
	// ZeroingMethodUnmap: Write Zeroes may deallocate the range (NVMe DEAC,
	// SCSI WRITE SAME with UNMAP). Several times faster than writing, but not
	// instant, and the kernel does not guarantee the speed: the drive may
	// still write the zeros.
	ZeroingMethodUnmap = "Unmap"
	// ZeroingMethodWriteZeroes: the drive zeroes the range itself, at its
	// firmware's speed.
	ZeroingMethodWriteZeroes = "WriteZeroes"
	// ZeroingMethodOverwrite: the drive has no Write Zeroes, so the node
	// writes zeros at the drive's write speed.
	ZeroingMethodOverwrite = "Overwrite"
)

// nvmeIdentifyTimeout bounds one Identify Namespace command.
const nvmeIdentifyTimeout = 5 * time.Second

// deallocateAnswers keeps each drive's answer to whether Write Zeroes
// deallocates, keyed by its name and wwid, so that a drive is asked once per
// driver run and a drive that later takes over the name is asked again.
//
//nolint:gochecknoglobals // process-wide per-drive cache
var (
	deallocateAnswersMutex sync.Mutex
	deallocateAnswers      = map[string]bool{}
)

// GetDeviceZeroingMethod returns how the kernel zeroes the drive deviceName:
// one of the ZeroingMethod values, or "" when its queue limits cannot be
// read. A partition has no queue/ of its own, so pass its drive.
//
// The kernel reports whether Write Zeroes may deallocate from Linux 6.17. An
// older kernel deallocates on an NVMe drive all the same, it only does not
// say so, so there the drive itself is asked, once per driver run: this runs
// for every selected drive on every reconcile pass, the answer does not
// change, and each ask is an admin command that a drive whose admin queue
// hangs holds for up to the kernel's admin timeout and then answers with a
// controller reset. A drive that cannot be asked counts, until the driver
// restarts, as one that does not deallocate; only a caller that gave up
// before the drive answered leaves the question for the next call.
func GetDeviceZeroingMethod(ctx context.Context, deviceName string) string {
	deviceName = filepath.Base(deviceName)
	queuePath := filepath.Join(SysfsClassPath, deviceName, "queue")
	unmapMaxHardwareBytes := readSysfsFile(filepath.Join(queuePath, "write_zeroes_unmap_max_hw_bytes"))
	method := zeroingMethod(readSysfsFile(filepath.Join(queuePath, "write_zeroes_max_bytes")), unmapMaxHardwareBytes)
	if method != ZeroingMethodWriteZeroes || unmapMaxHardwareBytes != "" || getDeviceTransport(deviceName) != TransportNVME {
		return method
	}

	answerKey := deviceName + " " + readSysfsFile(filepath.Join(SysfsClassPath, deviceName, "wwid"))
	deallocateAnswersMutex.Lock()
	deallocates, answered := deallocateAnswers[answerKey]
	deallocateAnswersMutex.Unlock()
	if !answered {
		deallocateFeatures, err := readNVMeDeallocateFeatures(ctx, deviceName)
		if err != nil && ctx.Err() != nil {
			return method
		}
		if err != nil {
			csilog.LogWarningS(ctx, "cannot tell whether the drive deallocates on Write Zeroes, reporting that it does not until the driver restarts", "device", deviceName, "error", err)
		}
		deallocates = err == nil && deallocatesOnWriteZeroes(deallocateFeatures)
		deallocateAnswersMutex.Lock()
		deallocateAnswers[answerKey] = deallocates
		deallocateAnswersMutex.Unlock()
	}
	if !deallocates {
		return method
	}

	return ZeroingMethodUnmap
}

// readNVMeDeallocateFeatures asks the drive for DLFEAT, the Deallocate Logical
// Block Features byte of its Identify Namespace data.
func readNVMeDeallocateFeatures(ctx context.Context, deviceName string) (uint8, error) {
	ctx, cancel := context.WithTimeout(ctx, nvmeIdentifyTimeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, "nvme", "id-ns", filepath.Join("/dev", deviceName), "--output-format=json") //nolint:gosec // it should be safe with filepath.Base
	output, err := cmd.Output()
	if err != nil {
		return 0, fmt.Errorf("nvme id-ns failed: %w", err)
	}

	var identity struct {
		DeallocateFeatures uint8 `json:"dlfeat"`
	}
	err = json.Unmarshal(output, &identity)
	if err != nil {
		return 0, fmt.Errorf("nvme id-ns printed no JSON: %w", err)
	}

	return identity.DeallocateFeatures, nil
}

// deallocatesOnWriteZeroes applies to DLFEAT the rule of the kernel's NVMe
// driver (Linux 6.2 and newer), which sets the Deallocate bit in a Write
// Zeroes command when the drive reads deallocated blocks as zeros (bits 2:0
// are 001b) and supports that bit (bit 3). A kernel older than that never
// sets the bit; a drive that reads Unmap here then zeroes at its firmware's
// speed.
func deallocatesOnWriteZeroes(deallocateFeatures uint8) bool {
	const (
		readBehaviorMask        = 0x7
		readsZeros              = 0x1
		deallocateInWriteZeroes = 1 << 3
	)

	return deallocateFeatures&readBehaviorMask == readsZeros && deallocateFeatures&deallocateInWriteZeroes != 0
}

// Why a drive refuses writes, as GetDeviceReadOnlyReason reports it.
const (
	// ReadOnlyKernel: the kernel marks the drive read-only. For an NVMe drive
	// that is a namespace the drive write-protects (NVMe feature 0x84) or one
	// the kernel cannot fully write; for any drive, an operator's
	// `blockdev --setro`.
	ReadOnlyKernel = "the kernel marks the drive read-only (NVMe namespace write protection or blockdev --setro)"
)

// GetDeviceReadOnlyReason reports why the drive refuses writes by its own
// account, or "" when nothing says it does. A drive the kernel calls
// read-only fails every write from user space (partition table edits,
// zeroing, superblock wipes).
//
// Only the kernel's flag in sysfs decides. The check runs for every selected
// drive on every reconcile pass, and a command sent to a drive whose admin
// queue hangs keeps nvme-cli in an uninterruptible wait for up to the
// kernel's admin timeout (60 s by default), which the pass would wait out.
// So a worn-out NVMe drive that has put its media in read-only mode without
// the kernel flag counts as writable.
func GetDeviceReadOnlyReason(deviceName string) string {
	deviceName = filepath.Base(deviceName)
	if readSysfsFile(filepath.Join(SysfsClassPath, deviceName, "ro")) == "1" {
		return ReadOnlyKernel
	}

	return ""
}

// zeroingMethod maps the two Write Zeroes queue limits to a zeroing method.
// The unmap limit exists from Linux 6.17; before that a drive that
// deallocates reads as WriteZeroes here. The hardware limit decides, not the
// tunable write_zeroes_unmap_max_bytes, because a fallocate PUNCH_HOLE on
// the drive deallocates whenever the drive can, whatever the tunable says.
func zeroingMethod(writeZeroesMaxBytes string, unmapMaxHardwareBytes string) string {
	writeZeroesBytes, err := strconv.ParseUint(writeZeroesMaxBytes, 10, 64)
	if err != nil {
		return ""
	}
	if writeZeroesBytes == 0 {
		return ZeroingMethodOverwrite
	}
	unmapBytes, err := strconv.ParseUint(unmapMaxHardwareBytes, 10, 64)
	if err != nil || unmapBytes == 0 {
		return ZeroingMethodWriteZeroes
	}

	return ZeroingMethodUnmap
}

// ProcessAllDevices probes all block devices in /sys/block and returns their information.
// Similar to process_all_devices() in lsblk.c.
// https://github.com/util-linux/util-linux/blob/v2.41/misc-utils/lsblk.c#L1934-L1990
func ProcessAllDevices(ctx context.Context) ([]DeviceInfo, error) {
	entries, err := os.ReadDir(SysfsBlockPath)
	if err != nil {
		return nil, fmt.Errorf("failed to read /sys/block: %w", err)
	}

	scan := newScanState()
	devices := make([]DeviceInfo, 0, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		if _, ok := scan.processed[name]; ok {
			continue
		}

		devices = append(devices, processDependencies(ctx, scan, name)...)
		if isHidden(name) {
			continue
		}

		_, isProcessed := scan.processed[name]
		if isProcessed {
			continue
		}
		scan.processed[name] = struct{}{}

		devices = append(devices, getDeviceInfo(ctx, scan, name, ""))
	}
	// Every identity probe short-circuits once the context is done, so a scan
	// that outlived its context is a half-identified list in which unprobed
	// partitions look blank; callers must retry it, not act on it.
	err = ctx.Err()
	if err != nil {
		return nil, fmt.Errorf("device scan interrupted: %w", err)
	}

	return devices, nil
}

// ProcessDependencies returns a list of dependent device names (partitions and holders).
// Similar to process_dependencies() in lsblk.c.
// https://github.com/util-linux/util-linux/blob/v2.41/misc-utils/lsblk.c#L1682-L1778
func ProcessDependencies(ctx context.Context, parentName string) []DeviceInfo {
	return processDependencies(ctx, newScanState(), parentName)
}

//nolint:revive // false positive
func processDependencies(ctx context.Context, scan *scanState, parentName string) []DeviceInfo {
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

		_, isProcessed := scan.processed[subName]
		if isProcessed {
			continue
		}
		scan.processed[subName] = struct{}{}

		// Collect device information.
		deps = append(deps, getDeviceInfo(ctx, scan, subName, parentName))
	}

	// 2. Process holders
	holders := GetDeviceHolders(parentName, false)
	for _, holder := range holders {
		_, isProcessed := scan.processed[holder]
		if isProcessed {
			continue
		}
		scan.processed[holder] = struct{}{}
		deps = append(deps, getDeviceInfo(ctx, scan, holder, parentName))
	}

	// 3. Process dependencies
	dependencies := getDeviceDependencies(parentName, false)
	for _, dependency := range dependencies {
		_, isProcessed := scan.processed[dependency]
		if isProcessed {
			continue
		}
		scan.processed[dependency] = struct{}{}
		deps = append(deps, getDeviceInfo(ctx, scan, dependency, parentName))
	}

	return deps
}

// getControllerTransports reads the transport of each NVMe controller behind a
// whole NVMe disk. A multipath head disk's device directory is its subsystem,
// which has no transport: its controllers are the nvme<digits> links in it
// that have one (a link to a removed controller has none).
func getControllerTransports(deviceDir string) []string {
	transport := readSysfsFile(filepath.Join(deviceDir, "transport"))
	if transport != "" {
		return []string{transport}
	}

	entries, err := os.ReadDir(deviceDir)
	if err != nil {
		return nil
	}
	var transports []string
	for _, entry := range entries {
		controllerNumber, found := strings.CutPrefix(entry.Name(), "nvme")
		if !found || controllerNumber == "" || strings.Trim(controllerNumber, "0123456789") != "" {
			continue
		}
		transportPath := filepath.Join(deviceDir, entry.Name(), "transport")
		_, err = os.Stat(transportPath)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		transports = append(transports, readSysfsFile(transportPath))
	}

	return transports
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

// readMemberStateAndSlot reads one MD member's effective state and kernel slot
// from its sysfs dev-<member> directory in one pass. The state is "" when the
// member has no readable state attribute, MDMemberStateMissing when the backing
// "block" symlink is gone (the rdev was kicked but its dev-<member> directory
// lingers until mddev_unlock, or the bind-time link creation failed, or the
// block device itself is gone while the rdev is still positioned), and otherwise
// the kernel state string with a genuinely idle hot-spare (spare flag +
// slot=none) collapsed to MDMemberStateIdleSpare. The slot is the numeric
// dev-<member>/slot, or -1 when the member is unpositioned ("none") or the
// attribute is unreadable; it is reported for a missing member too, because
// its rdev keeps raid_disk until md kicks it and the kick is what frees the
// slot — callers predicting where an add lands must still see it as busy.
//
// The kernel marks all non-in_sync, non-faulty members "spare", but only those
// with slot=none are genuine idle hot-spares; a numeric slot means the member is
// rebuilding to fill that position. A replacement-flagged member is never a
// genuine idle hot-spare, even at slot=none: `mdadm --add` re-adds an
// interrupted relocation's abandoned replacement as "spare,replacement" with
// slot=none; collapsing it to idle-spare would hide the replacement flag, so
// every idle-spare reader would take it for a plain spare and
// IsUnsyncedReplacementMember would miss it.
func readMemberStateAndSlot(memberDir string) (string, int) {
	state := readSysfsFile(filepath.Join(memberDir, "state"))
	if state == "" {
		return "", -1
	}
	slotText := readSysfsFile(filepath.Join(memberDir, "slot"))
	slot, err := strconv.Atoi(slotText)
	if err != nil {
		slot = -1
	}
	_, err = os.Stat(filepath.Join(memberDir, "block"))
	if err != nil {
		return MDMemberStateMissing, slot
	}
	if !strings.Contains(state, "spare") {
		return state, slot
	}
	if strings.Contains(state, "replacement") {
		return state, slot
	}
	if slotText == "none" {
		return MDMemberStateIdleSpare, -1
	}

	return state, slot
}

// IsMDArrayName reports whether the named block device is an MD or MS RAID
// array: the kernel gives every array an md (ms for the ms module) directory
// in sysfs. The name does not tell: a memory stick's is mspblk0, and an array
// assembled with CREATE names=yes is md_home.
func IsMDArrayName(name string) bool {
	info, err := os.Stat(filepath.Join(SysfsClassPath, filepath.Base(name), MDSysfsSubdir(name)))

	return err == nil && info.IsDir()
}

// memberSysfsDir returns the sysfs dev-<member> directory for deviceName as a
// member of its MD holder array, or "" if deviceName is an array itself or has
// no MD holder. Shared by getMDDeviceState and getMDMemberSlot; locked by an
// exact-path unit test.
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
	state, _ := readMemberStateAndSlot(memberDir)

	return state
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

// getSysfsColumn returns deviceName's 1-based mirror column within its MD holder
// array, or -1 when it has no positioned column (array itself, no MD holder, or an
// unreadable/reshaping/legacy layout). Reads the member's raw slot and the holder
// array's raid_disks/layout, then applies columnForSlot. Parallels getMDMemberSlot.
func getSysfsColumn(deviceName string, holders []string) int {
	memberDir := memberSysfsDir(deviceName, holders)
	if memberDir == "" {
		return -1
	}

	slot, err := strconv.Atoi(readSysfsFile(filepath.Join(memberDir, "slot")))
	if err != nil {
		return -1
	}

	raidDisks, copies, ok := mdArrayGeometryFromDir(filepath.Dir(memberDir))

	return columnForSlot(slot, raidDisks, copies, ok)
}

const (
	provenLookInterval = 20 * time.Millisecond
	provenLookTimeout  = time.Second
	provenLookWindows  = 3

	statCompletedField = 4 // writes completed, the fifth number of the block stat file
)

// SettleMDDeviceState writes clean to array_state when it reads exactly active,
// and returns the state read back ("" when it cannot be read). md can leave an
// idle md array in active, and shows broken only in place of clean. It refuses
// the write while the pod's writes are pending; on a read-only md array the
// same write would turn it read-write.
func SettleMDDeviceState(ctx context.Context, mdDeviceName string) string {
	name := filepath.Base(mdDeviceName)
	// One open file for all steps: once the md array is stopped it fails, and
	// never reaches another md array that takes the name.
	stateFile, err := os.OpenFile(filepath.Join(SysfsClassPath, name, MDSysfsSubdir(name), "array_state"), os.O_RDWR, 0) //nolint:gosec // sysfs path of an md array
	if err != nil {
		return ""
	}
	defer stateFile.Close() //nolint:errcheck // each write reports its own error

	buffer := make([]byte, os.Getpagesize())
	length, err := stateFile.Read(buffer)
	if err != nil {
		return ""
	}
	state := strings.TrimSpace(string(buffer[:length]))
	if state != MDArrayStateActive {
		return state
	}

	_, err = stateFile.WriteAt([]byte(MDArrayStateClean), 0)
	if err != nil && !errors.Is(err, syscall.EBUSY) {
		csilog.LogWarningS(ctx, "write of clean to the md array state failed", "mdDevice", name, "error", err)
	}

	_, err = stateFile.Seek(0, io.SeekStart)
	if err != nil {
		return ""
	}
	length, err = stateFile.Read(buffer)
	if err != nil {
		return ""
	}
	state = strings.TrimSpace(string(buffer[:length]))
	// The other answers are not logged: an md array under light writes gives one in every pass.
	if state == MDArrayStateBroken {
		csilog.LogWarningS(ctx, "md array is broken; its state read active until clean was written", "mdDevice", name)
	}

	return state
}

// IsMDDeviceProvenNotBroken proves from sysfs alone that an md array is not broken:
// array_state is clean, or writes complete in three windows of a look of at most
// a second, or an md array still active at its end settles to clean. md refuses
// every write of a broken md array before it counts it.
//
//nolint:funlen,gocognit,gocyclo,cyclop,maintidx // one look loop, splitting it hides the order of the reads
func IsMDDeviceProvenNotBroken(ctx context.Context, mdDeviceName string) bool {
	name := filepath.Base(mdDeviceName)
	statePath := filepath.Join(SysfsClassPath, name, MDSysfsSubdir(name), "array_state")
	inflightPath := filepath.Join(SysfsClassPath, name, "inflight")
	statPath := filepath.Join(SysfsClassPath, name, "stat")

	began := time.Now()
	windows := 0
	anchored := false
	var anchorCompleted, anchorInFlight, completed, inFlight uint64
	var state string

	for {
		state = readSysfsFile(statePath)
		switch state {
		case MDArrayStateClean:
			return true
		case MDArrayStateActive, "active-idle":
			inFlightFields := strings.Fields(readSysfsFile(inflightPath))
			completedFields := strings.Fields(readSysfsFile(statPath))
			parsed := len(inFlightFields) > 1 && len(completedFields) > statCompletedField
			var inFlightErr, completedErr error
			if parsed {
				inFlight, inFlightErr = strconv.ParseUint(inFlightFields[1], 10, 64)
				completed, completedErr = strconv.ParseUint(completedFields[statCompletedField], 10, 64)
			}

			switch {
			case !parsed || inFlightErr != nil || completedErr != nil:
			case !anchored || completed < anchorCompleted:
				anchorCompleted, anchorInFlight, anchored = completed, inFlight, true
				windows = 0
			case completed-anchorCompleted > anchorInFlight:
				windows++
				anchorCompleted, anchorInFlight = completed, inFlight
			default:
			}
		case "write-pending":
			windows, anchored = 0, false
		default:
			csilog.LogWarningS(ctx, "md array not proven alive", "mdDevice", name, "arrayState", state, "completed", completed, "inFlight", inFlight)

			return false
		}

		if windows >= provenLookWindows {
			return true
		}
		if time.Since(began) >= provenLookTimeout {
			if state == MDArrayStateActive && ctx.Err() == nil {
				state = SettleMDDeviceState(ctx, name)
			}
			if state == MDArrayStateClean {
				return true
			}
			csilog.LogWarningS(ctx, "md array not proven alive", "mdDevice", name, "arrayState", state, "completed", completed, "inFlight", inFlight)

			return false
		}

		select {
		case <-ctx.Done():
			return false
		case <-time.After(provenLookInterval):
		}
	}
}

// GetMDDeviceAction reads the md array's sync_action straight from sysfs
// (idle, recover, resync, check, repair, reshape or frozen); "" when it cannot
// be read.
func GetMDDeviceAction(mdDeviceName string) string {
	return readSysfsFile(filepath.Join(SysfsClassPath, filepath.Base(mdDeviceName), MDSysfsSubdir(mdDeviceName), "sync_action"))
}

// GetMDDeviceSyncedPercent reads how far the md array's running sync is from
// its sysfs sync_completed ("done / total" sectors) as a percentage; 0 when
// no sync runs or the file cannot be read.
func GetMDDeviceSyncedPercent(mdDeviceName string) float64 {
	name := filepath.Base(mdDeviceName)
	doneText, totalText, found := strings.Cut(readSysfsFile(filepath.Join(SysfsClassPath, name, MDSysfsSubdir(name), "sync_completed")), " / ")
	if !found {
		return 0
	}
	done, doneErr := strconv.ParseFloat(doneText, 64)
	total, totalErr := strconv.ParseFloat(totalText, 64)
	if doneErr != nil || totalErr != nil || total <= 0 {
		return 0
	}

	return 100 * done / total
}

// MDDeviceMembersFromDir reads an MD array's members from its sysfs md
// directory in one pass, returning name → effective state
// (readMemberStateAndSlot) and name → kernel slot for every POSITIONED member.
// Slots come from the array side on purpose: a member whose block device is not
// enumerable this scan (NVMe-oF namespace gone, hidden, dangling dev-*/block
// link) still occupies its slot in the kernel until it is kicked, and callers
// that predict where a `--add` lands must see it as busy — mdadm's own --slot
// pre-check skips such a member, so it would not refuse the collision.
// Unpositioned members (slot "none": idle spares, abandoned replacements) have
// no slot entry. The slot map is not injective — an in-progress replacement
// shares its primary's slot — so it is an occupancy set, not a slot → member
// index. Both maps are empty (non-nil) when the directory is unreadable.
func MDDeviceMembersFromDir(mdDir string) (map[string]string, map[string]int) {
	mdMembers := make(map[string]string)
	mdMemberSlots := make(map[string]int)
	entries, err := os.ReadDir(mdDir)
	if err != nil {
		return mdMembers, mdMemberSlots
	}
	for _, entry := range entries {
		if !entry.IsDir() || !strings.HasPrefix(entry.Name(), "dev-") {
			continue
		}
		mdMemberState, slot := readMemberStateAndSlot(filepath.Join(mdDir, entry.Name()))
		if mdMemberState == "" {
			continue
		}
		memberName := strings.TrimPrefix(entry.Name(), "dev-")
		mdMembers[memberName] = mdMemberState
		if slot >= 0 {
			mdMemberSlots[memberName] = slot
		}
	}

	return mdMembers, mdMemberSlots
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

// getDeviceInfo collects one device's DeviceInfo: identity from a bounded
// `blkid -o export -p <device>` (see scanState.probeIdentity for what "no
// identity" means per device class), everything else from sysfs.
//
//nolint:funlen // it is just long, not complex
func getDeviceInfo(ctx context.Context, scan *scanState, deviceName string, parentName string) DeviceInfo {
	var mdUUID string

	devicePath := filepath.Join("/dev", filepath.Base(deviceName))
	deviceType := GetDeviceType(deviceName)
	deviceTransport := getDeviceTransport(deviceName)
	physicalParentName := resolvePhysicalParent(deviceName, parentName)
	identity, mediaUnreadable := scan.probeIdentity(ctx, devicePath, deviceType, deviceTransport, physicalParentName)
	fsUUID := identity.fsUUID
	partitionUUID := identity.partitionUUID
	partitionLabel := identity.partitionLabel
	partitionType := identity.partitionType

	mdMembers := make(map[string]string)
	mdMemberSlots := make(map[string]int)
	mdAction := ""
	mdRaidDisks := 0
	mdCopies := 0
	if deviceTransport == TransportNVMEoF { //nolint:gocritic // it is intentionally if-else for readability
		// remote NVMe-oF device has no PART_ENTRY_UUID in blkid output
		// /dev/nvme2n1: UUID="77777801-3f1b-437d-a954-8235423f6c49"
		// /sys/class/block/nvme2n1/nguid:77777701-f7ff-437d-a954-8235423f6c49
		partitionUUID = getNVMEoFGlobalID(deviceName)
		partitionType = ""
		mdUUID = fsUUID
		fsUUID = ""
	} else if deviceType == TypeMD || deviceType == TypeMD0 || deviceType == TypeMD1 || deviceType == TypeMD10 {
		// md device has no PART_ENTRY_UUID in blkid output
		// /dev/md101: UUID="77777901-3f1b-437d-a954-8235423f6c49"
		// /sys/class/block/md101/md/uuid:77777801-3f1b-437d-a954-8235423f6c49
		partitionUUID = ""
		partitionType = ""
		mdUUID = getMDDeviceUUID(ctx, deviceName)
		// fsUUID = fsUUID
		mdDir := filepath.Join(SysfsClassPath, filepath.Base(deviceName), MDSysfsSubdir(deviceName))
		mdMembers, mdMemberSlots = MDDeviceMembersFromDir(mdDir)
		mdAction = GetMDDeviceAction(deviceName)
		mdRaidDisks, mdCopies, _ = mdArrayGeometryFromDir(mdDir)
	} else {
		// regular partition
		// /dev/nvme1n1p1: UUID="77777801-3f1b-437d-a954-8235423f6c49" PART_ENTRY_UUID="77777701-f9ea-437d-a954-8235423f6c49"
		// /sys/class/block/nvme1n1p1/uevent:PARTUUID=77777701-f9ea-437d-a954-8235423f6c49
		// partitionUUID = partitionUUID
		mdUUID = fsUUID
		fsUUID = ""
	}
	var controllerTransports []string
	if deviceType == TypeDisk && (deviceTransport == TransportNVME || deviceTransport == TransportNVMEoF) {
		controllerTransports = getControllerTransports(filepath.Join(SysfsClassPath, filepath.Base(deviceName), "device"))
	}
	holders := GetDeviceHolders(deviceName, false)

	return DeviceInfo{
		Name:                   deviceName,
		ParentName:             physicalParentName,
		FSUUID:                 fsUUID,
		MDUUID:                 mdUUID,
		PartitionUUID:          partitionUUID,
		PartitionLabel:         partitionLabel,
		PartitionType:          partitionType,
		DeviceTransport:        deviceTransport,
		DeviceType:             deviceType,
		MDMembers:              mdMembers,
		MDMemberSlots:          mdMemberSlots,
		Holders:                holders,
		Slot:                   getMDMemberSlot(deviceName, holders),
		Column:                 getSysfsColumn(deviceName, holders),
		MDRaidDisks:            mdRaidDisks,
		MDCopies:               mdCopies,
		MediaUnreadable:        mediaUnreadable,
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
		ControllerTransports:   controllerTransports,
		LogicalSectorSize:      GetDeviceLogicalSectorSize(deviceName),
	}
}

// readMediaRegion reads size bytes at offset from devicePath straight off the
// media — O_DIRECT, like mdadm's own dev_open, so a page-cache hit cannot mask
// a dead path — and returns them (short at end of device) or the I/O error.
// It exists because neither `mdadm --examine` nor `blkid -p` tells "nothing
// there" from "could not read": see ExamineMDSuperblock and
// scanState.probeIdentity. offset and size must be multiples of the logical
// sector size (the callers pass sector-aligned constants).
//
// The read runs in its own goroutine, bounded by ctx and mediaProbeTimeout: a
// read stuck in the block layer cannot be interrupted, only abandoned, so on
// expiry the caller gets the context error and the goroutine finishes (or
// fails) on its own later. Block devices always accept O_DIRECT; filesystems
// that reject it (EINVAL, e.g. tmpfs before Linux 6.6) fall back to a buffered
// read so the unit tests run anywhere.
func readMediaRegion(ctx context.Context, devicePath string, offset int64, size int) ([]byte, error) {
	err := ctx.Err()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, mediaProbeTimeout)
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

		// O_DIRECT needs a sector-aligned buffer: over-allocate and slice to alignment.
		raw := make([]byte, size+mediaProbeAlignment)
		aligned := mediaProbeAlignment - int(uintptr(unsafe.Pointer(&raw[0]))%mediaProbeAlignment) //nolint:gosec // pointer arithmetic only for alignment
		region := raw[aligned : aligned+size]
		read, readErr := file.ReadAt(region, offset)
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
