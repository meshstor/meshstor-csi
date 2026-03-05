// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package devicecache

import (
	"context"

	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

type contextKey struct{}

// Cache holds a cached result of blkid.ProcessAllDevices for the duration
// of a single top-level CSI call. The first call to GetDevices performs
// the actual scan; subsequent calls return the cached result. Call
// Invalidate to force a rescan on the next GetDevices call.
type Cache struct {
	devices []blkid.DeviceInfo
	loaded  bool
}

// NewContext returns a new context with an empty device cache attached.
// Call this at the beginning of each top-level CSI handler.
func NewContext(ctx context.Context) context.Context {
	return context.WithValue(ctx, contextKey{}, &Cache{})
}

// GetDevices returns the cached device list, scanning on first call.
// If ctx has no cache (e.g. called outside a CSI handler), it falls
// through to a direct blkid.ProcessAllDevices call with no caching.
func GetDevices(ctx context.Context) ([]blkid.DeviceInfo, error) {
	cache, ok := ctx.Value(contextKey{}).(*Cache)
	if !ok || cache == nil {
		return blkid.ProcessAllDevices(ctx)
	}

	if cache.loaded {
		return cache.devices, nil
	}

	devices, err := blkid.ProcessAllDevices(ctx)
	if err != nil {
		return nil, err
	}

	cache.devices = devices
	cache.loaded = true

	return devices, nil
}

// Preload sets the cached device list directly. This is useful in tests
// to avoid calling blkid.ProcessAllDevices.
func Preload(ctx context.Context, devices []blkid.DeviceInfo) {
	cache, ok := ctx.Value(contextKey{}).(*Cache)
	if !ok || cache == nil {
		return
	}

	cache.devices = devices
	cache.loaded = true
}

// Invalidate clears the cached device list so the next GetDevices call
// will perform a fresh scan. Use this after partition creation or removal.
func Invalidate(ctx context.Context) {
	cache, ok := ctx.Value(contextKey{}).(*Cache)
	if !ok || cache == nil {
		return
	}

	cache.devices = nil
	cache.loaded = false
}
