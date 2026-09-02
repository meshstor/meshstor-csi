// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package k8s

import (
	"context"
	"testing"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

// TestBuildObservedSnapshotIsComplete pins the full-snapshot rule at the
// property level: every non-replaced CR entry yields a full observed entry and
// every replaced-state entry yields a generation-only entry — omission would
// release SSA ownership and delete the omitted entry's fields.
func TestBuildObservedSnapshotIsComplete(t *testing.T) {
	t.Parallel()

	gen := int64(4)
	latest := &meshstorv1.MeshStorVolume{}
	latest.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: "n1", NVMEoFNamespaceID: 1, State: StateSynced, PartitionUUID: "77777701-aaaa-0000-0000-000000000001", Generation: &gen},
		{NodeID: "n1", NVMEoFNamespaceID: 2, State: StateReplacing, PartitionUUID: "77777702-bbbb-0000-0000-000000000001", Generation: &gen},
	}
	observed, _ := buildObservedSnapshot(context.Background(), latest, nil, "ms0", false)
	if len(observed) != 2 {
		t.Fatalf("snapshot dropped entries: %d, want 2", len(observed))
	}
	if observed[0].State == "" || observed[0].Generation == nil || *observed[0].Generation != 4 {
		t.Fatalf("full entry malformed: %+v", observed[0])
	}
	if observed[1].State != "" || observed[1].UpdatedAt != nil || observed[1].Generation == nil || *observed[1].Generation != 4 {
		t.Fatalf("generation-only entry malformed: %+v", observed[1])
	}
}

// A replaced-state entry re-enters the snapshot with its Slot/Stripe, not only
// its Generation: observed is the sole owner of those fields, so omitting them
// from the full apply would have the apiserver delete them — and an entry
// stripped of its column can no longer block that column's ceiling. A Deleting
// member with no live device carries its stored tuple forward untouched.
func TestBuildObservedSnapshotReplacedStateEntryCarriesPosition(t *testing.T) {
	t.Parallel()

	slot, stripe, gen := 0, 1, int64(7)
	latest := &meshstorv1.MeshStorVolume{}
	latest.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: "n1", NVMEoFNamespaceID: 1, State: StateDeleting, PartitionUUID: "77777701-aaaa-0000-0000-000000000001", Slot: &slot, Stripe: &stripe, Generation: &gen},
	}
	observed, _ := buildObservedSnapshot(context.Background(), latest, nil, "ms0", false)
	if len(observed) != 1 {
		t.Fatalf("snapshot has %d entries, want 1", len(observed))
	}
	entry := observed[0]
	if entry.State != "" || entry.UpdatedAt != nil {
		t.Fatalf("replaced-state entry claimed intent fields: %+v", entry)
	}
	if entry.Slot == nil || *entry.Slot != 0 || entry.Stripe == nil || *entry.Stripe != 1 {
		t.Fatalf("replaced-state entry lost its column: slot=%v stripe=%v", entry.Slot, entry.Stripe)
	}
	if entry.Generation == nil || *entry.Generation != 7 {
		t.Fatalf("replaced-state entry lost its rank: %v", entry.Generation)
	}
}

// An entry with no identity never matches a live member. A local holder whose
// media could not be read this scan carries a blank PartitionUUID, and a
// Requested (pre-UUID) entry is blank too — pairing the two on "" == "" would
// let observed seize a Requested entry into Synced off a member that is not
// it, and rank it. The entry keeps its intent state and no rank is minted.
func TestBuildObservedSnapshotNeverMatchesAnEntryWithoutIdentity(t *testing.T) {
	t.Parallel()

	latest := &meshstorv1.MeshStorVolume{}
	latest.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: "n1", NVMEoFNamespaceID: 1, State: StateRequested},
	}
	devices := []blkid.DeviceInfo{
		{Name: "nvme0n1p1", PartitionUUID: "", MediaUnreadable: true, Holders: []string{"ms0"}, MDState: "in_sync", Slot: 0, Stripe: 1},
	}
	observed, _ := buildObservedSnapshot(context.Background(), latest, devices, "ms0", false)
	if len(observed) != 1 {
		t.Fatalf("snapshot has %d entries, want 1", len(observed))
	}
	if observed[0].State != StateRequested {
		t.Fatalf("identity-less entry matched an unreadable holder: state = %q, want %q carried", observed[0].State, StateRequested)
	}
	if observed[0].Slot != nil || observed[0].Stripe != nil || observed[0].Generation != nil {
		t.Fatalf("identity-less entry gained geometry or rank off a member that is not it: %+v", observed[0])
	}
}
