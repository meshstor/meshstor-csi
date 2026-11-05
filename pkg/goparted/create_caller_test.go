// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package goparted_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/pkg/goparted"
	"github.com/meshstor/meshstor-csi/test/testdevice"
)

const callerTestPartitionBytes = uint64(16 * 1024 * 1024)

// givingUpContext is a caller's context that is cancelled at the moment it is
// first consulted. The first Err still reports no error; everything after it
// sees the cancellation. It stands for a caller whose deadline expires right
// after a create has started.
type givingUpContext struct {
	context.Context //nolint:containedctx // a test double that wraps a real context

	cancel    context.CancelFunc
	consulted atomic.Bool
}

func newGivingUpContext() *givingUpContext {
	inner, cancel := context.WithCancel(context.Background())

	return &givingUpContext{Context: inner, cancel: cancel}
}

func (c *givingUpContext) Err() error {
	err := c.Context.Err()
	if !c.consulted.Swap(true) {
		c.cancel()
	}

	return err
}

func (c *givingUpContext) Done() <-chan struct{} {
	if !c.consulted.Swap(true) {
		c.cancel()
	}

	return c.Context.Done()
}

// callerTestDevice returns the scratch block device, held for the test's
// duration, or skips the test when none is set.
func callerTestDevice(t *testing.T) string {
	t.Helper()

	deviceName := filepath.Base(os.Getenv(testDeviceEnv))
	if deviceName == "" || deviceName == "." {
		t.Skipf("set %s to a block device name or path (e.g. /dev/loop777) to run this test", testDeviceEnv)
	}
	testdevice.LockDevice(t, deviceName)

	return deviceName
}

// findServedPartition returns the partition partitionUUID as the kernel
// serves it on deviceName, or nil when the kernel does not know it.
func findServedPartition(deviceName string, partitionUUID string) *blkid.DeviceInfo {
	partitions := blkid.ProcessDependencies(context.Background(), deviceName)
	index := slices.IndexFunc(partitions, func(partition blkid.DeviceInfo) bool { return partition.PartitionUUID == partitionUUID })
	if index < 0 {
		return nil
	}

	return &partitions[index]
}

// removeIfCreated removes the partition partitionUUID when the table holds
// it, whether or not the kernel was told.
func removeIfCreated(t *testing.T, deviceName string, partitionUUID string) {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	err := errors.Join(goparted.ProbeDevice(ctx, deviceName), goparted.UdevSettle(ctx))
	if err != nil {
		t.Errorf("cleanup reprobe of %s: %v", deviceName, err)
	}
	partition := findServedPartition(deviceName, partitionUUID)
	if partition == nil {
		return
	}
	err = goparted.RemovePartition(ctx, partition)
	if err != nil {
		t.Errorf("cleanup RemovePartition(%q): %v", partition.Name, err)
	}
}

// TestCreatePartition_ExpiredCallerChangesNothing pins that a caller whose
// deadline already passed, for example while it waited for the device lock,
// starts nothing: no entry is written to the table.
//
//nolint:paralleltest // drives the shared scratch device
func TestCreatePartition_ExpiredCallerChangesNothing(t *testing.T) {
	deviceName := callerTestDevice(t)
	partitionUUID := uuid.New().String()
	t.Cleanup(func() { removeIfCreated(t, deviceName, partitionUUID) })

	gapBefore, err := goparted.GetBiggestGap(deviceName)
	if err != nil {
		t.Fatalf("GetBiggestGap(%q): %v", deviceName, err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = goparted.CreatePartition(ctx, deviceName, partitionUUID, fmt.Sprintf("meshstor-caller-%d", time.Now().UnixNano()), callerTestPartitionBytes)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("CreatePartition error = %v, want context.Canceled", err)
	}

	gapAfter, err := goparted.GetBiggestGap(deviceName)
	if err != nil {
		t.Fatalf("GetBiggestGap(%q): %v", deviceName, err)
	}
	if gapAfter != gapBefore {
		t.Fatalf("the biggest gap went from %d to %d bytes: an entry was written for a caller that had already given up", gapBefore, gapAfter)
	}
}

// TestCreatePartition_FinishesAfterItsCallerGivesUp pins that a create whose
// caller gives up right after it started still tells the kernel about the
// entry it wrote. While another partition of the drive is in use the kernel
// refuses to re-read the table, so it learns a new entry only from the
// reprobe that follows the table write. A create that stopped in between left
// an entry the kernel did not know, and the next attempt, not finding the
// partition, could carve a second one for the same slot.
//
//nolint:paralleltest // drives the shared scratch device
func TestCreatePartition_FinishesAfterItsCallerGivesUp(t *testing.T) {
	deviceName := callerTestDevice(t)
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	inUse, err := goparted.CreatePartition(ctx, deviceName, uuid.New().String(), fmt.Sprintf("meshstor-caller-%d", time.Now().UnixNano()), callerTestPartitionBytes)
	if err != nil {
		t.Fatalf("CreatePartition(%q): %v", deviceName, err)
	}
	t.Cleanup(func() { removeIfCreated(t, deviceName, inUse.PartitionUUID) })
	holder, err := os.Open(filepath.Join("/dev", inUse.Name))
	if err != nil {
		t.Fatalf("open %s: %v", inUse.Name, err)
	}
	t.Cleanup(func() { _ = holder.Close() }) //nolint:errcheck // releasing a read-only descriptor

	partitionUUID := uuid.New().String()
	t.Cleanup(func() { removeIfCreated(t, deviceName, partitionUUID) })

	// The caller gave up, so what it gets back does not matter. The drive does.
	_, _ = goparted.CreatePartition(newGivingUpContext(), deviceName, partitionUUID, fmt.Sprintf("meshstor-caller-%d", time.Now().UnixNano()), callerTestPartitionBytes) //nolint:errcheck // see above

	if findServedPartition(deviceName, partitionUUID) == nil {
		t.Fatal("the kernel does not serve the new partition: the create stopped between the table write and the reprobe")
	}
}
