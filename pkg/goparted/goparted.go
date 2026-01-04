package goparted

import (
	"errors"
	"reflect"
	"slices"

	"github.com/diskfs/go-diskfs"
	"github.com/diskfs/go-diskfs/partition/gpt"
)

const alignBytes = uint64(1024 * 1024) // 1 MiB

var (
	ErrInvalidSectorSize         = errors.New("invalid sector size")
	ErrNoSuitableFreeRegionFound = errors.New("no suitable free region found")
	ErrDiskNotGPT                = errors.New("disk is not GPT")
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

func CreatePartition(diskPath string, partitionName string, partitionUUID string, partitionSizeBytes uint64) error {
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

	start, end, err := findAlignedFreeRegion(gptTable, partitionSizeBytes)
	if err != nil {
		return err
	}

	newPartition := &gpt.Partition{
		Start: start,
		End:   end,
		Type:  gpt.LinuxRAID,
		Name:  partitionName,
		GUID:  partitionUUID,
	}

	gptTable.Partitions = append(gptTable.Partitions, newPartition)

	err = disk.Partition(gptTable)
	if err != nil {
		return err
	}

	return disk.Close()
}
