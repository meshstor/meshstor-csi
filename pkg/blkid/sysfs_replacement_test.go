// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package blkid //nolint:testpackage // tests unexported readMemberState

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeMemberFile stages one sysfs attribute file inside a fake dev-<member>
// directory. A trailing newline mirrors how the kernel formats sysfs values.
func writeMemberFile(t *testing.T, dir, name, content string) {
	t.Helper()
	err := os.WriteFile(filepath.Join(dir, name), []byte(content+"\n"), 0o600)
	if err != nil {
		t.Fatalf("stage %s file: %v", name, err)
	}
}

// TestReadMemberStatePreservesReplacement reproduces the root cause of the
// round-trip 3-member relocation wedge.
//
// When an interrupted relocation's abandoned replacement partition is brought
// back into the array via `mdadm --add` (a re-add), the kernel restores it as a
// floating replacement that reads "spare,replacement" with slot=none (verified
// on mdadm v4.6 / loop devices). Collapsing ANY spare-flagged member with
// slot=none to the synthetic idle-spare state would discard the "replacement"
// flag, making mdraid.FindIdleSpareMembers pick the leftover as a
// `--replace --with` target (the mdadm EEXIST spin) and
// mdraid.IsUnsyncedReplacementMember blind to it.
//
// A replacement-flagged member is never a genuine idle hot-spare, regardless of
// slot, so readMemberState must preserve the replacement flag.
func TestReadMemberStatePreservesReplacement(t *testing.T) {
	t.Parallel()

	memberDir := t.TempDir()
	writeMemberFile(t, memberDir, "state", "spare,replacement")
	writeMemberFile(t, memberDir, "block", "")
	writeMemberFile(t, memberDir, "slot", "none")

	got := readMemberState(memberDir)

	if got == MDMemberStateIdleSpare {
		t.Fatalf("readMemberState masked the replacement flag: a re-added abandoned replacement "+
			"(spare,replacement, slot=none) was collapsed to %q, which makes FindIdleSpareMembers "+
			"select it and IsUnsyncedReplacementMember miss it (the relocation wedge)", got)
	}
	if !strings.Contains(got, "replacement") {
		t.Fatalf("readMemberState dropped the replacement flag: got %q, want a state still containing %q", got, "replacement")
	}
}

// TestReadMemberStateGenuineSpare is the control: a plain spare with slot=none
// and its block link present is a real idle hot-spare and must collapse to
// idle-spare.
func TestReadMemberStateGenuineSpare(t *testing.T) {
	t.Parallel()

	memberDir := t.TempDir()
	writeMemberFile(t, memberDir, "state", "spare")
	writeMemberFile(t, memberDir, "block", "")
	writeMemberFile(t, memberDir, "slot", "none")

	got := readMemberState(memberDir)

	if got != MDMemberStateIdleSpare {
		t.Fatalf("readMemberState(spare, slot=none, block present) = %q, want %q", got, MDMemberStateIdleSpare)
	}
}

// TestReadMemberState covers the block-link and empty-state branches that
// distinguish readMemberState from a raw state read.
func TestReadMemberState(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		state string // "" means do not stage a state file
		slot  string // "" means do not stage a slot file
		block bool   // whether to stage a block file (link present)
		want  string
	}{
		{name: "in_sync with block link present", state: "in_sync", block: true, want: "in_sync"},
		{name: "block link gone reports missing", state: "in_sync", block: false, want: MDMemberStateMissing},
		{name: "rebuilding spare keeps numeric slot", state: "spare", slot: "0", block: true, want: "spare"},
		{name: "no state attribute reports empty", state: "", block: true, want: ""},
		{name: "replacement without block link reports missing", state: "spare,replacement", slot: "none", block: false, want: MDMemberStateMissing},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			memberDir := t.TempDir()
			if tt.state != "" {
				writeMemberFile(t, memberDir, "state", tt.state)
			}
			if tt.slot != "" {
				writeMemberFile(t, memberDir, "slot", tt.slot)
			}
			if tt.block {
				writeMemberFile(t, memberDir, "block", "")
			}

			got := readMemberState(memberDir)
			if got != tt.want {
				t.Fatalf("readMemberState() = %q, want %q", got, tt.want)
			}
		})
	}
}
