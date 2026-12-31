// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package goparted

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/diskfs/go-diskfs"
	"github.com/diskfs/go-diskfs/partition/gpt"
	"k8s.io/klog/v2"

	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/pkg/csilog"
	"github.com/meshstor/meshstor-csi/pkg/udevsettle"
)

const alignBytes = uint64(1024 * 1024) // 1 MiB

// partitionTableRereadMsg is the error substring returned by go-diskfs when
// the kernel cannot re-read the partition table (e.g. because a partition is
// mounted). The write itself succeeds, so we treat this as non-fatal.
const (
	partitionTableRereadMsg = "unable to re-read the partition table. Kernel still uses old partition table"
	partprobeFailedMsg      = "we have been unable to inform the kernel of the change"
)

func isPartitionTableRereadError(err error) bool {
	return err != nil && strings.Contains(err.Error(), partitionTableRereadMsg)
}

var (
	ErrInvalidSectorSize         = errors.New("invalid sector size")
	ErrNoSuitableFreeRegionFound = errors.New("no suitable free region found")
	ErrDiskNotGPT                = errors.New("disk is not GPT")
	ErrPartitionNotFound         = errors.New("partition not found")
	ErrPartitionDevNodeNotFound  = errors.New("partition exists in sysfs but has no /dev node")
	ErrMDDeviceNotFound          = errors.New("MD device not found")
	ErrPartitionInUse            = errors.New("partition is in use by")
	ErrPartitionNameStale        = errors.New("device name no longer belongs to the partition")
)

func alignUpSector(sector, alignmentSectors uint64) uint64 {
	if sector%alignmentSectors == 0 {
		return sector
	}

	return sector + (alignmentSectors - (sector % alignmentSectors))
}

// checkGap checks if we can fit a partition of minSectors between gapStartSector and gapEndSector.
// Returns aligned start sector, aligned end sector, and true if the gap is large enough.
func checkGap(gapStartSector, gapEndSector, alignSectors, minSectors uint64) (uint64, uint64, bool) {
	if gapStartSector > gapEndSector || minSectors == 0 || alignSectors == 0 {
		return 0, 0, false
	}

	alignedGapStartSector := alignUpSector(gapStartSector, alignSectors)
	if alignedGapStartSector < gapStartSector { // overflow from alignment
		return 0, 0, false
	}

	if alignedGapStartSector > gapEndSector {
		return 0, 0, false
	}

	requiredEnd := alignedGapStartSector + minSectors - 1
	if requiredEnd < alignedGapStartSector { // overflow guard
		return 0, 0, false
	}

	if requiredEnd > gapEndSector {
		return 0, 0, false
	}

	return alignedGapStartSector, requiredEnd, true
}

func getGapSectors(gapStart, gapEnd, alignSectors uint64) uint64 {
	if gapStart > gapEnd {
		return 0
	}

	alignedStart := alignUpSector(gapStart, alignSectors)
	if alignedStart < gapStart { // overflow from alignment
		return 0
	}

	if alignedStart > gapEnd {
		return 0
	}

	return gapEnd - alignedStart + 1
}

func getSortedPartitions(partitions []*gpt.Partition) []*gpt.Partition {
	sorted := slices.Clone(partitions)
	slices.SortFunc(sorted, func(a, b *gpt.Partition) int {
		if a.Start < b.Start {
			return -1
		}
		if a.Start > b.Start {
			return 1
		}

		return 0
	})

	return sorted
}

func findAlignedFreeRegion(gptTable *gpt.Table, minSizeBytes uint64) (uint64, uint64, error) {
	if gptTable.LogicalSectorSize < 0 {
		return 0, 0, ErrInvalidSectorSize
	}
	sectorSize := uint64(gptTable.LogicalSectorSize)
	if sectorSize == 0 || alignBytes%sectorSize != 0 {
		return 0, 0, ErrInvalidSectorSize
	}
	alignSectors := alignBytes / sectorSize
	minSectors := (minSizeBytes + sectorSize - 1) / sectorSize

	// Sort by start LBA
	partitions := getSortedPartitions(gptTable.Partitions)

	// Cursor starts at first usable LBA
	cursorSector := reflect.ValueOf(gptTable).Elem().FieldByName("firstDataSector").Uint()

	var bestStart, bestEnd, bestGapSectors uint64

	// Check gaps between partitions
	for _, partition := range partitions {
		if cursorSector < partition.Start {
			gapStart := cursorSector
			gapEnd := partition.Start - 1
			startSector, endSector, bigEnough := checkGap(gapStart, gapEnd, alignSectors, minSectors)
			if bigEnough {
				gapSectors := getGapSectors(gapStart, gapEnd, alignSectors)
				if gapSectors != 0 && (bestGapSectors == 0 || gapSectors < bestGapSectors) {
					bestStart = startSector
					bestEnd = endSector
					bestGapSectors = gapSectors
				}
			}
		}
		if partition.End+1 > cursorSector {
			cursorSector = partition.End + 1
		}
	}

	// Check final gap before last usable LBA
	if cursorSector <= gptTable.LastDataSector() {
		gapStart := cursorSector
		gapEnd := gptTable.LastDataSector()
		startSector, endSector, bigEnough := checkGap(gapStart, gapEnd, alignSectors, minSectors)
		if bigEnough {
			gapSectors := getGapSectors(gapStart, gapEnd, alignSectors)
			if gapSectors != 0 && (bestGapSectors == 0 || gapSectors < bestGapSectors) {
				bestStart = startSector
				bestEnd = endSector
				bestGapSectors = gapSectors
			}
		}
	}

	if bestGapSectors == 0 {
		return 0, 0, ErrNoSuitableFreeRegionFound
	}

	return bestStart, bestEnd, nil
}

