// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package goparted //nolint:testpackage // testing unexported functions

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/diskfs/go-diskfs"
	"github.com/diskfs/go-diskfs/partition/gpt"
	"github.com/google/uuid"
	"golang.org/x/sys/unix"

	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/test/testdevice"
)

const (
	scratchDeviceEnvironment        = "TEST_DEVICE"
	scratchPartitionBytes    uint64 = 16 * 1024 * 1024
	scratchFillByte          byte   = 0xA5
)

// scratchDevice returns the scratch block device the test may partition, held
// for the test's duration, or skips the test when none is set.
func scratchDevice(t *testing.T) string {
	t.Helper()

	deviceName := filepath.Base(os.Getenv(scratchDeviceEnvironment))
	if deviceName == "" || deviceName == "." {
		t.Skipf("set %s to a block device name or path (e.g. /dev/loop777) to run this test", scratchDeviceEnvironment)
	}
	testdevice.LockDevice(t, deviceName)

	return deviceName
}

// createFilledPartition creates a scratch partition, fills every byte of it
// with scratchFillByte and removes it again when the test ends.
func createFilledPartition(ctx context.Context, t *testing.T, deviceName string) *blkid.DeviceInfo {
	t.Helper()

	partition, err := CreatePartition(ctx, deviceName, uuid.New().String(), fmt.Sprintf("meshstor-zero-%d", time.Now().UnixNano()), scratchPartitionBytes)
	if err != nil {
		t.Fatalf("CreatePartition(%q): %v", deviceName, err)
	}
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.WithoutCancel(ctx), 60*time.Second)
		defer cleanupCancel()
		_, findErr := findPartitionByPartitionUUID(cleanupCtx, deviceName, partition.PartitionUUID)
		if findErr != nil {
			return // the test removed it
		}
		removeErr := RemovePartition(cleanupCtx, partition)
		if removeErr != nil {
			t.Errorf("cleanup RemovePartition(%q): %v", partition.Name, removeErr)
		}
	})

	partitionFile, err := os.OpenFile(filepath.Join("/dev", partition.Name), os.O_WRONLY, 0)
	if err != nil {
		t.Fatalf("open %s: %v", partition.Name, err)
	}
	_, err = partitionFile.Write(bytes.Repeat([]byte{scratchFillByte}, int(scratchPartitionBytes)))
	if err != nil {
		t.Fatalf("fill %s: %v", partition.Name, err)
	}
	err = errors.Join(partitionFile.Sync(), partitionFile.Close())
	if err != nil {
		t.Fatalf("flush %s: %v", partition.Name, err)
	}

	return partition
}

// requireEveryByte fails the test unless the partition is scratchPartitionBytes
// long and every byte of it is want. It reads the media, not the page cache.
func requireEveryByte(t *testing.T, partitionName string, want byte) {
	t.Helper()

	partitionFile, err := os.OpenFile(filepath.Join("/dev", partitionName), os.O_RDONLY|unix.O_DIRECT, 0) //nolint:gosec // a scratch partition
	if err != nil {
		t.Fatalf("open %s: %v", partitionName, err)
	}
	defer partitionFile.Close() //nolint:errcheck // a read-only test descriptor

	// O_DIRECT needs an aligned buffer; a page-aligned mapping is one.
	content, err := unix.Mmap(-1, 0, int(scratchPartitionBytes), unix.PROT_READ|unix.PROT_WRITE, unix.MAP_ANON|unix.MAP_PRIVATE)
	if err != nil {
		t.Fatalf("allocate a read buffer: %v", err)
	}
	defer unix.Munmap(content) //nolint:errcheck // a test buffer

	readBytes := 0
	for readBytes < len(content) {
		count, readErr := partitionFile.Read(content[readBytes:])
		if readErr != nil {
			t.Fatalf("read %s at %d: %v", partitionName, readBytes, readErr)
		}
		readBytes += count
	}
	differs := slices.IndexFunc(content, func(value byte) bool { return value != want })
	if differs >= 0 {
		t.Fatalf("%s byte %d is %#x, want every byte %#x", partitionName, differs, content[differs], want)
	}
}

