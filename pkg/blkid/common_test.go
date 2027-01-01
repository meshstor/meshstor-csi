// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package blkid //nolint:testpackage // tests unexported findKeyValue

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/google/uuid"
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

func TestDeviceInfo_IsCreating(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name          string
		partitionType string
		expected      bool
	}{
		{"creating_uppercase", "4BE17215-8F54-4485-B42A-E41C394572E4", true},
		{"creating_lowercase", CreatingPartitionType, true},
		{"linux_data", "a19d880f-05fc-4d3b-a006-743f0f84911e", false},
		{"unknown_type", "", false},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			device := &DeviceInfo{PartitionType: testCase.partitionType}
			result := device.IsCreating()
			if result != testCase.expected {
				t.Fatalf("IsCreating() for type %q=%v, want %v", testCase.partitionType, result, testCase.expected)
			}
		})
	}
}

// An unknown type is neither creating nor zeroed: the two predicates are
// not complements.
func TestDeviceInfo_IsZeroed(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name          string
		partitionType string
		expected      bool
	}{
		{"creating_uppercase", "4BE17215-8F54-4485-B42A-E41C394572E4", false},
		{"creating_lowercase", CreatingPartitionType, false},
		{"linux_raid", "a19d880f-05fc-4d3b-a006-743f0f84911e", true},
		{"unknown_type", "", false},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			device := &DeviceInfo{PartitionType: testCase.partitionType}
			result := device.IsZeroed()
			if result != testCase.expected {
				t.Fatalf("IsZeroed() for type %q=%v, want %v", testCase.partitionType, result, testCase.expected)
			}
		})
	}
}

// TestIsMDArrayName checks that a block device is an md array when sysfs
// gives it the md (ms for the ms module) directory, whatever its name.
//
//nolint:paralleltest // gomonkey patches os.Stat
func TestIsMDArrayName(t *testing.T) {
	testCases := []struct {
		name     string
		input    string
		subdir   string // "" stages no directory, "file" a file in its place
		expected bool
	}{
		{name: "md_array", input: "md127", subdir: "md", expected: true},
		{name: "ms_array", input: "ms101", subdir: "ms", expected: true},
		{name: "named_md_array", input: "md_home", subdir: "md", expected: true},
		{name: "named_ms_array", input: "ms_home", subdir: "ms", expected: true},
		{name: "memory_stick", input: "mspblk0", expected: false},
		{name: "array_name_without_its_directory", input: "md127", expected: false},
		{name: "md_entry_is_a_file", input: "md127", subdir: "file", expected: false},
		{name: "non_raid_disk", input: "sda", expected: false},
		{name: "empty", input: "", expected: false},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			staged := t.TempDir()
			deviceDir := filepath.Join(staged, testCase.input)
			err := os.MkdirAll(deviceDir, 0o750)
			if err != nil {
				t.Fatalf("mkdir: %v", err)
			}
			switch testCase.subdir {
			case "":
			case "file":
				err = os.WriteFile(filepath.Join(deviceDir, MDSysfsSubdir(testCase.input)), nil, 0o600)
			default:
				err = os.Mkdir(filepath.Join(deviceDir, testCase.subdir), 0o750)
			}
			if err != nil {
				t.Fatalf("stage %s: %v", testCase.subdir, err)
			}
			patches := gomonkey.ApplyFunc(os.Stat, func(name string) (os.FileInfo, error) {
				return os.Lstat(filepath.Join(staged, strings.TrimPrefix(name, SysfsClassPath)))
			})
			defer patches.Reset()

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

func TestParseMDExamine(t *testing.T) {
	t.Parallel()

	// Real mdadm v4.6 --examine shapes. Events 0 means no data was ever
	// written; an absent or non-decimal Events line (v0.90 prints hi.lo) is
	// unknown, never blank; a Recovery Offset line marks a partial copy
	// whatever the role, because the kernel writes MD_FEATURE_RECOVERY_OFFSET
	// only while the member's In_sync flag is clear.
	testCases := []struct {
		name   string
		output string
		want   MDSuperblock
	}{
		{
			name:   "active_in_sync",
			output: "        Version : 1.2\n    Feature Map : 0x1\n         Events : 42\n   Device Role : Active device 1\n",
			want:   MDSuperblock{Events: 42, FeatureMap: 0x1, Role: "Active device 1"},
		},
		{
			name:   "active_mid_recovery",
			output: "    Feature Map : 0x3\nRecovery Offset : 12574720 sectors\n         Events : 42\n   Device Role : Active device 1\n",
			want:   MDSuperblock{Events: 42, FeatureMap: 0x3, RecoveryOffset: true, Role: "Active device 1"},
		},
		{
			name:   "completed_replacement",
			output: "    Feature Map : 0x11\n         Events : 42\n   Device Role : Replacement device 1\n",
			want:   MDSuperblock{Events: 42, FeatureMap: 0x11, Role: "Replacement device 1"},
		},
		{
			name:   "spare",
			output: "    Feature Map : 0x0\n         Events : 7\n   Device Role : spare\n",
			want:   MDSuperblock{Events: 7, Role: "spare"},
		},
		{
			name:   "events_zero",
			output: "         Events : 0\n   Device Role : Active device 0\n",
			want:   MDSuperblock{Events: 0, Role: "Active device 0"},
		},
		{
			name:   "array_state",
			output: "   Device Role : Active device 1\n   Array State : .A ('A' == active, '.' == missing, 'R' == replacing)\n         Events : 9\n",
			want:   MDSuperblock{Events: 9, Role: "Active device 1", ArrayState: ".A"},
		},
		{
			name:   "events_missing",
			output: "        Version : 1.2\n",
			want:   MDSuperblock{Events: EventsUnknown},
		},
		{
			name:   "events_unparseable",
			output: "        Version : 0.90.00\n         Events : 0.28\n",
			want:   MDSuperblock{Events: EventsUnknown},
		},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			got := parseMDExamine([]byte(testCase.output))
			if got != testCase.want {
				t.Fatalf("parseMDExamine() = %+v, want %+v", got, testCase.want)
			}
		})
	}
}

