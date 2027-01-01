// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package goparted //nolint:testpackage // testing unexported functions

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

// tablePartitionNumbers is how many numbers the scratch drive's GPT has, as
// parted and sgdisk make it.
const tablePartitionNumbers = 128

// servedNumbers returns the partition numbers the kernel serves on the drive.
func servedNumbers(t *testing.T, deviceName string) []int {
	t.Helper()

	entries, err := os.ReadDir(filepath.Join(blkid.SysfsClassPath, deviceName))
	if err != nil {
		t.Fatalf("list the partitions of %s: %v", deviceName, err)
	}
	numbers := make([]int, 0, len(entries))
	for _, entry := range entries {
		content, readErr := os.ReadFile(filepath.Join(blkid.SysfsClassPath, deviceName, entry.Name(), "partition")) //nolint:gosec // a sysfs path of the scratch drive
		if readErr != nil {
			continue // not a partition
		}
		number, parseErr := strconv.Atoi(strings.TrimSpace(string(content)))
		if parseErr != nil {
			t.Fatalf("partition number of %s: %v", entry.Name(), parseErr)
		}
		numbers = append(numbers, number)
	}

	return numbers
}

// servedNumber returns the number of the kernel's partition partitionName.
func servedNumber(t *testing.T, partitionName string) int {
	t.Helper()

	content, err := os.ReadFile(filepath.Join(blkid.SysfsClassPath, partitionName, "partition")) //nolint:gosec // a sysfs path of the scratch drive
	if err != nil {
		t.Fatalf("read the number of %s: %v", partitionName, err)
	}
	number, err := strconv.Atoi(strings.TrimSpace(string(content)))
	if err != nil {
		t.Fatalf("partition number of %s: %v", partitionName, err)
	}

	return number
}

// plantNumbers gives the drive one 1 MiB partition per number, the way another
// program would, and removes them when the test ends. They lie at the end of
// the drive, away from the partitions the tests create at its start.
func plantNumbers(ctx context.Context, t *testing.T, deviceName string, numbers []int) {
	t.Helper()

	sectorBytes := uint64(blkid.GetDeviceLogicalSectorSize(deviceName))
	if sectorBytes == 0 {
		t.Fatalf("%s reports no logical sector size", deviceName)
	}
	mebibyteSectors := testMebibyte / sectorBytes
	// The last two mebibytes are left to the backup table.
	lastMebibyte := blkid.GetDeviceSize(deviceName)/testMebibyte - 3
	newArgs := make([]string, 0, len(numbers)+1)
	deleteArgs := make([]string, 0, len(numbers)+1)
	for index, number := range numbers {
		startSector := (lastMebibyte - uint64(index)) * mebibyteSectors //nolint:gosec // a slice index
		newArgs = append(newArgs, fmt.Sprintf("--new=%d:%d:%d", number, startSector, startSector+mebibyteSectors-1))
		deleteArgs = append(deleteArgs, fmt.Sprintf("--delete=%d", number))
	}
	devicePath := filepath.Join("/dev", deviceName)
	runSgdisk := func(runCtx context.Context, args []string) error {
		output, err := exec.CommandContext(runCtx, "sgdisk", append(args, devicePath)...).CombinedOutput() //nolint:gosec // the scratch drive
		if err != nil {
			return fmt.Errorf("sgdisk %s: %w: %s", devicePath, err, output)
		}

		return errors.Join(ProbeDevice(runCtx, deviceName), UdevSettle(runCtx))
	}

	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.WithoutCancel(ctx), 120*time.Second)
		defer cleanupCancel()
		err := runSgdisk(cleanupCtx, deleteArgs)
		if err != nil {
			t.Errorf("cleanup of the planted partitions: %v", err)
		}
	})
	err := runSgdisk(ctx, newArgs)
	if err != nil {
		t.Fatalf("plant %d partitions: %v", len(numbers), err)
	}
}

// TestCreatePartition_UsesAFreeNumberBelowTheHighest pins that a drive whose
// last number is in use still takes new partitions while lower numbers are
// free. One above the highest is a number the table does not have.
//
//nolint:paralleltest // drives the shared scratch device
func TestCreatePartition_UsesAFreeNumberBelowTheHighest(t *testing.T) {
	deviceName := scratchDevice(t)
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	if slices.Contains(servedNumbers(t, deviceName), tablePartitionNumbers) {
		t.Skipf("%s already holds number %d", deviceName, tablePartitionNumbers)
	}
	plantNumbers(ctx, t, deviceName, []int{tablePartitionNumbers})

	created := createFilledPartition(ctx, t, deviceName)
	number := servedNumber(t, created.Name)
	if number >= tablePartitionNumbers {
		t.Fatalf("%s got number %d beside number %d", created.Name, number, tablePartitionNumbers)
	}
}

