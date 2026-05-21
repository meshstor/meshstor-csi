// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package mdraid //nolint:testpackage // testing with unexported globs

import (
	"os"
	"path/filepath"
	"testing"
)

//nolint:paralleltest // tests modify glob/path globals
func TestCalculateNextDeviceName(t *testing.T) {
	tests := []struct {
		name     string
		files    []string
		expected string
	}{
		{
			name:     "no_existing_devices",
			files:    nil,
			expected: "md101",
		},
		{
			name:     "sequential_devices",
			files:    []string{"md101", "md102"},
			expected: "md103",
		},
		{
			name:     "non_sequential_devices",
			files:    []string{"md101", "md105"},
			expected: "md106",
		},
		{
			name:     "single_device",
			files:    []string{"md200"},
			expected: "md201",
		},
		{
			name:     "devices_with_non_numeric_suffixes",
			files:    []string{"md101", "md102p1", "md103"},
			expected: "md104",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()

			for _, name := range tt.files {
				f, err := os.Create(filepath.Join(dir, name)) //nolint:gosec // test file creation
				if err != nil {
					t.Fatalf("create file: %v", err)
				}
				_ = f.Close()
			}

			withGlobs(t, dir, dir, "")

			got := CalculateNextDeviceName("auto")
			if got != tt.expected {
				t.Fatalf("CalculateNextDeviceName() = %q, want %q", got, tt.expected)
			}
		})
	}
}

//nolint:paralleltest // tests modify glob/path globals
func TestCalculateNextDeviceName_SkipsSysfsReservedName(t *testing.T) {
	devDir := t.TempDir()
	sysDir := t.TempDir()

	// /dev has md101 only; /sys/block has md101 AND md102 (stale).
	for _, name := range []string{"md101"} {
		f, err := os.Create(filepath.Join(devDir, name)) //nolint:gosec // test file creation
		if err != nil {
			t.Fatalf("create dev file: %v", err)
		}
		_ = f.Close()
	}
	for _, name := range []string{"md101", "md102"} {
		err := os.Mkdir(filepath.Join(sysDir, name), 0o750)
		if err != nil {
			t.Fatalf("mkdir sys entry: %v", err)
		}
	}

	withGlobs(t, devDir, sysDir, "")

	got := CalculateNextDeviceName("auto")
	if got != "md103" {
		t.Fatalf("CalculateNextDeviceName() = %q, want %q", got, "md103")
	}
}

//nolint:paralleltest // tests modify glob/path globals
func TestCalculateNextDeviceName_PrefersMSWhenMSStatExists(t *testing.T) {
	devDir := t.TempDir()
	sysDir := t.TempDir()
	msStat := filepath.Join(t.TempDir(), "msstat")

	err := os.WriteFile(msStat, []byte("Personalities : [raid1]\n"), 0o600) //nolint:gosec,mnd // test fixture
	if err != nil {
		t.Fatalf("write msstat: %v", err)
	}

	// Pre-existing ms102 in /dev/ → next allocation should be ms103.
	f, err := os.Create(filepath.Join(devDir, "ms102")) //nolint:gosec // test file creation
	if err != nil {
		t.Fatalf("create ms102: %v", err)
	}
	_ = f.Close()

	withGlobs(t, devDir, sysDir, msStat)

	got := CalculateNextDeviceName("auto")
	if got != "ms103" {
		t.Fatalf("CalculateNextDeviceName() = %q, want %q", got, "ms103")
	}
}

// withGlobs points the md/ms device and sysfs globs at devDir/sysDir for
// the duration of the test, and overrides msStatPath. Pass an empty
// msStat to leave /proc/msstat absent (md preferred); pass a path to an
// existing file to force ms preferred.
func withGlobs(t *testing.T, devDir, sysDir, msStat string) {
	t.Helper()

	origDev := mdDeviceGlob
	origSys := sysBlockGlob
	origMSStat := msStatPath

	mdDeviceGlob = filepath.Join(devDir, "m[ds][0-9][0-9][0-9]*")
	sysBlockGlob = filepath.Join(sysDir, "m[ds][0-9][0-9][0-9]*")
	if msStat == "" {
		msStatPath = filepath.Join(t.TempDir(), "absent-msstat")
	} else {
		msStatPath = msStat
	}

	t.Cleanup(func() {
		mdDeviceGlob = origDev
		sysBlockGlob = origSys
		msStatPath = origMSStat
	})
}

//nolint:paralleltest // tests modify glob/path globals
func TestCalculateNextDeviceName_PinnedSubsystem(t *testing.T) {
	devDir := t.TempDir()
	sysDir := t.TempDir()

	// /proc/msstat absent — auto would pick md. Pinning ms should still pick ms.
	withGlobs(t, devDir, sysDir, "")

	if got := CalculateNextDeviceName("ms"); got != "ms101" {
		t.Fatalf("pinned ms: got %q, want %q", got, "ms101")
	}
	if got := CalculateNextDeviceName("md"); got != "md101" {
		t.Fatalf("pinned md: got %q, want %q", got, "md101")
	}
	if got := CalculateNextDeviceName("auto"); got != "md101" {
		t.Fatalf("auto with no msstat: got %q, want %q", got, "md101")
	}
}
