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

// A replaced-state entry re-enters the snapshot with its Slot/Column, not only
// its Generation: observed is the sole owner of those fields, so omitting them
// from the full apply would have the apiserver delete them — and an entry
// stripped of its column can no longer block that column's ceiling. A Deleting
// member with no live device carries its stored tuple forward untouched.
func TestBuildObservedSnapshotReplacedStateEntryCarriesPosition(t *testing.T) {
	t.Parallel()

	slot, column, gen := 0, 1, int64(7)
	latest := &meshstorv1.MeshStorVolume{}
	latest.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: "n1", NVMEoFNamespaceID: 1, State: StateDeleting, PartitionUUID: "77777701-aaaa-0000-0000-000000000001", Slot: &slot, Column: &column, Generation: &gen},
	}
	observed, _ := buildObservedSnapshot(context.Background(), latest, nil, "ms0", false)
	if len(observed) != 1 {
		t.Fatalf("snapshot has %d entries, want 1", len(observed))
	}
	entry := observed[0]
	if entry.State != "" || entry.UpdatedAt != nil {
		t.Fatalf("replaced-state entry claimed intent fields: %+v", entry)
	}
	if entry.Slot == nil || *entry.Slot != 0 || entry.Column == nil || *entry.Column != 1 {
		t.Fatalf("replaced-state entry lost its column: slot=%v column=%v", entry.Slot, entry.Column)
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
		{Name: "nvme0n1p1", PartitionUUID: "", MediaUnreadable: true, Holders: []string{"ms0"}, MDState: "in_sync", Slot: 0, Column: 1},
	}
	observed, _ := buildObservedSnapshot(context.Background(), latest, devices, "ms0", false)
	if len(observed) != 1 {
		t.Fatalf("snapshot has %d entries, want 1", len(observed))
	}
	if observed[0].State != StateRequested {
		t.Fatalf("identity-less entry matched an unreadable holder: state = %q, want %q carried", observed[0].State, StateRequested)
	}
	if observed[0].Slot != nil || observed[0].Column != nil || observed[0].Generation != nil {
		t.Fatalf("identity-less entry gained geometry or rank off a member that is not it: %+v", observed[0])
	}
}

// A rank is minted within a mirror column. A member observed in_sync in a
// column other than the one recorded beside its rank carries a value that means
// nothing there: it is voided, and the void is itself an in-sync-set change, so
// the same snapshot re-ranks it at its new column's ceiling +1 together with
// that column's peer. Without the void the monotonic guard sees 4 < 7 and keeps
// rank 7 in the wrong bucket; without the transition the void strands it at 0.
func TestBuildObservedSnapshotVoidsAndReliftsAMovedMember(t *testing.T) {
	t.Parallel()

	latest := volumeWith(ranked("na", 1, columnOneA, 1, 7), ranked("nb", 2, columnTwoA, 2, 3))
	devices := []blkid.DeviceInfo{inSync("moved", columnOneA, 2, 2), inSync("peer", columnTwoA, 3, 2)}

	observed, liftable := buildObservedSnapshot(context.Background(), latest, devices, "ms0", false)
	if liftable != 2 {
		t.Fatalf("liftable = %d, want 2", liftable)
	}
	ranks := ranksByNode(observed)
	if ranks["na"] != 4 {
		t.Fatalf("moved member = %d, want colMax[2]+1 = 4 (7 keeps the stale rank in the wrong bucket; 0 voids without the same-apply lift)", ranks["na"])
	}
	if ranks["nb"] != 4 {
		t.Fatalf("column-2 peer = %d, want 4 (the void is a transition; the peer lifts with the mover)", ranks["nb"])
	}
	if observed[0].Column == nil || *observed[0].Column != 2 {
		t.Fatalf("moved member column = %v, want the fresh column 2", observed[0].Column)
	}
}