// requirePartitionStart reads where the kernel starts the partition, in
// 512-byte sectors.
func requirePartitionStart(t *testing.T, partitionName string) uint64 {
	t.Helper()

	startSectors, err := readSysfsSectors(filepath.Join(blkid.SysfsClassPath, partitionName, "start"))
	if err != nil {
		t.Fatalf("read the start of %s: %v", partitionName, err)
	}

	return startSectors
}

// TestCreatePartition_ZeroesAReusedRangeAndSparesItsNeighbours reuses the range
// of a removed partition that was full of data, between two neighbours that
// are still full. The new partition must read as zero from its first byte to
// its last, and the neighbours must keep every byte: the zeros are written
// through the drive's own node, so only the range arithmetic keeps them off
// the neighbours. One neighbour is held exclusively meanwhile, the way an
// array holds its members, because zeroing a drive whose partitions are in
// use takes a different path through the kernel than zeroing an idle one.
//
//nolint:paralleltest // drives the shared scratch device
func TestCreatePartition_ZeroesAReusedRangeAndSparesItsNeighbours(t *testing.T) {
	deviceName := scratchDevice(t)
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	before := createFilledPartition(ctx, t, deviceName)
	removed := createFilledPartition(ctx, t, deviceName)
	after := createFilledPartition(ctx, t, deviceName)
	removedStartSectors := requirePartitionStart(t, removed.Name)

	err := RemovePartition(ctx, removed)
	if err != nil {
		t.Fatalf("RemovePartition(%q): %v", removed.Name, err)
	}

	heldNeighbour, err := os.OpenFile(filepath.Join("/dev", before.Name), os.O_RDONLY|unix.O_EXCL, 0)
	if err != nil {
		t.Fatalf("hold %s exclusively: %v", before.Name, err)
	}
	reused, err := CreatePartition(ctx, deviceName, uuid.New().String(), fmt.Sprintf("meshstor-zero-%d", time.Now().UnixNano()), scratchPartitionBytes)
	closeErr := heldNeighbour.Close()
	if err != nil {
		t.Fatalf("CreatePartition(%q) into the removed partition's range: %v", deviceName, err)
	}
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cleanupCancel()
		removeErr := RemovePartition(cleanupCtx, reused)
		if removeErr != nil {
			t.Errorf("cleanup RemovePartition(%q): %v", reused.Name, removeErr)
		}
	})
	if closeErr != nil {
		t.Fatalf("release %s: %v", before.Name, closeErr)
	}

	reusedStartSectors := requirePartitionStart(t, reused.Name)
	if reusedStartSectors != removedStartSectors {
		t.Fatalf("the new partition starts at sector %d, not at the removed one's %d, so it proves nothing about reused sectors", reusedStartSectors, removedStartSectors)
	}
	requireEveryByte(t, reused.Name, 0)
	requireEveryByte(t, before.Name, scratchFillByte)
	requireEveryByte(t, after.Name, scratchFillByte)
}

// dropEntryBehindTheKernel removes the partition's entry from the table on
// the media while the kernel keeps serving the partition. The caller must
// hold the partition open: that is what makes the kernel refuse the re-read.
func dropEntryBehindTheKernel(t *testing.T, deviceName string, partition *blkid.DeviceInfo) {
	t.Helper()

	scratch, gptTable := openGPT(t, filepath.Join("/dev", deviceName), diskfs.ReadWrite)
	gptTable.Partitions = slices.DeleteFunc(gptTable.Partitions, func(entry *gpt.Partition) bool {
		return strings.EqualFold(entry.UUID(), partition.PartitionUUID)
	})
	err := scratch.Partition(gptTable)
	if !isPartitionTableRereadError(err) {
		t.Fatalf("writing the table without %s returned %v; want the kernel to refuse the re-read, or it no longer serves the partition", partition.Name, err)
	}
	err = scratch.Close()
	if err != nil {
		t.Fatalf("close %s: %v", deviceName, err)
	}
}

