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
	"syscall"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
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

// fakeMDExamine returns an exec.Cmd double for `mdadm --examine --export` that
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

func TestGetMDEventsCounter_UnreadableSuperblockIsUnknown(t *testing.T) { //nolint:paralleltest // gomonkey patches package-level funcs
	patches := gomonkey.ApplyFunc(exec.CommandContext, func(_ context.Context, _ string, args ...string) *exec.Cmd {
		return fakeMDExamine(noSuperblockMessage(args[len(args)-1]), 1)
	})
	defer patches.Reset()
	patchProbe(patches, nil, errTestIO)

	device := DeviceInfo{Name: "nvme9n1p1", mdEventsCounter: MDEventsCounterUnknown}
	counter, err := device.GetMDEventsCounter(t.Context())
	if !errors.Is(err, ErrSuperblockUnreadable) || !errors.Is(err, errTestIO) {
		t.Fatalf("GetMDEventsCounter() err = %v, want ErrSuperblockUnreadable wrapping the read error", err)
	}
	if counter != MDEventsCounterUnknown {
		t.Fatalf("GetMDEventsCounter() = %q, want %q (an unreadable member must never be classified empty)", counter, MDEventsCounterUnknown)
	}
	if device.mdEventsCounter != MDEventsCounterUnknown {
		t.Fatalf("mdEventsCounter memoized as %q after a failed read, want %q", device.mdEventsCounter, MDEventsCounterUnknown)
	}
}

func TestGetMDEventsCounter_NoSuperblockNoMagicIsEmpty(t *testing.T) { //nolint:paralleltest // gomonkey patches package-level funcs
	patches := gomonkey.ApplyFunc(exec.CommandContext, func(_ context.Context, _ string, args ...string) *exec.Cmd {
		return fakeMDExamine(noSuperblockMessage(args[len(args)-1]), 1)
	})
	defer patches.Reset()
	invoked := patchProbe(patches, make([]byte, mdSuperblockProbeSize), nil)

	device := DeviceInfo{Name: "nvme9n1p1", mdEventsCounter: MDEventsCounterUnknown}
	counter, err := device.GetMDEventsCounter(t.Context())
	if err != nil {
		t.Fatalf("GetMDEventsCounter() err = %v, want nil", err)
	}
	if counter != MDEventsCounterEmpty {
		t.Fatalf("GetMDEventsCounter() = %q, want %q", counter, MDEventsCounterEmpty)
	}
	if !*invoked {
		t.Fatal("readMediaRegion not invoked: mdadm's message alone must not certify a device empty")
	}
	if device.mdEventsCounter != MDEventsCounterEmpty {
		t.Fatalf("mdEventsCounter = %q, want %q memoized", device.mdEventsCounter, MDEventsCounterEmpty)
	}
}

// TestGetMDEventsCounter_NoSuperblockButMagicIsUnknown covers the guess-loop
// hole: load_super1 tries minor 0 (tail) first and `case 1: return 1` aborts
// the whole v1 probe on a read error there, so a member with an intact v1.2
// superblock at 4 KiB still yields "No md superblock detected" when only its
// tail sector fails to read. Media that carries MD_SB_MAGIC contradicts
// mdadm's verdict and must stay unknown, never empty.
func TestGetMDEventsCounter_NoSuperblockButMagicIsUnknown(t *testing.T) { //nolint:paralleltest // gomonkey patches package-level funcs
	patches := gomonkey.ApplyFunc(exec.CommandContext, func(_ context.Context, _ string, args ...string) *exec.Cmd {
		return fakeMDExamine(noSuperblockMessage(args[len(args)-1]), 1)
	})
	defer patches.Reset()
	patchProbe(patches, mdMagicRegion(), nil)

	device := DeviceInfo{Name: "nvme9n1p1", mdEventsCounter: MDEventsCounterUnknown}
	counter, err := device.GetMDEventsCounter(t.Context())
	if !errors.Is(err, ErrSuperblockMagicPresent) {
		t.Fatalf("GetMDEventsCounter() err = %v, want ErrSuperblockMagicPresent", err)
	}
	if counter != MDEventsCounterUnknown {
		t.Fatalf("GetMDEventsCounter() = %q, want %q (MD magic on media contradicts mdadm's no-superblock verdict)", counter, MDEventsCounterUnknown)
	}
	if device.mdEventsCounter != MDEventsCounterUnknown {
		t.Fatalf("mdEventsCounter memoized as %q, want %q", device.mdEventsCounter, MDEventsCounterUnknown)
	}
}

