// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package blkid //nolint:testpackage // tests unexported getMDDeviceState

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
)

// TestGetMDDeviceStateReadsArrayState checks that an md array's state is the
// word of its sysfs array_state, for md and ms arrays, and nothing else is read.
//
//nolint:paralleltest // gomonkey patches package-level funcs
func TestGetMDDeviceStateReadsArrayState(t *testing.T) {
	tests := []struct {
		mdDeviceName string
		arrayState   string
	}{
		{mdDeviceName: "md193", arrayState: "clean"},
		{mdDeviceName: "md193", arrayState: "active"},
		{mdDeviceName: "md193", arrayState: "write-pending"},
		{mdDeviceName: "md193", arrayState: "read-auto"},
		{mdDeviceName: "md193", arrayState: "broken"},
		{mdDeviceName: "ms7", arrayState: "clean"},
		{mdDeviceName: "ms7", arrayState: "broken"},
	}

	for _, tt := range tests {
		t.Run(tt.mdDeviceName+" "+tt.arrayState, func(t *testing.T) {
			wantPath := filepath.Join(SysfsClassPath, tt.mdDeviceName, MDSysfsSubdir(tt.mdDeviceName), "array_state")
			patches := gomonkey.NewPatches()
			t.Cleanup(patches.Reset)
			patches.ApplyFunc(IsMDArrayName, func(string) bool { return true })
			patches.ApplyFunc(readSysfsFile, func(path string) string {
				if path != wantPath {
					t.Fatalf("read %s, want only %s", path, wantPath)
				}

				return tt.arrayState
			})

			got := getMDDeviceState(tt.mdDeviceName, nil)
			if got != tt.arrayState {
				t.Fatalf("getMDDeviceState(%s) = %q, want %q", tt.mdDeviceName, got, tt.arrayState)
			}
		})
	}
}

// TestProcessAllDevicesTakesNoMDArrayFromANamePrefix checks that a block
// device whose name only starts like an md array's (a memory stick's mspblk0)
// is not taken for an md array.
//
//nolint:paralleltest // gomonkey patches package-level funcs
func TestProcessAllDevicesTakesNoMDArrayFromANamePrefix(t *testing.T) {
	staged := t.TempDir()
	err := os.Mkdir(filepath.Join(staged, "mspblk0"), 0o750)
	if err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	blockEntries, err := os.ReadDir(staged)
	if err != nil {
		t.Fatalf("read %s: %v", staged, err)
	}
	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	patchIdentity(patches, blockIdentity{verdict: blkidNothingFound})
	patches.ApplyFunc(isHidden, func(string) bool { return false })
	// The host's sysfs holds only the memory stick.
	patches.ApplyFunc(os.ReadDir, func(name string) ([]os.DirEntry, error) {
		if name == SysfsBlockPath {
			return blockEntries, nil
		}

		return nil, os.ErrNotExist
	})

	devices, err := ProcessAllDevices(context.Background())
	if err != nil {
		t.Fatalf("ProcessAllDevices() error = %v, want none", err)
	}
	if len(devices) != 1 || devices[0].Name != "mspblk0" || devices[0].IsMDDevice() {
		t.Fatalf("ProcessAllDevices() = %+v, want only mspblk0, not an md array", devices)
	}
}
