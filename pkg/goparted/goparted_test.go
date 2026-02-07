// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package goparted_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/meshstor/meshstor-csi/pkg/goparted"
)

const testDeviceEnv = "TEST_DEVICE"

//nolint:paralleltest // no parallel test possible
func TestCreatePartition(t *testing.T) {
	deviceName := filepath.Base(os.Getenv(testDeviceEnv))
	if deviceName == "" || deviceName == "." {
		t.Skipf("set %s to a block device name or path (e.g. /dev/loop777) to run this test", testDeviceEnv)
	}

	gap, err := goparted.GetBiggestGap(deviceName)
	if err != nil {
		t.Fatalf("GetBiggestGap(%q): %v", deviceName, err)
	}

	minPartitionSize := uint64(16 * 1024 * 1024)
	if gap < minPartitionSize {
		t.Skipf("not enough free space on %s: need %d bytes, have %d bytes", deviceName, minPartitionSize, gap)
	}

	partitionUUID := uuid.New().String()
	partitionName := fmt.Sprintf("meshstor-test-%d", time.Now().UnixNano())

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	partition, err := goparted.CreatePartition(ctx, deviceName, partitionUUID, partitionName, minPartitionSize)
	if err != nil {
		t.Fatalf("CreatePartition(%q): %v", deviceName, err)
	}

	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cleanupCancel()
		err := goparted.RemovePartition(cleanupCtx, partition)
		if err != nil {
			t.Fatalf("cleanup RemovePartition(%q): %v", partition.Name, err)
		}
	})

	if partition.PartitionUUID != partitionUUID {
		t.Fatalf("partition UUID mismatch: got %q, want %q", partition.PartitionUUID, partitionUUID)
	}
	if partition.ParentName != deviceName {
		t.Fatalf("partition parent mismatch: got %q, want %q", partition.ParentName, deviceName)
	}
	if partition.Name == "" {
		t.Fatal("partition name is empty")
	}
}