func TestParseMDExamine_BadBlockLogAndFeatureMap(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name        string
		output      string
		badBlockLog bool
		featureMap  uint64
		cutCatchUp  bool
		full        bool
	}{
		{name: "bad_block_log", output: "Bad Block Log : 512 entries available at offset 16 sectors\n", badBlockLog: true},
		{name: "bad_blocks_present", output: "Bad Block Log : 512 entries available at offset 16 sectors - bad blocks present.\n", badBlockLog: true},
		{name: "no_bad_block_log", output: "Events : 7\n"},
		{name: "feature_map_1", output: "Feature Map : 0x1\n", featureMap: 0x1},
		{name: "feature_map_3", output: "Feature Map : 0x3\n", featureMap: 0x3},
		{name: "cut_catch_up", output: "Feature Map : 0x83\nRecovery Offset : 1024 sectors\n", featureMap: 0x83, cutCatchUp: true},
		{name: "feature_map_93", output: "Feature Map : 0x93\n", featureMap: 0x93},
		{name: "full", output: "Events : 7\nDevice Role : Active device 1\n", full: true},
		{name: "offset_not_full", output: "Events : 7\nDevice Role : Active device 1\nRecovery Offset : 8 sectors\n"},
		{name: "spare_not_full", output: "Events : 7\nDevice Role : spare\n"},
		{name: "events_zero_not_full", output: "Events : 0\nDevice Role : Active device 1\n"},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			got := parseMDExamine([]byte(testCase.output))
			if got.BadBlockLog != testCase.badBlockLog || got.FeatureMap != testCase.featureMap {
				t.Fatalf("parseMDExamine() = %+v, want BadBlockLog %t FeatureMap %#x", got, testCase.badBlockLog, testCase.featureMap)
			}
			if got.IsCutCatchUp() != testCase.cutCatchUp || got.IsFull() != testCase.full {
				t.Fatalf("IsCutCatchUp() = %t IsFull() = %t, want %t %t", got.IsCutCatchUp(), got.IsFull(), testCase.cutCatchUp, testCase.full)
			}
		})
	}
}

func TestMDSuperblockIsCutFirstRebuild(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name   string
		output string
		want   bool
	}{
		{name: "first_rebuild_cut", output: "Feature Map : 0x3\nEvents : 12\nDevice Role : Active device 2\nRecovery Offset : 153600 sectors\n", want: true},
		{name: "catch_up_cut", output: "Feature Map : 0x83\nEvents : 12\nDevice Role : Active device 2\nRecovery Offset : 153600 sectors\n"},
		{name: "full", output: "Feature Map : 0x1\nEvents : 12\nDevice Role : Active device 2\n"},
		{name: "replacement", output: "Feature Map : 0x13\nEvents : 12\nDevice Role : Replacement device 2\nRecovery Offset : 153600 sectors\n"},
		{name: "spare", output: "Feature Map : 0x1\nEvents : 12\nDevice Role : spare\n"},
		{name: "never_ran", output: "Feature Map : 0x3\nEvents : 0\nDevice Role : Active device 2\nRecovery Offset : 0 sectors\n"},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			got := parseMDExamine([]byte(testCase.output)).IsCutFirstRebuild()
			if got != testCase.want {
				t.Fatalf("IsCutFirstRebuild() = %t, want %t", got, testCase.want)
			}
		})
	}
}

func TestMDSuperblockLastOfColumn(t *testing.T) {
	t.Parallel()

	raid1 := MDSuperblock{Events: 9, RaidDisks: 2, Copies: 2}
	rc3 := MDSuperblock{RaidDisks: 3, Copies: 3}
	raid10 := MDSuperblock{RaidDisks: 4, Copies: 2}
	testCases := []struct {
		name           string
		base           MDSuperblock
		role           string
		arrayState     string
		recoveryOffset bool
		wantLast       bool
		wantDecided    bool
	}{
		{name: "healthy_copy", base: raid1, role: "Active device 1", arrayState: "AA", wantDecided: true},
		{name: "stale_restart_newer_copy", base: raid1, role: "Active device 1", arrayState: ".A", wantLast: true, wantDecided: true},
		{name: "rc1_only_copy_reads_last", base: raid1, role: "Active device 0", arrayState: "A.", wantLast: true, wantDecided: true},
		{name: "replaced_old_copy", base: raid1, role: "Active device 1", arrayState: "AR", wantDecided: true},
		{name: "own_role_replacing_partner_gone", base: raid1, role: "Active device 1", arrayState: ".R", wantLast: true, wantDecided: true},
		{name: "completed_replacement_alone", base: raid1, role: "Active device 1", arrayState: ".A", wantLast: true, wantDecided: true},
		{name: "completed_replacement_role_defence", base: raid1, role: "Replacement device 1", arrayState: ".A", wantLast: true, wantDecided: true},
		{name: "incomplete_replacement", base: raid1, role: "Replacement device 1", arrayState: ".R", recoveryOffset: true, wantDecided: true},
		{name: "rebuilding_copy", base: raid1, role: "Active device 0", arrayState: "A.", recoveryOffset: true, wantDecided: true},
		{name: "spare", base: raid1, role: "spare", arrayState: ".A", wantDecided: true},
		{name: "rc3_survivor", base: rc3, role: "Active device 2", arrayState: "..A", wantLast: true, wantDecided: true},
		{name: "rc3_two_left", base: rc3, role: "Active device 1", arrayState: ".AA", wantDecided: true},
		{name: "raid10_node_b_col1", base: raid10, role: "Active device 1", arrayState: ".A.A", wantLast: true, wantDecided: true},
		{name: "raid10_node_b_col2", base: raid10, role: "Active device 3", arrayState: ".A.A", wantLast: true, wantDecided: true},
		{name: "raid10_healthy", base: raid10, role: "Active device 2", arrayState: "AAAA", wantDecided: true},
		{name: "raid10_col1_short", base: raid10, role: "Active device 0", arrayState: "A.AA", wantLast: true, wantDecided: true},
		{name: "raid10_col2_full", base: raid10, role: "Active device 2", arrayState: "A.AA", wantDecided: true},
		{name: "no_array_state", base: raid1, role: "Active device 1"},
		{name: "wrong_length", base: raid1, role: "Active device 1", arrayState: "AAA"},
		{name: "three_holders", base: raid1, role: "Active device 1", arrayState: "?A"},
		{name: "no_copies", base: MDSuperblock{Events: 9, RaidDisks: 2}, role: "Active device 1", arrayState: ".A"},
		{name: "own_char_missing", base: raid1, role: "Active device 1", arrayState: "A."},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			superblock := testCase.base
			superblock.Role = testCase.role
			superblock.ArrayState = testCase.arrayState
			superblock.RecoveryOffset = testCase.recoveryOffset
			last, decided := superblock.LastOfColumn()
			if last != testCase.wantLast || decided != testCase.wantDecided {
				t.Fatalf("LastOfColumn() = (%t, %t), want (%t, %t)", last, decided, testCase.wantLast, testCase.wantDecided)
			}
		})
	}
}

