// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package blkid //nolint:testpackage // tests unexported readMemberStateAndSlot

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
// slot, so readMemberStateAndSlot must preserve the replacement flag.
func TestReadMemberStatePreservesReplacement(t *testing.T) {
	t.Parallel()

	memberDir := t.TempDir()
	writeMemberFile(t, memberDir, "state", "spare,replacement")
	writeMemberFile(t, memberDir, "block", "")
	writeMemberFile(t, memberDir, "slot", "none")

	got, slot := readMemberStateAndSlot(memberDir)

	if got == MDMemberStateIdleSpare {
		t.Fatalf("readMemberStateAndSlot masked the replacement flag: a re-added abandoned replacement "+
			"(spare,replacement, slot=none) was collapsed to %q, which makes FindIdleSpareMembers "+
			"select it and IsUnsyncedReplacementMember miss it (the relocation wedge)", got)
	}
	if !strings.Contains(got, "replacement") {
		t.Fatalf("readMemberStateAndSlot dropped the replacement flag: got %q, want a state still containing %q", got, "replacement")
	}
	if slot != -1 {
		t.Fatalf("readMemberStateAndSlot slot = %d, want -1 for an unpositioned (slot=none) leftover", slot)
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

	got, slot := readMemberStateAndSlot(memberDir)

	if got != MDMemberStateIdleSpare {
		t.Fatalf("readMemberStateAndSlot(spare, slot=none, block present) = %q, want %q", got, MDMemberStateIdleSpare)
	}
	if slot != -1 {
		t.Fatalf("readMemberStateAndSlot slot = %d, want -1 for an idle spare", slot)
	}
}

// TestReadMemberStateAndSlot covers the block-link and empty-state branches
// that distinguish readMemberStateAndSlot from a raw state read, and pins that
// the kernel slot is reported for every positioned member — including one whose
// block link is gone: the rdev still holds its slot until it is kicked, so the
// slot must survive the missing classification.
func TestReadMemberStateAndSlot(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		state    string // "" means do not stage a state file
		slot     string // "" means do not stage a slot file
		block    bool   // whether to stage a block file (link present)
		want     string
		wantSlot int
	}{
		{name: "in_sync with block link present", state: "in_sync", slot: "1", block: true, want: "in_sync", wantSlot: 1},
		{name: "in_sync without slot attribute is unpositioned", state: "in_sync", block: true, want: "in_sync", wantSlot: -1},
		{name: "block link gone reports missing and keeps its slot", state: "in_sync", slot: "0", block: false, want: MDMemberStateMissing, wantSlot: 0},
		{name: "rebuilding spare keeps numeric slot", state: "spare", slot: "0", block: true, want: "spare", wantSlot: 0},
		{name: "no state attribute reports empty", state: "", slot: "0", block: true, want: "", wantSlot: -1},
		{name: "replacement without block link reports missing", state: "spare,replacement", slot: "none", block: false, want: MDMemberStateMissing, wantSlot: -1},
		{name: "active replacement shares the primary's slot", state: "spare,replacement", slot: "0", block: true, want: "spare,replacement", wantSlot: 0},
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

			got, slot := readMemberStateAndSlot(memberDir)
			if got != tt.want || slot != tt.wantSlot {
				t.Fatalf("readMemberStateAndSlot() = (%q, %d), want (%q, %d)", got, slot, tt.want, tt.wantSlot)
			}
		})
	}
}