// createPartitionEntry adds a new CREATING GPT entry and waits for the kernel
// to materialize its device node, holding the device write lock for the whole
// span (GPT read-modify-write + partprobe/settle reprobe + superblock wipe).
// The CREATING type is written by the same table write that creates the
// entry, so no crash can leave an unzeroed partition that reads ready. The
// zeroing worker zeroes the body later, outside the device lock, and flips
// the entry to Linux RAID.
//
// Before it writes the entry it checks the free range against the partitions
// the kernel serves, under the same lock, so the entry never names sectors of
// a partition whose own entry is gone while the kernel still serves it.
//
//nolint:funlen // it is just long, not complex
func createPartitionEntry(ctx context.Context, deviceName string, partitionUUID string, partitionName string, partitionSizeBytes uint64) (*blkid.DeviceInfo, error) {
	unlock := lockDevice(deviceName)
	defer unlock()

	// An expired caller starts nothing. A create that has started runs to its
	// end whatever happens to the caller's deadline: nothing stops between the
	// table write and the reprobe, where the kernel does not know the entry
	// yet. The next attempt finds the partition this one created.
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	ctx = context.WithoutCancel(ctx)

	devicePath := filepath.Join("/dev", deviceName)
	disk, err := diskfs.Open(devicePath, diskfs.WithOpenMode(diskfs.ReadWrite))
	if err != nil {
		return nil, err
	}

	table, err := disk.GetPartitionTable()
	if err != nil {
		return nil, errors.Join(err, disk.Close())
	}

	gptTable, ok := table.(*gpt.Table)
	if !ok {
		return nil, errors.Join(ErrDiskNotGPT, disk.Close())
	}

	start, end, err := findAlignedFreeRegion(gptTable, partitionSizeBytes)
	if err != nil {
		return nil, errors.Join(err, disk.Close())
	}

	sectorSize := uint64(gptTable.LogicalSectorSize) //nolint:gosec // findAlignedFreeRegion refused a size that is not positive
	offsetBytes, lengthBytes := start*sectorSize, (end-start+1)*sectorSize
	sysfsDevicePath := filepath.Join(blkid.SysfsClassPath, deviceName)
	err = checkRangeUnpartitioned(sysfsDevicePath, offsetBytes, lengthBytes)
	if errors.Is(err, ErrRangeHoldsPartition) {
		// The table lists the range as free, so the partition in it is one the
		// kernel kept when its entry was removed, because something held it
		// open during that reprobe. Reprobe once more: the kernel drops it
		// unless it is still in use, and a partition in use keeps refusing
		// the range.
		probeErr := ProbeDevice(ctx, deviceName)
		if probeErr != nil {
			return nil, errors.Join(err, probeErr, disk.Close())
		}
		err = checkRangeUnpartitioned(sysfsDevicePath, offsetBytes, lengthBytes)
	}
	if err != nil {
		return nil, errors.Join(fmt.Errorf("not creating a partition on %s at offset %d, length %d: %w", deviceName, offsetBytes, lengthBytes, err), disk.Close())
	}

	partitionNumber, err := lowestFreePartitionNumber(gptTable, sysfsDevicePath)
	if err != nil {
		return nil, errors.Join(fmt.Errorf("not creating a partition on %s: %w", deviceName, err), disk.Close())
	}

	gptTable.Partitions = append(gptTable.Partitions, &gpt.Partition{
		Start: start,
		End:   end,
		Type:  CreatingType,
		Name:  partitionName,
		GUID:  partitionUUID,
		Index: partitionNumber,
	})

	err = disk.Partition(gptTable)
	if err != nil && !isPartitionTableRereadError(err) {
		return nil, errors.Join(err, disk.Close())
	}

	closeErr := disk.Close()
	if closeErr != nil {
		return nil, closeErr
	}

	return ensurePartitionVisible(ctx, deviceName, partitionUUID)
}

// CreatePartition carves a new partition and returns it CREATING: its body
// still holds whatever the reused sectors held until the zeroing worker zeroes
// it and flips it to Linux RAID. A partition still to be zeroed is a success,
// not an error, so a caller that tries the next drive on error never carves a
// duplicate.
func CreatePartition(ctx context.Context, deviceName string, partitionUUID string, partitionName string, partitionSizeBytes uint64) (*blkid.DeviceInfo, error) {
	_, err := createPartitionEntry(ctx, deviceName, partitionUUID, partitionName, partitionSizeBytes)
	if err != nil {
		return nil, err
	}

	// Re-read DeviceInfo so the returned struct reflects the wiped state. The
	// read inside ensurePartitionVisible happened before ZeroSuperblock, so
	// MDUUID (and any other eagerly-populated blkid-derived field) would
	// otherwise carry the stale on-disk value and get the partition wrongly
	// skipped as a foreign MD member (IsMeshstorMDUUID + !IsMDUUIDMatch) in
	// downstream MD assembly.
	//
	// The re-read holds the device READ lock: a concurrent writer's partprobe
	// on the same parent re-reads the entire table, tearing down and re-adding
	// every sibling partition node, so an unlocked re-read can miss the
	// partition just created.
	runlock := rlockDevice(deviceName)
	defer runlock()

	return findPartitionByPartitionUUID(ctx, deviceName, partitionUUID)
}