func TestRereadMDSuperblock_DropsTheMemo(t *testing.T) { //nolint:paralleltest // gomonkey patches package-level funcs
	calls := 0
	patches := gomonkey.ApplyFunc(exec.CommandContext, func(_ context.Context, _ string, args ...string) *exec.Cmd {
		calls++
		if calls == 1 {
			return fakeMDExamine("Events : 5\nDevice Role : Active device 0\n", 0)
		}

		return fakeMDExamine(noSuperblockMessage(args[len(args)-1]), 1)
	})
	defer patches.Reset()
	patchProbe(patches, make([]byte, mdSuperblockProbeSize), nil)

	device := DeviceInfo{Name: "nvme9n1p1"}
	superblock, err := device.ExamineMDSuperblock(t.Context())
	if err != nil || superblock.Events != 5 {
		t.Fatalf("ExamineMDSuperblock() = %+v, %v, want events 5", superblock, err)
	}
	superblock, err = device.RereadMDSuperblock(t.Context())
	if err != nil || superblock.Events != EventsNone {
		t.Fatalf("RereadMDSuperblock() = %+v, %v, want EventsNone (the memo must not answer)", superblock, err)
	}
}

func TestMDSuperblockIsEmpty(t *testing.T) {
	t.Parallel()

	// Dataless is "nothing on the media" or "a superblock that never ran"; an
	// unknown counter is neither, so it can never be treated as fresh.
	testCases := []struct {
		name   string
		events int
		want   bool
	}{
		{name: "data_bearing", events: 42, want: false},
		{name: "never_ran", events: 0, want: true},
		{name: "no_superblock", events: EventsNone, want: true},
		{name: "unknown", events: EventsUnknown, want: false},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			got := MDSuperblock{Events: testCase.events}.IsEmpty()
			if got != testCase.want {
				t.Fatalf("IsEmpty() = %v for Events %d, want %v", got, testCase.events, testCase.want)
			}
		})
	}
}

func TestParseMDExamineGeometry(t *testing.T) {
	t.Parallel()

	// mdadm prints the raid10 layout in its human form and no Layout line for
	// raid1 (pinned on real arrays by TestArbitrateExamineDeviceRoleAndGeometry).
	// Only raid1 and a raid10 near layout have the mirror depth columnForSlot
	// divides by; anything else reads as 0 and never matches a volume spec.
	testCases := []struct {
		name      string
		output    string
		raidDisks int
		copies    int
	}{
		{name: "raid1", output: "     Raid Level : raid1\n   Raid Devices : 2\n", raidDisks: 2, copies: 2},
		{name: "raid10_near_2", output: "     Raid Level : raid10\n   Raid Devices : 4\n         Layout : near=2\n", raidDisks: 4, copies: 2},
		{name: "raid10_near_4", output: "     Raid Level : raid10\n   Raid Devices : 8\n         Layout : near=4\n", raidDisks: 8, copies: 4},
		{name: "raid10_far", output: "     Raid Level : raid10\n   Raid Devices : 4\n         Layout : far=2\n", raidDisks: 4},
		{name: "raid10_offset", output: "     Raid Level : raid10\n   Raid Devices : 4\n         Layout : offset=2\n", raidDisks: 4},
		{name: "raid10_near_and_far", output: "     Raid Level : raid10\n   Raid Devices : 4\n         Layout : near=2, far=2\n", raidDisks: 4},
		{name: "raid10_missing_layout", output: "     Raid Level : raid10\n   Raid Devices : 4\n", raidDisks: 4},
		{name: "raid5", output: "     Raid Level : raid5\n   Raid Devices : 3\n         Layout : left-symmetric\n", raidDisks: 3},
		{name: "missing_level", output: "   Raid Devices : 4\n         Layout : near=2\n", raidDisks: 4},
		{name: "raid_devices_unparseable", output: "     Raid Level : raid1\n   Raid Devices : four\n"},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			got := parseMDExamine([]byte(testCase.output))
			if got.RaidDisks != testCase.raidDisks || got.Copies != testCase.copies {
				t.Fatalf("parseMDExamine() = %d devices in %d-way mirrors, want %d in %d-way", got.RaidDisks, got.Copies, testCase.raidDisks, testCase.copies)
			}
		})
	}
}

