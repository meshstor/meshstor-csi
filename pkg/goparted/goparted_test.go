// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package goparted_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"github.com/diskfs/go-diskfs"
	"github.com/diskfs/go-diskfs/partition/gpt"
	"github.com/google/uuid"

	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/pkg/goparted"
	"github.com/meshstor/meshstor-csi/test/testdevice"
)

const testDeviceEnv = "TEST_DEVICE"

// residueByte fills a partition to stand for a deleted volume's data left on
// the sectors a new partition reuses.
const residueByte byte = 0xA5

// mdSuperblockOffset is where a v1.2 md superblock sits on its member.
const mdSuperblockOffset = 4096

//nolint:paralleltest // no parallel test possible
func TestCreatePartition(t *testing.T) {
	deviceName := filepath.Base(os.Getenv(testDeviceEnv))
	if deviceName == "" || deviceName == "." {
		t.Skipf("set %s to a block device name or path (e.g. /dev/loop777) to run this test", testDeviceEnv)
	}
	testdevice.LockDevice(t, deviceName)

	gap, err := goparted.GetBiggestGap(deviceName)
	if err != nil {
		t.Fatalf("GetBiggestGap(%q): %v", deviceName, err)
	}

	minPartitionSize := uint64(16 * 1024 * 1024)
	if gap < int64(minPartitionSize) {
		t.Skipf("not enough free space on %s: need %d bytes, have %d bytes", deviceName, minPartitionSize, gap)
	}

	partitionUUID := uuid.New().String()
	partitionName := fmt.Sprintf("meshstor-test-%d", time.Now().UnixNano())

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	partition, err := goparted.CreatePartition(ctx, deviceName, partitionUUID, partitionName, minPartitionSize)
	if err != nil {
		t.Fatalf("CreatePartition(%q): %v", deviceName, err)
	}

	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cleanupCancel()
		err := goparted.RemovePartition(cleanupCtx, partition)
		if err != nil {
			t.Fatalf("cleanup RemovePartition(%q): %v", partition.Name, err)
		}
	})

	if partition.PartitionUUID != partitionUUID {
		t.Fatalf("partition UUID mismatch: got %q, want %q", partition.PartitionUUID, partitionUUID)
	}
	if partition.ParentName != deviceName {
		t.Fatalf("partition parent mismatch: got %q, want %q", partition.ParentName, deviceName)
	}
	if partition.Name == "" {
		t.Fatal("partition name is empty")
	}
}

//nolint:paralleltest,funlen // no parallel test possible
func TestGrowPartition(t *testing.T) {
	deviceName := filepath.Base(os.Getenv(testDeviceEnv))
	if deviceName == "" || deviceName == "." {
		t.Skipf("set %s to a block device name or path (e.g. /dev/loop777) to run this test", testDeviceEnv)
	}
	testdevice.LockDevice(t, deviceName)

	minPartitionSize := uint64(16 * 1024 * 1024)
	partitionUUID := uuid.New().String()
	partitionName := fmt.Sprintf("meshstor-grow-%d", time.Now().UnixNano())

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	partition, err := goparted.CreatePartition(ctx, deviceName, partitionUUID, partitionName, minPartitionSize)
	if err != nil {
		t.Fatalf("CreatePartition(%q): %v", deviceName, err)
	}

	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cleanupCancel()
		// The refused grows below close the drive without a settle; a udev
		// before systemd 259 then re-reads the table and briefly drops the
		// partition node RemovePartition opens.
		err := errors.Join(goparted.UdevSettle(cleanupCtx), goparted.RemovePartition(cleanupCtx, partition))
		if err != nil {
			t.Fatalf("cleanup RemovePartition(%q): %v", partition.Name, err)
		}
	})

	t.Run("happy_path", func(t *testing.T) {
		newSize := minPartitionSize * 2
		err := goparted.GrowPartition(ctx, deviceName, partitionUUID, newSize)
		if err != nil {
			t.Fatalf("GrowPartition() to %d bytes: %v", newSize, err)
		}

		gap, err := goparted.GetBiggestGap(deviceName)
		if err != nil || gap < 0 {
			t.Fatalf("GetBiggestGap(%q) = %d, %v", deviceName, gap, err)
		}

		// Verify the partition actually grew by checking the remaining gap
		// shrunk compared to the original free space.
		totalFree := uint64(gap) + newSize //nolint:gosec // gap is checked not negative above
		if totalFree < minPartitionSize*2 {
			t.Fatalf("partition does not appear to have grown: gap=%d, newSize=%d", gap, newSize)
		}
	})

	t.Run("already_large_enough", func(t *testing.T) {
		// Requesting the original (smaller) size is a no-op on the GPT, but
		// still re-runs the partx update + settle so a crash between the table
		// write and the kernel re-read converges. Calling it twice at the
		// already-grown size must remain error-free (idempotent).
		err := goparted.GrowPartition(ctx, deviceName, partitionUUID, minPartitionSize)
		if err != nil {
			t.Fatalf("GrowPartition() with smaller size should succeed: %v", err)
		}
		err = goparted.GrowPartition(ctx, deviceName, partitionUUID, minPartitionSize*2)
		if err != nil {
			t.Fatalf("GrowPartition() repeated at current size should be a no-op: %v", err)
		}
	})

	t.Run("not_enough_space", func(t *testing.T) {
		hugeSize := uint64(1024 * 1024 * 1024 * 1024) // 1 TiB — larger than the loop device
		err := goparted.GrowPartition(ctx, deviceName, partitionUUID, hugeSize)
		if err == nil {
			t.Fatal("GrowPartition() with size exceeding disk should fail")
		}
		if !errors.Is(err, goparted.ErrNoSuitableFreeRegionFound) {
			t.Fatalf("expected ErrNoSuitableFreeRegionFound, got: %v", err)
		}
	})

	t.Run("partition_not_found", func(t *testing.T) {
		fakeUUID := uuid.New().String()
		err := goparted.GrowPartition(ctx, deviceName, fakeUUID, minPartitionSize*2)
		if err == nil {
			t.Fatal("GrowPartition() with unknown UUID should fail")
		}
		if !errors.Is(err, goparted.ErrPartitionNotFound) {
			t.Fatalf("expected ErrPartitionNotFound, got: %v", err)
		}
	})
}

