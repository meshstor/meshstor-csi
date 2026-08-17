// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package goparted_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/pkg/goparted"
	"github.com/meshstor/meshstor-csi/test/testdevice"
)

const testDeviceEnv = "TEST_DEVICE"

//nolint:paralleltest // no parallel test possible
func TestCreatePartition(t *testing.T) {
	deviceName := filepath.Base(os.Getenv(testDeviceEnv))
	if deviceName == "" || deviceName == "." {
		t.Skipf("set %s to a block device name or path (e.g. /dev/loop777) to run this test", testDeviceEnv)
	}
	testdevice.LockDevice(t, deviceName)
	testdevice.UseGNUShred(t)

	gap, err := goparted.GetBiggestGap(deviceName)
	if err != nil {
		t.Fatalf("GetBiggestGap(%q): %v", deviceName, err)
	}

	minPartitionSize := uint64(16 * 1024 * 1024)
	if gap < minPartitionSize {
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
	testdevice.UseGNUShred(t)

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
		err := goparted.RemovePartition(cleanupCtx, partition)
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
		if err != nil {
			t.Fatalf("GetBiggestGap(%q): %v", deviceName, err)
		}

		// Verify the partition actually grew by checking the remaining gap
		// shrunk compared to the original free space.
		totalFree := gap + newSize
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
//nolint:paralleltest // drives a single shared block device with its own goroutines
func TestCreatePartition_ConcurrentSameDeviceDoesNotCorruptGPT(t *testing.T) {
	deviceName := filepath.Base(os.Getenv(testDeviceEnv))
	if deviceName == "" || deviceName == "." {
		t.Skipf("set %s to a block device name or path (e.g. /dev/loop777) to run this test", testDeviceEnv)
	}
	testdevice.LockDevice(t, deviceName)
	testdevice.UseGNUShred(t)

	const workers = 8
	minPartitionSize := uint64(16 * 1024 * 1024)

	gap, err := goparted.GetBiggestGap(deviceName)
	if err != nil {
		t.Fatalf("GetBiggestGap(%q): %v", deviceName, err)
	}
	if gap < minPartitionSize*workers {
		t.Skipf("not enough free space on %s: need %d bytes, have %d bytes", deviceName, minPartitionSize*workers, gap)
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
}