func TestGetSuperblockColumn(t *testing.T) {
	t.Parallel()

	// The (raidDisks, copies) pairs are what DetermineRAIDLevel yields for each
	// (replicaCount, stripeWidth), including the max(replicaCount, 2) trap: a
	// replicaCount=1 volume is raid1 with 2 raid devices (sw=1) or raid10 n2
	// with 4 (sw=2). Passing Spec.ReplicaCount through as copies would mis-map
	// every role of every rc=1 volume, and this table is what catches that.
	raid1 := MDSuperblock{Events: 42, RaidDisks: 2, Copies: 2}
	raid10 := MDSuperblock{Events: 42, RaidDisks: 4, Copies: 2}
	testCases := []struct {
		name       string
		superblock MDSuperblock
		role       string
		raidDisks  int
		copies     int
		want       int
	}{
		{name: "rc1_sw1_role_0_is_column_1", superblock: raid1, role: "Active device 0", raidDisks: 2, copies: 2, want: 1},
		{name: "rc1_sw1_role_1_is_column_1", superblock: raid1, role: "Active device 1", raidDisks: 2, copies: 2, want: 1},
		{name: "rc1_sw2_role_1_is_column_1", superblock: raid10, role: "Active device 1", raidDisks: 4, copies: 2, want: 1},
		{name: "rc1_sw2_role_2_is_column_2", superblock: raid10, role: "Active device 2", raidDisks: 4, copies: 2, want: 2},
		{name: "rc2_sw2_role_3_is_column_2", superblock: raid10, role: "Active device 3", raidDisks: 4, copies: 2, want: 2},
		{name: "replacement_maps_to_its_role", superblock: raid10, role: "Replacement device 3", raidDisks: 4, copies: 2, want: 2},
		{name: "spare_has_no_column", superblock: raid10, role: "spare", raidDisks: 4, copies: 2, want: ColumnNone},
		{name: "journal_has_no_column", superblock: raid10, role: "Journal", raidDisks: 4, copies: 2, want: ColumnNone},
		{name: "blank_device_has_no_column", superblock: MDSuperblock{Events: EventsNone}, raidDisks: 2, copies: 2, want: ColumnNone},
		{name: "role_beyond_geometry_has_no_column", superblock: raid1, role: "Active device 7", raidDisks: 2, copies: 2, want: ColumnNone},
		{name: "garbage_role_has_no_column", superblock: raid1, role: "Active banana", raidDisks: 2, copies: 2, want: ColumnNone},
		{name: "trailing_token_has_no_column", superblock: raid1, role: "Active device 2 3", raidDisks: 2, copies: 2, want: ColumnNone},
		{name: "unknown_form_has_no_column", superblock: raid1, role: "Standby device 1", raidDisks: 2, copies: 2, want: ColumnNone},
		{name: "other_device_count_has_no_column", superblock: raid10, role: "Active device 0", raidDisks: 6, copies: 2, want: ColumnNone},
		{name: "other_mirror_depth_has_no_column", superblock: raid10, role: "Active device 0", raidDisks: 4, copies: 4, want: ColumnNone},
		{name: "unrecognized_geometry_has_no_column", superblock: MDSuperblock{Events: 42, RaidDisks: 4}, role: "Active device 0", raidDisks: 4, copies: 2, want: ColumnNone},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			superblock := testCase.superblock
			superblock.Role = testCase.role
			got := superblock.GetSuperblockColumn(testCase.raidDisks, testCase.copies)
			if got != testCase.want {
				t.Fatalf("GetSuperblockColumn() = %d, want %d", got, testCase.want)
			}
		})
	}
}

func TestIsIncompleteReplacement(t *testing.T) { //nolint:paralleltest,tparallel // gomonkey patches package-level funcs
	// A replacement whose copy COMPLETED but whose promotion never ran (array
	// stopped, or the old member vanished before `mdadm --remove`) keeps the
	// Replacement role with NO Recovery Offset line: it holds a full copy and
	// must be re-addable instead of waiting out MemberMissingTimeout (the
	// 2c1d-nvmeof-all-remotes-disconnect e2e run, 15 min outage).
	testCases := []struct {
		name   string
		output string
		want   bool
	}{
		{name: "interrupted_replacement", output: "   Device Role : Replacement device 1\nRecovery Offset : 12574720 sectors\n         Events : 42\n", want: true},
		{name: "active", output: "   Device Role : Active device 1\n         Events : 42\n", want: false},
		{name: "active_mid_recovery", output: "   Device Role : Active device 1\nRecovery Offset : 12574720 sectors\n         Events : 42\n", want: false},
		{name: "spare", output: "   Device Role : spare\n         Events : 42\n", want: false},
		{name: "completed_replacement", output: "   Device Role : Replacement device 1\n   Array State : AA\n         Events : 42\n", want: false},
	}
	for _, testCase := range testCases { //nolint:paralleltest // gomonkey patches package-level funcs
		t.Run(testCase.name, func(t *testing.T) {
			patches := gomonkey.ApplyFunc(exec.CommandContext, func(context.Context, string, ...string) *exec.Cmd {
				return fakeMDExamine(testCase.output, 0)
			})
			defer patches.Reset()

			device := DeviceInfo{Name: "nvme9n1p1"}
			got := device.IsIncompleteReplacement(t.Context())
			if got != testCase.want {
				t.Fatalf("IsIncompleteReplacement() = %v, want %v", got, testCase.want)
			}
		})
	}
}

func TestIsIncompleteReplacement_ExamineFailureFailsOpen(t *testing.T) { //nolint:paralleltest // gomonkey patches package-level funcs
	patches := gomonkey.ApplyFunc(exec.CommandContext, func(_ context.Context, _ string, args ...string) *exec.Cmd {
		return fakeMDExamine(fmt.Sprintf("mdadm: cannot open %s: No such file or directory\n", args[len(args)-1]), 1)
	})
	defer patches.Reset()

	device := DeviceInfo{Name: "nvme9n1p1"}
	if device.IsIncompleteReplacement(t.Context()) {
		t.Fatal("IsIncompleteReplacement() = true on an examine failure, want false: a transient error must never drop a re-add candidate")
	}
}

