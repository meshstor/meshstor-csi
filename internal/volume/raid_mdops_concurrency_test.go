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
	"github.com/meshstor/meshstor-csi/internal/volume"
	"github.com/meshstor/meshstor-csi/internal/volumeid"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/pkg/goparted"
)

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
	// Simulated scan: the next name is derived from how many arrays have been
	// materialized so far. Without serialization, concurrent callers read the
	// same count and pick the same name.
	patches.ApplyFunc(mdraid.CalculateNextDeviceName, func(_ string) string {
		regMu.Lock()
		defer regMu.Unlock()

		return fmt.Sprintf("md%d", 101+len(materialized))
	})
	// Simulated materialization with a delay wide enough to expose the race.
	patches.ApplyFunc(mdraid.Create, func(_ context.Context, deviceName string, _ string, _ int, _ int, _ string, _ string, _ []string) error {
		time.Sleep(50 * time.Millisecond)
		regMu.Lock()
		materialized[deviceName] = true
		regMu.Unlock()

		return nil
	})

	const n = 8
	names := make([]string, n)
	start := make(chan struct{})

	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			name, err := volume.CreateMDDevice(ctx, "vol", 1, 1, "md", "internal", nil, nil)
			if err != nil {
				t.Errorf("CreateMDDevice returned error: %v", err)

				return
			}
			names[i] = name
		}(i)
	}
	close(start)
	wg.Wait()

	assertUniqueNames(t, names)
}
