// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package devicecache_test

import (
	"context"
	"testing"

	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

func TestGetDevices_WithoutCache(t *testing.T) {
	t.Parallel()

	// Without a cache in context, GetDevices falls through to
	// blkid.ProcessAllDevices which requires /sys/block (Linux).
	// This test just verifies no panic occurs on a plain context.
	ctx := context.Background()
	_, _ = devicecache.GetDevices(ctx)
}

func TestInvalidate_WithoutCache(t *testing.T) {
	t.Parallel()

	// Invalidate on a context without a cache should not panic.
	ctx := context.Background()
	devicecache.Invalidate(ctx)
}

func TestNewContext_CreatesCache(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	cachedCtx := devicecache.NewContext(ctx)

	if cachedCtx == ctx {
		t.Fatal("expected new context, got the same one")
	}
}

func TestPreload_ReturnsCachedDevices(t *testing.T) {
	t.Parallel()

	ctx := devicecache.NewContext(context.Background())
	expected := []blkid.DeviceInfo{
		{Name: "sda", DeviceType: blkid.TypeDisk},
		{Name: "sda1", DeviceType: blkid.TypePartition},
	}
	devicecache.Preload(ctx, expected)

	devices, err := devicecache.GetDevices(ctx)
	if err != nil {
		t.Fatalf("GetDevices returned error: %v", err)
	}
	if len(devices) != len(expected) {
		t.Fatalf("got %d devices, want %d", len(devices), len(expected))
	}
	for i, device := range devices {
		if device.Name != expected[i].Name {
			t.Fatalf("device[%d].Name=%q, want %q", i, device.Name, expected[i].Name)
		}
	}
}

func TestPreload_WithoutCache(t *testing.T) {
	t.Parallel()

	// Preload on a context without a cache should not panic.
	ctx := context.Background()
	devicecache.Preload(ctx, []blkid.DeviceInfo{{Name: "sda"}})
}