// TestIsIncompleteReplacement_ReadsTheMediaNotTheMemo: zeroAndPinPartition wipes
// the superblock and then re-adds the same DeviceInfo value, so a reading
// taken before the wipe must not veto the re-add.
func TestIsIncompleteReplacement_ReadsTheMediaNotTheMemo(t *testing.T) { //nolint:paralleltest // gomonkey patches package-level funcs
	patches := gomonkey.ApplyFunc(exec.CommandContext, func(_ context.Context, _ string, args ...string) *exec.Cmd {
		return fakeMDExamine(noSuperblockMessage(args[len(args)-1]), 1)
	})
	defer patches.Reset()
	patchProbe(patches, make([]byte, mdSuperblockProbeSize), nil)

	device := DeviceInfo{Name: "nvme9n1p1", mdSuperblock: &MDSuperblock{Events: 42, RecoveryOffset: true, Role: "Replacement device 1"}}
	if device.IsIncompleteReplacement(t.Context()) {
		t.Fatal("IsIncompleteReplacement() = true from the memoized reading, want false: the media is blank now")
	}
	if device.mdSuperblock == nil || device.mdSuperblock.Events != EventsNone {
		t.Fatalf("mdSuperblock = %+v after the re-read, want the no-superblock reading memoized", device.mdSuperblock)
	}
}

// fakeMDExamine returns an exec.Cmd double for `mdadm --examine` that
// prints output and exits with exitCode.
func fakeMDExamine(output string, exitCode int) *exec.Cmd {
	return exec.Command("sh", "-c", fmt.Sprintf("printf '%%s' '%s'; exit %d", output, exitCode)) //nolint:gosec,noctx // test double; exec.CommandContext is the patched target
}

// noSuperblockMessage is what mdadm's Examine prints when guess_super() finds
// no supertype — for a blank device AND for one whose superblock read failed
// (guess_super calls load_super with devname NULL, muting the read error).
func noSuperblockMessage(devicePath string) string {
	return fmt.Sprintf("mdadm: No md superblock detected on %s.\n", devicePath)
}

// mdMagicRegion returns a probe buffer that starts with MD_SB_MAGIC in
// little-endian byte order, as a v1.2 superblock at 4 KiB would.
func mdMagicRegion() []byte {
	region := make([]byte, mdSuperblockProbeSize)
	binary.LittleEndian.PutUint32(region, mdSuperblockMagic)

	return region
}

// patchProbe replaces readMediaRegion with a stub returning region and err,
// and records whether it was invoked for the MD v1.2 superblock region.
func patchProbe(patches *gomonkey.Patches, region []byte, err error) *bool {
	invoked := false
	patches.ApplyFunc(readMediaRegion, func(_ context.Context, _ string, offset int64, size int) ([]byte, error) {
		if offset != mdSuperblockOffset || size != mdSuperblockProbeSize {
			return nil, fmt.Errorf("%w: readMediaRegion(offset=%d, size=%d), want the v1.2 superblock region", errTestIO, offset, size)
		}
		invoked = true

		return region, err
	})

	return &invoked
}

var errTestIO = errors.New("read /dev/nvme9n1p1: input/output error")

func TestExamineMDSuperblock_UnreadableSuperblockIsUnknown(t *testing.T) { //nolint:paralleltest // gomonkey patches package-level funcs
	patches := gomonkey.ApplyFunc(exec.CommandContext, func(_ context.Context, _ string, args ...string) *exec.Cmd {
		return fakeMDExamine(noSuperblockMessage(args[len(args)-1]), 1)
	})
	defer patches.Reset()
	patchProbe(patches, nil, errTestIO)

	device := DeviceInfo{Name: "nvme9n1p1"}
	superblock, err := device.ExamineMDSuperblock(t.Context())
	if !errors.Is(err, ErrSuperblockUnreadable) || !errors.Is(err, errTestIO) {
		t.Fatalf("ExamineMDSuperblock() err = %v, want ErrSuperblockUnreadable wrapping the read error", err)
	}
	if superblock.Events != EventsUnknown {
		t.Fatalf("ExamineMDSuperblock().Events = %d, want EventsUnknown (an unreadable member must never be classified empty)", superblock.Events)
	}
	if device.mdSuperblock != nil {
		t.Fatalf("mdSuperblock memoized as %+v after a failed read, want nil", device.mdSuperblock)
	}
}

// TestExamineMDSuperblock_MdadmThatDoesNotFinishIsUnknown: an mdadm held by a
// drive that does not answer gives up at the bound as an unreadable
// superblock, so its caller is not held until the kernel fails the read and
// nothing reads the member as blank.
func TestExamineMDSuperblock_MdadmThatDoesNotFinishIsUnknown(t *testing.T) { //nolint:paralleltest // gomonkey patches package-level funcs
	stdinRead, stdinWrite, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = stdinWrite.Close() // lets the double exit
		_ = stdinRead.Close()
	})
	patches := gomonkey.ApplyFunc(exec.CommandContext, func(context.Context, string, ...string) *exec.Cmd {
		cmd := exec.Command("sh", "-c", "read -r line") //nolint:gosec,noctx // test double: waits like a read the drive never answers
		cmd.Stdin = stdinRead

		return cmd
	})
	t.Cleanup(patches.Reset)
	probed := patchProbe(patches, nil, errTestIO)

	original := examineTimeout
	examineTimeout = 100 * time.Millisecond
	t.Cleanup(func() { examineTimeout = original })

	type examineResult struct {
		superblock MDSuperblock
		err        error
	}
	device := DeviceInfo{Name: "nvme9n1p1"}
	results := make(chan examineResult, 1)
	go func() {
		superblock, err := device.ExamineMDSuperblock(t.Context())
		results <- examineResult{superblock, err}
	}()

	var result examineResult
	select {
	case result = <-results:
	case <-time.After(3 * time.Second):
		t.Fatal("ExamineMDSuperblock still waits on an mdadm that does not finish")
	}
	if !errors.Is(result.err, ErrSuperblockUnreadable) || !errors.Is(result.err, context.DeadlineExceeded) {
		t.Fatalf("ExamineMDSuperblock() err = %v, want ErrSuperblockUnreadable wrapping context.DeadlineExceeded", result.err)
	}
	if result.superblock.Events != EventsUnknown {
		t.Fatalf("ExamineMDSuperblock().Events = %d, want EventsUnknown (a member that did not answer must never be classified empty)", result.superblock.Events)
	}
	if device.mdSuperblock != nil {
		t.Fatalf("mdSuperblock memoized as %+v after a timed-out read, want nil", device.mdSuperblock)
	}
	if *probed {
		t.Fatal("the media probe ran after a timed-out mdadm, want the timeout returned as is")
	}
}

