// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume_test

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"

	"github.com/meshstor/meshstor-csi/internal/mdraid"
	"github.com/meshstor/meshstor-csi/internal/nvmeof"
	"github.com/meshstor/meshstor-csi/internal/volume"
	"github.com/meshstor/meshstor-csi/internal/volumeid"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/pkg/goparted"
)

// runConcurrentAllocations invokes call from count goroutines released
// simultaneously and returns the device name each call produced.
func runConcurrentAllocations(t *testing.T, count int, call func() (string, error)) []string {
	t.Helper()
	names := make([]string, count)
	start := make(chan struct{})

	var waitGroup sync.WaitGroup
	for index := range count {
		waitGroup.Go(func() {
			<-start
			name, err := call()
			if err != nil {
				t.Errorf("allocation returned error: %v", err)

				return
			}
			names[index] = name
		})
	}
	close(start)
	waitGroup.Wait()

	return names
}

// assertUniqueNames fails if any non-empty device name appears more than once.
func assertUniqueNames(t *testing.T, names []string) {
	t.Helper()
	seen := make(map[string]bool, len(names))
	for _, name := range names {
		if name == "" {
			continue
		}
		if seen[name] {
			t.Fatalf("duplicate MD device name allocated: %q (all: %v)", name, names)
		}
		seen[name] = true
	}
}

// nextNameFromRegistry returns a CalculateNextDeviceName replacement whose result
// is derived from how many arrays have been materialized so far. Without
// serialization, concurrent callers read the same count and pick the same name.
func nextNameFromRegistry(regMu *sync.Mutex, materialized map[string]bool) func(string) string {
	return func(_ string) string {
		regMu.Lock()
		defer regMu.Unlock()

		return fmt.Sprintf("md%d", 101+len(materialized))
	}
}

//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestCreateMDDevice_ConcurrentCallsGetUniqueNames(t *testing.T) {
	ctx := context.Background()

	var regMu sync.Mutex
	materialized := make(map[string]bool)

	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)

	patches.ApplyFunc(mdraid.ResolveSubsystem, func(_ string, _ string) (string, error) {
		return "md", nil
	})
	patches.ApplyFunc(volumeid.GetMDDeviceUUID, func(_ string) string {
		return "test-md-uuid"
	})
	patches.ApplyFunc(volume.InterleaveMDPartitions, func(_ context.Context, _ int, _ int, _ []blkid.DeviceInfo, _ []blkid.DeviceInfo, _ string) []string {
		return []string{"/dev/test"}
	})
	patches.ApplyFunc(goparted.WaitForMDDevice, func(_ context.Context, _ string) error {
		return nil
	})
	patches.ApplyFunc(mdraid.CalculateNextDeviceName, nextNameFromRegistry(&regMu, materialized))
	// Simulated materialization with a delay wide enough to expose the race.
	patches.ApplyFunc(mdraid.Create, func(_ context.Context, deviceName string, _ string, _ int, _ int, _ string, _ string, _ []string) error {
		time.Sleep(50 * time.Millisecond)
		regMu.Lock()
		materialized[deviceName] = true
		regMu.Unlock()

		return nil
	})

	names := runConcurrentAllocations(t, 8, func() (string, error) {
		return volume.CreateMDDevice(ctx, "vol", 1, 1, "md", "internal", nil, nil)
	})

	assertUniqueNames(t, names)
}

//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestAssembleMDDevice_ConcurrentCallsGetUniqueNames(t *testing.T) {
	ctx := context.Background()

	var regMu sync.Mutex
	materialized := make(map[string]bool)

	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)

	patches.ApplyFunc(mdraid.ResolveSubsystem, func(_ string, _ string) (string, error) {
		return "md", nil
	})
	patches.ApplyFunc(volume.StopMDDevicesForVolume, func(_ context.Context, _ string) error {
		return nil
	})
	patches.ApplyFunc(volumeid.GetMDDeviceUUID, func(_ string) string {
		return "test-md-uuid"
	})
	patches.ApplyFunc(volumeid.IsMDUUIDMismatch, func(_ string, _ string) bool {
		return false
	})
	patches.ApplyFunc(nvmeof.NicePartitionName, func(_ blkid.DeviceInfo, _ string) string {
		return "x"
	})
	patches.ApplyFunc(mdraid.CalculateNextDeviceName, nextNameFromRegistry(&regMu, materialized))
	patches.ApplyFunc(mdraid.Assemble, func(_ context.Context, deviceName string, _ []string) error {
		time.Sleep(50 * time.Millisecond)
		regMu.Lock()
		materialized[deviceName] = true
		regMu.Unlock()

		return nil
	})

	nonEmptyPartitions := []blkid.DeviceInfo{{Name: "x", MDUUID: "test-md-uuid"}}

	names := runConcurrentAllocations(t, 8, func() (string, error) {
		return volume.AssembleMDDevice(ctx, "local-node", "vol", "md", "internal", nil, nonEmptyPartitions)
	})

	assertUniqueNames(t, names)
}
