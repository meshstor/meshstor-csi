// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package blkid_test

import (
	"context"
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
