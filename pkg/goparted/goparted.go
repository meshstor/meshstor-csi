package goparted

import (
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
	"github.com/meshstor/meshstor-csi/pkg/blkidprobe"
	"golang.org/x/sys/unix"
	"k8s.io/klog"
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

//nolint:revive // it is readable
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

//nolint:revive,cyclop // it is still readable
func CreatePartition(diskPath string, partitionUUID string, partitionName string, partitionSizeBytes uint64) (string, error) {
	disk, err := diskfs.Open(diskPath, diskfs.WithOpenMode(diskfs.ReadWrite))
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

	return ensurePartitionDevNode(diskPath, start, partitionUUID)
}

func ProbeDevice(diskPath string) error {
	cmd := exec.Command("partprobe", diskPath) //nolint:gosec,noctx // ignore security risk and freezing risk here
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("partprobe %s failed: %s: %w", diskPath, string(output), err)
	}

	return nil
}

// ensurePartitionDevNode ensures /dev/<partition> exists for a freshly created partition.
// We locate the partition in sysfs by matching start+size (in sectors) and, if the /dev node is missing,
// create it (equivalent to: mknod /dev/<name> b <major> <minor>).
//
//nolint:revive // it is not complex, just long
func ensurePartitionDevNode(diskPath string, startSector uint64, partitionUUID string) (string, error) {
	parent := filepath.Base(diskPath)

	const (
		retries       = 100
		retryInterval = 100 * time.Millisecond
	)

	var lastErr error
	for range retries {
		err := ProbeDevice(diskPath)
		if err != nil {
			return "", err
		}

		err = createMknodBlockDevices(diskPath)
		if err != nil {
			return "", err
		}

		partName, err := findPartitionByStart(parent, startSector, partitionUUID)
		if err != nil {
			lastErr = err
			time.Sleep(retryInterval)

			continue
		}

		devPath := filepath.Join("/dev", partName)
		_, err = os.Stat(devPath)
		if err == nil {
			// Partition is found
			return partName, nil
		}
	}

	if lastErr == nil {
		lastErr = ErrPartitionNotFound
	}

	return "", lastErr
}

func findPartitionByStart(parent string, startSector uint64, partitionUUID string) (string, error) {
	devices := blkidprobe.ProcessDependencies(parent)
	for _, device := range devices {
		if device.StartSector != startSector {
			continue
		}

		if device.PartUUID != partitionUUID {
			continue // UUID is not ready yet
		}
		klog.Infof("Found device: %s, PARTUUID: %s", device.Name, device.PartUUID)

		return device.Name, nil
	}

	return "", ErrPartitionNotFound
}

//nolint:revive // it is not complex, just long
func createMknodBlockDevices(diskPath string) error {
	parent := filepath.Base(diskPath)
	lines, err := os.ReadFile("/proc/partitions")
	if err != nil {
		return err
	}

	for line := range strings.SplitSeq(string(lines), "\n") {
		columns := strings.Fields(line)
		if len(columns) < 4 { //nolint:mnd // file has 4 columns
			continue
		}

		devName := columns[3]
		if !strings.HasPrefix(devName, parent) {
			continue // skip devices that are not part of the parent
		}

		majNum, err := strconv.ParseUint(columns[0], 10, 32)
		if err != nil {
			continue
		}
		minNum, err := strconv.ParseUint(columns[1], 10, 32)
		if err != nil {
			continue
		}

		devPath := filepath.Join("/dev", devName)
		_, err = os.Stat(devPath)
		if err == nil {
			continue // already exists
		}

		err = createMknodBlockDevice(devPath, uint32(majNum), uint32(minNum))
		if err != nil {
			return err
		}
	}

	return nil
}

func RemovePartition(diskPath string, partitionUUID string) error {
	disk, err := diskfs.Open(diskPath, diskfs.WithOpenMode(diskfs.ReadWrite))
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
		return p.GUID == partitionUUID
	})

	err = disk.Partition(gptTable)
	if err != nil {
		return err
	}

	return disk.Close()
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

func createMknodBlockDevice(path string, majNum uint32, minNum uint32) error {
	// S_IFBLK | 0660
	mode := uint32(unix.S_IFBLK | 0o660)   //nolint:mnd // mode is 0660
	dev := int(unix.Mkdev(majNum, minNum)) //nolint:gosec // overflow is not possible here, right?

	err := unix.Mknod(path, mode, dev)
	if err != nil && !errors.Is(err, unix.EEXIST) {
		return fmt.Errorf("mknod %s b %d %d failed: %w", path, majNum, minNum, err)
	}

	return nil
}

func FormatXFS(devicePath string, fsUUID string) error {
	// https://doc.beegfs.io/latest/advanced_topics/storage_tuning.html
	// mkfs.xfs -d su=128k,sw=8 -l version=2,su=128k -isize=512 agcount=128 /dev/sdX
	commandArgs := []string{"mkfs.xfs", "-f", "-m", "uuid=" + fsUUID, devicePath}
	cmd := exec.Command(commandArgs[0], commandArgs[1:]...) //nolint:gosec,noctx // ignore security risk and freezing risk here
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("xfs format failed: %s: %w", string(output), err)
	}

	return nil
}

// GetBiggestGap finds the size of the biggest gap on diskPath.
//
//nolint:revive,cyclop // it is still readable
func GetBiggestGap(diskPath string) (uint64, error) {
	disk, err := diskfs.Open(diskPath, diskfs.WithOpenMode(diskfs.ReadOnly))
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