func ProbeDevice(ctx context.Context, parentName string) error {
	parentPath := filepath.Join("/dev", parentName)
	cmd := exec.CommandContext(ctx, "partprobe", parentPath) //nolint:gosec // ignore security risk and freezing risk here
	output, err := cmd.CombinedOutput()
	if err != nil && !strings.Contains(string(output), partprobeFailedMsg) {
		return fmt.Errorf("partprobe failed: %s: %w", strings.TrimSuffix(string(output), "\n"), err)
	}

	return nil
}

// ProbeResizePartition asks the kernel to update its in-memory partition size
// for a single partition. It runs `partx -u -n <partitionNumber> /dev/<deviceName>`.
// When the partition is busy (held by mdraid or NVMe-oF), partx falls back to
// BLKPG_RESIZE_PARTITION which succeeds without a busy check.
func ProbeResizePartition(ctx context.Context, deviceName string, partitionNumber int) error {
	devicePath := filepath.Join("/dev", deviceName)
	commandArgs := []string{"partx", "-u", "-n", strconv.Itoa(partitionNumber), devicePath}
	cmd := exec.CommandContext(ctx, commandArgs[0], commandArgs[1:]...) //nolint:gosec // no user input
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("partx update failed: %s: %w", strings.TrimSuffix(string(output), "\n"), err)
	}

	return nil
}

// udevSettleTimeout bounds one UdevSettle call.
const udevSettleTimeout = 10 * time.Second

// UdevSettle waits up to udevSettleTimeout for the host's udevd to handle
// every queued uevent. A settle that fails is only logged: the host queue is
// node-wide, so one slow event on any device would otherwise fail a step whose
// on-disk change already happened, and no step relies on the settle for
// safety (the holder check and wipefs's exclusive open guard the wipe against
// local users; neither sees an nvmet export, which callers check). It returns
// an error only when ctx itself ends.
func UdevSettle(ctx context.Context) error {
	settleCtx, cancel := context.WithTimeout(ctx, udevSettleTimeout)
	defer cancel()

	err := udevsettle.Settle(settleCtx)
	if err == nil || ctx.Err() != nil {
		return err
	}
	csilog.LogWarningS(ctx, "udev did not settle, carrying on", "error", err)

	return nil
}

//nolint:gochecknoglobals // tunable from tests; bounds the under-lock wait for a new partition
var partitionVisibleTimeout = 90 * time.Second

// ensurePartitionVisible waits for /dev/<partition> to materialize for a
// freshly created partition, then clears any stale MD/filesystem superblock
// left on the reused sectors. It runs UNDER the device write lock: its
// partprobe/udev settle reprobe the parent GPT, and ZeroSuperblock flushes the
// parent's buffers. It deliberately does NOT zero the partition body: the
// zeroing worker does that later, outside the device lock, so the long zeroing
// never serializes other GPT work on the same disk.
//
// The returned DeviceInfo is read BEFORE the wipe, so its MDUUID may be stale;
// CreatePartition re-reads after the wipe to return a clean struct.
//
//nolint:funlen // it is just long, not complex
func ensurePartitionVisible(ctx context.Context, parentName string, partitionUUID string) (*blkid.DeviceInfo, error) {
	const (
		retries       = 100
		retryInterval = 100 * time.Millisecond
	)

	// Bound the wall clock as well as the rounds: on a busy host udev queue
	// every round waits out a whole UdevSettle, all of it under the device
	// write lock. The first round always runs: the table already holds the
	// new entry, and until a reprobe the kernel does not know it.
	deadline := time.Now().Add(partitionVisibleTimeout)
	var lastErr error
	for round := range retries {
		if round > 0 && time.Now().After(deadline) {
			break
		}

		err := ProbeDevice(ctx, parentName)
		if err != nil {
			return nil, err
		}

		err = UdevSettle(ctx)
		if err != nil {
			return nil, err
		}

		partition, err := findPartitionByPartitionUUID(ctx, parentName, partitionUUID)
		if err != nil {
			lastErr = err
			time.Sleep(retryInterval)

			continue
		}

		partitionPath := filepath.Join("/dev", partition.Name)
		_, err = os.Stat(partitionPath)
		if err != nil {
			// /dev node not ready yet, wait for udev
			lastErr = err
			time.Sleep(retryInterval)

			continue
		}

		var stopErr error
		for _, holder := range partition.Holders {
			if blkid.IsMDArrayName(holder) {
				err = stopMDDevice(ctx, holder)
				if err != nil {
					stopErr = err
				}
			}
		}
		if stopErr != nil {
			lastErr = stopErr
			time.Sleep(retryInterval)

			continue
		}

		// Always wipe superblocks on freshly created partitions to clear
		// any leftover MD RAID metadata from previously deleted volumes
		// that occupied the same disk sectors.
		err = ZeroSuperblock(ctx, partition.Name, partition.ParentName)
		if err != nil {
			return nil, err
		}

		return partition, nil
	}

	if lastErr == nil {
		lastErr = ErrPartitionNotFound
	}

	return nil, lastErr
}

func stopMDDevice(ctx context.Context, deviceName string) error {
	devicePath := filepath.Join("/dev", deviceName)
	commandArgs := []string{"mdadm", "--verbose", "--stop", devicePath}
	cmd := exec.CommandContext(ctx, commandArgs[0], commandArgs[1:]...) //nolint:gosec // no user input
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("mdadm stop failed: %s: %w", strings.TrimSuffix(string(output), "\n"), err)
	}

	return nil
}

