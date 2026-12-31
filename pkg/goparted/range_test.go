// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package goparted //nolint:testpackage // testing unexported functions

import (
	"cmp"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

const testMebibyte uint64 = 1024 * 1024

// fakeSysfsPartition is one partition directory under a fake drive's sysfs
// directory. An empty start or size leaves that file out; an empty number
// stands for partition 1.
type fakeSysfsPartition struct {
	name   string
	number string
	start  string
	size   string
}

// newFakeSysfsDrive builds a drive's sysfs directory the way the kernel lays
// it out: the drive's own attribute files, attribute directories that are not
// partitions, and one directory per partition.
func newFakeSysfsDrive(t *testing.T, partitions []fakeSysfsPartition) string {
	t.Helper()

	sysfsDevicePath := filepath.Join(t.TempDir(), "nvme0n1")
	files := map[string]string{
		"size":                             "976773168\n",
		"queue/write_zeroes_max_bytes":     "2097152\n",
		"holders/placeholder":              "",
		"queue/logical_block_size":         "512\n",
		"power/runtime_suspended_time":     "0\n",
		"integrity/protection_interval_by": "0\n",
	}
	for _, partition := range partitions {
		files[filepath.Join(partition.name, "partition")] = cmp.Or(partition.number, "1") + "\n"
		if partition.start != "" {
			files[filepath.Join(partition.name, "start")] = partition.start + "\n"
		}
		if partition.size != "" {
			files[filepath.Join(partition.name, "size")] = partition.size + "\n"
		}
	}
	for name, content := range files {
		path := filepath.Join(sysfsDevicePath, name)
		err := os.MkdirAll(filepath.Dir(path), 0o750)
		if err != nil {
			t.Fatalf("create %s: %v", filepath.Dir(path), err)
		}
		err = os.WriteFile(path, []byte(content), 0o600)
		if err != nil {
			t.Fatalf("write %s: %v", path, err)
		}
	}

	return sysfsDevicePath
}

// TestCheckRangeUnpartitioned pins the last check before a new entry is
// written: a range is refused when any partition the kernel serves shares even
// one sector with it, or when a partition's extent cannot be read; a partition
// that only touches the range is not in the way.
//
//nolint:funlen // table-driven test with many cases
func TestCheckRangeUnpartitioned(t *testing.T) {
	t.Parallel()

	// The range is sectors [204800, 237568): 16 MiB at 100 MiB.
	const (
		offsetBytes = 100 * testMebibyte
		lengthBytes = 16 * testMebibyte
	)
	tests := []struct {
		name       string
		partitions []fakeSysfsPartition
		wantErr    bool
		wantHeld   bool
	}{
		{name: "no partitions"},
		{
			name:       "a partition ends where the range starts",
			partitions: []fakeSysfsPartition{{name: "nvme0n1p1", start: "202752", size: "2048"}},
		},
		{
			name:       "a partition starts where the range ends",
			partitions: []fakeSysfsPartition{{name: "nvme0n1p1", start: "237568", size: "2048"}},
		},
		{
			name:       "a partition's last sector is the range's first",
			partitions: []fakeSysfsPartition{{name: "nvme0n1p1", start: "202752", size: "2049"}},
			wantErr:    true,
			wantHeld:   true,
		},
		{
			name:       "a partition's first sector is the range's last",
			partitions: []fakeSysfsPartition{{name: "nvme0n1p1", start: "237567", size: "2048"}},
			wantErr:    true,
			wantHeld:   true,
		},
		{
			name:       "a partition inside the range",
			partitions: []fakeSysfsPartition{{name: "nvme0n1p1", start: "210000", size: "8"}},
			wantErr:    true,
			wantHeld:   true,
		},
		{
			name:       "the range inside a partition",
			partitions: []fakeSysfsPartition{{name: "nvme0n1p1", start: "2048", size: "1000000"}},
			wantErr:    true,
			wantHeld:   true,
		},
		{
			name: "the second partition overlaps",
			partitions: []fakeSysfsPartition{
				{name: "nvme0n1p1", start: "2048", size: "2048"},
				{name: "nvme0n1p2", start: "220000", size: "2048"},
			},
			wantErr:  true,
			wantHeld: true,
		},
		{
			name:       "a partition's start cannot be read",
			partitions: []fakeSysfsPartition{{name: "nvme0n1p1", size: "2048"}},
			wantErr:    true,
		},
		{
			name:       "a partition's size is not a number",
			partitions: []fakeSysfsPartition{{name: "nvme0n1p1", start: "2048", size: "unknown"}},
			wantErr:    true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			err := checkRangeUnpartitioned(newFakeSysfsDrive(t, tt.partitions), offsetBytes, lengthBytes)
			if (err != nil) != tt.wantErr {
				t.Fatalf("checkRangeUnpartitioned() error = %v, want an error: %v", err, tt.wantErr)
			}
			if errors.Is(err, ErrRangeHoldsPartition) != tt.wantHeld {
				t.Fatalf("checkRangeUnpartitioned() error = %v, want ErrRangeHoldsPartition: %v", err, tt.wantHeld)
			}
		})
	}

	t.Run("the drive has no sysfs directory", func(t *testing.T) {
		t.Parallel()

		err := checkRangeUnpartitioned(filepath.Join(t.TempDir(), "absent"), offsetBytes, lengthBytes)
		if err == nil {
			t.Fatal("checkRangeUnpartitioned() accepted a range on a drive whose partitions it cannot list")
		}
	})
}
