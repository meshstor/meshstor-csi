// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volumelock

import (
	"sync"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Map provides per-volume locking using a non-blocking try-lock approach.
// If a volume is already locked, Lock returns an error immediately.
type Map struct {
	locks sync.Map
}

// Lock attempts to acquire the lock for the given volume ID.
// Returns an error if the volume is already locked.
func (m *Map) Lock(volumeID string) error {
	_, exists := m.locks.LoadOrStore(volumeID, true)
	if exists {
		return status.Error(codes.Unavailable, "Volume is already locked")
	}

	return nil
}

// Unlock releases the lock for the given volume ID.
func (m *Map) Unlock(volumeID string) {
	m.locks.Delete(volumeID)
}

// IsLocked returns true if the given volume ID is currently locked.
func (m *Map) IsLocked(volumeID string) bool {
	_, exists := m.locks.Load(volumeID)

	return exists
}

// LockedIDs returns a snapshot of currently-locked volume IDs.
// The returned slice is independent of subsequent Lock/Unlock calls.
// Iteration order is unspecified.
func (m *Map) LockedIDs() []string {
	ids := make([]string, 0)
	m.locks.Range(func(key, _ any) bool {
		id, ok := key.(string)
		if !ok {
			return true
		}
		ids = append(ids, id)

		return true
	})

	return ids
}
