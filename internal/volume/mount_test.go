// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume_test

import (
	"reflect"
	"testing"

	"github.com/meshstor/meshstor-csi/internal/volume"
)

func TestBuildMountOptions(t *testing.T) {
	t.Parallel()

	baseOptions := []string{
		"noatime",
		"nodiratime",
		"logbufs=8",
		"logbsize=256k",
		"largeio",
		"inode64",
		"swalloc",
		"allocsize=131072k",
	}

	testCases := []struct {
		name       string
		readonly   bool
		mountFlags []string
		expected   []string
	}{
		{
			name:       "readwrite_no_flags",
			readonly:   false,
			mountFlags: nil,
			expected:   baseOptions,
		},
		{
			name:       "readonly_with_flags",
			readonly:   true,
			mountFlags: []string{"noexec", "nodev"},
			expected:   append(append([]string{}, baseOptions...), "ro", "noexec", "nodev"),
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			actual := volume.BuildMountOptions(testCase.readonly, testCase.mountFlags)
			if !reflect.DeepEqual(actual, testCase.expected) {
				t.Fatalf("BuildMountOptions=%v, want %v", actual, testCase.expected)
			}
		})
	}
}