func TestExamineMDSuperblock_NoSuperblockNoMagicIsEmpty(t *testing.T) { //nolint:paralleltest // gomonkey patches package-level funcs
	patches := gomonkey.ApplyFunc(exec.CommandContext, func(_ context.Context, _ string, args ...string) *exec.Cmd {
		return fakeMDExamine(noSuperblockMessage(args[len(args)-1]), 1)
	})
	defer patches.Reset()
	invoked := patchProbe(patches, make([]byte, mdSuperblockProbeSize), nil)

	device := DeviceInfo{Name: "nvme9n1p1"}
	superblock, err := device.ExamineMDSuperblock(t.Context())
	if err != nil {
		t.Fatalf("ExamineMDSuperblock() err = %v, want nil", err)
	}
	if superblock.Events != EventsNone {
		t.Fatalf("ExamineMDSuperblock().Events = %d, want EventsNone (no superblock on the media)", superblock.Events)
	}
	if !*invoked {
		t.Fatal("readMediaRegion not invoked: mdadm's message alone must not certify a device empty")
	}
	if device.mdSuperblock == nil || device.mdSuperblock.Events != EventsNone {
		t.Fatalf("mdSuperblock = %+v, want the no-superblock reading memoized", device.mdSuperblock)
	}
}

// TestExamineMDSuperblock_NoSuperblockButMagicIsUnknown covers the guess-loop
// hole: load_super1 tries minor 0 (tail) first and `case 1: return 1` aborts
// the whole v1 probe on a read error there, so a member with an intact v1.2
// superblock at 4 KiB still yields "No md superblock detected" when only its
// tail sector fails to read. Media that carries MD_SB_MAGIC contradicts
// mdadm's verdict and must stay unknown, never empty.
func TestExamineMDSuperblock_NoSuperblockButMagicIsUnknown(t *testing.T) { //nolint:paralleltest // gomonkey patches package-level funcs
	patches := gomonkey.ApplyFunc(exec.CommandContext, func(_ context.Context, _ string, args ...string) *exec.Cmd {
		return fakeMDExamine(noSuperblockMessage(args[len(args)-1]), 1)
	})
	defer patches.Reset()
	patchProbe(patches, mdMagicRegion(), nil)

	device := DeviceInfo{Name: "nvme9n1p1"}
	superblock, err := device.ExamineMDSuperblock(t.Context())
	if !errors.Is(err, ErrSuperblockMagicPresent) {
		t.Fatalf("ExamineMDSuperblock() err = %v, want ErrSuperblockMagicPresent", err)
	}
	if superblock.Events != EventsUnknown {
		t.Fatalf("ExamineMDSuperblock().Events = %d, want EventsUnknown (MD magic on media contradicts mdadm's no-superblock verdict)", superblock.Events)
	}
	if device.mdSuperblock != nil {
		t.Fatalf("mdSuperblock memoized as %+v, want nil", device.mdSuperblock)
	}
}

func TestExamineMDSuperblock_OtherExamineFailureSkipsProbe(t *testing.T) { //nolint:paralleltest // gomonkey patches package-level funcs
	patches := gomonkey.ApplyFunc(exec.CommandContext, func(_ context.Context, _ string, args ...string) *exec.Cmd {
		return fakeMDExamine(fmt.Sprintf("mdadm: cannot open %s: No such file or directory\n", args[len(args)-1]), 1)
	})
	defer patches.Reset()
	invoked := patchProbe(patches, make([]byte, mdSuperblockProbeSize), nil)

	device := DeviceInfo{Name: "nvme9n1p1"}
	superblock, err := device.ExamineMDSuperblock(t.Context())
	if err == nil {
		t.Fatal("ExamineMDSuperblock() err = nil, want the mdadm exit error")
	}
	if superblock.Events != EventsUnknown {
		t.Fatalf("ExamineMDSuperblock().Events = %d, want EventsUnknown", superblock.Events)
	}
	if *invoked {
		t.Fatal("readMediaRegion invoked for an mdadm failure other than \"No md superblock detected\"")
	}
	if device.mdSuperblock != nil {
		t.Fatalf("mdSuperblock memoized as %+v, want nil", device.mdSuperblock)
	}
}

