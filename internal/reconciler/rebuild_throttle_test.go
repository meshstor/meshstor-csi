// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package reconciler //nolint:testpackage // redirects the unexported mdSysfsBlockPath

import (
	"cmp"
	"maps"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/internal/nodeinfo"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

const (
	throttleTestMDDeviceName = "ms101"
	throttleTestMDUUID       = "77777801-6223-44a4-9b2a-07d927c803a7"

	// The knob file names are spelled out here, not taken from the code under
	// test, so a wrong name there cannot pass.
	throttleTestSpeedMin = "sync_speed_min"
	throttleTestSpeedMax = "sync_speed_max"
	throttleTestDepth    = "sync_io_depth"

	// The knobs as md prints them on a fresh array, trailing newline included:
	// any write drops the newline, so a knob that must be left alone is seen
	// to be.
	throttleTestSystemSpeedMin = "1000 (system)\n"
	throttleTestSystemSpeedMax = "200000 (system)\n"
	throttleTestSystemDepth    = "32 (system)\n"

	// The two written knobs as md prints them once they hold the test's settings.
	throttleTestLocalSpeedMax = "390625 (local)\n"
	throttleTestLocalDepth    = "4 (local)\n"

	// throttleTestNoKnob stands for a knob file that is not there.
	throttleTestNoKnob = "(no file)"

	throttleTestSpeedLimit       = 3200000000
	throttleTestSpeedLimitKnob   = "390625"
	throttleTestSyncDepth        = 4
	throttleTestSyncDepthKnob    = "4"
	throttleTestLargestKnobValue = "2147483647"
)

// redirectMDSysfs points the throttle at an empty directory in place of
// /sys/block and returns that directory.
func redirectMDSysfs(t *testing.T) string {
	t.Helper()

	root := t.TempDir()
	original := mdSysfsBlockPath
	mdSysfsBlockPath = root
	t.Cleanup(func() { mdSysfsBlockPath = original })

	return root
}

// stageKnobs creates an array's sysfs directory with the given knob files.
func stageKnobs(t *testing.T, directory string, knobs map[string]string) {
	t.Helper()

	require.NoError(t, os.MkdirAll(directory, 0o750))
	for knob, content := range knobs {
		require.NoError(t, os.WriteFile(filepath.Join(directory, knob), []byte(content), 0o600))
	}
}

// readKnobs returns the content of every file in an array's sysfs directory,
// so comparing it also catches a file that was created.
func readKnobs(t *testing.T, directory string) map[string]string {
	t.Helper()

	entries, err := os.ReadDir(directory)
	require.NoError(t, err)

	knobs := make(map[string]string, len(entries))
	for _, entry := range entries {
		content, err := os.ReadFile(filepath.Join(directory, entry.Name())) //nolint:gosec // the path is this test's own temporary file
		require.NoError(t, err)
		knobs[entry.Name()] = string(content)
	}

	return knobs
}

//nolint:paralleltest,funlen // redirects the package-level mdSysfsBlockPath; the length is the table of cases
func TestApplyRebuildThrottle(t *testing.T) {
	tests := []struct {
		name string
		// The scanned device. "" takes the default: ms101, a raid1 array with a
		// MeshStor UUID, whose knobs are under ms101/ms.
		deviceName, deviceType, mdUUID, directory string
		// The knob files before the call. "" takes what md prints on a fresh array.
		stagedSpeedMin, stagedSpeedMax, stagedDepth string
		// The NodeInfo passed in. It is the local node's unless notLocal is set.
		notLocal   bool
		speedLimit uint64
		syncDepth  uint
		// The knob files after the call. sync_speed_min must always read as staged.
		wantSpeedMax, wantDepth string
	}{
		{
			name:       "limit and depth over kernel defaults",
			speedLimit: throttleTestSpeedLimit, syncDepth: throttleTestSyncDepth,
			wantSpeedMax: throttleTestSpeedLimitKnob, wantDepth: throttleTestSyncDepthKnob,
		},
		{
			name:           "matching local values are left alone",
			stagedSpeedMax: throttleTestLocalSpeedMax, stagedDepth: throttleTestLocalDepth,
			speedLimit: throttleTestSpeedLimit, syncDepth: throttleTestSyncDepth,
			wantSpeedMax: throttleTestLocalSpeedMax, wantDepth: throttleTestLocalDepth,
		},
		{
			name:       "raid10 array under md",
			deviceName: "md127", deviceType: blkid.TypeMD10, directory: "md127/md",
			speedLimit: 1000000000, syncDepth: throttleTestSyncDepth,
			wantSpeedMax: "122070", wantDepth: throttleTestSyncDepthKnob,
		},
		{
			name:           "zero hands both knobs back",
			stagedSpeedMax: throttleTestLocalSpeedMax, stagedDepth: throttleTestLocalDepth,
			speedLimit: 0, syncDepth: 0,
			wantSpeedMax: "system", wantDepth: "system",
		},
		{
			name:       "zero leaves system-mode knobs alone",
			speedLimit: 0, syncDepth: 0,
			wantSpeedMax: throttleTestSystemSpeedMax, wantDepth: throttleTestSystemDepth,
		},
		{
			name:       "limit with a zero depth",
			speedLimit: throttleTestSpeedLimit, syncDepth: 0,
			wantSpeedMax: throttleTestSpeedLimitKnob, wantDepth: throttleTestSystemDepth,
		},
		{
			name:           "limit below the array's floor",
			stagedSpeedMin: "500000 (local)\n",
			speedLimit:     throttleTestSpeedLimit, syncDepth: throttleTestSyncDepth,
			wantSpeedMax: "500000", wantDepth: throttleTestSyncDepthKnob,
		},
		{
			name:       "values above what md can show",
			speedLimit: 1 << 62, syncDepth: 1 << 40,
			wantSpeedMax: throttleTestLargestKnobValue, wantDepth: throttleTestLargestKnobValue,
		},
		{
			name:        "kernel without sync_io_depth",
			stagedDepth: throttleTestNoKnob,
			speedLimit:  throttleTestSpeedLimit, syncDepth: throttleTestSyncDepth,
			wantSpeedMax: throttleTestSpeedLimitKnob, wantDepth: throttleTestNoKnob,
		},
		{
			name:           "floor unreadable",
			stagedSpeedMin: throttleTestNoKnob,
			speedLimit:     throttleTestSpeedLimit, syncDepth: throttleTestSyncDepth,
			wantSpeedMax: throttleTestSystemSpeedMax, wantDepth: throttleTestSyncDepthKnob,
		},
		{
			name:       "another owner's array",
			deviceName: "md0", mdUUID: "0a1b2c3d-0000-4000-8000-000000000001", directory: "md0/md",
			speedLimit: throttleTestSpeedLimit, syncDepth: throttleTestSyncDepth,
			wantSpeedMax: throttleTestSystemSpeedMax, wantDepth: throttleTestSystemDepth,
		},
		{
			name:       "member partition with the array's UUID",
			deviceName: "nvme0n1p3", deviceType: blkid.TypePartition, directory: "nvme0n1p3/md",
			speedLimit: throttleTestSpeedLimit, syncDepth: throttleTestSyncDepth,
			wantSpeedMax: throttleTestSystemSpeedMax, wantDepth: throttleTestSystemDepth,
		},
		{
			// The zero NodeInfo: what a node with no entry in the node listing yields.
			// It carries no settings, so its zeros must not hand the knobs back.
			name:           "local node missing from the listing",
			notLocal:       true,
			stagedSpeedMax: throttleTestLocalSpeedMax, stagedDepth: throttleTestLocalDepth,
			speedLimit: 0, syncDepth: 0,
			wantSpeedMax: throttleTestLocalSpeedMax, wantDepth: throttleTestLocalDepth,
		},
		{
			name:       "a NodeInfo that is not the local node's",
			notLocal:   true,
			speedLimit: throttleTestSpeedLimit, syncDepth: throttleTestSyncDepth,
			wantSpeedMax: throttleTestSystemSpeedMax, wantDepth: throttleTestSystemDepth,
		},
	}

	isNoKnob := func(_ string, content string) bool { return content == throttleTestNoKnob }

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			directory := filepath.Join(redirectMDSysfs(t), cmp.Or(tt.directory, "ms101/ms"))
			staged := map[string]string{
				throttleTestSpeedMin: cmp.Or(tt.stagedSpeedMin, throttleTestSystemSpeedMin),
				throttleTestSpeedMax: cmp.Or(tt.stagedSpeedMax, throttleTestSystemSpeedMax),
				throttleTestDepth:    cmp.Or(tt.stagedDepth, throttleTestSystemDepth),
			}
			maps.DeleteFunc(staged, isNoKnob)
			stageKnobs(t, directory, staged)

			ctx := devicecache.NewContext(t.Context())
			devicecache.Preload(ctx, []blkid.DeviceInfo{{
				Name:       cmp.Or(tt.deviceName, throttleTestMDDeviceName),
				DeviceType: cmp.Or(tt.deviceType, blkid.TypeMD1),
				MDUUID:     cmp.Or(tt.mdUUID, throttleTestMDUUID),
			}})

			ApplyRebuildThrottle(ctx, nodeinfo.NodeInfo{IsLocal: !tt.notLocal, RebuildSpeedLimit: tt.speedLimit, RebuildSyncDepth: tt.syncDepth})

			want := maps.Clone(staged)
			want[throttleTestSpeedMax] = tt.wantSpeedMax
			want[throttleTestDepth] = tt.wantDepth
			maps.DeleteFunc(want, isNoKnob)
			require.Equal(t, want, readKnobs(t, directory))
		})
	}
}

