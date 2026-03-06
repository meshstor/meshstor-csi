// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package csidriver //nolint:testpackage // it tests internal functions

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

//nolint:paralleltest,funlen // it is a test, not a function
func TestResolveDeviceAlias(t *testing.T) {
	// Do NOT call t.Parallel() because we modify global variable devicePathPrefixes

	// Setup temporary directory structure to mock /dev
	tempDir := t.TempDir()

	// Create subdirectories
	dirs := []string{
		tempDir, // mocks /dev
		filepath.Join(tempDir, "disk", "by-id"),
		filepath.Join(tempDir, "disk", "by-path"),
	}

	for _, dir := range dirs {
		err := os.MkdirAll(dir, 0o750)
		if err != nil {
			t.Fatalf("failed to create directory %s: %v", dir, err)
		}
	}

	// Save original prefixes and restore after test
	originalPrefixes := devicePathPrefixes
	devicePathPrefixes = dirs // override with our temp dirs
	defer func() {
		devicePathPrefixes = originalPrefixes
	}()

	// Create a dummy device file in "dev"
	deviceFile := filepath.Join(dirs[0], "sda")
	err := os.WriteFile(deviceFile, []byte("device"), 0o600)
	if err != nil {
		t.Fatalf("failed to create device file: %v", err)
	}

	// Create a symlink in "by-id" pointing to the device file
	symlinkFile := filepath.Join(dirs[1], "scsi-0QEMU_QEMU_HARDDISK_drive-scsi0")
	err = os.Symlink("../../sda", symlinkFile)
	if err != nil {
		t.Fatalf("failed to create symlink: %v", err)
	}

	// Create a nested symlink in "by-path" pointing to the "by-id" symlink
	nestedSymlinkFile := filepath.Join(dirs[2], "pci-0000:00:00.0-scsi-0:0:0:0")
	err = os.Symlink("../../disk/by-id/scsi-0QEMU_QEMU_HARDDISK_drive-scsi0", nestedSymlinkFile)
	if err != nil {
		t.Fatalf("failed to create nested symlink: %v", err)
	}

	// Create a broken symlink
	brokenSymlinkFile := filepath.Join(dirs[1], "broken-link")
	err = os.Symlink("../../sdb", brokenSymlinkFile)
	if err != nil {
		t.Fatalf("failed to create broken symlink: %v", err)
	}

	// Test cases
	tests := []struct {
		name       string
		alias      string
		wantDevice string
		wantFound  bool
	}{
		{
			name:       "found_in_dev",
			alias:      "sda",
			wantDevice: "sda",
			wantFound:  true,
		},
		{
			name:       "found_in_by_id_symlink",
			alias:      "scsi-0QEMU_QEMU_HARDDISK_drive-scsi0",
			wantDevice: "sda", // Should resolve to sda
			wantFound:  true,
		},
		{
			name:       "found_in_by_path_nested_symlink",
			alias:      "pci-0000:00:00.0-scsi-0:0:0:0",
			wantDevice: "sda", // Should resolve to sda
			wantFound:  true,
		},
		{
			name:       "not_found_non_existent",
			alias:      "sdb",
			wantDevice: "sdb", // Returns alias if not found
			wantFound:  false,
		},
		{
			name:       "not_found_broken_symlink",
			alias:      "broken-link",
			wantDevice: "broken-link", // Returns alias if resolution fails
			wantFound:  false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			gotDevice, gotFound := resolveDeviceAlias(ctx, tt.alias)

			if gotFound != tt.wantFound {
				t.Errorf("resolveDeviceAlias(%q) found=%v, want %v", tt.alias, gotFound, tt.wantFound)
			}
			if gotDevice != tt.wantDevice {
				t.Errorf("resolveDeviceAlias(%q) device=%q, want %q", tt.alias, gotDevice, tt.wantDevice)
			}
		})
	}
}