func TestExamineMDSuperblock_ExamineSuccessSkipsProbe(t *testing.T) { //nolint:paralleltest,tparallel // gomonkey patches package-level funcs
	testCases := []struct {
		name   string
		output string
		want   int
	}{
		{name: "events_present", output: "          Level : raid10\n         Events : 42\n", want: 42},
		{name: "events_zero", output: "          Level : raid10\n         Events : 0\n", want: 0},
		{name: "events_missing", output: "          Level : raid10\n", want: EventsUnknown},
	}
	for _, testCase := range testCases { //nolint:paralleltest // gomonkey patches package-level funcs
		t.Run(testCase.name, func(t *testing.T) {
			patches := gomonkey.ApplyFunc(exec.CommandContext, func(context.Context, string, ...string) *exec.Cmd {
				return fakeMDExamine(testCase.output, 0)
			})
			defer patches.Reset()
			invoked := patchProbe(patches, nil, errTestIO)

			device := DeviceInfo{Name: "nvme9n1p1"}
			superblock, err := device.ExamineMDSuperblock(t.Context())
			if err != nil {
				t.Fatalf("ExamineMDSuperblock() err = %v, want nil", err)
			}
			if superblock.Events != testCase.want {
				t.Fatalf("ExamineMDSuperblock().Events = %d, want %d", superblock.Events, testCase.want)
			}
			if *invoked {
				t.Fatal("readMediaRegion invoked although mdadm read the superblock itself")
			}
			if device.mdSuperblock == nil || device.mdSuperblock.Events != testCase.want {
				t.Fatalf("mdSuperblock = %+v, want Events %d memoized", device.mdSuperblock, testCase.want)
			}
		})
	}
}

func TestExamineMDSuperblock_ReadsOnceForEveryField(t *testing.T) { //nolint:paralleltest // gomonkey patches package-level funcs
	execCount := 0
	patches := gomonkey.ApplyFunc(exec.CommandContext, func(context.Context, string, ...string) *exec.Cmd {
		execCount++

		return fakeMDExamine("     Raid Level : raid10\n   Raid Devices : 4\n         Layout : near=2\n   Device Role : Active device 1\nRecovery Offset : 12574720 sectors\n         Events : 42\n", 0)
	})
	defer patches.Reset()

	device := DeviceInfo{Name: "nvme9n1p1"}
	first, err := device.ExamineMDSuperblock(t.Context())
	if err != nil {
		t.Fatalf("ExamineMDSuperblock() err = %v, want nil", err)
	}
	second, err := device.ExamineMDSuperblock(t.Context())
	if err != nil {
		t.Fatalf("second ExamineMDSuperblock() err = %v, want nil", err)
	}
	want := MDSuperblock{Events: 42, RecoveryOffset: true, Role: "Active device 1", RaidDisks: 4, Copies: 2}
	if first != want || second != want {
		t.Fatalf("ExamineMDSuperblock() = %+v then %+v, want %+v both times", first, second, want)
	}
	if execCount != 1 {
		t.Fatalf("mdadm executed %d times for two readings, want 1", execCount)
	}
}

func TestHasMDSuperblockMagic(t *testing.T) {
	t.Parallel()

	bigEndian := make([]byte, 8)
	binary.BigEndian.PutUint32(bigEndian, mdSuperblockMagic)

	testCases := []struct {
		name   string
		region []byte
		want   bool
	}{
		{name: "magic_little_endian", region: mdMagicRegion(), want: true},
		{name: "magic_only_four_bytes", region: mdMagicRegion()[:4], want: true},
		{name: "zeroed", region: make([]byte, mdSuperblockProbeSize), want: false},
		{name: "wrong_byte_order", region: bigEndian, want: false},
		{name: "short_read", region: mdMagicRegion()[:3], want: false},
		{name: "empty", region: nil, want: false},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			got := hasMDSuperblockMagic(testCase.region)
			if got != testCase.want {
				t.Fatalf("hasMDSuperblockMagic() = %v, want %v", got, testCase.want)
			}
		})
	}
}

func TestReadMediaRegion(t *testing.T) {
	t.Parallel()

	// A member image: garbage in the first 4 KiB (a GPT-ish header would live
	// there on a whole disk), MD magic exactly at the v1.2 offset, then payload.
	image := make([]byte, 4*mdSuperblockProbeSize)
	for index := range image {
		image[index] = byte(index)
	}
	binary.LittleEndian.PutUint32(image[mdSuperblockOffset:], mdSuperblockMagic)
	member := filepath.Join(t.TempDir(), "member")
	err := os.WriteFile(member, image, 0o600)
	if err != nil {
		t.Fatal(err)
	}

	region, err := readMediaRegion(t.Context(), member, mdSuperblockOffset, mdSuperblockProbeSize)
	if err != nil {
		t.Fatalf("readMediaRegion(member, superblock) = %v, want nil", err)
	}
	if len(region) != mdSuperblockProbeSize {
		t.Fatalf("readMediaRegion(member, superblock) len = %d, want %d", len(region), mdSuperblockProbeSize)
	}
	if !hasMDSuperblockMagic(region) {
		t.Fatalf("readMediaRegion(member, superblock) does not start with MD magic: % x", region[:8])
	}
	if !bytes.Equal(region[4:], image[mdSuperblockOffset+4:mdSuperblockOffset+mdSuperblockProbeSize]) {
		t.Fatal("readMediaRegion(member, superblock) returned bytes from the wrong offset")
	}

	// The parent GPT sentinel: the primary GPT (protective MBR, header, up
	// to 256 entries) lies within the first gptProbeSize bytes on 512- and 4096-byte
	// sector disks alike; a small image just yields what it has.
	region, err = readMediaRegion(t.Context(), member, 0, gptProbeSize)
	if err != nil {
		t.Fatalf("readMediaRegion(member, gpt) = %v, want nil", err)
	}
	if !bytes.Equal(region, image) {
		t.Fatalf("readMediaRegion(member, gpt) len = %d, want the whole %d-byte image from offset 0", len(region), len(image))
	}

	// A device too short to hold a v1.2 superblock at all yields whatever lies
	// past 4 KiB (possibly nothing) with no error: there is no magic to find.
	short := filepath.Join(t.TempDir(), "short")
	err = os.WriteFile(short, image[:mdSuperblockOffset+16], 0o600)
	if err != nil {
		t.Fatal(err)
	}
	region, err = readMediaRegion(t.Context(), short, mdSuperblockOffset, mdSuperblockProbeSize)
	if err != nil {
		t.Fatalf("readMediaRegion(short) = %v, want nil", err)
	}
	if len(region) != 16 {
		t.Fatalf("readMediaRegion(short) len = %d, want 16", len(region))
	}
	region, err = readMediaRegion(t.Context(), filepath.Join(t.TempDir(), "absent"), mdSuperblockOffset, mdSuperblockProbeSize)
	if err == nil {
		t.Fatalf("readMediaRegion(absent) = %x, nil; want error", region)
	}
}

