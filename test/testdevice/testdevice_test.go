// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package testdevice //nolint:testpackage // testing unexported functions

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

// tryLock reports whether an independent open file description can take the
// device lock right now, standing in for the second `go test` binary. It asks
// for exactly the mode LockDevice takes, so a mode that fails to exclude its
// own peers shows up here.
func tryLock(t *testing.T, deviceName string) bool {
	t.Helper()

	file, err := os.OpenFile(lockPath(deviceName), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatalf("open lock file: %v", err)
	}
	defer file.Close() //nolint:errcheck // closing releases the lock either way

	err = unix.Flock(int(file.Fd()), lockMode|unix.LOCK_NB) //nolint:gosec // a file descriptor always fits an int
	if err == nil {
		return true
	}
	if errors.Is(err, unix.EWOULDBLOCK) {
		return false
	}
	t.Fatalf("flock: %v", err)

	return false
}

// TestLockDevice_ExcludesOtherBinariesUntilTestEnds pins the property that
// keeps pkg/goparted and internal/csidriver off each other's partitions when
// `go test ./...` runs their binaries in parallel against one TEST_DEVICE: the
// lock is exclusive across independent opens, and it is released when the
// holding test finishes.
//
//nolint:paralleltest // exercises a cross-process lock
func TestLockDevice_ExcludesOtherBinariesUntilTestEnds(t *testing.T) {
	deviceName := "meshstor-testdevice-unit"
	t.Cleanup(func() { _ = os.Remove(lockPath(deviceName)) }) //nolint:errcheck // best-effort cleanup

	if !tryLock(t, deviceName) {
		t.Fatal("device lock was already held before the test started")
	}

	t.Run("held", func(t *testing.T) {
		LockDevice(t, deviceName)

		if tryLock(t, deviceName) {
			t.Error("a second holder took the device lock while LockDevice held it")
		}
	})

	if !tryLock(t, deviceName) {
		t.Error("device lock stayed held after the locking test finished")
	}
}

// TestUseGNUShred_RedirectsShredToTheGNUBuild pins that after the helper runs,
// the `shred` a test's device code execs is the GNU build — that is the whole
// point, since the uutils shred shipping as the default coreutils refuses block
// devices.
//
//nolint:paralleltest // mutates PATH
func TestUseGNUShred_RedirectsShredToTheGNUBuild(t *testing.T) {
	fake := filepath.Join(t.TempDir(), "gnushred")
	err := os.WriteFile(fake, []byte("#!/bin/sh\necho \"shred (GNU coreutils) 9.7\"\n"), 0o755) //nolint:gosec // a test stub must be executable
	if err != nil {
		t.Fatalf("write fake gnushred: %v", err)
	}
	gnuShredPath = fake
	t.Cleanup(func() { gnuShredPath = defaultGNUShredPath })

	UseGNUShred(t)

	resolved, err := exec.LookPath("shred")
	if err != nil {
		t.Fatalf("LookPath(\"shred\") after UseGNUShred: %v", err)
	}
	output, err := exec.CommandContext(t.Context(), resolved).CombinedOutput() //nolint:gosec // path came from LookPath in this test
	if err != nil {
		t.Fatalf("run resolved shred: %v", err)
	}
	if !strings.Contains(string(output), "GNU coreutils") {
		t.Fatalf("`shred` resolves to %q which reports %q; want the GNU build", resolved, strings.TrimSpace(string(output)))
	}
}

// TestUseGNUShred_LeavesPathAloneWithoutGNUShred pins that a host without the
// GNU build keeps its PATH untouched, so the tests fail on the real problem
// rather than on a broken shim.
//
//nolint:paralleltest // mutates PATH
func TestUseGNUShred_LeavesPathAloneWithoutGNUShred(t *testing.T) {
	gnuShredPath = filepath.Join(t.TempDir(), "absent")
	t.Cleanup(func() { gnuShredPath = defaultGNUShredPath })

	want := os.Getenv("PATH")
	UseGNUShred(t)

	got := os.Getenv("PATH")
	if got != want {
		t.Fatalf("PATH = %q after UseGNUShred on a host without gnushred; want it unchanged (%q)", got, want)
	}
}
