// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package mdraid //nolint:testpackage // testing with unexported mdDeviceGlob

import (
	"os"
	"path/filepath"
	"testing"
)

//nolint:paralleltest // tests modify mdDeviceGlob global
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

			// Create fake device files
			for _, name := range tt.files {
				f, err := os.Create(filepath.Join(dir, name)) //nolint:gosec // test file creation
				if err != nil {
					t.Fatalf("create file: %v", err)
				}
				_ = f.Close()
			}

			original := mdDeviceGlob
			mdDeviceGlob = filepath.Join(dir, "md[0-9][0-9][0-9]*")
			t.Cleanup(func() { mdDeviceGlob = original })

			got := CalculateNextDeviceName()
			if got != tt.expected {
				t.Fatalf("CalculateNextDeviceName() = %q, want %q", got, tt.expected)
			}
		})
	}
}
