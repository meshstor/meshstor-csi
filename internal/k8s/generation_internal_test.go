// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package k8s //nolint:testpackage // exercises the unexported snapshot build and its lift

import (
	"context"
	"testing"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

func internalPtr64(v int64) *int64 { return &v }

func internalPtrInt(v int) *int { return &v }

const (
	columnOneA   = "77777701-aaaa-0000-0000-000000000001"
	columnOneB   = "77777701-bbbb-0000-0000-000000000001"
	columnOneC   = "77777701-cccc-0000-0000-000000000001"
	columnTwoA   = "77777702-aaaa-0000-0000-000000000001"
	columnThreeA = "77777703-aaaa-0000-0000-000000000001"
)

// volumeWith returns a CR carrying exactly the given status partitions.
func volumeWith(partitions ...meshstorv1.MeshStorVolumePartition) *meshstorv1.MeshStorVolume {
	latest := &meshstorv1.MeshStorVolume{}
	latest.Status.Partitions = partitions

	return latest
}

// ranked returns a Synced entry recorded at {Column: column, Generation: generation}.
func ranked(nodeID string, nsid uint32, partitionUUID string, column int, generation int64) meshstorv1.MeshStorVolumePartition {
	return meshstorv1.MeshStorVolumePartition{
		NodeID: nodeID, NVMEoFNamespaceID: nsid, PartitionUUID: partitionUUID, State: StateSynced,
		Column: internalPtrInt(column), Generation: internalPtr64(generation),
	}
}

// inSync returns a positioned in_sync member of ms0.
func inSync(name string, partitionUUID string, slot int, column int) blkid.DeviceInfo {
	return blkid.DeviceInfo{Name: name, PartitionUUID: partitionUUID, Holders: []string{"ms0"}, MDState: "in_sync", Slot: slot, Column: column}
}

func ranksByNode(observed []meshstorv1.MeshStorVolumePartition) map[string]int64 {
	ranks := map[string]int64{}
	for _, partition := range observed {
		ranks[partition.NodeID] = GenerationValue(partition)
	}

	return ranks
}

// The lift arithmetic under a forced lift (the explicit bump): the in_sync
// member goes to colMax+1 for its column and carries the Slot/Column of the
// reading that justified it; the rebuilding member keeps its carried rank
// (stays behind — that is the fence) and is not counted liftable.
func TestBuildObservedSnapshotForcedLiftRanksInSyncMembers(t *testing.T) {
	t.Parallel()

	latest := volumeWith(ranked("n1", 1, columnOneA, 1, 2), ranked("n2", 1, columnOneB, 1, 2))
	devices := []blkid.DeviceInfo{
		{Name: "ms0", MDMembers: map[string]string{"good": "in_sync", "laggard": "spare"}},
		inSync("good", columnOneA, 0, 1),
		{Name: "laggard", PartitionUUID: columnOneB, Holders: []string{"ms0"}, MDState: "spare", Slot: 1, Column: 1},
	}

	observed, liftable := buildObservedSnapshot(context.Background(), latest, devices, "ms0", true)
	if liftable != 1 {
		t.Fatalf("liftable = %d, want 1 (the laggard is not liftable)", liftable)
	}
	ranks := ranksByNode(observed)
	if ranks["n1"] != 3 {
		t.Fatalf("lifted member = %d, want colMax+1 = 3", ranks["n1"])
	}
	if ranks["n2"] != 2 {
		t.Fatalf("excluded member = %d, want unchanged 2 (stays behind)", ranks["n2"])
	}
	if observed[0].Slot == nil || *observed[0].Slot != 0 || observed[0].Column == nil || *observed[0].Column != 1 {
		t.Fatalf("lifted entry geometry = slot %v column %v, want the live reading 0/1", observed[0].Slot, observed[0].Column)
	}
}

// A column can be left with only a rank below 0. The lift still goes above 0,
// the rank of a fresh partition, or the two would tie.
func TestBuildObservedSnapshotForcedLiftGoesAboveAFreshPartition(t *testing.T) {
	t.Parallel()

	latest := volumeWith(ranked("n1", 1, columnOneA, 1, -1))
	devices := []blkid.DeviceInfo{inSync("good", columnOneA, 0, 1)}

	observed, _ := buildObservedSnapshot(context.Background(), latest, devices, "ms0", true)
	if got := GenerationValue(observed[0]); got != 1 {
		t.Fatalf("lifted member = %d, want 1", got)
	}
}

// The rank write records md's verdict too: a held faulty member becomes Faulty
// beside the lift of its column's in-sync member, and keeps its rank.
func TestBuildObservedSnapshotForcedLiftMarksAFaultyMemberFaulty(t *testing.T) {
	t.Parallel()

	latest := volumeWith(ranked("n1", 1, columnOneA, 1, 2), ranked("n2", 1, columnOneB, 1, 2))
	devices := []blkid.DeviceInfo{
		inSync("good", columnOneA, 0, 1),
		{Name: "failed", PartitionUUID: columnOneB, Holders: []string{"ms0"}, MDState: "faulty", Slot: -1, Column: -1},
	}

	observed, _ := buildObservedSnapshot(context.Background(), latest, devices, "ms0", true)
	if observed[1].State != StateFaulty || GenerationValue(observed[1]) != 2 {
		t.Fatalf("faulty member = state %q generation %d, want Faulty and 2", observed[1].State, GenerationValue(observed[1]))
	}
	if observed[0].State != StateSynced || GenerationValue(observed[0]) != 3 {
		t.Fatalf("in-sync member = state %q generation %d, want Synced and 3", observed[0].State, GenerationValue(observed[0]))
	}
}

// A stats call that finds a Faulty partition complete again writes Syncing and
// leaves its rank to the next call. The forced lift ranks it at once.
func TestBuildObservedSnapshotRanksAReturnedFaultyPartitionOneCallLater(t *testing.T) {
	t.Parallel()

	for _, testCase := range []struct {
		state, wantState string
		forceLift        bool
		wantGeneration   int64
	}{
		{state: StateFaulty, wantState: StateSyncing, wantGeneration: 1},
		{state: StateSyncing, wantState: StateSynced, wantGeneration: 3},
		{state: StateFaulty, wantState: StateSynced, forceLift: true, wantGeneration: 3},
	} {
		returned := ranked("n1", 1, columnOneA, 1, 1)
		returned.State = testCase.state
		latest := volumeWith(returned, ranked("n2", 1, columnOneB, 1, 2))
		devices := []blkid.DeviceInfo{inSync("back", columnOneA, 0, 1), inSync("survivor", columnOneB, 1, 1)}

		observed, _ := buildObservedSnapshot(context.Background(), latest, devices, "ms0", testCase.forceLift)
		if observed[0].State != testCase.wantState || GenerationValue(observed[0]) != testCase.wantGeneration {
			t.Errorf("%s, forced lift %v: state %q generation %d, want %q and %d", testCase.state, testCase.forceLift,
				observed[0].State, GenerationValue(observed[0]), testCase.wantState, testCase.wantGeneration)
		}
		if got := GenerationValue(observed[1]); got != 3 {
			t.Errorf("%s, forced lift %v: survivor's generation = %d, want 3", testCase.state, testCase.forceLift, got)
		}
	}
}

// A stats tick with no transition must not lift: an unconditional lift would
// advance every in_sync member's rank on every tick and write the CR each
// time. The members are still reported liftable — that count is the bump's
// signal, not a statement that a lift ran.
func TestBuildObservedSnapshotDoesNotLiftWithoutTransition(t *testing.T) {
	t.Parallel()

	latest := volumeWith(ranked("n1", 1, columnOneA, 1, 2), ranked("n2", 1, columnOneB, 1, 2))
	devices := []blkid.DeviceInfo{inSync("a", columnOneA, 0, 1), inSync("b", columnOneB, 1, 1)}

	observed, liftable := buildObservedSnapshot(context.Background(), latest, devices, "ms0", false)
	if liftable != 2 {
		t.Fatalf("liftable = %d, want 2", liftable)
	}
	ranks := ranksByNode(observed)
	if ranks["n1"] != 2 || ranks["n2"] != 2 {
		t.Fatalf("ranks lifted without a transition: %v, want both unchanged at 2", ranks)
	}
}

// A state transition (here C drops from Synced to rebuilding) is an
// authoritative in-sync-set change: the members still in sync rise to
// colMax+1 in the same snapshot and C stays at 4, below its column's max.
func TestBuildObservedSnapshotLiftsOnTransition(t *testing.T) {
	t.Parallel()

	latest := volumeWith(ranked("na", 1, columnOneA, 1, 4), ranked("nb", 2, columnOneB, 1, 4), ranked("nc", 3, columnOneC, 1, 4))
	devices := []blkid.DeviceInfo{
		inSync("a", columnOneA, 0, 1),
		inSync("b", columnOneB, 1, 1),
		{Name: "c", PartitionUUID: columnOneC, Holders: []string{"ms0"}, MDState: "spare", Slot: 2, Column: 1},
	}

	observed, _ := buildObservedSnapshot(context.Background(), latest, devices, "ms0", false)
	ranks := ranksByNode(observed)
	if ranks["na"] != 5 || ranks["nb"] != 5 {
		t.Fatalf("in-sync members = %d/%d, want both at colMax+1 = 5", ranks["na"], ranks["nb"])
	}
	if ranks["nc"] != 4 {
		t.Fatalf("dropped member = %d, want unchanged 4", ranks["nc"])
	}
	if observed[2].State != StateSyncing {
		t.Fatalf("dropped member state = %q, want %q", observed[2].State, StateSyncing)
	}
}

// Membership is read from the member itself, never from the array's MDMembers
// map. The scan builds each device at a different moment, so a member that left
// the array mid-scan still appears in_sync in the array's map while its own
// reading already shows no holder — lifting it off the stale map would rank a
// departed copy level with the survivor it no longer tracks. Its departure is
// the transition that lifts the survivor.
func TestBuildObservedSnapshotIgnoresTheArraysStaleMemberMap(t *testing.T) {
	t.Parallel()

	latest := volumeWith(ranked("na", 1, columnOneA, 1, 4), ranked("nb", 1, columnOneB, 1, 4))
	devices := []blkid.DeviceInfo{
		{Name: "ms0", MDMembers: map[string]string{"good": "in_sync", "departed": "in_sync"}},
		inSync("good", columnOneA, 0, 1),
		{Name: "departed", PartitionUUID: columnOneB, Holders: nil, MDState: "", Slot: -1, Column: -1},
	}

	observed, liftable := buildObservedSnapshot(context.Background(), latest, devices, "ms0", false)
	if liftable != 1 {
		t.Fatalf("liftable = %d, want 1 (the departed member must not count off the array's stale flag)", liftable)
	}
	ranks := ranksByNode(observed)
	if ranks["na"] != 5 {
		t.Fatalf("surviving member = %d, want colMax+1 = 5", ranks["na"])
	}
	if ranks["nb"] != 4 {
		t.Fatalf("departed member = %d, want unchanged 4", ranks["nb"])
	}
}

// A diverged in_sync member (UUID-YY 1, kernel column 2, carried rank 5) lifts
// to colMax[2]+1 = 8, not colMax[1]+1 = 4: its data mirrors column 2, so that
// is the column its epoch belongs to.
func TestBuildObservedSnapshotLiftsByPhysicalColumn(t *testing.T) {
	t.Parallel()

	latest := volumeWith(ranked("na", 1, columnOneA, 2, 5), ranked("nb", 2, columnTwoA, 2, 7), ranked("nc", 3, columnOneB, 1, 3))
	devices := []blkid.DeviceInfo{inSync("a", columnOneA, 2, 2), inSync("b", columnTwoA, 3, 2), inSync("c", columnOneB, 0, 1)}

	observed, _ := buildObservedSnapshot(context.Background(), latest, devices, "ms0", true)
	if got := ranksByNode(observed)["na"]; got != 8 {
		t.Fatalf("diverged member = %d, want 8 (the PHYSICAL column 2's ceiling, +1)", got)
	}
}

// A replaced-state entry that names a live in_sync member is lifted, and
// receives that member's Slot/Column, without gaining a state or a stamp: an
// entry with a rank and no column could not block its column, and observed is
// the sole owner of those fields while intent keeps the state.
func TestBuildObservedSnapshotLiftsReplacedStateEntry(t *testing.T) {
	t.Parallel()

	latest := volumeWith(meshstorv1.MeshStorVolumePartition{
		NodeID: "n1", NVMEoFNamespaceID: 1, PartitionUUID: columnOneA, State: StateDeleting, Column: internalPtrInt(1), Generation: internalPtr64(2),
	})
	devices := []blkid.DeviceInfo{inSync("leaving", columnOneA, 1, 1)}

	observed, liftable := buildObservedSnapshot(context.Background(), latest, devices, "ms0", true)
	if liftable != 1 || len(observed) != 1 {
		t.Fatalf("liftable = %d, entries = %d, want 1/1", liftable, len(observed))
	}
	entry := observed[0]
	if entry.State != "" || entry.UpdatedAt != nil {
		t.Fatalf("replaced-state entry claimed intent fields: %+v", entry)
	}
	if GenerationValue(entry) != 3 {
		t.Fatalf("replaced-state entry rank = %d, want the lift to 3", GenerationValue(entry))
	}
	if entry.Slot == nil || *entry.Slot != 1 || entry.Column == nil || *entry.Column != 1 {
		t.Fatalf("replaced-state entry did not receive its column: slot=%v column=%v", entry.Slot, entry.Column)
	}
}

// A member is ranked only from a reading that carries its whole tuple: an
// in_sync member whose Slot or Column could not be read from the array's sysfs
// (reshape in flight, unreadable attribute) has no column to rank in and is
// not lifted — fail closed rather than mint a rank against a guessed column.
// With no liftable member the snapshot reports 0, the bump's refusal signal.
func TestBuildObservedSnapshotSkipsMembersWithUnreadableGeometry(t *testing.T) {
	t.Parallel()

	latest := volumeWith(ranked("na", 1, columnOneA, 1, 4), ranked("nb", 2, columnOneB, 1, 4))
	devices := []blkid.DeviceInfo{inSync("nocolumn", columnOneA, 1, -1), inSync("noslot", columnOneB, -1, 1)}

	observed, liftable := buildObservedSnapshot(context.Background(), latest, devices, "ms0", true)
	if liftable != 0 {
		t.Fatalf("liftable = %d, want 0 (neither member read back its whole position)", liftable)
	}
	ranks := ranksByNode(observed)
	if ranks["na"] != 4 || ranks["nb"] != 4 {
		t.Fatalf("ranks minted against unreadable geometry: %v, want both unchanged at 4", ranks)
	}
}

// The ceiling is bucketed by the RECORDED Column — the column the kernel placed
// the member in — never by the UUID's intended YY. An entry with no identity or
// no reliable recorded column can neither witness nor block.
func TestColMaxByColumnKeysByRecordedColumn(t *testing.T) {
	t.Parallel()

	partitions := []meshstorv1.MeshStorVolumePartition{
		// Diverged: UUID-YY says column 1, the kernel put it in column 2.
		{NodeID: "node-a", NVMEoFNamespaceID: 1, PartitionUUID: columnOneA, Column: internalPtrInt(2), Generation: internalPtr64(7)},
		{NodeID: "node-a", NVMEoFNamespaceID: 2, PartitionUUID: columnOneB, Column: internalPtrInt(1), Generation: internalPtr64(3)},
		// Never positioned: no recorded column, no rank — contributes nothing anywhere.
		{NodeID: "node-b", NVMEoFNamespaceID: 3, PartitionUUID: columnThreeA},
		// Reap-race zombie: a rank and a column but NO identity. Must neither
		// bucket nor block, or a deleted partition's ghost fences its column.
		{NodeID: "node-b", NVMEoFNamespaceID: 4, Column: internalPtrInt(1), Generation: internalPtr64(99)},
		// Column 0 is not a column the kernel ever reports: unreliable, skipped.
		{NodeID: "node-c", NVMEoFNamespaceID: 5, PartitionUUID: columnOneC, Column: internalPtrInt(0), Generation: internalPtr64(5)},
	}

	colMax := ColMaxByColumn(partitions)
	if colMax[1] != 3 {
		t.Fatalf("colMax[1] = %d, want 3 (zombie 99 and column-0 entry 5 must not bucket; the diverged member's 7 belongs to column 2)", colMax[1])
	}
	if colMax[2] != 7 {
		t.Fatalf("colMax[2] = %d, want 7 (recorded column beats UUID-YY)", colMax[2])
	}
	if len(colMax) != 2 {
		t.Fatalf("entries without identity or a recorded column leaked into colMax: %v", colMax)
	}
}
