// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package blkid_test

import (
	"context"
	"errors"
	"runtime"
	"testing"

	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

//nolint:paralleltest // no parallel test possible
func TestProcessAllDevices(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("ProcessAllDevices is Linux-specific")
	}

	devices, err := blkid.ProcessAllDevices(context.Background())
	if err != nil {
		t.Fatalf("ProcessAllDevices returned error: %v", err)
	}

	for i, device := range devices {
		if device.Name == "" {
			t.Fatalf("device %d has empty name", i)
		}
	}
}

// TestProcessAllDevices_CancelledContext: a scan whose context expired cannot
// have probed every device (each probe short-circuits once the context is
// done), so it must fail rather than hand back a half-identified list in which
// unprobed partitions look blank.
//
//nolint:paralleltest // no parallel test possible
func TestProcessAllDevices_CancelledContext(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("ProcessAllDevices is Linux-specific")
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	devices, err := blkid.ProcessAllDevices(ctx)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("ProcessAllDevices(cancelled ctx) = %d devices, %v; want context.Canceled", len(devices), err)
	}
}