func findPartitionByPartitionUUID(ctx context.Context, parentName string, partitionUUID string) (*blkid.DeviceInfo, error) {
	partitions := blkid.ProcessDependencies(ctx, parentName)
	for _, partition := range partitions {
		if partition.PartitionUUID != partitionUUID {
			continue // UUID is not ready yet
		}

		return &partition, nil
	}

	return nil, ErrPartitionNotFound
}

//nolint:funlen // one sequence under the drive lock: match the name to its entry, wipe, drop the entry
func RemovePartition(ctx context.Context, partition *blkid.DeviceInfo) error {
	unlock := lockDevice(partition.ParentName)
	defer unlock()

	holders := blkid.GetDeviceHolders(partition.Name, true)
	if len(holders) > 0 {
		return fmt.Errorf("%w: %s", ErrPartitionInUse, strings.Join(holders, ", "))
	}

	parentPath := filepath.Join("/dev", partition.ParentName)
	disk, err := diskfs.Open(parentPath, diskfs.WithOpenMode(diskfs.ReadWrite))
	if err != nil {
		return err
	}

	table, err := disk.GetPartitionTable()
	if err != nil {
		return errors.Join(err, disk.Close())
	}

	gptTable, ok := table.(*gpt.Table)
	if !ok {
		// No table to check the name against. The caller may give the
		// partition up, and `sgdisk -e` can bring it back from the backup
		// table: leave no superblock on it.
		err = ZeroSuperblock(ctx, partition.Name, partition.ParentName)
		if err == nil {
			err = ErrDiskNotGPT
		}

		return errors.Join(err, disk.Close())
	}

	// The wipe goes by the device name, which the caller read before it took
	// the lock above. A partition number, and with it a name, goes to the next
	// new partition as soon as it is free, so the name can be another volume's
	// partition by now. The table decides: an entry that is gone was removed
	// before, and only the kernel has to catch up; an entry that is there is
	// wiped only if the kernel's partition of that name begins where the entry
	// begins, which is how the device scan ties a name to an entry.
	entryIndex := slices.IndexFunc(gptTable.Partitions, func(p *gpt.Partition) bool {
		return strings.EqualFold(p.UUID(), partition.PartitionUUID)
	})
	if entryIndex < 0 {
		return errors.Join(disk.Close(), ProbeDevice(ctx, partition.ParentName), UdevSettle(ctx))
	}
	entryOffsetBytes := gptTable.Partitions[entryIndex].Start * uint64(gptTable.LogicalSectorSize) //nolint:gosec // a sector size that is not positive matches no start, so nothing is wiped
	startSectors, err := readSysfsSectors(filepath.Join(blkid.SysfsClassPath, partition.ParentName, partition.Name, "start"))
	if err != nil || startSectors*sysfsSectorBytes != entryOffsetBytes {
		return errors.Join(fmt.Errorf("%w: %s is not %s", ErrPartitionNameStale, partition.Name, partition.PartitionUUID), err, disk.Close())
	}

	err = ZeroSuperblock(ctx, partition.Name, partition.ParentName)
	if err != nil {
		return errors.Join(err, disk.Close())
	}

	gptTable.Partitions = slices.Delete(gptTable.Partitions, entryIndex, entryIndex+1)

	err = disk.Partition(gptTable)
	if err != nil && !isPartitionTableRereadError(err) {
		return errors.Join(err, disk.Close())
	}

	err = disk.Close()
	if err != nil {
		return err
	}

	err = ProbeDevice(ctx, partition.ParentName)
	if err != nil {
		return err
	}

	err = UdevSettle(ctx)
	if err != nil {
		return err
	}

	return nil
}

//nolint:gochecknoglobals // tunable from tests; bounds the post-create udev/array-bringup wait
var waitForMDDeviceTimeout = 100 * time.Second

func WaitForMDDevice(ctx context.Context, mdDeviceName string) error {
	mdDevicePath := filepath.Join("/dev", mdDeviceName)
	// Bound the wall clock, not the iteration count: each UdevSettle can wait
	// up to udevSettleTimeout, so a fixed iteration cap could ride well past
	// the gRPC deadline. A wall-clock deadline lets us return
	// ErrMDDeviceNotFound cleanly and let kubelet retry.
	deadline := time.Now().Add(waitForMDDeviceTimeout)
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		err := UdevSettle(ctx)
		if err != nil {
			return err
		}
		_, err = os.Stat(mdDevicePath)
		if err == nil {
			return nil
		}
		time.Sleep(100 * time.Millisecond) //nolint:mnd // 100ms poll interval
	}

	return fmt.Errorf("%w: %s", ErrMDDeviceNotFound, mdDeviceName)
}

