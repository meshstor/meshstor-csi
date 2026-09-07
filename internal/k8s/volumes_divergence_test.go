// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package k8s //nolint:testpackage // tests unexported collectMirrorDivergences

import (
	"sync"
	"testing"

	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

func TestCollectMirrorDivergences(t *testing.T) {
	t.Parallel()
	var warned sync.Map

	// A positioned member of md0 with a corrupt (undecodable) UUID — diverged.
	corrupt := blkid.DeviceInfo{Name: "nvme0n1p1", PartitionUUID: "corrupt", Column: 1, Holders: []string{"md0"}}
	// A positioned member whose UUID agrees with its physical column — not diverged.
	agree := blkid.DeviceInfo{Name: "nvme1n1p1", PartitionUUID: "77777701-aaaa-44a4-9b2a-07d927c803a7", Column: 1, Holders: []string{"md0"}}
	// A holder of a DIFFERENT array — must be ignored.
	other := blkid.DeviceInfo{Name: "nvme2n1p1", PartitionUUID: "corrupt", Column: 1, Holders: []string{"md9"}}
	devices := []blkid.DeviceInfo{corrupt, agree, other}

	// First pass: only the corrupt md0 member is reported.
	got := collectMirrorDivergences(devices, "md0", &warned)
	if len(got) != 1 || got[0].Name != "nvme0n1p1" {
		t.Fatalf("first pass: got %v, want [nvme0n1p1]", names(got))
	}
	// Second pass, same state: already warned at this Column → nothing new.
	if got := collectMirrorDivergences(devices, "md0", &warned); len(got) != 0 {
		t.Fatalf("second pass: expected no re-warn, got %v", names(got))
	}
	// The corrupt member heals (UUID now matches physical column 1) → evicted, no warn.
	corrupt.PartitionUUID = "77777701-cccc-44a4-9b2a-07d927c803a7"
	if got := collectMirrorDivergences([]blkid.DeviceInfo{corrupt}, "md0", &warned); len(got) != 0 {
		t.Fatalf("healed pass: expected no warn, got %v", names(got))
	}
	if _, stillThere := warned.Load("nvme0n1p1"); stillThere {
		t.Fatal("expected healed device evicted from warned map")
	}
}

func names(ds []blkid.DeviceInfo) []string {
	out := make([]string, len(ds))
	for i, d := range ds {
		out[i] = d.Name
	}

	return out
}

// A positioned local holder whose identity could not be read this scan (blank
// PartitionUUID, MediaUnreadable) is unknown, not diverged: it is neither
// reported nor stored, and a previously warned entry survives the unreadable
// tick, so a media hiccup can neither raise a false alarm nor make a real,
// persisting divergence re-fire on the next readable scan.
func TestCollectMirrorDivergences_UnreadableIsSkipped(t *testing.T) {
	t.Parallel()
	var warned sync.Map

	unreadable := blkid.DeviceInfo{Name: "nvme0n1p1", PartitionUUID: "", Column: 1, Holders: []string{"md0"}, MediaUnreadable: true}
	if got := collectMirrorDivergences([]blkid.DeviceInfo{unreadable}, "md0", &warned); len(got) != 0 {
		t.Fatalf("fresh unreadable pass: a blank-but-unreadable identity is unknown, not corruption; got %v", names(got))
	}
	if _, stored := warned.Load("nvme0n1p1"); stored {
		t.Fatal("fresh unreadable pass stored a dedup entry for an unknown identity")
	}

	diverged := blkid.DeviceInfo{Name: "nvme0n1p1", PartitionUUID: "77777702-aaaa-44a4-9b2a-07d927c803a7", Column: 1, Holders: []string{"md0"}}
	if got := collectMirrorDivergences([]blkid.DeviceInfo{diverged}, "md0", &warned); len(got) != 1 {
		t.Fatalf("setup pass: want 1 divergence, got %v", names(got))
	}

	if got := collectMirrorDivergences([]blkid.DeviceInfo{unreadable}, "md0", &warned); len(got) != 0 {
		t.Fatalf("unreadable pass: want no report, got %v", names(got))
	}
	if _, stillThere := warned.Load("nvme0n1p1"); !stillThere {
		t.Fatal("unreadable pass evicted the warned entry; a later readable scan would re-fire the same divergence")
	}
	if got := collectMirrorDivergences([]blkid.DeviceInfo{diverged}, "md0", &warned); len(got) != 0 {
		t.Fatalf("readable pass after unreadable: same divergence must stay deduped, got %v", names(got))
	}
}

// A remote member's PartitionUUID is its sysfs nguid, known even when its
// media could not be read (MediaUnreadable then covers only MDUUID). Its
// column verdict is real and must still be reported: the unreadable skip is
// about an unknown identity, not about the flag alone.
func TestCollectMirrorDivergences_UnreadableRemoteWithNGUIDIsJudged(t *testing.T) {
	t.Parallel()
	var warned sync.Map

	remote := blkid.DeviceInfo{
		Name: "nvme3n1", PartitionUUID: "77777702-aaaa-44a4-9b2a-07d927c803a7", Column: 1,
		Holders: []string{"md0"}, MediaUnreadable: true, DeviceTransport: blkid.TransportNVMEoF,
	}
	if got := collectMirrorDivergences([]blkid.DeviceInfo{remote}, "md0", &warned); len(got) != 1 {
		t.Fatalf("remote with a known nguid mismatching its column must be reported, got %v", names(got))
	}
}

// Device names are recycled: nvmeXnY on reconnect, pN on a GPT rewrite, and MD
// names via highest+1 (md101 is reused once the previous md101 is stopped) —
// so after an unstage another volume can assemble under the same md name with
// the same member name in the same column, and the function is never called
// for the old array again in between. The dedup entry must therefore carry
// the member's identity: the same name and column with a different
// PartitionUUID is a NEW divergence, whether the array name changed or not.
func TestCollectMirrorDivergences_RecycledNameIsNewAlarm(t *testing.T) {
	t.Parallel()
	var warned sync.Map

	first := blkid.DeviceInfo{Name: "nvme0n1p1", PartitionUUID: "77777702-aaaa-44a4-9b2a-07d927c803a7", Column: 1, Holders: []string{"md101"}}
	if got := collectMirrorDivergences([]blkid.DeviceInfo{first}, "md101", &warned); len(got) != 1 {
		t.Fatalf("first volume: want 1, got %v", names(got))
	}

	// Same md name (unstage → reassemble), same member name and column, but a
	// different partition (fresh XXXX / other volume suffix).
	second := blkid.DeviceInfo{Name: "nvme0n1p1", PartitionUUID: "77777702-bbbb-44a4-9b2a-07d927c803a7", Column: 1, Holders: []string{"md101"}}
	if got := collectMirrorDivergences([]blkid.DeviceInfo{second}, "md101", &warned); len(got) != 1 {
		t.Fatalf("recycled name under the same md name: want a new alarm, got %v", names(got))
	}
	if got := collectMirrorDivergences([]blkid.DeviceInfo{second}, "md101", &warned); len(got) != 0 {
		t.Fatalf("recycled name, same identity again: want dedup, got %v", names(got))
	}

	// Same name and identity but on another array name: the same persisting
	// divergence (a restage), not a new one.
	if got := collectMirrorDivergences([]blkid.DeviceInfo{{Name: "nvme0n1p1", PartitionUUID: second.PartitionUUID, Column: 1, Holders: []string{"md102"}}}, "md102", &warned); len(got) != 0 {
		t.Fatalf("same member re-assembled under another md name: want dedup, got %v", names(got))
	}

	// Same name and identity but a different physical column: changed, so reported.
	moved := blkid.DeviceInfo{Name: "nvme0n1p1", PartitionUUID: second.PartitionUUID, Column: 3, Holders: []string{"md102"}}
	if got := collectMirrorDivergences([]blkid.DeviceInfo{moved}, "md102", &warned); len(got) != 1 {
		t.Fatalf("same member in another column: want a new alarm, got %v", names(got))
	}
}

// A holder can drop out of one device scan without leaving the array (its /dev
// node is momentarily absent, an NVMe-oF path blip): the array's sysfs, not the
// scan, is what says who its members are. Such a holder must keep its dedup
// entry so its return does not re-fire the same divergence.
func TestCollectMirrorDivergences_VanishedHolderKeepsEntry(t *testing.T) {
	t.Parallel()
	var warned sync.Map

	diverged := blkid.DeviceInfo{Name: "nvme0n1p1", PartitionUUID: "corrupt", Column: 1, Holders: []string{"md0"}}
	sibling := blkid.DeviceInfo{Name: "nvme1n1p1", PartitionUUID: "77777701-aaaa-44a4-9b2a-07d927c803a7", Column: 1, Holders: []string{"md0"}}
	if got := collectMirrorDivergences([]blkid.DeviceInfo{diverged, sibling}, "md0", &warned); len(got) != 1 {
		t.Fatalf("setup pass: want 1, got %v", names(got))
	}

	if got := collectMirrorDivergences([]blkid.DeviceInfo{sibling}, "md0", &warned); len(got) != 0 {
		t.Fatalf("vanished pass: want nothing, got %v", names(got))
	}
	if _, stillThere := warned.Load("nvme0n1p1"); !stillThere {
		t.Fatal("a holder missing from one scan was evicted; its return would re-fire the same divergence")
	}
	if got := collectMirrorDivergences([]blkid.DeviceInfo{diverged, sibling}, "md0", &warned); len(got) != 0 {
		t.Fatalf("return pass: same divergence must stay deduped, got %v", names(got))
	}
}
