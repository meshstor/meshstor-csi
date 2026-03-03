// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package csi //nolint:testpackage // it tests internal functions

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestIsValidVolumeID(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		in   string
		want bool
	}{
		{name: "valid_1", in: "pvc-f8ed0ca4-7ec5-4f9d-a2b2-d0ce6d8497fb", want: true},
		{name: "valid_2", in: "pvc-1c01bb77-7fc3-48be-9190-5d90c6b73298", want: true},
		{name: "valid_3", in: "pvc-00b37c01-6223-44a4-9b2a-07d927c803a7", want: true},

		{name: "empty", in: "", want: false},
		{name: "no_prefix", in: "f8ed0ca4-7ec5-4f9d-a2b2-d0ce6d8497fb", want: false},
		{name: "wrong_prefix", in: "pvx-f8ed0ca4-7ec5-4f9d-a2b2-d0ce6d8497fb", want: false},
		{name: "wrong_length_short", in: "pvc-f8ed0ca4-7ec5-4f9d-a2b2-d0ce6d8497f", want: false},
		{name: "wrong_length_long", in: "pvc-f8ed0ca4-7ec5-4f9d-a2b2-d0ce6d8497fbb", want: false},
		{name: "missing_dashes", in: "pvc-f8ed0ca47ec54f9da2b2d0ce6d8497fb", want: false},
		{name: "bad_dash_positions", in: "pvc-f8ed0ca4_7ec5-4f9d-a2b2-d0ce6d8497fb", want: false},
		{name: "non_hex", in: "pvc-f8ed0ca4-7ec5-4f9d-a2b2-d0ce6d8497fz", want: false},
		{name: "uppercase_rejected", in: "pvc-F8ED0CA4-7EC5-4F9D-A2B2-D0CE6D8497FB", want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := isValidVolumeID(tt.in)
			if got != tt.want {
				t.Fatalf("isValidVolumeID(%q)=%v, want %v", tt.in, got, tt.want)
			}
		})
	}
}

func TestGetFilesystemUUID(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "valid_example",
			in:   "pvc-00b37c01-6223-44a4-9b2a-07d927c803a7",
			want: fsPrefix + "6223-44a4-9b2a-07d927c803a7",
		},
		{
			name: "valid_another",
			in:   "pvc-f8ed0ca4-7ec5-4f9d-a2b2-d0ce6d8497fb",
			want: fsPrefix + "7ec5-4f9d-a2b2-d0ce6d8497fb",
		},
		{
			name: "invalid_empty",
			in:   "",
			want: "",
		},
		{
			name: "invalid_format",
			in:   "pvc-invalid-uuid-format",
			want: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := getFilesystemUUID(tt.in)
			if got != tt.want {
				t.Fatalf("getFilesystemUUID(%q)=%q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

//nolint:funlen // it is just long, not complex
func TestGetPartitionUUID(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		in         string
		wantPrefix string
		wantSuffix string
		wantValid  bool
	}{
		{
			name:       "valid_example",
			in:         "pvc-00b37c01-6223-44a4-9b2a-07d927c803a7",
			wantPrefix: partitionPrefix,
			wantSuffix: "-44a4-9b2a-07d927c803a7",
			wantValid:  true,
		},
		{
			name:       "valid_another",
			in:         "pvc-f8ed0ca4-7ec5-4f9d-a2b2-d0ce6d8497fb",
			wantPrefix: partitionPrefix,
			wantSuffix: "-4f9d-a2b2-d0ce6d8497fb",
			wantValid:  true,
		},
		{
			name:      "invalid_empty",
			in:        "",
			wantValid: false,
		},
		{
			name:      "invalid_format",
			in:        "pvc-invalid",
			wantValid: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := getPartitionUUID(tt.in)
			if !tt.wantValid {
				if got != "" {
					t.Fatalf("getPartitionUUID(%q)=%q, want empty string", tt.in, got)
				}

				return
			}

			if !strings.HasPrefix(got, tt.wantPrefix) {
				t.Errorf("getPartitionUUID(%q) prefix mismatch: got %q, want prefix %q", tt.in, got, tt.wantPrefix)
			}
			if !strings.HasSuffix(got, tt.wantSuffix) {
				t.Errorf("getPartitionUUID(%q) suffix mismatch: got %q, want suffix %q", tt.in, got, tt.wantSuffix)
			}
			if len(got) != 36 {
				t.Errorf("getPartitionUUID(%q) length=%d, want 36", tt.in, len(got))
			}

			// Validate format with regex
			match, err := regexp.MatchString(`^`+partitionPrefix+`[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`, got)
			if err != nil {
				t.Fatalf("regex error: %v", err)
			}
			if !match {
				t.Errorf("getPartitionUUID(%q)=%q does not match expected UUID format", tt.in, got)
			}
		})
	}
}

func TestGetPartitionLabel(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "valid_example",
			in:   "pvc-00b37c01-6223-44a4-9b2a-07d927c803a7",
			want: "meshstor-pvc-00b37c01-6223-44a4",
		},
		{
			name: "valid_another",
			in:   "pvc-f8ed0ca4-7ec5-4f9d-a2b2-d0ce6d8497fb",
			want: "meshstor-pvc-f8ed0ca4-7ec5-4f9d",
		},
		{
			name: "invalid_empty",
			in:   "",
			want: "",
		},
		{
			name: "invalid_format",
			in:   "pvc-invalid",
			want: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := getPartitionLabel(tt.in)
			if got != tt.want {
				t.Errorf("getPartitionLabel(%q)=%q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

func TestGetMDDeviceUUID(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "valid_example",
			in:   "pvc-00b37c01-6223-44a4-9b2a-07d927c803a7",
			want: mdPrefix + "6223-44a4-9b2a-07d927c803a7",
		},
		{
			name: "invalid_empty",
			in:   "",
			want: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := getMDDeviceUUID(tt.in)
			if got != tt.want {
				t.Errorf("getMDDeviceUUID(%q)=%q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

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
