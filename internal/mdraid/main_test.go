// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package mdraid_test

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/meshstor/meshstor-csi/test/testdevice"
)

// The scratch partitions the root arbitration tests build their arrays on,
// carved once for the whole binary and dropped again when it exits.
//
// Sizes are ordered large-first so a claim can take the next entry that fits:
// three 256 MiB entries serve the interrupted-recovery and replacement tests,
// and the four 64 MiB entries bring the pool to the seven members the raid10
// geometry test holds at once (its raid1 array is still assembled when the
// raid10 one is built).
//
//nolint:gochecknoglobals // one scratch device per test binary is process-wide by construction
var pool struct {
	sizesMB    []int
	partitions []string
	next       int
	skipReason string
}

//nolint:gochecknoglobals // see pool
var poolSizesMB = []int{256, 256, 256, 64, 64, 64, 64}

// TestMain carves the scratch partitions before the root tests and drops them
// after. The device itself is created and destroyed by `make test`; this only
// partitions what TEST_DEVICE already points at.
//
// The device lock is held for the whole binary rather than per test: an
// assembled array keeps the parent table busy, so any other package's
// partprobe on the same disk would fail to re-read it for as long as these
// tests run.
func TestMain(m *testing.M) {
	release := setupPool()
	m.Run()
	release()
}

// setupPool provisions the partitions and returns the teardown. Every failure
// path records a skip reason instead of aborting, so a host without the
// scratch device runs the rest of the package's tests normally.
func setupPool() func() {
	deviceName := filepath.Base(os.Getenv("TEST_DEVICE"))
	if deviceName == "" || deviceName == "." {
		pool.skipReason = "set TEST_DEVICE to a block device (e.g. /dev/loop777) to run this test"

		return func() {}
	}
	if os.Geteuid() != 0 {
		pool.skipReason = "requires root (run via `sudo make test`)"

		return func() {}
	}

	unlock, err := testdevice.LockDeviceProcess(deviceName)
	if err != nil {
		pool.skipReason = fmt.Sprintf("lock %s: %v", deviceName, err)

		return func() {}
	}

	partitions, err := testdevice.CreatePartitions(deviceName, poolSizesMB)
	if err != nil {
		unlock()
		pool.skipReason = fmt.Sprintf("carve scratch partitions on %s: %v", deviceName, err)

		return func() {}
	}
	pool.sizesMB = poolSizesMB
	pool.partitions = partitions

	return func() {
		err := testdevice.DeletePartitions(deviceName, partitions)
		if err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "testdevice: %v\n", err)
		}
		unlock()
	}
}

// claimPartition hands out the next pooled partition of at least minSizeMB,
// wiped of whatever the previous test left on it, and returns its /dev path.
// Claims reset when the test ends, so each test sees the pool from the top.
func claimPartition(t *testing.T, minSizeMB int) string {
	t.Helper()
	if pool.skipReason != "" {
		t.Skip(pool.skipReason)
	}
	t.Cleanup(func() { pool.next = 0 })

	for pool.next < len(pool.partitions) {
		name := pool.partitions[pool.next]
		size := pool.sizesMB[pool.next]
		pool.next++
		if size < minSizeMB {
			continue
		}
		err := testdevice.WipePartition(name)
		if err != nil {
			t.Fatalf("wipe pooled partition: %v", err)
		}

		return filepath.Join("/dev", name)
	}

	t.Fatalf("scratch pool exhausted: no free partition of at least %d MiB in %v", minSizeMB, pool.sizesMB)

	return ""
}