// ZeroSuperblock erases every signature on the partition. The partition's own
// page cache is dropped first: nvmet and md write below it, so a page cached
// while either held the partition can hide a superblock from wipefs and mdadm.
func ZeroSuperblock(ctx context.Context, partitionName string, parentName string) error {
	commandArgs := []string{"blockdev", "--flushbufs", filepath.Join("/dev", partitionName)}
	cmd := exec.CommandContext(ctx, commandArgs[0], commandArgs[1:]...) //nolint:gosec // ignore security risk, no user input
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("blockdev flushbufs failed: %s: %w", strings.TrimSuffix(string(output), "\n"), err)
	}

	commandArgs = []string{"wipefs", "--all", filepath.Join("/dev", partitionName)}
	cmd = exec.CommandContext(ctx, commandArgs[0], commandArgs[1:]...) //nolint:gosec // ignore security risk, no user input
	output, err = cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("wipefs failed: %s: %w", strings.TrimSuffix(string(output), "\n"), err)
	}

	commandArgs = []string{"mdadm", "--zero-superblock", filepath.Join("/dev", partitionName)}
	cmd = exec.CommandContext(ctx, commandArgs[0], commandArgs[1:]...) //nolint:gosec // ignore security risk, no user input
	output, err = cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("mdadm zero superblock failed: %s: %w", strings.TrimSuffix(string(output), "\n"), err)
	}

	commandArgs = []string{"blockdev", "--flushbufs", filepath.Join("/dev", parentName)}
	cmd = exec.CommandContext(ctx, commandArgs[0], commandArgs[1:]...) //nolint:gosec // ignore security risk, no user input
	output, err = cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("blockdev flushbufs failed: %s: %w", strings.TrimSuffix(string(output), "\n"), err)
	}

	return nil
}

// FormatXFS runs mkfs.xfs and reports whether it did. Details https://wiki.archlinux.org/title/XFS
//
// A device that already carries a completed XFS with fsUUID is left untouched:
// fsUUID is derived from the volume ID, so that filesystem is the volume's own,
// and its data must outlive a caller that lost track of the format (a CR whose
// spec.formattedAt a restore or a lossy writer dropped). Anything else — no
// signature, another filesystem's stale one, an interrupted mkfs.xfs — is
// overwritten. A device whose superblock cannot be read is not formatted.
//
// Flag rationale:
//
//	-f                             force overwrite of any existing signature.
//	-K                             no discard: members are zeroed; on
//	                               drives whose deallocated blocks need
//	                               not read zero a discard could make
//	                               mirror copies differ again.
//	-s size=4096                   match NVMe 4 KiB LBA. XFS sector size is
//	                               the atomic unit for metadata and log
//	                               writes; aligning to device LBA
//	                               eliminates sub-sector RMW at the
//	                               controller.
//	-b size=4096                   default FS block size. With 8 KiB
//	                               application pages (e.g. PostgreSQL) each
//	                               page is two contiguous FS blocks issued
//	                               as one bio. LBS (bsize > PAGE_SIZE)
//	                               landed in kernel 6.12 but has an
//	                               unresolved redo-log regression — NOT
//	                               recommended.
//	-i size=512                    default once crc=1 is enabled. 256 B
//	                               inodes are incompatible with V5 and
//	                               force the deprecated V4 format.
//	-m crc=1                       required for finobt / reflink / sparse;
//	                               CRC32c is hardware-accelerated. V4
//	                               removal is scheduled for Sep 2030.
//	-m finobt=1                    free-inode btree; zero steady-state
//	                               cost.
//	-m reflink=0                   explicit OFF. Nothing in the stack uses
//	                               FICLONE; enabling it forces every write
//	                               to consult the refcount btree and
//	                               degrades latency predictability.
//	-m rmapbt=0                    reverse-map btree is for xfs_scrub
//	                               only; non-trivial per-allocation cost.
//	-m bigtime=1                   extend timestamps to year 2486.
//	-m inobtcount=1                inode-btree count; speeds mount.
//	-m metadir=0                   upstream kernels before 6.13 refuse to
//	                               mount it; its persistent quota flags
//	                               are unused (volumes mount noquota).
//	-n parent=0                    parent pointers serve online scrub and
//	                               repair, which the driver never runs;
//	                               they slow create, rename and unlink on
//	                               6.12 kernels.
//	-i exchange=0                  file content exchange; experimental in
//	                               6.12 and nothing in the stack uses it.
//	-l version=2                   V1 is pre-2.4 deprecated; V2 supports
//	                               ≥ 32 KiB log buffers and stripe-aligned
//	                               log writes.
//	-l lazy-count=1                removes the superblock counter from the
//	                               hot path. Implicit on V5, set explicit
//	                               for self-documentation.
//	-l internal                    explicit: do NOT use an external log
//	                               (logdev=). External logs add a second
//	                               failure domain and delayed logging
//	                               since 2.6.39 amortises most of the
//	                               internal-log cost anyway.
//
// RAID10 only:
//
//	-d su=64k                      match mdraid chunk=64K (see
//	                               mdraid.Create). XFS stripe-aligns
//	                               allocations on files > 512 KiB, so
//	                               large segment files align cleanly
//	                               across all mirror pairs.
//	-d sw=<stripeWidth>          number of data copies per stripe. For
//	                               RAID10 n2 with 4 members sw=2.
//	-l su=4096                     log stripe unit pinned to the FS block
//	                               size. A large log su pads every small
//	                               commit-path log write — devastating for
//	                               fsync latency. Red Hat PTG §8.4: "set
//	                               the log stripe unit to 1 block so that
//	                               unaligned log writes are triggered as
//	                               possible".
//
// RAID1 only: -d su=/-d sw= and -l su= are OMITTED. md exports no stripe
// geometry for RAID1 (blkid_get_topology returns zero); forcing any
// stripe unit is meaningless (every block is fully mirrored) and can
// cause log padding waste.
//
// Options that depend on the size of the md array and on nothing else:
// stripeWidth changes only su and sw above.
//
// XFS divides the device into allocation groups of equal size. Each group
// keeps its own free space and inodes under its own locks, so writers in
// different groups do not wait for each other. The log is the journal of
// XFS: every change of metadata is written there first. It lies inside one
// group. The size of a group and the size of the log are fixed at the format:
// a resize only appends groups of the same size and leaves the log as it is.
// The values are therefore chosen for a volume that will grow.
//
//	md array, MiB      groups       log, MiB
//	300 to 1151        size / 72    64
//	1152 to 3839       16           size / 20, at least 64
//	3840 to 16639      32           group size - 8
//	16640 to 32 TiB    32           512
//	above 32 TiB       1 per TiB    512
//
// Example: the md array of a 2Gi volume has 2045 MiB, which gives 16 groups
// and a log of 2045 / 20 = 102 MiB.
//
//	-d agcount=<n>                 the XFS tuning guide advises at least
//	                               32 groups for many parallel writers. A
//	                               new file goes to the group of its
//	                               directory, so directories made before
//	                               a resize stay in the first groups: too
//	                               few of those slow parallel creates and
//	                               deletes for good. Not more than 32: a
//	                               resize adds groups, and the same guide
//	                               advises against more than a few
//	                               hundred. 32 become about 256 when a
//	                               volume grows to 8 times its size.
//	                               Small volumes get fewer, because a
//	                               group must be large enough to hold the
//	                               log. The largest volumes get more,
//	                               because a group must be smaller than
//	                               1 TiB.
//	-l size=<n>m                   mkfs.xfs refuses a log below 64 MiB. A
//	                               small log fills up fast, and XFS must
//	                               then write the changed metadata to its
//	                               final place more often. A large log
//	                               takes space (size / 20 is 5 % of the
//	                               volume) and makes the mount after a
//	                               crash slow, hence 512: that mount
//	                               replays the log. This is slowest after
//	                               a database whose synced commits each
//	                               change metadata, because they are
//	                               replayed one by one. Always given:
//	                               without a size mkfs.xfs goes by the
//	                               CPU count of the node that formats.
//
// Not set here, deliberately:
//
//	-b size=8192/16384             see -b above (LBS not production-ready
//	                               as of kernel 6.12).
func FormatXFS(ctx context.Context, deviceName string, fsUUID string, stripeWidth int) (bool, error) {
	deviceSize := blkid.GetDeviceSize(deviceName)
	devicePath := filepath.Join("/dev", deviceName)

	existingFSUUID, err := blkid.GetXFSUUID(ctx, devicePath)
	if err != nil {
		return false, fmt.Errorf("refusing to format %s, its superblock is unreadable: %w", devicePath, err)
	}
	if existingFSUUID != "" && strings.EqualFold(existingFSUUID, fsUUID) {
		return false, nil
	}

	commandArgs := []string{
		"mkfs.xfs", "-f", "-K",
		"-s", "size=4096",
		"-b", "size=4096",
		"-i", "size=512,exchange=0",
		"-n", "parent=0",
		"-m", "crc=1,finobt=1,reflink=0,rmapbt=0,bigtime=1,inobtcount=1,metadir=0,uuid=" + fsUUID,
	}

	dataOpts, logOpts := buildDynamicOpts(stripeWidth, deviceSize)

	if len(dataOpts) > 0 {
		commandArgs = append(commandArgs, "-d", strings.Join(dataOpts, ","))
	}
	if len(logOpts) > 0 {
		commandArgs = append(commandArgs, "-l", strings.Join(logOpts, ","))
	}
	commandArgs = append(commandArgs, devicePath)

	cmd := exec.CommandContext(ctx, commandArgs[0], commandArgs[1:]...) //nolint:gosec // ignore security risk and freezing risk here
	output, err := cmd.CombinedOutput()
	if err != nil {
		return false, fmt.Errorf("xfs format failed: %s: %w", strings.TrimSuffix(string(output), "\n"), err)
	}

	return true, nil
}