// TestCreatePartition_DriveWithoutAFreeNumber fills a real table: with every
// number in use the create refuses by name and writes nothing, the drive
// reports no free space, so placement does not count on it, and a partition
// that is already there still grows in place, which needs no number.
//
//nolint:paralleltest // drives the shared scratch device
func TestCreatePartition_DriveWithoutAFreeNumber(t *testing.T) {
	deviceName := scratchDevice(t)
	ctx, cancel := context.WithTimeout(context.Background(), 240*time.Second)
	defer cancel()

	grown := createFilledPartition(ctx, t, deviceName)
	gapBefore, err := GetBiggestGap(deviceName)
	if err != nil || gapBefore < int64(3*scratchPartitionBytes) { //nolint:gosec // a small constant
		t.Fatalf("GetBiggestGap(%q) before the table is full = %d, %v; the test needs room", deviceName, gapBefore, err)
	}

	served := servedNumbers(t, deviceName)
	freeNumbers := make([]int, 0, tablePartitionNumbers)
	for number := 1; number <= tablePartitionNumbers; number++ {
		if !slices.Contains(served, number) {
			freeNumbers = append(freeNumbers, number)
		}
	}
	plantNumbers(ctx, t, deviceName, freeNumbers)
	tableBefore := readTableRegion(t, deviceName)

	newPartitionUUID := uuid.New().String()
	_, err = CreatePartition(ctx, deviceName, newPartitionUUID, fmt.Sprintf("meshstor-number-%d", time.Now().UnixNano()), scratchPartitionBytes)
	if !errors.Is(err, ErrNoFreePartitionNumber) {
		t.Fatalf("CreatePartition on a full table: error = %v, want ErrNoFreePartitionNumber", err)
	}
	if string(readTableRegion(t, deviceName)) != string(tableBefore) {
		t.Fatal("the refused create changed the partition table")
	}

	gapBytes, err := GetBiggestGap(deviceName)
	if gapBytes != 0 || err != nil {
		t.Fatalf("GetBiggestGap on a full table = %d, %v; want 0, as the create refuses", gapBytes, err)
	}

	err = GrowPartition(ctx, deviceName, grown.PartitionUUID, 2*scratchPartitionBytes)
	if err != nil {
		t.Fatalf("GrowPartition in place on a full table: %v", err)
	}
	if blkid.GetDeviceSize(grown.Name) != 2*scratchPartitionBytes {
		t.Fatalf("%s is %d bytes after the grow, want %d", grown.Name, blkid.GetDeviceSize(grown.Name), 2*scratchPartitionBytes)
	}
}

// readTableRegion returns the start of the drive that holds the primary GPT.
func readTableRegion(t *testing.T, deviceName string) []byte {
	t.Helper()

	const tableRegionBytes = 64 * 1024
	device, err := os.Open(filepath.Join("/dev", deviceName)) //nolint:gosec // the scratch drive
	if err != nil {
		t.Fatalf("open %s: %v", deviceName, err)
	}
	defer device.Close() //nolint:errcheck // a read-only test descriptor
	region := make([]byte, tableRegionBytes)
	_, err = device.ReadAt(region, 0)
	if err != nil {
		t.Fatalf("read the table of %s: %v", deviceName, err)
	}

	return region
}

// TestCreatePartition_SkipsANumberTheKernelStillServes stages a removed
// partition that something still holds open, so the kernel keeps serving it
// under its number, and makes that number the next one both by "one above the
// highest" and by "lowest free in the table". The kernel does not show a new
// partition under a number it still serves: such a create waits out its whole
// bound under the drive lock, fails and leaves its entry behind.
//
//nolint:paralleltest // drives the shared scratch device
func TestCreatePartition_SkipsANumberTheKernelStillServes(t *testing.T) {
	deviceName := scratchDevice(t)
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()

	// The leftover is the newest partition, in a gap of exactly its size
	// between two others: the new, bigger partition cannot take its range.
	createFilledPartition(ctx, t, deviceName)
	gap := createFilledPartition(ctx, t, deviceName)
	createFilledPartition(ctx, t, deviceName)
	err := RemovePartition(ctx, gap)
	if err != nil {
		t.Fatalf("RemovePartition(%q): %v", gap.Name, err)
	}
	leftover := createFilledPartition(ctx, t, deviceName)
	leftoverNumber := servedNumber(t, leftover.Name)

	holder, err := os.Open(filepath.Join("/dev", leftover.Name))
	if err != nil {
		t.Fatalf("open %s: %v", leftover.Name, err)
	}
	t.Cleanup(func() {
		_ = holder.Close() //nolint:errcheck // releasing a read-only descriptor
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cleanupCancel()
		// The table no longer lists the partition; let the kernel drop it too.
		probeErr := errors.Join(ProbeDevice(cleanupCtx, deviceName), UdevSettle(cleanupCtx))
		if probeErr != nil {
			t.Errorf("cleanup reprobe of %s: %v", deviceName, probeErr)
		}
	})
	dropEntryBehindTheKernel(t, deviceName, leftover)

	startedAt := time.Now()
	created, err := CreatePartition(ctx, deviceName, uuid.New().String(), fmt.Sprintf("meshstor-number-%d", time.Now().UnixNano()), 2*scratchPartitionBytes)
	if err != nil {
		t.Fatalf("CreatePartition beside %s, which the kernel still serves, after %s: %v", leftover.Name, time.Since(startedAt), err)
	}
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cleanupCancel()
		removeErr := RemovePartition(cleanupCtx, created)
		if removeErr != nil {
			t.Errorf("cleanup RemovePartition(%q): %v", created.Name, removeErr)
		}
	})
	if servedNumber(t, created.Name) == leftoverNumber {
		t.Fatalf("%s took number %d, which the kernel still serves", created.Name, leftoverNumber)
	}
	requireEveryByte(t, leftover.Name, scratchFillByte)
}

