// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package devicecache_test

import (
	"context"
	"testing"

	"github.com/meshstor/meshstor-csi/internal/devicecache"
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