// buildDynamicOpts returns the -d and -l options of mkfs.xfs for an md array
// of deviceSize bytes, 0 when the size could not be read. The doc above
// FormatXFS says what the options mean and why they have these values; the
// comments here say where each number comes from. A wrong number shows late:
// mkfs.xfs refuses a log that does not fit into a group, NodeStageVolume
// fails on every retry, and the pod never starts.
func buildDynamicOpts(stripeWidth int, deviceSize uint64) ([]string, []string) {
	const (
		minAllocationGroupMiB uint64 = 72            // the smallest log, 64 MiB, plus logSpareMiB
		maxAllocationGroupMiB uint64 = 1024*1024 - 1 // XFS allows 1 TiB less one block; in whole MiB that is 1 TiB less 1 MiB
		logSpareMiB           uint64 = 8             // kept free beside the log in its group; mkfs.xfs needs less than 1 MiB, the rest is margin
	)
	deviceSizeMiB := deviceSize / (1024 * 1024) //nolint:mnd // bytes to MiB

	// 300 MiB, the smallest device mkfs.xfs accepts, gives 300/72 = 4 groups.
	// The floor of 4 acts only on smaller devices and on an unknown size (0);
	// without it the log size below would divide by zero.
	// At 16 groups the count stops and the groups grow instead, which makes
	// room for a larger log, until 32 groups of 120 MiB fit. That step is at
	// 3840 MiB, not at a round 4096: the md array of a 4Gi volume has only
	// 4090 MiB and would miss it.
	// Above 32 TiB the count is the size divided by the largest group, rounded
	// up.
	allocationGroupCount := min(max(deviceSizeMiB/minAllocationGroupMiB, 4), 16) //nolint:mnd // see the doc above FormatXFS
	if deviceSizeMiB >= 32*120 {                                                 //nolint:mnd // 32 groups, each with room for a log of 112 MiB
		allocationGroupCount = max(32, (deviceSizeMiB+maxAllocationGroupMiB-1)/maxAllocationGroupMiB) //nolint:mnd // see the doc above FormatXFS
	}
	// The last term keeps the log inside one group. It wraps around on a
	// device below 32 MiB (unsigned); min() then takes size/20, and the
	// result is 64.
	logSizeMiB := max(64, min(512, deviceSizeMiB/20, deviceSizeMiB/allocationGroupCount-logSpareMiB)) //nolint:mnd // see the doc above FormatXFS

	dataOpts := []string{}
	logOpts := []string{"internal", "version=2", "lazy-count=1"}
	if stripeWidth >= 2 { //nolint:mnd,revive // stripeWidth ≥ 2 indicates a RAID10 stripe
		// Stripe geometry must match the md chunk regardless of size.
		dataOpts = append(dataOpts, "su=64k", fmt.Sprintf("sw=%d", stripeWidth))
		logOpts = append(logOpts, "su=4096")
	}
	dataOpts = append(dataOpts, fmt.Sprintf("agcount=%d", allocationGroupCount))
	logOpts = append(logOpts, fmt.Sprintf("size=%dm", logSizeMiB))

	return dataOpts, logOpts
}

