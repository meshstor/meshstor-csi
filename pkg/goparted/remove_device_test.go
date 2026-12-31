// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package goparted //nolint:testpackage // testing unexported functions

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

// swapSignature is what mkswap writes, at swapSignatureOffset on a host with
// 4096-byte pages: a signature that wipefs erases.
const (
	swapSignature       = "SWAPSPACE2"
	swapSignatureOffset = 4086
)

// writeSignature puts a real signature on the partition.
func writeSignature(ctx context.Context, t *testing.T, partitionName string) {
	t.Helper()

	output, err := exec.CommandContext(ctx, "mkswap", filepath.Join("/dev", partitionName)).CombinedOutput() //nolint:gosec // a scratch partition
	if err != nil {
		t.Fatalf("mkswap %s: %v: %s", partitionName, err, output)
	}
	if !hasSignature(t, partitionName) {
		t.Fatalf("%s holds no signature after mkswap", partitionName)
	}
}

func hasSignature(t *testing.T, partitionName string) bool {
	t.Helper()

	partitionFile, err := os.Open(filepath.Join("/dev", partitionName)) //nolint:gosec // a scratch partition
	if err != nil {
		t.Fatalf("open %s: %v", partitionName, err)
	}
	defer partitionFile.Close() //nolint:errcheck // a read-only test descriptor
	content := make([]byte, len(swapSignature))
	_, err = partitionFile.ReadAt(content, swapSignatureOffset)
	if err != nil {
		t.Fatalf("read %s: %v", partitionName, err)
	}

	return string(content) == swapSignature
}

// TestRemovePartition_OutdatedNameTouchesNoOtherPartition removes a partition
// twice through one record. In between another volume's partition took over
// its number, and with it its device name: the second removal reports the
// partition as gone and leaves the signature and the entry of the other one
// alone.
//
//nolint:paralleltest // drives the shared scratch device
func TestRemovePartition_OutdatedNameTouchesNoOtherPartition(t *testing.T) {
	deviceName := scratchDevice(t)
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	outdated := createFilledPartition(ctx, t, deviceName)
	err := RemovePartition(ctx, outdated)
	if err != nil {
		t.Fatalf("RemovePartition(%q): %v", outdated.Name, err)
	}
	other := createFilledPartition(ctx, t, deviceName)
	if other.Name != outdated.Name {
		t.Fatalf("the other partition is %s, not %s, so it proves nothing about an outdated name", other.Name, outdated.Name)
	}
	writeSignature(ctx, t, other.Name)

	err = RemovePartition(ctx, outdated)
	if err != nil {
		t.Errorf("RemovePartition of a partition that is already gone: %v, want nil", err)
	}
	if !hasSignature(t, other.Name) {
		t.Error("the other partition lost its signature")
	}
	if findGPTEntry(t, filepath.Join("/dev", deviceName), other.PartitionUUID) == nil {
		t.Fatal("the other partition lost its entry")
	}
}

// TestRemovePartition_NameOfAnotherEntryIsRefused hands the removal a record
// whose device name is one partition and whose partition UUID is another's,
// both alive. It must refuse: wiping by the name would erase the first, and
// dropping the entry would take the second away unwiped.
//
//nolint:paralleltest // drives the shared scratch device
func TestRemovePartition_NameOfAnotherEntryIsRefused(t *testing.T) {
	deviceName := scratchDevice(t)
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	named := createFilledPartition(ctx, t, deviceName)
	identified := createFilledPartition(ctx, t, deviceName)
	writeSignature(ctx, t, named.Name)

	err := RemovePartition(ctx, &blkid.DeviceInfo{Name: named.Name, ParentName: deviceName, PartitionUUID: identified.PartitionUUID})
	if !errors.Is(err, ErrPartitionNameStale) {
		t.Errorf("RemovePartition(%s as %s): error = %v, want ErrPartitionNameStale", named.Name, identified.PartitionUUID, err)
	}
	if !hasSignature(t, named.Name) {
		t.Error("the named partition lost its signature")
	}
	devicePath := filepath.Join("/dev", deviceName)
	if findGPTEntry(t, devicePath, named.PartitionUUID) == nil || findGPTEntry(t, devicePath, identified.PartitionUUID) == nil {
		t.Fatal("an entry was dropped by a removal that had to refuse")
	}
}