// A moved member still rebuilding in its new column is voided but not lifted:
// its old rank would otherwise fence the new column's true mirror behind a
// value minted somewhere else, and it earns a rank there only once in sync.
func TestBuildObservedSnapshotVoidsAMovedRebuildingMember(t *testing.T) {
	t.Parallel()

	latest := volumeWith(ranked("na", 1, columnOneA, 1, 7), ranked("nb", 2, columnTwoA, 2, 3))
	devices := []blkid.DeviceInfo{
		{Name: "moved", PartitionUUID: columnOneA, Holders: []string{"ms0"}, MDState: "spare", Slot: 2, Column: 2},
		inSync("peer", columnTwoA, 3, 2),
	}

	observed, liftable := buildObservedSnapshot(context.Background(), latest, devices, "ms0", false)
	if liftable != 1 {
		t.Fatalf("liftable = %d, want 1 (the rebuilding mover is not liftable)", liftable)
	}
	ranks := ranksByNode(observed)
	if ranks["na"] != 0 {
		t.Fatalf("moved rebuilding member = %d, want 0 (its column-1 rank means nothing in column 2)", ranks["na"])
	}
	if ranks["nb"] != 4 {
		t.Fatalf("column-2 peer = %d, want colMax[2]+1 = 4", ranks["nb"])
	}
	if observed[0].State != StateSyncing || observed[0].Column == nil || *observed[0].Column != 2 {
		t.Fatalf("moved rebuilding member = %+v, want Syncing in column 2", observed[0])
	}
}

// A replaced-state entry is voided through the same holder-scoped match: a
// WantReplacement member still live in the array that moved columns re-earns
// its rank in the column its data now mirrors, and intent keeps the state.
func TestBuildObservedSnapshotVoidsAMovedReplacedStateMember(t *testing.T) {
	t.Parallel()

	latest := volumeWith(meshstorv1.MeshStorVolumePartition{
		NodeID: "na", NVMEoFNamespaceID: 1, PartitionUUID: columnOneA, State: StateWantReplacement,
		Slot: internalPtrInt(0), Column: internalPtrInt(1), Generation: internalPtr64(7),
	})
	devices := []blkid.DeviceInfo{inSync("moved", columnOneA, 2, 2)}

	observed, _ := buildObservedSnapshot(context.Background(), latest, devices, "ms0", false)
	if len(observed) != 1 {
		t.Fatalf("snapshot has %d entries, want 1", len(observed))
	}
	entry := observed[0]
	if entry.State != "" || entry.UpdatedAt != nil {
		t.Fatalf("replaced-state entry claimed intent fields: %+v", entry)
	}
	if entry.Column == nil || *entry.Column != 2 {
		t.Fatalf("moved replaced-state member column = %v, want the fresh column 2", entry.Column)
	}
	if GenerationValue(entry) != 1 {
		t.Fatalf("moved replaced-state member = %d, want colMax[2]+1 = 1 (7 keeps the stale rank in the wrong bucket; 0 voids without the same-apply lift)", GenerationValue(entry))
	}
}

// A partition claimed by a different array reads its position in THAT array's
// geometry. The holder scope keeps such a reading from voiding a Deleting
// blocker's rank: nothing matches, and the stored tuple carries forward untouched.
func TestBuildObservedSnapshotDoesNotVoidThroughAForeignHolder(t *testing.T) {
	t.Parallel()

	latest := volumeWith(meshstorv1.MeshStorVolumePartition{
		NodeID: "na", NVMEoFNamespaceID: 1, PartitionUUID: columnOneA, State: StateDeleting,
		Slot: internalPtrInt(0), Column: internalPtrInt(1), Generation: internalPtr64(7),
	})
	devices := []blkid.DeviceInfo{
		{Name: "nvme0n1p1", PartitionUUID: columnOneA, Holders: []string{"md9"}, MDState: "in_sync", Slot: 3, Column: 2},
	}

	observed, liftable := buildObservedSnapshot(context.Background(), latest, devices, "ms0", false)
	if liftable != 0 {
		t.Fatalf("liftable = %d, want 0 (a foreign holder is not a member of ms0)", liftable)
	}
	entry := observed[0]
	if GenerationValue(entry) != 7 {
		t.Fatalf("Deleting blocker = %d, want 7: its rank was voided through a foreign array's geometry", GenerationValue(entry))
	}
	if entry.Slot == nil || *entry.Slot != 0 || entry.Column == nil || *entry.Column != 1 {
		t.Fatalf("foreign-held entry lost its stored tuple: slot=%v column=%v", entry.Slot, entry.Column)
	}
}

func TestMovedColumn(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		written  *int
		recorded *int
		want     bool
	}{
		{"another column", internalPtrInt(2), internalPtrInt(1), true},
		{"same column", internalPtrInt(1), internalPtrInt(1), false},
		{"no column written", nil, internalPtrInt(1), false},
		{"nothing recorded", internalPtrInt(2), nil, false},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := movedColumn(tt.written, tt.recorded); got != tt.want {
				t.Fatalf("movedColumn = %v, want %v", got, tt.want)
			}
		})
	}
}