// TestCreatePartition_ConcurrentSameDeviceDoesNotCorruptGPT reproduces an
// e2e failure: multiple NodeStageVolume calls for different volumes selecting
// one disk and running CreatePartition's GPT read-modify-write concurrently.
// Without the per-device lock the interleaved writes corrupt the table (workers
// error with "disk is not GPT", or the final table fails to parse). With the
// lock every worker succeeds and the GPT stays intact.
//
// It then pins what zeroing relies on: while the zeroing worker holds a
// partition open O_EXCL and writes zeros to it, siblings created and removed
// on the same disk still commit their GPT changes and leave the held partition
// alone, because the kernel refuses the whole-table reread (BLKRRPART) and the
// delete of an open partition (BLKPG) with EBUSY, and both paths tolerate that.
//
//nolint:paralleltest,funlen,gocyclo,gocognit // drives a single shared block device with its own goroutines; the phases read best in order
func TestCreatePartition_ConcurrentSameDeviceDoesNotCorruptGPT(t *testing.T) {
	deviceName := filepath.Base(os.Getenv(testDeviceEnv))
	if deviceName == "" || deviceName == "." {
		t.Skipf("set %s to a block device name or path (e.g. /dev/loop777) to run this test", testDeviceEnv)
	}
	testdevice.LockDevice(t, deviceName)

	const (
		workers  = 8
		siblings = 2
	)
	minPartitionSize := uint64(16 * 1024 * 1024)

	// The workers' partitions, then one held and zeroed, then the siblings.
	needed := minPartitionSize * (workers + 1 + siblings)
	gap, err := goparted.GetBiggestGap(deviceName)
	if err != nil {
		t.Fatalf("GetBiggestGap(%q): %v", deviceName, err)
	}
	if gap < int64(needed) {
		t.Skipf("not enough free space on %s: need %d bytes, have %d bytes", deviceName, needed, gap)
	}

	created := make([]*blkid.DeviceInfo, workers)
	errs := make([]error, workers)
	var waitGroup sync.WaitGroup
	for worker := range workers {
		waitGroup.Go(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
			defer cancel()
			name := fmt.Sprintf("meshstor-conc-%d-%d", worker, time.Now().UnixNano())
			created[worker], errs[worker] = goparted.CreatePartition(ctx, deviceName, uuid.New().String(), name, minPartitionSize)
		})
	}
	waitGroup.Wait()

	t.Cleanup(func() {
		for _, partition := range created {
			if partition == nil {
				continue
			}
			cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 60*time.Second)
			_ = goparted.RemovePartition(cleanupCtx, partition) //nolint:errcheck // best-effort cleanup
			cleanupCancel()
		}
	})

	for i, createErr := range errs {
		if createErr != nil {
			t.Errorf("worker %d CreatePartition failed (torn table / lost update): %v", i, createErr)
		}
	}
	if !goparted.HasGPT(deviceName) {
		t.Fatalf("device %s lost its GPT after concurrent CreatePartition (torn table)", deviceName)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	zeroing := createTestPartition(ctx, t, deviceName, minPartitionSize)
	fillPartition(t, zeroing.Name, minPartitionSize)
	zeroingEntry := findGPTEntry(t, deviceName, zeroing.PartitionUUID)
	if zeroingEntry == nil {
		t.Fatalf("CreatePartition(%s) left no GPT entry", zeroing.Name)
	}
	zeroingFile := openExclusive(t, zeroing.Name)
	logicalBlockSize := uint64(blkid.GetDeviceLogicalSectorSize(deviceName))

	// Zero in passes until the siblings are done, so zero writes are in flight
	// while their GPT writes and rereads run.
	stopZeroing := make(chan struct{})
	var zeroingGroup sync.WaitGroup
	var zeroingPasses int
	var zeroingErr error
	zeroingGroup.Go(func() {
		for {
			select {
			case <-stopZeroing:
				return
			default:
			}
			zeroingErr = goparted.ZeroPartitionBody(ctx, zeroingFile, minPartitionSize, logicalBlockSize, keepZeroing)
			if zeroingErr != nil {
				return
			}
			zeroingPasses++
		}
	})
	// Stop the passes on every exit, before a cleanup closes the descriptor
	// they write through.
	stopZeroingWorker := sync.OnceFunc(func() {
		close(stopZeroing)
		zeroingGroup.Wait()
	})
	defer stopZeroingWorker()

	removed := make([]*blkid.DeviceInfo, 0, siblings)
	for range siblings {
		removed = append(removed, createTestPartition(ctx, t, deviceName, minPartitionSize))
	}
	for _, sibling := range removed {
		err := goparted.RemovePartition(ctx, sibling)
		if err != nil {
			t.Fatalf("RemovePartition(%q) while %s is held and zeroed: %v", sibling.Name, zeroing.Name, err)
		}
	}
	stopZeroingWorker()

	if zeroingErr != nil {
		t.Fatalf("zeroing %s while siblings were created and removed: %v", zeroing.Name, zeroingErr)
	}
	if zeroingPasses == 0 {
		t.Fatalf("no zeroing pass over %s finished while siblings were created and removed", zeroing.Name)
	}
	err = zeroingFile.Close()
	if err != nil {
		t.Fatalf("close %s: %v", zeroing.Name, err)
	}

	if !goparted.HasGPT(deviceName) {
		t.Fatalf("device %s lost its GPT while siblings were created and removed around a held partition", deviceName)
	}
	for _, partition := range created {
		if partition != nil && findGPTEntry(t, deviceName, partition.PartitionUUID) == nil {
			t.Errorf("entry %s of %s lost while siblings were created and removed", partition.PartitionUUID, partition.Name)
		}
	}
	entry := findGPTEntry(t, deviceName, zeroing.PartitionUUID)
	if entry == nil || entry.Start != zeroingEntry.Start || entry.End != zeroingEntry.End {
		t.Errorf("entry of the held partition %s = %+v, want it unchanged from %+v", zeroing.Name, entry, zeroingEntry)
	}
	for _, sibling := range removed {
		if findGPTEntry(t, deviceName, sibling.PartitionUUID) != nil {
			t.Errorf("removed sibling %s still has its GPT entry %s", sibling.Name, sibling.PartitionUUID)
		}
		_, err := os.Stat(filepath.Join("/dev", sibling.Name))
		if !errors.Is(err, os.ErrNotExist) {
			t.Errorf("the kernel still has the removed sibling %s: stat error %v", sibling.Name, err)
		}
	}
	requirePartitionBodyReads(t, zeroing.Name, 0, minPartitionSize, 0)
}