// TestEnlargePartitionTable_LivePartitionsStay makes the table of a real drive
// longer while one of its partitions is in use. The kernel has to keep serving
// the same partitions with the same bytes, and number 129 then works for a
// new one.
//
//nolint:paralleltest // drives the shared scratch device
func TestEnlargePartitionTable_LivePartitionsStay(t *testing.T) {
	deviceName := scratchDevice(t)
	ctx, cancel := context.WithTimeout(context.Background(), 240*time.Second)
	defer cancel()
	restoreTableLength(t, deviceName)

	partition := createFilledPartition(ctx, t, deviceName)
	holder, err := os.Open(filepath.Join("/dev", partition.Name))
	if err != nil {
		t.Fatalf("open %s: %v", partition.Name, err)
	}
	defer holder.Close() //nolint:errcheck // a read-only test descriptor
	servedBefore := servedNumbers(t, deviceName)

	enlarged, err := EnlargePartitionTable(ctx, deviceName)
	if err != nil || !enlarged {
		t.Fatalf("EnlargePartitionTable(%q) = %v, %v; want true, nil", deviceName, enlarged, err)
	}
	err = errors.Join(UdevSettle(ctx), ProbeDevice(ctx, deviceName))
	if err != nil {
		t.Fatalf("reprobe %s: %v", deviceName, err)
	}
	if !slices.Equal(servedNumbers(t, deviceName), servedBefore) {
		t.Fatalf("the kernel serves the numbers %v, want %v as before", servedNumbers(t, deviceName), servedBefore)
	}
	requireEveryByte(t, partition.Name, scratchFillByte)

	freeNumbers := make([]int, 0, tablePartitionNumbers)
	for number := 1; number <= tablePartitionNumbers; number++ {
		if !slices.Contains(servedBefore, number) {
			freeNumbers = append(freeNumbers, number)
		}
	}
	plantNumbers(ctx, t, deviceName, freeNumbers)
	created := createFilledPartition(ctx, t, deviceName)
	if servedNumber(t, created.Name) != tablePartitionNumbers+1 {
		t.Fatalf("%s got number %d, want %d", created.Name, servedNumber(t, created.Name), tablePartitionNumbers+1)
	}
}

// restoreTableLength gives the scratch drive its table of
// tablePartitionNumbers back when the test ends, for the tests after it.
func restoreTableLength(t *testing.T, deviceName string) {
	t.Helper()

	const tableRegionBytes = 64 * 1024
	table := readTableRegion(t, deviceName)
	device, err := os.OpenFile(filepath.Join("/dev", deviceName), os.O_RDWR|os.O_SYNC, 0) //nolint:gosec // the scratch drive
	if err != nil {
		t.Fatalf("open %s: %v", deviceName, err)
	}
	backupOffset := int64(blkid.GetDeviceSize(deviceName)) - tableRegionBytes //nolint:gosec // a drive's size
	backup := make([]byte, tableRegionBytes)
	_, err = device.ReadAt(backup, backupOffset)
	if err != nil {
		t.Fatalf("read the backup table of %s: %v", deviceName, err)
	}
	t.Cleanup(func() {
		_, backupErr := device.WriteAt(backup, backupOffset)
		_, tableErr := device.WriteAt(table, 0)
		restoreErr := errors.Join(backupErr, tableErr, device.Close())
		if restoreErr != nil {
			t.Errorf("restore the partition table of %s: %v", deviceName, restoreErr)
		}
	})
}