// An array in the scan can have stopped by the time its knobs are reached. Its
// sysfs directory is gone then, and nothing may be created in its place.
//
//nolint:paralleltest // redirects the package-level mdSysfsBlockPath
func TestApplyRebuildThrottle_ArrayGoneSinceTheScan(t *testing.T) {
	root := redirectMDSysfs(t)

	ctx := devicecache.NewContext(t.Context())
	devicecache.Preload(ctx, []blkid.DeviceInfo{{Name: throttleTestMDDeviceName, DeviceType: blkid.TypeMD1, MDUUID: throttleTestMDUUID}})

	ApplyRebuildThrottle(ctx, nodeinfo.NodeInfo{IsLocal: true, RebuildSpeedLimit: throttleTestSpeedLimit, RebuildSyncDepth: throttleTestSyncDepth})

	entries, err := os.ReadDir(root)
	require.NoError(t, err)
	require.Empty(t, entries)
}

// A knob that fails costs only itself: the other knob of its array and the
// arrays after it are still set. Each knob fails on one array, so the test
// holds whichever knob is written first.
//
//nolint:paralleltest // redirects the package-level mdSysfsBlockPath
func TestApplyRebuildThrottle_OneFailingArrayDoesNotStopTheNext(t *testing.T) {
	root := redirectMDSysfs(t)

	// A directory in a knob's place makes reading it fail, and not with "no such file".
	failingDepthDirectory := filepath.Join(root, "ms100", "ms")
	stageKnobs(t, failingDepthDirectory, map[string]string{
		throttleTestSpeedMin: throttleTestSystemSpeedMin,
		throttleTestSpeedMax: throttleTestSystemSpeedMax,
	})
	require.NoError(t, os.Mkdir(filepath.Join(failingDepthDirectory, throttleTestDepth), 0o750))

	failingSpeedMaxDirectory := filepath.Join(root, "ms101", "ms")
	stageKnobs(t, failingSpeedMaxDirectory, map[string]string{
		throttleTestSpeedMin: throttleTestSystemSpeedMin,
		throttleTestDepth:    throttleTestSystemDepth,
	})
	require.NoError(t, os.Mkdir(filepath.Join(failingSpeedMaxDirectory, throttleTestSpeedMax), 0o750))

	nextDirectory := filepath.Join(root, "ms102", "ms")
	stageKnobs(t, nextDirectory, map[string]string{
		throttleTestSpeedMin: throttleTestSystemSpeedMin,
		throttleTestSpeedMax: throttleTestSystemSpeedMax,
		throttleTestDepth:    throttleTestSystemDepth,
	})

	ctx := devicecache.NewContext(t.Context())
	devicecache.Preload(ctx, []blkid.DeviceInfo{
		{Name: "ms100", DeviceType: blkid.TypeMD1, MDUUID: "77777801-0d6c-4e0f-a7c1-5b1f6f0c2a11"},
		{Name: throttleTestMDDeviceName, DeviceType: blkid.TypeMD1, MDUUID: throttleTestMDUUID},
		{Name: "ms102", DeviceType: blkid.TypeMD1, MDUUID: "77777801-ddf3-4198-b148-6db253f5016e"},
	})

	ApplyRebuildThrottle(ctx, nodeinfo.NodeInfo{IsLocal: true, RebuildSpeedLimit: throttleTestSpeedLimit, RebuildSyncDepth: throttleTestSyncDepth})

	speedMaxBesideFailingDepth, err := os.ReadFile(filepath.Join(failingDepthDirectory, throttleTestSpeedMax)) //nolint:gosec // the path is this test's own temporary file
	require.NoError(t, err)
	require.Equal(t, throttleTestSpeedLimitKnob, string(speedMaxBesideFailingDepth))

	depthBesideFailingSpeedMax, err := os.ReadFile(filepath.Join(failingSpeedMaxDirectory, throttleTestDepth)) //nolint:gosec // the path is this test's own temporary file
	require.NoError(t, err)
	require.Equal(t, throttleTestSyncDepthKnob, string(depthBesideFailingSpeedMax))

	require.Equal(t, map[string]string{
		throttleTestSpeedMin: throttleTestSystemSpeedMin,
		throttleTestSpeedMax: throttleTestSpeedLimitKnob,
		throttleTestDepth:    throttleTestSyncDepthKnob,
	}, readKnobs(t, nextDirectory))
}