func TestReadMediaRegion_CancelledContext(t *testing.T) {
	t.Parallel()

	member := filepath.Join(t.TempDir(), "member")
	err := os.WriteFile(member, make([]byte, 4*mdSuperblockProbeSize), 0o600)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = readMediaRegion(ctx, member, mdSuperblockOffset, mdSuperblockProbeSize)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("readMediaRegion(cancelled ctx) = %v, want context.Canceled", err)
	}
}

// TestReadMediaRegion_HungOpenIsBounded pins the deadline: a device whose
// open/read never returns (a FIFO with no writer blocks in open) must not pin
// the caller — the probe gives up on ctx expiry and reports the deadline error,
// leaving the stuck goroutine to finish on its own.
func TestReadMediaRegion_HungOpenIsBounded(t *testing.T) {
	t.Parallel()

	fifo := filepath.Join(t.TempDir(), "hung")
	err := syscall.Mkfifo(fifo, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	// Reap the abandoned goroutine: opening the writer end releases its blocked
	// open, after which its ReadAt fails (ESPIPE) and it exits.
	t.Cleanup(func() {
		writer, openErr := os.OpenFile(fifo, os.O_WRONLY, 0) //nolint:gosec // test FIFO under t.TempDir
		if openErr == nil {
			_ = writer.Close()
		}
	})

	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err = readMediaRegion(ctx, fifo, mdSuperblockOffset, mdSuperblockProbeSize)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("readMediaRegion(hung device) = %v, want context.DeadlineExceeded", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatalf("readMediaRegion(hung device) returned after %v, want ~ctx deadline", time.Since(start))
	}
}

func TestGetSuperblockSlot(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name string
		role string
		want int
	}{
		{name: "active_role_names_its_slot", role: "Active device 3", want: 3},
		{name: "replacement_role_names_its_slot", role: "Replacement device 1", want: 1},
		{name: "spare_has_no_slot", role: "spare", want: -1},
		{name: "faulty_has_no_slot", role: "faulty", want: -1},
		{name: "journal_has_no_slot", role: "Journal", want: -1},
		{name: "blank_device_has_no_slot", role: "", want: -1},
		{name: "negative_slot_is_refused", role: "Active device -1", want: -1},
		{name: "trailing_token_is_refused", role: "Active device 2 3", want: -1},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			got := MDSuperblock{Role: testCase.role}.GetSuperblockSlot()
			if got != testCase.want {
				t.Fatalf("GetSuperblockSlot() = %d, want %d", got, testCase.want)
			}
		})
	}
}

// GetXFSUUID names a filesystem off the media only once mkfs.xfs completed it.
// A device it cannot read is an error, never blank: the caller runs mkfs.xfs -f
// on blank.
func TestGetXFSUUID(t *testing.T) {
	t.Parallel()

	fsUUID := uuid.MustParse("77777901-6223-44a4-9b2a-07d927c803a7")
	superblock := func(magic string, inProgress byte) []byte {
		region := make([]byte, 4096)
		copy(region, magic)
		copy(region[32:], fsUUID[:])
		region[126] = inProgress

		return region
	}
	testCases := []struct {
		name   string
		region []byte
		want   string
	}{
		{name: "completed_filesystem_is_named", region: superblock("XFSB", 0), want: fsUUID.String()},
		{name: "interrupted_mkfs_is_none", region: superblock("XFSB", 1)},
		{name: "other_signature_is_none", region: superblock("XFSC", 0)},
		{name: "blank_device_is_none", region: make([]byte, 4096)},
		{name: "device_shorter_than_a_superblock_is_none", region: []byte("XFSB")},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			devicePath := filepath.Join(t.TempDir(), "md101")
			err := os.WriteFile(devicePath, testCase.region, 0o600)
			if err != nil {
				t.Fatalf("write device image: %v", err)
			}
			got, err := GetXFSUUID(t.Context(), devicePath)
			if err != nil {
				t.Fatalf("GetXFSUUID() err = %v", err)
			}
			if got != testCase.want {
				t.Fatalf("GetXFSUUID() = %q, want %q", got, testCase.want)
			}
		})
	}

	t.Run("unreadable_device_is_an_error", func(t *testing.T) {
		t.Parallel()

		_, err := GetXFSUUID(t.Context(), filepath.Join(t.TempDir(), "md101"))
		if err == nil {
			t.Fatal("GetXFSUUID() on an unreadable device returned no error")
		}
	})
}

// A disk is a local PCIe drive only when at least one controller was found
// and every one is PCIe; an unreadable controller ("") counts against it.
func TestHasOnlyPCIeControllers(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name       string
		transports []string
		expected   bool
	}{
		{"no controllers recorded", nil, false},
		{"no controller found", []string{}, false},
		{"plain PCIe disk", []string{"pcie"}, true},
		{"dual-port PCIe drive", []string{"pcie", "pcie"}, true},
		{"NVMe/TCP namespace", []string{"tcp"}, false},
		{"nvme-loop namespace", []string{"loop"}, false},
		{"one PCIe and one TCP controller", []string{"pcie", "tcp"}, false},
		{"one controller unreadable", []string{"pcie", ""}, false},
		{"only controller unreadable", []string{""}, false},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			device := DeviceInfo{ControllerTransports: testCase.transports}
			result := HasOnlyPCIeControllers(device)
			if result != testCase.expected {
				t.Fatalf("HasOnlyPCIeControllers() for %q = %v, want %v", testCase.transports, result, testCase.expected)
			}
		})
	}
}
