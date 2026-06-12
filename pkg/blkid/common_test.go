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

func TestNormalizeMDUUID(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name     string
		input    string
		expected string
	}{
		{
			name:     "mdadm_colon_format_real",
			input:    "77777771:ddf34198:b1486db2:53f5016e",
			expected: "77777771-ddf3-4198-b148-6db253f5016e",
		},
		{
			name:     "mdadm_colon_format_generic",
			input:    "aaaaaaaa:bbbbbbbb:cccccccc:dddddddd",
			expected: "aaaaaaaa-bbbb-bbbb-cccc-ccccdddddddd",
		},
		{
			name:     "already_dash_format_unchanged",
			input:    "77777771-ddf3-4198-b148-6db253f5016e",
			expected: "77777771-ddf3-4198-b148-6db253f5016e",
		},
		{
			name:     "empty_string_unchanged",
			input:    "",
			expected: "",
		},
		{
			name:     "wrong_group_count_unchanged",
			input:    "77777771:ddf34198:b1486db2",
			expected: "77777771:ddf34198:b1486db2",
		},
		{
			name:     "wrong_group_length_unchanged",
			input:    "77777771:ddf3:b1486db2:53f5016e",
			expected: "77777771:ddf3:b1486db2:53f5016e",
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			result := NormalizeMDUUID(testCase.input)
			if result != testCase.expected {
				t.Fatalf("NormalizeMDUUID(%q)=%q, want %q", testCase.input, result, testCase.expected)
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

func TestIsMDArrayName(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name     string
		input    string
		expected bool
	}{
		{name: "md_zero", input: "md0", expected: true},
		{name: "md_three_digit", input: "md101", expected: true},
		{name: "md_partitionable", input: "md_d0", expected: true},
		{name: "ms_zero", input: "ms0", expected: true},
		{name: "ms_three_digit", input: "ms127", expected: true},
		{name: "non_raid_disk", input: "sda", expected: false},
		{name: "empty", input: "", expected: false},
		// "ms" / "msf*" / "mds" all *match* by simple prefix on purpose:
		// callers that follow RAID-specific code paths first inspect
		// sysfs metadata (md/level or ms/level) and reject names with
		// no such directory. Keeping the predicate prefix-only matches
		// the behaviour of the previous strings.HasPrefix(name, "md")
		// checks at the same callsites.
		{name: "ms_alone", input: "ms", expected: true},
		{name: "msftp", input: "msftp", expected: true},
		{name: "mds", input: "mds", expected: true},
		{name: "mdadm_extra", input: "mdadm-extra", expected: true},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			result := IsMDArrayName(testCase.input)
			if result != testCase.expected {
				t.Fatalf("IsMDArrayName(%q)=%v, want %v", testCase.input, result, testCase.expected)
			}
		})
	}
}

func TestMDSysfsSubdir(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name     string
		input    string
		expected string
	}{
		{name: "md_zero", input: "md0", expected: "md"},
		{name: "md_three_digit", input: "md101", expected: "md"},
		{name: "md_partitionable", input: "md_d0", expected: "md"},
		{name: "ms_zero", input: "ms0", expected: "ms"},
		{name: "ms_three_digit", input: "ms127", expected: "ms"},
		{name: "non_raid_disk_defaults_to_md", input: "sda", expected: "md"},
		{name: "empty_defaults_to_md", input: "", expected: "md"},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			result := MDSysfsSubdir(testCase.input)
			if result != testCase.expected {
				t.Fatalf("MDSysfsSubdir(%q)=%q, want %q", testCase.input, result, testCase.expected)
			}
		})
	}
}

func TestParseIncompleteReplacement(t *testing.T) {
	t.Parallel()

	// Real mdadm v4.6 --examine output: an interrupted relocation's abandoned
	// replacement target carries a "Replacement device N" role AND a
	// "Recovery Offset" line (MD_FEATURE_RECOVERY_OFFSET — the copy stopped
	// partway); a complete member carries an "Active device N" role.
	replacement := []byte("        Version : 1.2\n    Feature Map : 0x13\n   Device Role : Replacement device 1\nRecovery Offset : 12574720 sectors\n")
	active := []byte("        Version : 1.2\n    Feature Map : 0x1\n   Device Role : Active device 1\n")
	spareNoRole := []byte("        Version : 1.2\n    Feature Map : 0x0\n   Device Role : spare\n")

	// A replacement whose copy COMPLETED but whose promotion never ran (array
	// stopped or old member's device vanished between copy completion and
	// `mdadm --remove`) keeps the Replacement role with NO Recovery Offset
	// line: the kernel only writes MD_FEATURE_RECOVERY_OFFSET while In_sync is
	// clear, and In_sync is only set once recovery_offset reaches MaxSector.
	// Such a member holds a full copy; treating it as incomplete wedges the
	// volume degraded for the whole MemberMissingTimeout (the
	// 2c1d-nvmeof-all-remotes-disconnect e2e run, 15 min outage).
	completedReplacement := []byte("        Version : 1.2\n    Feature Map : 0x11\n          State : clean\n" +
		"   Device Role : Replacement device 1\n   Array State : AA ('A' == active, '.' == missing, 'R' == replacing)\n")

	if !parseIncompleteReplacement(replacement) {
		t.Fatal("parseIncompleteReplacement(interrupted replacement) = false, want true")
	}
	if parseIncompleteReplacement(active) {
		t.Fatal("parseIncompleteReplacement(active) = true, want false")
	}
	if parseIncompleteReplacement(spareNoRole) {
		t.Fatal("parseIncompleteReplacement(spare) = true, want false")
	}
	if parseIncompleteReplacement(completedReplacement) {
		t.Fatal("parseIncompleteReplacement(completed replacement, no Recovery Offset) = true, want false: " +
			"a completed copy must be re-addable instead of waiting out MemberMissingTimeout")
	}
}
