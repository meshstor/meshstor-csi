// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package blkid //nolint:testpackage // tests unexported resolveIdleSpare

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestResolveIdleSparePreservesReplacement reproduces the root cause of the
// round-trip 3-member relocation wedge.
//
// When an interrupted relocation's abandoned replacement partition is brought
// back into the array via `mdadm --add` (a re-add), the kernel restores it as a
// floating replacement that reads "spare,replacement" with slot=none (verified
// on mdadm v4.6 / loop devices). The current resolveIdleSpare collapses ANY
// spare-flagged member with slot=none to the synthetic idle-spare state,
// discarding the "replacement" flag. That makes mdraid.FindIdleSpareMember pick
// the leftover as a `--replace --with` target (the mdadm EEXIST spin) and
// mdraid.IsUnsyncedReplacementMember blind to it.
//
// A replacement-flagged member is never a genuine idle hot-spare, regardless of
// slot, so resolveIdleSpare must preserve the replacement flag.
func TestResolveIdleSparePreservesReplacement(t *testing.T) {
	t.Parallel()

	memberDir := t.TempDir()
	err := os.WriteFile(filepath.Join(memberDir, "slot"), []byte("none\n"), 0o600)
	if err != nil {
		t.Fatalf("stage slot file: %v", err)
	}

	got := resolveIdleSpare("spare,replacement", memberDir)

	if got == MDMemberStateIdleSpare {
		t.Fatalf("resolveIdleSpare masked the replacement flag: a re-added abandoned replacement "+
			"(spare,replacement, slot=none) was collapsed to %q, which makes FindIdleSpareMember "+
			"select it and IsUnsyncedReplacementMember miss it (the relocation wedge)", got)
	}
	if !strings.Contains(got, "replacement") {
		t.Fatalf("resolveIdleSpare dropped the replacement flag: got %q, want a state still containing %q", got, "replacement")
	}
}

// TestResolveIdleSpareGenuineSpare is the control: a plain spare with slot=none
// is a real idle hot-spare and must still collapse to idle-spare.
func TestResolveIdleSpareGenuineSpare(t *testing.T) {
	t.Parallel()

	memberDir := t.TempDir()
	err := os.WriteFile(filepath.Join(memberDir, "slot"), []byte("none\n"), 0o600)
	if err != nil {
		t.Fatalf("stage slot file: %v", err)
	}

	got := resolveIdleSpare("spare", memberDir)

	if got != MDMemberStateIdleSpare {
		t.Fatalf("resolveIdleSpare(spare, slot=none) = %q, want %q", got, MDMemberStateIdleSpare)
	}
}