// GrowPartition grows an existing GPT partition to the new size by rewriting
// the partition entry with an extended End sector. The new size must be larger
// than the current partition size. The partition is identified by its UUID.
// The free space immediately after the partition must be large enough to
// accommodate the growth.
//
//nolint:funlen // it is just long, not complex
func GrowPartition(ctx context.Context, deviceName string, partitionUUID string, newSizeBytes uint64) error {
	unlock := lockDevice(deviceName)
	defer unlock()

	devicePath := filepath.Join("/dev", deviceName)
	disk, err := diskfs.Open(devicePath, diskfs.WithOpenMode(diskfs.ReadWrite))
	if err != nil {
		return err
	}

	table, err := disk.GetPartitionTable()
	if err != nil {
		return errors.Join(err, disk.Close())
	}

	gptTable, ok := table.(*gpt.Table)
	if !ok {
		return errors.Join(ErrDiskNotGPT, disk.Close())
	}

	if gptTable.LogicalSectorSize < 0 {
		return errors.Join(ErrInvalidSectorSize, disk.Close())
	}
	sectorSize := uint64(gptTable.LogicalSectorSize)
	if sectorSize == 0 || alignBytes%sectorSize != 0 {
		return errors.Join(ErrInvalidSectorSize, disk.Close())
	}
	newSizeSectors := (newSizeBytes + sectorSize - 1) / sectorSize

	// Find the partition by UUID
	partIndex := -1
	for idx, partition := range gptTable.Partitions {
		if strings.EqualFold(partition.UUID(), partitionUUID) {
			partIndex = idx
			break
		}
	}
	if partIndex == -1 {
		return errors.Join(ErrPartitionNotFound, disk.Close())
	}

	partition := gptTable.Partitions[partIndex]
	currentSizeSectors := partition.End - partition.Start + 1
	if newSizeSectors <= currentSizeSectors {
		// The on-disk GPT already reflects the target size. A prior call may
		// have crashed after writing the table but before the kernel re-read
		// the new size: disk.Partition tolerates the BLKRRPART-busy error for
		// in-use members, so the GPT can be grown on disk while the kernel
		// partition keeps the old (smaller) size. Re-run the partx update +
		// settle so the kernel view converges to the table instead of leaving
		// the grow half-applied. Cheap when already in sync (partx -u is a
		// no-op that just re-reads the current size).
		partitionNumber := partition.GetIndex()
		closeErr := disk.Close()
		if closeErr != nil {
			return closeErr
		}
		err = ProbeResizePartition(ctx, deviceName, partitionNumber)
		if err != nil {
			return err
		}

		return UdevSettle(ctx)
	}

	// Check that the new end sector doesn't overlap the next partition or exceed disk bounds
	newEnd := partition.Start + newSizeSectors - 1
	sortedPartitions := getSortedPartitions(gptTable.Partitions)
	for _, other := range sortedPartitions {
		if other.Start <= partition.Start {
			continue
		}
		if newEnd >= other.Start {
			return errors.Join(fmt.Errorf("%w: not enough free space after partition to grow", ErrNoSuitableFreeRegionFound), disk.Close())
		}

		break // only need to check the immediate next partition
	}
	if newEnd > gptTable.LastDataSector() {
		return errors.Join(fmt.Errorf("%w: new size exceeds disk bounds", ErrNoSuitableFreeRegionFound), disk.Close())
	}

	gptTable.Partitions[partIndex].End = newEnd
	gptTable.Partitions[partIndex].Size = (newEnd - partition.Start + 1) * sectorSize

	err = disk.Partition(gptTable)
	if err != nil && !isPartitionTableRereadError(err) {
		return errors.Join(err, disk.Close())
	}

	closeErr := disk.Close()
	if closeErr != nil {
		return closeErr
	}

	partitionNumber := gptTable.Partitions[partIndex].GetIndex()
	err = ProbeResizePartition(ctx, deviceName, partitionNumber)
	if err != nil {
		return err
	}

	return UdevSettle(ctx)
}