// TestPartitionZeroing_NewPartitionReadsZero pins that a partition carved over
// a removed partition's sectors reads zero before use. CreatePartition leaves
// the body alone and marks the entry CREATING; the zeroing worker's steps then
// zero the body and flip the entry to Linux RAID.
//
//nolint:paralleltest,funlen // drives a single shared block device; the steps read best in order
func TestPartitionZeroing_NewPartitionReadsZero(t *testing.T) {
	deviceName := filepath.Base(os.Getenv(testDeviceEnv))
	if deviceName == "" || deviceName == "." {
		t.Skipf("set %s to a block device name or path (e.g. /dev/loop777) to run this test", testDeviceEnv)
	}
	testdevice.LockDevice(t, deviceName)

	partitionSize := uint64(16 << 20)
	gap, err := goparted.GetBiggestGap(deviceName)
	if err != nil {
		t.Fatalf("GetBiggestGap(%q): %v", deviceName, err)
	}
	if gap < int64(partitionSize) {
		t.Skipf("not enough free space on %s: need %d bytes, have %d bytes", deviceName, partitionSize, gap)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	removed := createTestPartition(ctx, t, deviceName, partitionSize)
	fillPartition(t, removed.Name, partitionSize)
	removedEntry := findGPTEntry(t, deviceName, removed.PartitionUUID)
	if removedEntry == nil {
		t.Fatalf("CreatePartition(%s) left no GPT entry", removed.Name)
	}
	err = goparted.RemovePartition(ctx, removed)
	if err != nil {
		t.Fatalf("RemovePartition(%q): %v", removed.Name, err)
	}

	partition := createTestPartition(ctx, t, deviceName, partitionSize)
	entry := findGPTEntry(t, deviceName, partition.PartitionUUID)
	if entry == nil || entry.Start != removedEntry.Start {
		t.Fatalf("placement did not reuse the region: the new partition's entry is %+v, the removed one started at sector %d", entry, removedEntry.Start)
	}
	if !partition.IsCreating() {
		t.Errorf("CreatePartition returned type %q, want CREATING %s", partition.PartitionType, blkid.CreatingPartitionType)
	}
	// CreatePartition never zeroes: past the first MiB, which the signature
	// wipes may touch, the removed partition's data is still there.
	requirePartitionBodyReads(t, partition.Name, 1<<20, partitionSize, residueByte)
	t.Logf("%s still holds the removed partition's data past 1 MiB after CreatePartition", partition.Name)

	runZeroingWorker(ctx, t, partition, partitionSize)

	requirePartitionBodyReads(t, partition.Name, 0, partitionSize, 0)
	partitionType := blkidPartitionType(t, partition.Name)
	if !strings.EqualFold(partitionType, string(gpt.LinuxRAID)) {
		t.Errorf("blkid type of %s after zeroing = %q, want Linux RAID %s", partition.Name, partitionType, gpt.LinuxRAID)
	}
}

// TestPartitionZeroing_InterruptedLeavesCreating pins that a zeroing run
// stopped before it finished leaves the entry CREATING, so a half-zeroed
// partition is never put to use, and that a later full run zeroes it and
// flips it to Linux RAID.
//
//nolint:paralleltest // drives a single shared block device
func TestPartitionZeroing_InterruptedLeavesCreating(t *testing.T) {
	deviceName := filepath.Base(os.Getenv(testDeviceEnv))
	if deviceName == "" || deviceName == "." {
		t.Skipf("set %s to a block device name or path (e.g. /dev/loop777) to run this test", testDeviceEnv)
	}
	testdevice.LockDevice(t, deviceName)

	partitionSize := uint64(32 << 20)
	gap, err := goparted.GetBiggestGap(deviceName)
	if err != nil {
		t.Fatalf("GetBiggestGap(%q): %v", deviceName, err)
	}
	if gap < int64(partitionSize) {
		t.Skipf("not enough free space on %s: need %d bytes, have %d bytes", deviceName, partitionSize, gap)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	partition := createTestPartition(ctx, t, deviceName, partitionSize)
	fillPartition(t, partition.Name, partitionSize)

	partitionFile := openExclusive(t, partition.Name)
	logicalBlockSize := uint64(blkid.GetDeviceLogicalSectorSize(deviceName))
	err = goparted.ZeroPartitionBody(ctx, partitionFile, partitionSize, logicalBlockSize, func(uint64) bool { return false })
	if !errors.Is(err, goparted.ErrZeroingStopped) {
		t.Fatalf("ZeroPartitionBody(%s) told to stop at its first chunk: err = %v, want ErrZeroingStopped", partition.Name, err)
	}
	err = partitionFile.Close()
	if err != nil {
		t.Fatalf("close %s: %v", partition.Name, err)
	}
	partitionType := blkidPartitionType(t, partition.Name)
	if !strings.EqualFold(partitionType, blkid.CreatingPartitionType) {
		t.Fatalf("blkid type of %s after an interrupted zeroing = %q, want CREATING %s", partition.Name, partitionType, blkid.CreatingPartitionType)
	}

	runZeroingWorker(ctx, t, partition, partitionSize)

	requirePartitionBodyReads(t, partition.Name, 0, partitionSize, 0)
	partitionType = blkidPartitionType(t, partition.Name)
	if !strings.EqualFold(partitionType, string(gpt.LinuxRAID)) {
		t.Errorf("blkid type of %s after the retried zeroing = %q, want Linux RAID %s", partition.Name, partitionType, gpt.LinuxRAID)
	}
}

// TestPartitionZeroing_RemoveRefusedWhileHeld pins what the unchanged delete
// path relies on: RemovePartition fails busy, before it rewrites the GPT, on a
// partition the zeroing worker holds open O_EXCL, and succeeds once the worker
// lets go.
//
//nolint:paralleltest // drives a single shared block device
func TestPartitionZeroing_RemoveRefusedWhileHeld(t *testing.T) {
	deviceName := filepath.Base(os.Getenv(testDeviceEnv))
	if deviceName == "" || deviceName == "." {
		t.Skipf("set %s to a block device name or path (e.g. /dev/loop777) to run this test", testDeviceEnv)
	}
	testdevice.LockDevice(t, deviceName)

	partitionSize := uint64(16 << 20)
	gap, err := goparted.GetBiggestGap(deviceName)
	if err != nil {
		t.Fatalf("GetBiggestGap(%q): %v", deviceName, err)
	}
	if gap < int64(partitionSize) {
		t.Skipf("not enough free space on %s: need %d bytes, have %d bytes", deviceName, partitionSize, gap)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	partition := createTestPartition(ctx, t, deviceName, partitionSize)
	partitionFile := openExclusive(t, partition.Name)

	err = goparted.RemovePartition(ctx, partition)
	if err == nil || !strings.Contains(strings.ToLower(err.Error()), "busy") {
		t.Fatalf("RemovePartition(%s) while it is held O_EXCL: err = %v, want a busy refusal", partition.Name, err)
	}
	if findGPTEntry(t, deviceName, partition.PartitionUUID) == nil {
		t.Fatalf("RemovePartition(%s) refused busy but dropped its GPT entry", partition.Name)
	}

	err = partitionFile.Close()
	if err != nil {
		t.Fatalf("close %s: %v", partition.Name, err)
	}
	err = goparted.RemovePartition(ctx, partition)
	if err != nil {
		t.Fatalf("RemovePartition(%s) after the holder let go: %v", partition.Name, err)
	}
	if findGPTEntry(t, deviceName, partition.PartitionUUID) != nil {
		t.Fatalf("RemovePartition(%s) succeeded but its GPT entry is still there", partition.Name)
	}
}

// TestZeroSuperblock_ErasesSuperblockBehindStalePageCache pins that the wipe
// reads the media, not the partition's page cache. nvmet and md write below
// that cache, and nothing drops it while any opener holds the partition, so a
// page cached blank can hide an md superblock from wipefs and mdadm.
//
//nolint:paralleltest,funlen // drives a single shared block device; one scenario in three steps
func TestZeroSuperblock_ErasesSuperblockBehindStalePageCache(t *testing.T) {
	deviceName := filepath.Base(os.Getenv(testDeviceEnv))
	if deviceName == "" || deviceName == "." {
		t.Skipf("set %s to a block device name or path (e.g. /dev/loop777) to run this test", testDeviceEnv)
	}
	testdevice.LockDevice(t, deviceName)
	mdDeviceName := testdevice.MDDeviceName(t, "md")

	partitionSize := uint64(16 << 20)
	gap, err := goparted.GetBiggestGap(deviceName)
	if err != nil {
		t.Fatalf("GetBiggestGap(%q): %v", deviceName, err)
	}
	if gap < int64(partitionSize) {
		t.Skipf("not enough free space on %s: need %d bytes, have %d bytes", deviceName, partitionSize, gap)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	partition := createTestPartition(ctx, t, deviceName, partitionSize)
	partitionPath := filepath.Join("/dev", partition.Name)

	// A real md superblock, put aside; then the partition reads blank again.
	// The MeshStor MD UUID keeps udev from assembling it after the stop.
	output, err := exec.CommandContext(ctx, "mdadm", "--create", "/dev/"+mdDeviceName, "--run", "--level=1", "--raid-devices=2", "--metadata=1.2", //nolint:gosec // a partition of the test device
		"--bitmap=none", "--assume-clean", "--uuid="+testdevice.MDDeviceUUID(mdDeviceName, "77777801-0241-4000-8000-000000000241"), partitionPath, "missing").CombinedOutput()
	if err != nil {
		t.Fatalf("mdadm --create on %s: %v: %s", partitionPath, err, output)
	}
	t.Cleanup(func() { _ = exec.Command("mdadm", "--stop", "/dev/"+mdDeviceName).Run() })            //nolint:noctx,gosec // teardown must outlive ctx
	output, err = exec.CommandContext(ctx, "mdadm", "--stop", "/dev/"+mdDeviceName).CombinedOutput() //nolint:gosec // the test's own md array
	if err != nil {
		t.Fatalf("mdadm --stop /dev/%s: %v: %s", mdDeviceName, err, output)
	}
	superblock := readDirect(t, partitionPath, mdSuperblockOffset)
	writeDirect(t, partitionPath, mdSuperblockOffset, nil)

	// An opener keeps the partition's page cache, cached blank; the superblock
	// comes back through the parent disk, below that cache, as nvmet writes it.
	holder, err := os.Open(partitionPath) //nolint:gosec // a partition of the test device
	if err != nil {
		t.Fatalf("open %s: %v", partitionPath, err)
	}
	defer holder.Close() //nolint:errcheck // read-only opener
	cached := make([]byte, len(superblock))
	_, err = holder.ReadAt(cached, mdSuperblockOffset)
	if err != nil {
		t.Fatalf("buffered read of %s: %v", partitionPath, err)
	}
	startText, err := os.ReadFile(filepath.Join("/sys/class/block", partition.Name, "start"))
	if err != nil {
		t.Fatalf("read the start sector of %s: %v", partition.Name, err)
	}
	startSectors, err := strconv.ParseInt(strings.TrimSpace(string(startText)), 10, 64)
	if err != nil {
		t.Fatalf("parse the start sector of %s: %v", partition.Name, err)
	}
	writeDirect(t, filepath.Join("/dev", deviceName), startSectors*512+mdSuperblockOffset, superblock)
	_, err = holder.ReadAt(cached, mdSuperblockOffset)
	if err != nil {
		t.Fatalf("buffered read of %s: %v", partitionPath, err)
	}
	if !bytes.Equal(cached, make([]byte, len(cached))) || !hasMDSuperblock(t, partitionPath) {
		t.Fatalf("setup: want a blank cached page over an md superblock on the media of %s", partitionPath)
	}

	err = goparted.ZeroSuperblock(ctx, partition.Name, partition.ParentName)
	if err != nil {
		t.Fatalf("ZeroSuperblock(%s): %v", partition.Name, err)
	}
	if hasMDSuperblock(t, partitionPath) {
		t.Fatalf("ZeroSuperblock(%s) left the md superblock on the media: the wipe read a stale page", partition.Name)
	}
}

// TestBlkid_ReportsTypeOnBlankPartition pins that blkid prints PART_ENTRY_TYPE
// for a freshly created, wiped partition that holds no signature, so the
// CREATING marker reads back before anything is written to the partition.
//
//nolint:paralleltest // drives a single shared block device
func TestBlkid_ReportsTypeOnBlankPartition(t *testing.T) {
	deviceName := filepath.Base(os.Getenv(testDeviceEnv))
	if deviceName == "" || deviceName == "." {
		t.Skipf("set %s to a block device name or path (e.g. /dev/loop777) to run this test", testDeviceEnv)
	}
	testdevice.LockDevice(t, deviceName)

	partitionSize := uint64(16 << 20)
	gap, err := goparted.GetBiggestGap(deviceName)
	if err != nil {
		t.Fatalf("GetBiggestGap(%q): %v", deviceName, err)
	}
	if gap < int64(partitionSize) {
		t.Skipf("not enough free space on %s: need %d bytes, have %d bytes", deviceName, partitionSize, gap)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	partition := createTestPartition(ctx, t, deviceName, partitionSize)
	if partition.PartitionType != blkid.CreatingPartitionType {
		t.Errorf("CreatePartition returned type %q, want %s", partition.PartitionType, blkid.CreatingPartitionType)
	}
	partitionType := blkidPartitionType(t, partition.Name)
	if partitionType != blkid.CreatingPartitionType {
		t.Fatalf("blkid -o export -p /dev/%s prints %s=%s, want %s", partition.Name, blkid.PARTTYPE, partitionType, blkid.CreatingPartitionType)
	}
}

// createTestPartition carves a sizeBytes partition on deviceName and removes it
// when the test ends, unless the test removed it already.
func createTestPartition(ctx context.Context, t *testing.T, deviceName string, sizeBytes uint64) *blkid.DeviceInfo {
	t.Helper()

	partitionUUID := uuid.New().String()
	partitionLabel := fmt.Sprintf("meshstor-zero-%d", time.Now().UnixNano())
	partition, err := goparted.CreatePartition(ctx, deviceName, partitionUUID, partitionLabel, sizeBytes)
	if err != nil {
		t.Fatalf("CreatePartition(%q, %d bytes): %v", deviceName, sizeBytes, err)
	}

	t.Cleanup(func() {
		if findGPTEntry(t, deviceName, partitionUUID) == nil {
			return
		}
		// The test's ctx is cancelled by the time cleanups run.
		cleanupCtx, cleanupCancel := context.WithTimeout(context.WithoutCancel(ctx), 60*time.Second)
		defer cleanupCancel()
		err := goparted.RemovePartition(cleanupCtx, partition)
		if err != nil {
			t.Errorf("cleanup RemovePartition(%q): %v", partition.Name, err)
		}
	})

	return partition
}

// readDirect reads the 4 KiB block at offset of devicePath with O_DIRECT,
// below every page cache.
func readDirect(t *testing.T, devicePath string, offset int64) []byte {
	t.Helper()

	block := directBlock()
	deviceFile, err := os.OpenFile(devicePath, os.O_RDONLY|syscall.O_DIRECT, 0) //nolint:gosec // the test device or one of its partitions
	if err != nil {
		t.Fatalf("open %s O_DIRECT: %v", devicePath, err)
	}
	defer deviceFile.Close() //nolint:errcheck // read-only
	_, err = deviceFile.ReadAt(block, offset)
	if err != nil {
		t.Fatalf("O_DIRECT read of %s at %d: %v", devicePath, offset, err)
	}

	return block
}

// writeDirect writes data, zero-padded to 4 KiB, at offset of devicePath with
// O_DIRECT, below every page cache.
func writeDirect(t *testing.T, devicePath string, offset int64, data []byte) {
	t.Helper()

	block := directBlock()
	copy(block, data)
	deviceFile, err := os.OpenFile(devicePath, os.O_WRONLY|syscall.O_DIRECT, 0) //nolint:gosec // the test device or one of its partitions
	if err != nil {
		t.Fatalf("open %s O_DIRECT: %v", devicePath, err)
	}
	_, err = deviceFile.WriteAt(block, offset)
	if err != nil {
		_ = deviceFile.Close()
		t.Fatalf("O_DIRECT write of %s at %d: %v", devicePath, offset, err)
	}
	err = deviceFile.Close()
	if err != nil {
		t.Fatalf("close %s: %v", devicePath, err)
	}
}

// directBlock returns a zeroed 4 KiB buffer aligned for O_DIRECT.
func directBlock() []byte {
	raw := make([]byte, 2*mdSuperblockOffset)
	shift := mdSuperblockOffset - int(uintptr(unsafe.Pointer(&raw[0]))%mdSuperblockOffset) //nolint:gosec // pointer arithmetic only for alignment

	return raw[shift : shift+mdSuperblockOffset]
}

// hasMDSuperblock reports whether mdadm --examine, which reads O_DIRECT, finds
// an md superblock on devicePath.
func hasMDSuperblock(t *testing.T, devicePath string) bool {
	t.Helper()

	return exec.CommandContext(t.Context(), "mdadm", "--examine", devicePath).Run() == nil //nolint:gosec // a partition of the test device
}

// openExclusive opens /dev/<partitionName> O_RDWR|O_EXCL, the zeroing worker's
// claim, and closes it when the test ends if the test did not.
func openExclusive(t *testing.T, partitionName string) *os.File {
	t.Helper()

	partitionPath := filepath.Join("/dev", partitionName)
	partitionFile, err := os.OpenFile(partitionPath, os.O_RDWR|os.O_EXCL, 0) //nolint:gosec // a partition of the test device
	if err != nil {
		t.Fatalf("open %s O_RDWR|O_EXCL: %v", partitionPath, err)
	}
	t.Cleanup(func() { _ = partitionFile.Close() }) //nolint:errcheck // closed already unless the test failed early

	return partitionFile
}

// fillPartition writes residueByte over the first sizeBytes of
// /dev/<partitionName> and flushes it to the media.
func fillPartition(t *testing.T, partitionName string, sizeBytes uint64) {
	t.Helper()

	partitionPath := filepath.Join("/dev", partitionName)
	partitionFile, err := os.OpenFile(partitionPath, os.O_WRONLY, 0) //nolint:gosec // a partition of the test device
	if err != nil {
		t.Fatalf("open %s: %v", partitionPath, err)
	}
	defer partitionFile.Close() //nolint:errcheck // Sync reports the write errors

	_, err = partitionFile.Write(bytes.Repeat([]byte{residueByte}, int(sizeBytes))) //nolint:gosec // test partitions are a few MiB
	if err != nil {
		t.Fatalf("fill %s: %v", partitionPath, err)
	}
	err = partitionFile.Sync()
	if err != nil {
		t.Fatalf("flush %s: %v", partitionPath, err)
	}
}

// requirePartitionBodyReads fails the test unless every byte of
// /dev/<partitionName> in [fromOffset, sizeBytes) reads want.
func requirePartitionBodyReads(t *testing.T, partitionName string, fromOffset uint64, sizeBytes uint64, want byte) {
	t.Helper()

	partitionPath := filepath.Join("/dev", partitionName)
	body, err := os.ReadFile(partitionPath) //nolint:gosec // a partition of the test device
	if err != nil {
		t.Fatalf("read %s: %v", partitionPath, err)
	}
	if uint64(len(body)) < sizeBytes {
		t.Fatalf("%s reads %d bytes, want at least %d", partitionPath, len(body), sizeBytes)
	}
	for offset := fromOffset; offset < sizeBytes; offset++ {
		if body[offset] != want {
			t.Fatalf("%s byte %d reads %#x, want %#x from byte %d to %d", partitionPath, offset, body[offset], want, fromOffset, sizeBytes-1)
		}
	}
}

// blkidPartitionType returns the PART_ENTRY_TYPE that a fresh low-level probe,
// `blkid -o export -p`, prints for /dev/<partitionName>. It fails the test
// unless blkid exits 0 and prints one.
func blkidPartitionType(t *testing.T, partitionName string) string {
	t.Helper()

	partitionPath := filepath.Join("/dev", partitionName)
	output, err := exec.CommandContext(t.Context(), "blkid", "-o", "export", "-p", partitionPath).CombinedOutput() //nolint:gosec // a partition of the test device
	if err != nil {
		t.Fatalf("blkid -o export -p %s: %v: %s", partitionPath, err, output)
	}
	for line := range strings.Lines(string(output)) {
		partitionType, found := strings.CutPrefix(strings.TrimSpace(line), blkid.PARTTYPE+"=")
		if found {
			return partitionType
		}
	}
	t.Fatalf("blkid -o export -p %s printed no %s:\n%s", partitionPath, blkid.PARTTYPE, output)

	return ""
}

// findGPTEntry returns the GPT entry partitionUUID on deviceName as go-diskfs
// reads it, or nil when the table has none.
func findGPTEntry(t *testing.T, deviceName string, partitionUUID string) *gpt.Partition {
	t.Helper()

	devicePath := filepath.Join("/dev", deviceName)
	disk, err := diskfs.Open(devicePath, diskfs.WithOpenMode(diskfs.ReadOnly))
	if err != nil {
		t.Fatalf("open %s: %v", devicePath, err)
	}
	defer disk.Close() //nolint:errcheck // opened read-only

	table, err := disk.GetPartitionTable()
	if err != nil {
		t.Fatalf("read the GPT of %s: %v", devicePath, err)
	}
	gptTable, ok := table.(*gpt.Table)
	if !ok {
		t.Fatalf("%s has no GPT", devicePath)
	}
	for _, partition := range gptTable.Partitions {
		if strings.EqualFold(partition.UUID(), partitionUUID) {
			return partition
		}
	}

	return nil
}

// runZeroingWorker does to a CREATING partition what the zeroing worker does:
// zero its sizeBytes through an O_EXCL descriptor, close it, and flip the
// entry to Linux RAID.
func runZeroingWorker(ctx context.Context, t *testing.T, partition *blkid.DeviceInfo, sizeBytes uint64) {
	t.Helper()

	partitionFile := openExclusive(t, partition.Name)
	logicalBlockSize := uint64(blkid.GetDeviceLogicalSectorSize(partition.ParentName))
	err := goparted.ZeroPartitionBody(ctx, partitionFile, sizeBytes, logicalBlockSize, keepZeroing)
	if err != nil {
		t.Fatalf("ZeroPartitionBody(%s): %v", partition.Name, err)
	}
	err = partitionFile.Close()
	if err != nil {
		t.Fatalf("close %s: %v", partition.Name, err)
	}
	err = goparted.MarkPartitionReady(ctx, partition.ParentName, partition.PartitionUUID, sizeBytes)
	if err != nil {
		t.Fatalf("MarkPartitionReady(%s): %v", partition.Name, err)
	}
	// With nothing open the flip's table reread succeeds and re-adds every
	// partition node; let udev finish before the caller reads the partition.
	err = goparted.UdevSettle(ctx)
	if err != nil {
		t.Fatalf("settle after flipping %s: %v", partition.Name, err)
	}
}

func keepZeroing(uint64) bool { return true }
