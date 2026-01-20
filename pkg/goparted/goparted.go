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
	"strings"
	"time"

	"github.com/diskfs/go-diskfs"
	"github.com/diskfs/go-diskfs/partition/gpt"

	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

const alignBytes = uint64(1024 * 1024) // 1 MiB

var (
	ErrInvalidSectorSize         = errors.New("invalid sector size")
	ErrNoSuitableFreeRegionFound = errors.New("no suitable free region found")
	ErrDiskNotGPT                = errors.New("disk is not GPT")
	ErrPartitionNotFound         = errors.New("partition not found after 10 seconds")
	ErrPartitionDevNodeNotFound  = errors.New("partition exists in sysfs but has no /dev node")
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

	// Check gaps between partitions
	for _, partition := range partitions {
		if cursorSector < partition.Start {
			startSector, endSector, bigEnough := checkGap(cursorSector, partition.Start-1, alignSectors, minSectors)
			if bigEnough {
				return startSector, endSector, nil
			}
		}
		if partition.End+1 > cursorSector {
			cursorSector = partition.End + 1
		}
	}

	// Check final gap before last usable LBA
	if cursorSector <= gptTable.LastDataSector() {
		startSector, endSector, bigEnough := checkGap(cursorSector, gptTable.LastDataSector(), alignSectors, minSectors)
		if bigEnough {
			return startSector, endSector, nil
		}
	}

	return 0, 0, ErrNoSuitableFreeRegionFound
}

func CreatePartition(ctx context.Context, devicePath string, partitionUUID string, partitionName string, partitionSizeBytes uint64) (string, error) {
	disk, err := diskfs.Open(devicePath, diskfs.WithOpenMode(diskfs.ReadWrite))
	if err != nil {
		return "", err
	}

	table, err := disk.GetPartitionTable()
	if err != nil {
		return "", err
	}

	gptTable, ok := table.(*gpt.Table)
	if !ok {
		return "", ErrDiskNotGPT
	}

	start, end, err := findAlignedFreeRegion(gptTable, partitionSizeBytes)
	if err != nil {
		return "", err
	}

	gptTable.Partitions = append(gptTable.Partitions, &gpt.Partition{
		Start: start,
		End:   end,
		Type:  gpt.LinuxRAID,
		Name:  partitionName,
		GUID:  partitionUUID,
	})

	err = disk.Partition(gptTable)
	if err != nil {
		if !strings.Contains(err.Error(), "unable to re-read the partition table. Kernel still uses old partition table") {
			return "", err
		}
	}

	closeErr := disk.Close()
	if closeErr != nil {
		return "", closeErr
	}

	return ensurePartitionDevNode(ctx, devicePath, partitionUUID)
}

func ProbeDevice(ctx context.Context, devicePath string) error {
	cmd := exec.CommandContext(ctx, "partprobe", devicePath) //nolint:gosec // ignore security risk and freezing risk here
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("partprobe failed: %s: %w", strings.TrimSuffix(string(output), "\n"), err)
	}

	return nil
}

func UdevSettle(ctx context.Context) error {
	cmd := exec.CommandContext(ctx, "udevadm", "settle", "--timeout=10") //nolint:gosec // ignore security risk and freezing risk here
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("udevadm settle failed: %s: %w", strings.TrimSuffix(string(output), "\n"), err)
	}

	return nil
}

// ensurePartitionDevNode ensures /dev/<partition> exists for a freshly created partition.
// We locate the partition in sysfs by matching start+size (in sectors) and, if the /dev node is missing,
// create it (equivalent to: mknod /dev/<name> b <major> <minor>).
func ensurePartitionDevNode(ctx context.Context, devicePath string, partitionUUID string) (string, error) {
	parent := filepath.Base(devicePath)

	const (
		retries       = 100
		retryInterval = 100 * time.Millisecond
	)

	var lastErr error
	for range retries {
		err := ProbeDevice(ctx, devicePath)
		if err != nil {
			return "", err
		}

		err = UdevSettle(ctx)
		if err != nil {
			return "", err
		}

		partitionName, err := findPartitionByPartUUID(parent, partitionUUID)
		if err != nil {
			lastErr = err
			time.Sleep(retryInterval)

			continue
		}

		devicePath := filepath.Join("/dev", partitionName)
		_, err = os.Stat(devicePath)
		if err == nil {
			// Partition is found
			return partitionName, nil
		}

		err = zeroPartition(ctx, devicePath)
		if err != nil {
			return "", err
		}
	}

	if lastErr == nil {
		lastErr = ErrPartitionNotFound
	}

	return "", lastErr
}

