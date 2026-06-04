// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package mdraid_test

import (
	"testing"

	"github.com/meshstor/meshstor-csi/internal/mdraid"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

// TestLeftoverReplacementSelectionConsequence documents the downstream effect of
// the idle-spare masking bug (see
// pkg/blkid.TestReadMemberStatePreservesReplacement).
//
// Once a re-added abandoned replacement ("spare,replacement", slot=none) has
// been collapsed to the synthetic idle-spare state, member selection picks it as
// a `--replace --with` target while the in-progress-replacement guard cannot see
// it. The un-masked kernel state behaves correctly on both. Preserving the
// replacement flag in readMemberState flips both checks to the correct branch.
func TestLeftoverReplacementSelectionConsequence(t *testing.T) {
	t.Parallel()

	masked := blkid.MDMemberStateIdleSpare // what idle-spare masking would return
	kernel := "spare,replacement"          // what the kernel actually reports

	// Masked: wrongly selected as an idle spare, invisible to the guard.
	if got := mdraid.FindIdleSpareMembers(map[string]string{"leftover": masked}); len(got) != 1 || got[0] != "leftover" {
		t.Fatalf("masked leftover not selected as idle spare: FindIdleSpareMembers = %v, want [leftover]", got)
	}
	if mdraid.IsUnsyncedReplacementMember(masked) {
		t.Fatalf("masked leftover unexpectedly visible to IsUnsyncedReplacementMember(%q)", masked)
	}

	// Un-masked kernel state: correctly NOT an idle spare, and visible to the guard.
	if got := mdraid.FindIdleSpareMembers(map[string]string{"leftover": kernel}); len(got) != 0 {
		t.Fatalf("kernel replacement state wrongly selected as idle spare: FindIdleSpareMembers = %v, want []", got)
	}
	if !mdraid.IsUnsyncedReplacementMember(kernel) {
		t.Fatalf("IsUnsyncedReplacementMember(%q) = false, want true", kernel)
	}
}
