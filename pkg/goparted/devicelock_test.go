// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package goparted //nolint:testpackage // exercises unexported lock helpers

import (
	"testing"
	"time"
)

func TestLockDevice_SerializesSameDevice(t *testing.T) {
	t.Parallel()

	unlock := lockDevice("dev-serialize")
	acquired := make(chan struct{})
	go func() {
		release := lockDevice("dev-serialize")
		close(acquired)
		release()
	}()

	select {
	case <-acquired:
		t.Fatal("second lockDevice acquired the same device while the first was held")
	case <-time.After(50 * time.Millisecond):
		// expected: blocked while the first lock is held
	}

	unlock()
	select {
	case <-acquired:
		// expected: acquires once released
	case <-time.After(time.Second):
		t.Fatal("second lockDevice did not acquire after the first released")
	}
}

func TestLockDevice_DistinctDevicesDoNotBlock(t *testing.T) {
	t.Parallel()

	unlockA := lockDevice("dev-a")
	defer unlockA()

	done := make(chan struct{})
	go func() {
		release := lockDevice("dev-b")
		release()
		close(done)
	}()

	select {
	case <-done:
		// expected: a lock on a different device never blocks
	case <-time.After(time.Second):
		t.Fatal("lockDevice on a distinct device blocked behind another device's lock")
	}
}

func TestRLockDevice_AllowsConcurrentReaders(t *testing.T) {
	t.Parallel()

	r1 := rlockDevice("dev-readers")
	defer r1()

	done := make(chan struct{})
	go func() {
		r2 := rlockDevice("dev-readers")
		r2()
		close(done)
	}()

	select {
	case <-done:
		// expected: read locks are shared
	case <-time.After(time.Second):
		t.Fatal("concurrent rlockDevice blocked")
	}
}

func TestRLockDevice_BlocksAgainstWriter(t *testing.T) {
	t.Parallel()

	unlock := lockDevice("dev-rw")
	acquired := make(chan struct{})
	go func() {
		release := rlockDevice("dev-rw")
		close(acquired)
		release()
	}()

	select {
	case <-acquired:
		t.Fatal("rlockDevice acquired while a write lock was held")
	case <-time.After(50 * time.Millisecond):
		// expected: reader blocks behind the writer
	}

	unlock()
	select {
	case <-acquired:
		// expected: reader acquires after writer releases
	case <-time.After(time.Second):
		t.Fatal("rlockDevice did not acquire after the writer released")
	}
}