func TestGetMDEventsCounter_OtherExamineFailureSkipsProbe(t *testing.T) { //nolint:paralleltest // gomonkey patches package-level funcs
	patches := gomonkey.ApplyFunc(exec.CommandContext, func(_ context.Context, _ string, args ...string) *exec.Cmd {
		return fakeMDExamine(fmt.Sprintf("mdadm: cannot open %s: No such file or directory\n", args[len(args)-1]), 1)
	})
	defer patches.Reset()
	invoked := patchProbe(patches, make([]byte, mdSuperblockProbeSize), nil)

	device := DeviceInfo{Name: "nvme9n1p1", mdEventsCounter: MDEventsCounterUnknown}
	counter, err := device.GetMDEventsCounter(t.Context())
	if err == nil {
		t.Fatal("GetMDEventsCounter() err = nil, want the mdadm exit error")
	}
	if counter != MDEventsCounterUnknown {
		t.Fatalf("GetMDEventsCounter() = %q, want %q", counter, MDEventsCounterUnknown)
	}
	if *invoked {
		t.Fatal("readMediaRegion invoked for an mdadm failure other than \"No md superblock detected\"")
	}
	if device.mdEventsCounter != MDEventsCounterUnknown {
		t.Fatalf("mdEventsCounter memoized as %q, want %q", device.mdEventsCounter, MDEventsCounterUnknown)
	}
}

func TestGetMDEventsCounter_ExamineSuccessSkipsProbe(t *testing.T) { //nolint:paralleltest,tparallel // gomonkey patches package-level funcs
	testCases := []struct {
		name   string
		output string
		want   string
	}{
		{name: "events_present", output: "MD_LEVEL=raid10\nMD_EVENTS=42\n", want: "42"},
		{name: "events_zero", output: "MD_LEVEL=raid10\nMD_EVENTS=0\n", want: MDEventsCounterEmpty},
		{name: "events_missing", output: "MD_LEVEL=raid10\n", want: MDEventsCounterEmpty},
	}
	for _, testCase := range testCases { //nolint:paralleltest // gomonkey patches package-level funcs
		t.Run(testCase.name, func(t *testing.T) {
			patches := gomonkey.ApplyFunc(exec.CommandContext, func(context.Context, string, ...string) *exec.Cmd {
				return fakeMDExamine(testCase.output, 0)
			})
			defer patches.Reset()
			invoked := patchProbe(patches, nil, errTestIO)

			device := DeviceInfo{Name: "nvme9n1p1", mdEventsCounter: MDEventsCounterUnknown}
			counter, err := device.GetMDEventsCounter(t.Context())
			if err != nil {
				t.Fatalf("GetMDEventsCounter() err = %v, want nil", err)
			}
			if counter != testCase.want {
				t.Fatalf("GetMDEventsCounter() = %q, want %q", counter, testCase.want)
			}
			if *invoked {
				t.Fatal("readMediaRegion invoked although mdadm read the superblock itself")
			}
			if device.mdEventsCounter != testCase.want {
				t.Fatalf("mdEventsCounter = %q, want %q memoized", device.mdEventsCounter, testCase.want)
			}
		})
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

	// The parent GPT sentinel: the primary GPT (protective MBR, header, 128
	// entries) lies within the first gptProbeSize bytes on 512- and 4096-byte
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
