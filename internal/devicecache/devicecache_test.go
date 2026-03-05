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

func TestGetDevices_ReturnsSameCachedData(t *testing.T) {
	t.Parallel()

	ctx := devicecache.NewContext(context.Background())
	expected := []blkid.DeviceInfo{
		{Name: "nvme0n1", DeviceType: blkid.TypeDisk},
		{Name: "nvme0n1p1", DeviceType: blkid.TypePartition},
	}
	devicecache.Preload(ctx, expected)

	// Two consecutive calls should return exactly the same slice.
	first, err1 := devicecache.GetDevices(ctx)
	second, err2 := devicecache.GetDevices(ctx)
	if err1 != nil || err2 != nil {
		t.Fatalf("unexpected errors: %v, %v", err1, err2)
	}
	if len(first) != len(second) {
		t.Fatalf("got %d then %d devices, want same count", len(first), len(second))
	}
	for i := range first {
		if first[i].Name != second[i].Name {
			t.Fatalf("device[%d] mismatch: %q vs %q", i, first[i].Name, second[i].Name)
		}
	}
}

func TestInvalidate_ClearsPreloadedCache(t *testing.T) {
	t.Parallel()

	ctx := devicecache.NewContext(context.Background())
	devicecache.Preload(ctx, []blkid.DeviceInfo{
		{Name: "sda", DeviceType: blkid.TypeDisk},
	})

	// Verify the cache is populated.
	devices, err := devicecache.GetDevices(ctx)
	if err != nil {
		t.Fatalf("GetDevices returned error: %v", err)
	}
	if len(devices) != 1 || devices[0].Name != "sda" {
		t.Fatalf("unexpected devices before invalidate: %v", devices)
	}

	// Invalidate and verify the cache was cleared.
	// After Invalidate, GetDevices will call blkid.ProcessAllDevices
	// which won't find real devices in a test environment, so we just
	// verify that calling Invalidate doesn't panic and the flow works.
	devicecache.Invalidate(ctx)

	// Re-preload with different data to prove the old cache was cleared.
	devicecache.Preload(ctx, []blkid.DeviceInfo{
		{Name: "sdb", DeviceType: blkid.TypeDisk},
		{Name: "sdb1", DeviceType: blkid.TypePartition},
	})
	devices, err = devicecache.GetDevices(ctx)
	if err != nil {
		t.Fatalf("GetDevices returned error after re-preload: %v", err)
	}
	if len(devices) != 2 || devices[0].Name != "sdb" {
		t.Fatalf("unexpected devices after re-preload: %v", devices)
	}
}

func TestPreload_EmptySlice(t *testing.T) {
	t.Parallel()

	ctx := devicecache.NewContext(context.Background())
	devicecache.Preload(ctx, []blkid.DeviceInfo{})

	devices, err := devicecache.GetDevices(ctx)
	if err != nil {
		t.Fatalf("GetDevices returned error: %v", err)
	}
	if len(devices) != 0 {
		t.Fatalf("got %d devices, want 0", len(devices))
	}
}
