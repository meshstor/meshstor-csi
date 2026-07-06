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
	corrupt := blkid.DeviceInfo{Name: "nvme0n1p1", PartitionUUID: "corrupt", Stripe: 1, Holders: []string{"md0"}}
	// A positioned member whose UUID agrees with its physical column — not diverged.
	agree := blkid.DeviceInfo{Name: "nvme1n1p1", PartitionUUID: "77777701-aaaa-44a4-9b2a-07d927c803a7", Stripe: 1, Holders: []string{"md0"}}
	// A holder of a DIFFERENT array — must be ignored.
	other := blkid.DeviceInfo{Name: "nvme2n1p1", PartitionUUID: "corrupt", Stripe: 1, Holders: []string{"md9"}}
	devices := []blkid.DeviceInfo{corrupt, agree, other}

	// First pass: only the corrupt md0 member is reported.
	got := collectMirrorDivergences(devices, "md0", &warned)
	if len(got) != 1 || got[0].Name != "nvme0n1p1" {
		t.Fatalf("first pass: got %v, want [nvme0n1p1]", names(got))
	}
	// Second pass, same state: already warned at this Stripe → nothing new.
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