func findPartitionByPartUUID(parent string, partitionUUID string) (string, error) {
	devices := blkid.ProcessDependencies(parent)
	for _, device := range devices {
		if device.PartitionUUID != partitionUUID {
			continue // UUID is not ready yet
		}

		return device.Name, nil
	}

	return "", ErrPartitionNotFound
}

func RemovePartition(ctx context.Context, devicePath string, partitionPath string, partitionUUID string) error {
	err := zeroFSSuperblock(ctx, partitionPath)
	if err != nil {
		return err
	}

	disk, err := diskfs.Open(devicePath, diskfs.WithOpenMode(diskfs.ReadWrite))
	if err != nil {
		return err
	}

	table, err := disk.GetPartitionTable()
	if err != nil {
		return err
	}

	gptTable, ok := table.(*gpt.Table)
	if !ok {
		return ErrDiskNotGPT
	}

	gptTable.Partitions = slices.DeleteFunc(gptTable.Partitions, func(p *gpt.Partition) bool {
		return strings.EqualFold(p.UUID(), partitionUUID)
	})

	err = disk.Partition(gptTable)
	if err != nil {
		if !strings.Contains(err.Error(), "unable to re-read the partition table. Kernel still uses old partition table") {
			return err
		}
	}

	err = disk.Close()
	if err != nil {
		return err
	}

	err = ProbeDevice(ctx, devicePath)
	if err != nil {
		return err
	}

	err = UdevSettle(ctx)
	if err != nil {
		return err
	}

	return nil
}

func WaitForDevice(devicePath string) error {
	for range 100 { // 100 * 0.1s = 10s
		_, err := os.Stat(devicePath)
		if err == nil {
			return nil
		}
		time.Sleep(100 * time.Millisecond) //nolint:mnd // 100ms is 0.1 second
	}

	return fmt.Errorf("%w: %s", ErrPartitionNotFound, devicePath)
}

func zeroFSSuperblock(ctx context.Context, partitionPath string) error {
	commandArgs := []string{"wipefs", "--all", partitionPath}
	cmd := exec.CommandContext(ctx, commandArgs[0], commandArgs[1:]...) //nolint:gosec // ignore security risk, no user input
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("wipefs failed: %s: %w", strings.TrimSuffix(string(output), "\n"), err)
	}

	return nil
}

func zeroPartition(ctx context.Context, partitionPath string) error {
	commandArgs := []string{"shred", "-f", "-n", "1", "-z", "-v", partitionPath}
	cmd := exec.CommandContext(ctx, commandArgs[0], commandArgs[1:]...) //nolint:gosec // ignore security risk, no user input
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("shred failed: %s: %w", strings.TrimSuffix(string(output), "\n"), err)
	}

	return nil
}

func FormatXFS(ctx context.Context, devicePath string, fsUUID string) error {
	// https://doc.beegfs.io/latest/advanced_topics/storage_tuning.html#formatting-options
	commandArgs := []string{
		"mkfs.xfs", "-f",
		"-i", "size=512",
		"-s", "size=4k",
		// TODO: "-d", "agcount=32", // for raid10 use: "-d", "agcount=32,su=512k,sw=2",
		"-l", "version=2", // for raid10 use: "-l", "version=2,su=512k",
		"-m", "uuid=" + fsUUID, devicePath,
	}
	cmd := exec.CommandContext(ctx, commandArgs[0], commandArgs[1:]...) //nolint:gosec // ignore security risk and freezing risk here
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("xfs format failed: %s: %w", strings.TrimSuffix(string(output), "\n"), err)
	}

	return nil
}

// GetBiggestGap finds the size of the biggest gap on devicePath.
func GetBiggestGap(devicePath string) (uint64, error) {
	disk, err := diskfs.Open(devicePath, diskfs.WithOpenMode(diskfs.ReadOnly))
	if err != nil {
		return 0, err
	}

	table, err := disk.GetPartitionTable()
	if err != nil {
		return 0, err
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

	alignSectors := alignBytes / sectorSize
	partitions := getSortedPartitions(gptTable.Partitions)

	// Start from the first usable sector
	cursorSector := reflect.ValueOf(gptTable).Elem().FieldByName("firstDataSector").Uint()

	var maxGapSectors uint64
	for _, partition := range partitions {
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

	return maxGapSectors * sectorSize, disk.Close()
}