// TestCreatePartition_RefusesARangeTheKernelStillServes stages a partition
// table that lost an entry the kernel still serves: the table lists the
// partition's sectors as free while its data is live. A create that trusted
// the table would zero that data. It must refuse, write no entry, and leave
// every byte of the partition as it was.
//
//nolint:paralleltest // drives the shared scratch device
func TestCreatePartition_RefusesARangeTheKernelStillServes(t *testing.T) {
	deviceName := scratchDevice(t)
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	live := createFilledPartition(ctx, t, deviceName)

	// An open partition makes the kernel refuse to re-read the table, so it
	// keeps serving the partition whose entry is dropped below.
	holder, err := os.Open(filepath.Join("/dev", live.Name))
	if err != nil {
		t.Fatalf("open %s: %v", live.Name, err)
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

	dropEntryBehindTheKernel(t, deviceName, live)

	newPartitionUUID := uuid.New().String()
	_, err = CreatePartition(ctx, deviceName, newPartitionUUID, fmt.Sprintf("meshstor-zero-%d", time.Now().UnixNano()), scratchPartitionBytes)
	if !errors.Is(err, ErrRangeHoldsPartition) {
		t.Fatalf("CreatePartition error = %v, want ErrRangeHoldsPartition for a range the kernel still serves", err)
	}

	requireEveryByte(t, live.Name, scratchFillByte)
	if findGPTEntry(t, filepath.Join("/dev", deviceName), newPartitionUUID) != nil {
		t.Fatal("the refused create still wrote its GPT entry")
	}
}

// TestCreatePartition_ClearsAPartitionTheKernelKeptWithoutItsEntry stages what
// a removal leaves when something held the partition open during its reprobe:
// the table no longer lists the partition, the kernel still does, and nothing
// uses it. A create must not stay refused over it forever. It reprobes, the
// kernel drops the leftover, and the new partition takes the range, zeroed.
//
//nolint:paralleltest // drives the shared scratch device
func TestCreatePartition_ClearsAPartitionTheKernelKeptWithoutItsEntry(t *testing.T) {
	deviceName := scratchDevice(t)
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	leftover := createFilledPartition(ctx, t, deviceName)
	leftoverStartSectors := requirePartitionStart(t, leftover.Name)

	holder, err := os.Open(filepath.Join("/dev", leftover.Name))
	if err != nil {
		t.Fatalf("open %s: %v", leftover.Name, err)
	}
	dropEntryBehindTheKernel(t, deviceName, leftover)
	err = holder.Close()
	if err != nil {
		t.Fatalf("release %s: %v", leftover.Name, err)
	}
	_, err = os.Stat(filepath.Join(blkid.SysfsClassPath, leftover.Name))
	if err != nil {
		t.Fatalf("the kernel no longer lists %s, so nothing is left over to clear: %v", leftover.Name, err)
	}

	reused, err := CreatePartition(ctx, deviceName, uuid.New().String(), fmt.Sprintf("meshstor-zero-%d", time.Now().UnixNano()), scratchPartitionBytes)
	if err != nil {
		t.Fatalf("CreatePartition(%q) over a partition the kernel kept without its entry: %v", deviceName, err)
	}
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.WithoutCancel(ctx), 60*time.Second)
		defer cleanupCancel()
		removeErr := RemovePartition(cleanupCtx, reused)
		if removeErr != nil {
			t.Errorf("cleanup RemovePartition(%q): %v", reused.Name, removeErr)
		}
	})

	reusedStartSectors := requirePartitionStart(t, reused.Name)
	if reusedStartSectors != leftoverStartSectors {
		t.Fatalf("the new partition starts at sector %d, not at the leftover's %d, so it proves nothing about the leftover", reusedStartSectors, leftoverStartSectors)
	}
	requireEveryByte(t, reused.Name, 0)
}
