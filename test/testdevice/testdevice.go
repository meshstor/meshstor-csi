// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

// Package testdevice serializes the tests that share the single scratch block
// device named by TEST_DEVICE.
package testdevice

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

// lockFileMode is the permission of the lock file; only the root-owned test
// binaries that drive the scratch device ever open it.
const lockFileMode = 0o600

// lockMode must be a mode that excludes a second holder asking for the same
// mode — every caller here is an equal peer racing for the same disk.
const lockMode = unix.LOCK_EX

// lockPath is the advisory lock file for one scratch device. The lock lives on
// a regular file rather than on the device node: udev and the util-linux tools
// take their own flocks on block devices while probing, so locking the node
// itself would contend with the very partprobe/settle cycle the tests drive.
func lockPath(deviceName string) string {
	return filepath.Join(os.TempDir(), "meshstor-test-"+deviceName+".lock")
}

// LockDevice blocks until the calling test owns deviceName, and releases it
// when the test ends.
//
// `go test ./...` runs one binary per package in parallel, and both
// pkg/goparted and internal/csidriver partition the same TEST_DEVICE. The
// per-device lock inside goparted only orders goroutines within a single
// process, so without this the two binaries interleave on one disk: a partprobe
// from one tears down and re-adds every partition node while the other is
// waiting for its freshly created partition to materialize ("partition not
// found after 10 seconds"), and concurrent GPT read-modify-writes from separate
// processes race outright.
func LockDevice(t *testing.T, deviceName string) {
	t.Helper()

	path := lockPath(deviceName)
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, lockFileMode) //nolint:gosec // lock file path is derived from the test device name
	if err != nil {
		t.Fatalf("open device lock %s: %v", path, err)
	}

	err = unix.Flock(int(file.Fd()), lockMode) //nolint:gosec // a file descriptor always fits an int
	if err != nil {
		_ = file.Close() // the lock was never taken
		t.Fatalf("lock device %s: %v", deviceName, err)
	}

	// Closing the descriptor releases the flock, so the lock never outlives the
	// test even if it panics.
	t.Cleanup(func() { _ = file.Close() }) // closing releases the lock
}
