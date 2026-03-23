// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package blkid //nolint:testpackage // tests unexported findKeyValue

import (
	"testing"
)

func TestFindKeyValue(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name     string
		output   string
		key      string
		expected string
	}{
		{
			name:     "found_key",
			output:   "MD_LEVEL=raid1\nMD_DEVICES=2\nMD_EVENTS=42\n",
			key:      "MD_EVENTS",
			expected: "42",
		},
		{
			name:     "key_not_found",
			output:   "MD_LEVEL=raid1\nMD_DEVICES=2\n",
			key:      "MD_EVENTS",
			expected: "",
		},
		{
			name:     "empty_output",
			output:   "",
			key:      "MD_EVENTS",
			expected: "",
		},
		{
			name:     "key_with_spaces",
			output:   "  MD_EVENTS  =  42  \n",
			key:      "MD_EVENTS",
			expected: "42",
		},
		{
			name:     "value_lowercased",
			output:   "MD_UUID=ABC-DEF-123\n",
			key:      "MD_UUID",
			expected: "abc-def-123",
		},
		{
			name:     "line_without_equals",
			output:   "no-equals\nMD_EVENTS=5\n",
			key:      "MD_EVENTS",
			expected: "5",
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			result := findKeyValue([]byte(testCase.output), testCase.key)
			if result != testCase.expected {
				t.Fatalf("findKeyValue(%q, %q)=%q, want %q", testCase.output, testCase.key, result, testCase.expected)
			}
		})
	}
}

func TestIsMDDevice(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name       string
		deviceType string
		expected   bool
	}{
		{"md_type", TypeMD, true},
		{"raid0_type", TypeMD0, true},
		{"raid1_type", TypeMD1, true},
		{"raid10_type", TypeMD10, true},
		{"disk_type", TypeDisk, false},
		{"partition_type", TypePartition, false},
		{"loop_type", TypeLoop, false},
		{"empty_type", "", false},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			device := &DeviceInfo{DeviceType: testCase.deviceType}
			result := device.IsMDDevice()
			if result != testCase.expected {
				t.Fatalf("IsMDDevice() for type %q=%v, want %v", testCase.deviceType, result, testCase.expected)
			}
		})
	}
}