// GrowXFS runs `xfs_growfs` on a mounted XFS filesystem to expand it to fill
// the underlying device.
func GrowXFS(ctx context.Context, mountPath string) error {
	commandArgs := []string{"xfs_growfs", mountPath}
	cmd := exec.CommandContext(ctx, commandArgs[0], commandArgs[1:]...) //nolint:gosec // no user input
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("xfs_growfs failed: %s: %w", strings.TrimSuffix(string(output), "\n"), err)
	}

	return nil
}

//nolint:gochecknoglobals // tunable from tests; bounds the wait for a drive's partition table
var biggestGapTimeout = 5 * time.Second

// GetBiggestGap finds the size of the biggest gap on deviceName: the largest
// new partition the drive can take. A drive without a free partition number
// takes none, so it reports 0, whatever its free space. A drive whose table
// does not read within biggestGapTimeout reports -1 (free space unknown); the
// read left behind ends when the drive answers or fails.
func GetBiggestGap(deviceName string) (int64, error) {
	type gapResult struct {
		gapBytes uint64
		err      error
	}
	results := make(chan gapResult, 1)
	go func() {
		gapBytes, err := readBiggestGap(deviceName)
		results <- gapResult{gapBytes, err}
	}()

	select {
	case result := <-results:
		return int64(result.gapBytes), result.err //nolint:gosec // a gap is smaller than the disk, far below 2^63 bytes
	case <-time.After(biggestGapTimeout):
		klog.InfoS("partition table did not read in time, reporting free space as unknown (-1)", "severity", "WARNING", "device", deviceName, "timeout", biggestGapTimeout)

		return -1, nil
	}
}

// readBiggestGap reads deviceName's partition table and returns its biggest
// aligned gap.
func readBiggestGap(deviceName string) (uint64, error) {
	runlock := rlockDevice(deviceName)
	defer runlock()

	devicePath := filepath.Join("/dev", deviceName)
	disk, err := diskfs.Open(devicePath, diskfs.WithOpenMode(diskfs.ReadOnly))
	if err != nil {
		return 0, err
	}
	defer disk.Close() //nolint:errcheck // best-effort close

	table, err := disk.GetPartitionTable()
	if err != nil {
		return 0, fmt.Errorf("%w: %w", ErrDiskNotGPT, err)
	}

	gptTable, ok := table.(*gpt.Table)
	if !ok {
		return 0, ErrDiskNotGPT
	}

	if gptTable.LogicalSectorSize < 0 {
		return 0, ErrInvalidSectorSize
	}
	sectorSize := uint64(gptTable.LogicalSectorSize)
	if sectorSize == 0 || alignBytes%sectorSize != 0 {
		return 0, ErrInvalidSectorSize
	}

	// The create asks the same rule under the same lock.
	_, err = lowestFreePartitionNumber(gptTable, filepath.Join(blkid.SysfsClassPath, deviceName))
	if errors.Is(err, ErrNoFreePartitionNumber) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}

	alignSectors := alignBytes / sectorSize

	// Start from the first usable sector
	cursorSector := reflect.ValueOf(gptTable).Elem().FieldByName("firstDataSector").Uint()

	var maxGapSectors uint64
	for _, partition := range getSortedPartitions(gptTable.Partitions) {
		if cursorSector < partition.Start {
			sizeSectors := getGapSectors(cursorSector, partition.Start-1, alignSectors)
			if sizeSectors > maxGapSectors {
				maxGapSectors = sizeSectors
			}
		}
		if partition.End+1 > cursorSector {
			cursorSector = partition.End + 1
		}
	}

	if cursorSector <= gptTable.LastDataSector() {
		sizeSectors := getGapSectors(cursorSector, gptTable.LastDataSector(), alignSectors)
		if sizeSectors > maxGapSectors {
			maxGapSectors = sizeSectors
		}
	}

	return maxGapSectors * sectorSize, nil
}

// HasGPT returns true if the device has a GPT partition table.
func HasGPT(deviceName string) bool {
	runlock := rlockDevice(deviceName)
	defer runlock()

	devicePath := filepath.Join("/dev", deviceName)
	disk, err := diskfs.Open(devicePath, diskfs.WithOpenMode(diskfs.ReadOnly))
	if err != nil {
		return false
	}
	defer disk.Close() //nolint:errcheck // best-effort close

	table, err := disk.GetPartitionTable()
	if err != nil {
		return false
	}

	_, ok := table.(*gpt.Table)

	return ok
}

// FormatNVMeNamespace formats the NVMe namespace to the specified block size (e.g. 4096).
// This uses "nvme format" with --block-size to convert the namespace sector size.
// WARNING: This destroys all data on the namespace.
func FormatNVMeNamespace(ctx context.Context, deviceName string, blockSize uint16) error {
	devicePath := filepath.Join("/dev", deviceName)
	blockSizeStr := strconv.FormatUint(uint64(blockSize), 10)
	commandArgs := []string{"nvme", "format", devicePath, "--block-size=" + blockSizeStr, "--force"}
	cmd := exec.CommandContext(ctx, commandArgs[0], commandArgs[1:]...) //nolint:gosec // no user input
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("nvme format failed: %s: %w", strings.TrimSuffix(string(output), "\n"), err)
	}

	return nil
}
