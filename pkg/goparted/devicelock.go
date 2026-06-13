// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package goparted

import "sync"

// deviceLocks serializes GPT partition-table access per physical device.
//
// A single device's GPT is a read-modify-write target: two concurrent writers
// to one disk's table interleave their read->modify->write and corrupt it.
// Every goparted function that opens a device's partition table — to mutate it
// (CreatePartition / RemovePartition / GrowPartition) or to read it (HasGPT /
// GetBiggestGap) — MUST hold the device's lock for the duration of that
// open->table->close access.
//
// Keyed by whole-disk device name (e.g. "nvme0n1"). Entries are NEVER deleted:
// device names are few and bounded per node, so never-delete sidesteps the
// classic "free a mutex another goroutine is about to lock" race.
//
// The RWMutex is NOT reentrant. No goparted locking function may call another
// goparted locking function for the same device while holding the lock.
var deviceLocks sync.Map //nolint:gochecknoglobals // process-wide per-device GPT serialization

func deviceMutex(deviceName string) *sync.RWMutex {
	value, _ := deviceLocks.LoadOrStore(deviceName, &sync.RWMutex{})
	mutex, ok := value.(*sync.RWMutex)
	if !ok {
		// Unreachable: only *sync.RWMutex is ever stored. Panic loudly rather
		// than return nil, which would nil-deref on the next Lock/RLock.
		panic("goparted: deviceLocks holds a non-*sync.RWMutex value")
	}

	return mutex
}

// lockDevice acquires the exclusive (write) lock for deviceName's partition
// table and returns a closure that releases it. Intended use: `defer
// lockDevice(name)()` or `unlock := lockDevice(name); ...; unlock()`.
func lockDevice(deviceName string) func() {
	mu := deviceMutex(deviceName)
	mu.Lock()

	return mu.Unlock
}

// rlockDevice acquires the shared (read) lock for deviceName's partition table
// and returns a closure that releases it.
func rlockDevice(deviceName string) func() {
	mu := deviceMutex(deviceName)
	mu.RLock()

	return mu.RUnlock
}
