// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package csidriver //nolint:testpackage // it tests internal functions

import (
	"reflect"
	"testing"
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

			actual := buildMountOptions(testCase.readonly, testCase.mountFlags)
			if !reflect.DeepEqual(actual, testCase.expected) {
				t.Fatalf("buildMountOptions=%v, want %v", actual, testCase.expected)
			}
		})
	}
}
