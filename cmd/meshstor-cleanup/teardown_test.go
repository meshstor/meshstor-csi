// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/agiledragon/gomonkey/v2"

	"github.com/meshstor/meshstor-csi/internal/mdraid"
	"github.com/meshstor/meshstor-csi/internal/nvmeof"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/pkg/goparted"
)

// teardownMDArray is the md array holding the partition in these tests; sysfs
// has no such device.
const teardownMDArray = "md0"

var (
	errFakeNvmet  = errors.New("nvmet rm failed")
	errFakeMDStop = errors.New("mdstop boom")
)

//nolint:paralleltest // gomonkey patches package globals
func TestTeardownAndRetire_CleanSequence(t *testing.T) {
	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyFunc(blkid.IsMDArrayName, func(name string) bool { return name == teardownMDArray })

	var calls []string

	patches.ApplyFunc(nvmeof.RemoveNamespaceByPartitionUUID, func(uuid string) (bool, error) {
		calls = append(calls, "nvmet:"+uuid)
		return true, nil
	})
	patches.ApplyFunc(mdraid.Stop, func(_ context.Context, dev string) error {
		calls = append(calls, "mdstop:"+dev)
		return nil
	})
	patches.ApplyFunc(blkid.GetDeviceHolders, func(_ string, _ bool) []string {
		// After md-stop, re-check should show no lingering holders.
		return nil
	})
	patches.ApplyFunc(goparted.RemovePartition, func(_ context.Context, p *blkid.DeviceInfo) error {
		calls = append(calls, "remove:"+p.PartitionUUID)
		return nil
	})

	partition := blkid.DeviceInfo{
		Name:          "nvme0n1p3",
		ParentName:    "nvme0n1",
		PartitionUUID: "77777770-aaaa-bbbb-cccc-000000000001",
		Holders:       []string{"md0"},
	}

	err := teardownAndRetire(context.Background(), partition)
	if err != nil {
		t.Fatalf("teardownAndRetire: %v", err)
	}

	want := []string{
		"nvmet:77777770-aaaa-bbbb-cccc-000000000001",
		"mdstop:md0",
		"remove:77777770-aaaa-bbbb-cccc-000000000001",
	}
	if !reflect.DeepEqual(calls, want) {
		t.Fatalf("calls=%v, want %v", calls, want)
	}
}

//nolint:paralleltest // gomonkey patches package globals
func TestTeardownAndRetire_AbortsOnLingeringHolder(t *testing.T) {
	patches := gomonkey.NewPatches()
	defer patches.Reset()

	patches.ApplyFunc(nvmeof.RemoveNamespaceByPartitionUUID, func(string) (bool, error) { return false, nil })
	patches.ApplyFunc(mdraid.Stop, func(context.Context, string) error { return nil })
	patches.ApplyFunc(blkid.GetDeviceHolders, func(string, bool) []string {
		return []string{"dm-0"}
	})
	called := false
	patches.ApplyFunc(goparted.RemovePartition, func(context.Context, *blkid.DeviceInfo) error {
		called = true
		return nil
	})

	partition := blkid.DeviceInfo{
		Name:          "nvme0n1p3",
		ParentName:    "nvme0n1",
		PartitionUUID: "77777770-aaaa-bbbb-cccc-000000000002",
		Holders:       []string{"dm-0"},
	}

	err := teardownAndRetire(context.Background(), partition)
	if err == nil {
		t.Fatal("expected error for lingering non-md holder")
	}
	if called {
		t.Fatal("RemovePartition must not be called when holders linger")
	}
}

//nolint:paralleltest // gomonkey patches package globals
func TestTeardownAndRetire_NvmetFailureAborts(t *testing.T) {
	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyFunc(blkid.IsMDArrayName, func(name string) bool { return name == teardownMDArray })

	patches.ApplyFunc(nvmeof.RemoveNamespaceByPartitionUUID, func(string) (bool, error) {
		return false, errFakeNvmet
	})
	mdCalled := false
	patches.ApplyFunc(mdraid.Stop, func(context.Context, string) error {
		mdCalled = true
		return nil
	})

	err := teardownAndRetire(context.Background(), blkid.DeviceInfo{
		PartitionUUID: "77777770-aaaa-bbbb-cccc-000000000003",
		Holders:       []string{"md0"},
	})
	if err == nil {
		t.Fatal("expected error to propagate")
	}
	if mdCalled {
		t.Fatal("mdraid.Stop must not run after nvmet failure")
	}
}

//nolint:paralleltest // gomonkey patches package globals
func TestTeardownAndRetire_MDStopFailureAborts(t *testing.T) {
	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyFunc(blkid.IsMDArrayName, func(name string) bool { return name == teardownMDArray })

	patches.ApplyFunc(nvmeof.RemoveNamespaceByPartitionUUID, func(string) (bool, error) { return false, nil })
	patches.ApplyFunc(mdraid.Stop, func(context.Context, string) error {
		return errFakeMDStop
	})
	rmCalled := false
	patches.ApplyFunc(goparted.RemovePartition, func(context.Context, *blkid.DeviceInfo) error {
		rmCalled = true
		return nil
	})

	err := teardownAndRetire(context.Background(), blkid.DeviceInfo{
		PartitionUUID: "77777770-aaaa-bbbb-cccc-000000000004",
		Holders:       []string{"md0"},
	})
	if err == nil {
		t.Fatal("expected error to propagate")
	}
	if rmCalled {
		t.Fatal("RemovePartition must not run after mdraid.Stop failure")
	}
}
