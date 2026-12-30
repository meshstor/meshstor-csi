// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package k8s //nolint:testpackage // exercises the unexported demotion snapshot

import (
	"context"
	"maps"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

const (
	demoteUUIDOne = "77777701-aaaa-0000-0000-0000000000d1"
	demoteUUIDTwo = "77777701-bbbb-0000-0000-0000000000d2"
	demoteUUIDCol = "77777702-aaaa-0000-0000-0000000000d3"

	demoteUUIDRebuild = "77777701-cccc-0000-0000-0000000000d4"
)

// held returns a reading of a member held by md0.
func held(partitionUUID string, state string, slot int, column int) blkid.DeviceInfo {
	return blkid.DeviceInfo{Name: "p" + partitionUUID[:8], PartitionUUID: partitionUUID, Holders: []string{"md0"}, MDState: state, Slot: slot, Column: column}
}

func demoteRanksByUUID(observed []meshstorv1.MeshStorVolumePartition, entries []meshstorv1.MeshStorVolumePartition) map[string]int64 {
	ranks := map[string]int64{}
	for index, partition := range observed {
		ranks[entries[index].PartitionUUID] = GenerationValue(partition)
	}

	return ranks
}

func TestBuildDemotionSnapshotLowersAFaultyPartitionBelowTheColumnsLowestInSync(t *testing.T) {
	t.Parallel()

	stamp := metav1.Time{Time: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}
	first, second := ranked("node-a", 1, demoteUUIDOne, 1, 3), ranked("node-b", 1, demoteUUIDTwo, 1, 3)
	first.Slot, second.Slot = internalPtrInt(0), internalPtrInt(1)
	first.UpdatedAt, second.UpdatedAt = &stamp, &stamp
	latest := volumeWith(first, second)
	devices := []blkid.DeviceInfo{held(demoteUUIDOne, "faulty", -1, -1), held(demoteUUIDTwo, "in_sync", 1, 1)}

	observed, lowered := buildDemotionSnapshot(context.Background(), latest, devices, "md0")
	if !lowered {
		t.Fatal("lowered = false, want true")
	}
	ranks := demoteRanksByUUID(observed, latest.Status.Partitions)
	if ranks[demoteUUIDOne] != 2 || ranks[demoteUUIDTwo] != 3 {
		t.Fatalf("ranks = %v, want faulty 2, in-sync 3", ranks)
	}
	for index, partition := range observed {
		want := latest.Status.Partitions[index]
		if *partition.Slot != *want.Slot || *partition.Column != *want.Column {
			t.Fatalf("entry %d: slot/column changed: %+v", index, partition)
		}
	}
	if observed[0].State != StateFaulty || observed[0].UpdatedAt == nil || observed[0].UpdatedAt.Equal(&stamp) {
		t.Fatalf("faulty entry = state %q updatedAt %v, want Faulty with updatedAt moved", observed[0].State, observed[0].UpdatedAt)
	}
	if observed[1].State != StateSynced || !observed[1].UpdatedAt.Equal(&stamp) {
		t.Fatalf("in-sync entry = state %q updatedAt %v, want Synced with updatedAt kept", observed[1].State, observed[1].UpdatedAt)
	}
}

func TestBuildDemotionSnapshotMarksAFaultyPartitionWhoseRankIsAlreadyLower(t *testing.T) {
	t.Parallel()

	latest := volumeWith(ranked("node-a", 1, demoteUUIDOne, 1, 1), ranked("node-b", 1, demoteUUIDTwo, 1, 5))
	devices := []blkid.DeviceInfo{held(demoteUUIDOne, "faulty", -1, -1), held(demoteUUIDTwo, "in_sync", 1, 1)}

	observed, changed := buildDemotionSnapshot(context.Background(), latest, devices, "md0")
	if !changed {
		t.Fatal("changed = false, want true (the faulty partition's state)")
	}
	if GenerationValue(observed[0]) != 1 || observed[0].State != StateFaulty {
		t.Fatalf("faulty entry = generation %d state %q, want 1 and Faulty", GenerationValue(observed[0]), observed[0].State)
	}
}

func TestBuildDemotionSnapshotMarksAStaleFaultyInSyncPartitionSynced(t *testing.T) {
	t.Parallel()

	stale := ranked("node-b", 1, demoteUUIDTwo, 1, 3)
	stale.State = StateFaulty
	stale.UpdatedAt = &metav1.Time{Time: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}
	latest := volumeWith(ranked("node-a", 1, demoteUUIDOne, 1, 3), stale)
	devices := []blkid.DeviceInfo{held(demoteUUIDOne, "faulty", -1, -1), held(demoteUUIDTwo, "in_sync", 1, 1)}

	observed, changed := buildDemotionSnapshot(context.Background(), latest, devices, "md0")
	if !changed {
		t.Fatal("changed = false, want true")
	}
	inSync := observed[1]
	if inSync.State != StateSynced || inSync.UpdatedAt.Equal(stale.UpdatedAt) || GenerationValue(inSync) != 3 {
		t.Fatalf("in-sync entry = state %q updatedAt %v generation %d, want Synced, moved, 3", inSync.State, inSync.UpdatedAt, GenerationValue(inSync))
	}
	if observed[0].State != StateFaulty || GenerationValue(observed[0]) != 2 {
		t.Fatalf("faulty entry = state %q generation %d, want Faulty and 2", observed[0].State, GenerationValue(observed[0]))
	}
}

func TestBuildDemotionSnapshotKeepsTheStateOfARebuildingPartition(t *testing.T) {
	t.Parallel()

	rebuilding := ranked("node-c", 1, demoteUUIDRebuild, 1, 4)
	rebuilding.State = StateSyncing
	latest := volumeWith(ranked("node-b", 1, demoteUUIDTwo, 1, 4), rebuilding)
	devices := []blkid.DeviceInfo{held(demoteUUIDTwo, "in_sync", 1, 1), held(demoteUUIDRebuild, "spare", 0, 1)}

	observed, changed := buildDemotionSnapshot(context.Background(), latest, devices, "md0")
	if !changed {
		t.Fatal("changed = false, want true (the rebuilding partition's rank)")
	}
	if observed[1].State != StateSyncing || GenerationValue(observed[1]) != 3 {
		t.Fatalf("rebuilding entry = state %q generation %d, want Syncing and 3", observed[1].State, GenerationValue(observed[1]))
	}
}

func TestBuildDemotionSnapshotWritesNothingWhenTheColumnsInSyncPartitionCannotBeNamed(t *testing.T) {
	t.Parallel()

	latest := volumeWith(ranked("node-a", 1, demoteUUIDOne, 1, 3), ranked("node-b", 1, demoteUUIDTwo, 1, 3))
	devices := []blkid.DeviceInfo{held(demoteUUIDOne, "faulty", -1, -1)}

	observed, changed := buildDemotionSnapshot(context.Background(), latest, devices, "md0")
	if changed {
		t.Fatal("changed = true, want false (no in-sync partition of the column can be named)")
	}
	if observed[0].State != StateSynced || GenerationValue(observed[0]) != 3 {
		t.Fatalf("faulty entry = state %q generation %d, want Synced and 3 unchanged", observed[0].State, GenerationValue(observed[0]))
	}
}

func TestBuildDemotionSnapshotUsesTheRecordedColumnWhenTheSlotReadsNone(t *testing.T) {
	t.Parallel()

	latest := volumeWith(
		ranked("node-a", 1, demoteUUIDOne, 1, 5),
		ranked("node-a", 2, demoteUUIDCol, 2, 9),
		ranked("node-b", 2, demoteUUIDTwo, 2, 9),
	)
	devices := []blkid.DeviceInfo{
		held(demoteUUIDOne, "in_sync", 0, 1), held(demoteUUIDCol, "in_sync", 1, 2), held(demoteUUIDTwo, "faulty", -1, -1),
	}

	observed, lowered := buildDemotionSnapshot(context.Background(), latest, devices, "md0")
	if !lowered {
		t.Fatal("lowered = false, want true")
	}
	if got := demoteRanksByUUID(observed, latest.Status.Partitions)[demoteUUIDTwo]; got != 8 {
		t.Fatalf("faulty column-2 partition = %d, want 8", got)
	}
}

func TestBuildDemotionSnapshotNeverRaisesARank(t *testing.T) {
	t.Parallel()

	failed := ranked("node-a", 1, demoteUUIDOne, 1, 1)
	failed.State = StateFaulty
	latest := volumeWith(failed, ranked("node-b", 1, demoteUUIDTwo, 1, 5))
	devices := []blkid.DeviceInfo{held(demoteUUIDOne, "faulty", -1, -1), held(demoteUUIDTwo, "in_sync", 1, 1)}

	observed, changed := buildDemotionSnapshot(context.Background(), latest, devices, "md0")
	if changed {
		t.Fatal("changed = true, want false")
	}
	if got := demoteRanksByUUID(observed, latest.Status.Partitions)[demoteUUIDOne]; got != 1 {
		t.Fatalf("faulty partition = %d, want unchanged 1", got)
	}
}

// A partition rebuilt since the last stats call is still at rank 0. A partition
// that failed before it goes below it: at equal ranks either could start the volume alone.
func TestBuildDemotionSnapshotLowersAFaultyPartitionBelowAFreshOne(t *testing.T) {
	t.Parallel()

	fresh := ranked("node-b", 1, demoteUUIDTwo, 1, 0)
	fresh.Generation = nil
	latest := volumeWith(ranked("node-a", 1, demoteUUIDOne, 1, 3), fresh)
	devices := []blkid.DeviceInfo{held(demoteUUIDOne, "faulty", -1, -1), held(demoteUUIDTwo, "in_sync", 1, 1)}

	observed, lowered := buildDemotionSnapshot(context.Background(), latest, devices, "md0")
	if !lowered {
		t.Fatal("lowered = false, want true")
	}
	ranks := demoteRanksByUUID(observed, latest.Status.Partitions)
	if ranks[demoteUUIDOne] != -1 || ranks[demoteUUIDTwo] != 0 {
		t.Fatalf("ranks = %v, want faulty -1, in-sync 0", ranks)
	}
}

// A rank counts only in a recorded column, and a partition rebuilt between two
// stats calls has none yet: the demotion records it for the in-sync partition.
func TestBuildDemotionSnapshotRecordsAMissingColumn(t *testing.T) {
	t.Parallel()

	for _, state := range []string{StateCreated, StateWantReplacement} {
		t.Run(state, func(t *testing.T) {
			t.Parallel()

			fresh := ranked("node-b", 2, demoteUUIDTwo, 2, 0)
			fresh.State, fresh.Column = state, nil
			latest := volumeWith(fresh, ranked("node-a", 2, demoteUUIDCol, 2, 3))
			devices := []blkid.DeviceInfo{held(demoteUUIDTwo, "in_sync", 3, 2), held(demoteUUIDCol, "faulty", -1, -1)}

			observed, _ := buildDemotionSnapshot(context.Background(), latest, devices, "md0")
			for _, partition := range observed {
				if partition.NodeID != "node-b" {
					continue
				}
				if partition.Slot == nil || *partition.Slot != 3 || partition.Column == nil || *partition.Column != 2 || GenerationValue(partition) != 0 {
					t.Fatalf("in-sync entry = slot %v column %v generation %d, want 3, 2, 0", partition.Slot, partition.Column, GenerationValue(partition))
				}

				return
			}
			t.Fatal("the in-sync partition has no entry in the snapshot")
		})
	}
}

// With no rank and no state left to write, the missing column alone is a change.
func TestBuildDemotionSnapshotWritesAMissingColumnAlone(t *testing.T) {
	t.Parallel()

	fresh := ranked("node-b", 1, demoteUUIDTwo, 1, 0)
	fresh.Column = nil
	devices := []blkid.DeviceInfo{held(demoteUUIDTwo, "in_sync", 1, 1)}

	_, changed := buildDemotionSnapshot(context.Background(), volumeWith(fresh), devices, "md0")
	if !changed {
		t.Fatal("changed = false, want true (the in-sync partition's column)")
	}
}

// A recorded column stays: the partition's rank was given in that column.
func TestBuildDemotionSnapshotKeepsARecordedColumn(t *testing.T) {
	t.Parallel()

	latest := volumeWith(ranked("node-b", 1, demoteUUIDTwo, 1, 3))
	devices := []blkid.DeviceInfo{held(demoteUUIDTwo, "in_sync", 2, 2)}

	observed, changed := buildDemotionSnapshot(context.Background(), latest, devices, "md0")
	if changed || *observed[0].Column != 1 {
		t.Fatalf("changed = %v, column = %d; want false and the recorded 1", changed, *observed[0].Column)
	}
}

func TestBuildDemotionSnapshotLowersNothingInAColumnWithoutAnInSyncPartition(t *testing.T) {
	t.Parallel()

	latest := volumeWith(
		ranked("node-a", 1, demoteUUIDOne, 1, 3),
		ranked("node-b", 1, demoteUUIDTwo, 1, 3),
		ranked("node-a", 2, demoteUUIDCol, 2, 7),
	)
	devices := []blkid.DeviceInfo{
		held(demoteUUIDOne, "faulty", -1, -1), held(demoteUUIDTwo, "in_sync", 1, 1), held(demoteUUIDCol, "spare", 2, 2),
	}

	observed, lowered := buildDemotionSnapshot(context.Background(), latest, devices, "md0")
	if !lowered {
		t.Fatal("lowered = false, want true (column 1 has a faulty entry)")
	}
	ranks := demoteRanksByUUID(observed, latest.Status.Partitions)
	if ranks[demoteUUIDOne] != 2 || ranks[demoteUUIDCol] != 7 {
		t.Fatalf("ranks = %v, want column 1 lowered to 2 and column 2 unchanged at 7", ranks)
	}
	if observed[0].State != StateFaulty || observed[2].State != StateSynced {
		t.Fatalf("states = %q, %q; want column 1's faulty entry Faulty and column 2's entry unchanged", observed[0].State, observed[2].State)
	}
}

// node-c's partition left the md array before node-a's failed, so node-a's was
// ranked above it. node-b's is the last in sync and may be ranked below both
// when it was rebuilt since the last stats call. Lowering node-a's alone would
// leave node-c's, the oldest, at the top.
//
//nolint:funlen // one table, a case per reading
func TestBuildDemotionSnapshotLowersAnOlderPartitionOutsideTheMDArray(t *testing.T) {
	t.Parallel()

	failed, inSyncOne := held(demoteUUIDOne, "faulty", -1, -1), held(demoteUUIDTwo, "in_sync", 1, 1)
	for _, tt := range []struct {
		name    string
		ranks   []int64 // node-a, node-b, node-c
		stateC  string
		devices []blkid.DeviceInfo
		want    []int64
	}{
		{"node-b was rebuilt after a drop", []int64{8, 4, 6}, StateMissing, []blkid.DeviceInfo{failed, inSyncOne}, []int64{3, 4, 1}},
		{"node-b is new", []int64{6, 0, 4}, StateMissing, []blkid.DeviceInfo{failed, inSyncOne}, []int64{-1, 0, -3}},
		{"node-b is new, node-c is on its way out", []int64{6, 0, 4}, StateDeleting, []blkid.DeviceInfo{failed, inSyncOne}, []int64{-1, 0, -3}},
		{"node-c was never seen in sync", []int64{6, 0, 4}, StateCreated, []blkid.DeviceInfo{failed, inSyncOne}, []int64{-1, 0, -3}},
		{"ranks below zero after an earlier break", []int64{0, -4, -2}, StateMissing, []blkid.DeviceInfo{failed, inSyncOne}, []int64{-5, -4, -7}},
		{"already below the last in sync", []int64{8, 9, 6}, StateMissing, []blkid.DeviceInfo{failed, inSyncOne}, []int64{8, 9, 6}},
		{"level with the failed one: not known to be older", []int64{6, 6, 6}, StateMissing, []blkid.DeviceInfo{failed, inSyncOne}, []int64{5, 6, 6}},
		{"above the failed one", []int64{6, 4, 7}, StateMissing, []blkid.DeviceInfo{failed, inSyncOne}, []int64{3, 4, 7}},
		{"the failed one cannot be named", []int64{8, 4, 6}, StateMissing, []blkid.DeviceInfo{inSyncOne}, []int64{8, 4, 6}},
		{"the last in sync cannot be named", []int64{8, 4, 6}, StateMissing, []blkid.DeviceInfo{failed}, []int64{8, 4, 6}},
		{"nothing failed, node-c was lowered before", []int64{8, 0, -3}, StateMissing, []blkid.DeviceInfo{inSyncOne}, []int64{8, 0, -3}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			partitions := []meshstorv1.MeshStorVolumePartition{
				ranked("node-a", 1, demoteUUIDOne, 1, tt.ranks[0]), ranked("node-b", 1, demoteUUIDTwo, 1, tt.ranks[1]), ranked("node-c", 1, demoteUUIDRebuild, 1, tt.ranks[2]),
			}
			partitions[2].State = tt.stateC
			// The second pass reads what the first one wrote and changes nothing.
			for pass := 1; pass <= 2; pass++ {
				observed, changed := buildDemotionSnapshot(context.Background(), volumeWith(partitions...), tt.devices, "md0")
				for index, partition := range observed {
					if GenerationValue(partition) != tt.want[index] {
						t.Fatalf("pass %d: rank of %s = %d, want %d", pass, partition.NodeID, GenerationValue(partition), tt.want[index])
					}
					partitions[index].Generation = partition.Generation
					if partition.State != "" { // an entry on its way out is written without its state
						partitions[index].State = partition.State
					}
				}
				if pass == 2 && changed {
					t.Fatal("pass 2: changed = true, want false")
				}
			}
			if partitions[2].State != tt.stateC || *partitions[2].Column != 1 {
				t.Fatalf("node-c's entry = state %q column %d, want %q and 1", partitions[2].State, *partitions[2].Column, tt.stateC)
			}
		})
	}
}

// Of two failed partitions the higher one tells which others are older: node-c's
// lacks writes that node-a's had, whatever node-d's is ranked.
func TestBuildDemotionSnapshotComparesWithTheHighestFailedPartition(t *testing.T) {
	t.Parallel()

	latest := volumeWith(
		ranked("node-a", 1, demoteUUIDOne, 1, 8), ranked("node-b", 1, demoteUUIDTwo, 1, 4),
		ranked("node-c", 1, demoteUUIDRebuild, 1, 6), ranked("node-d", 1, demoteUUIDCol, 1, 5),
	)
	devices := []blkid.DeviceInfo{held(demoteUUIDOne, "faulty", -1, -1), held(demoteUUIDTwo, "in_sync", 1, 1), held(demoteUUIDCol, "faulty", -1, -1)}

	observed, _ := buildDemotionSnapshot(context.Background(), latest, devices, "md0")
	want := map[string]int64{demoteUUIDOne: 3, demoteUUIDTwo: 4, demoteUUIDRebuild: 1, demoteUUIDCol: 3}
	if got := demoteRanksByUUID(observed, latest.Status.Partitions); !maps.Equal(got, want) {
		t.Fatalf("ranks = %v, want %v", got, want)
	}
}

// Ranks are compared inside a column only.
func TestBuildDemotionSnapshotLeavesOlderPartitionsOfOtherColumnsAlone(t *testing.T) {
	t.Parallel()

	const inSyncColumnTwo, outsideColumnTwo = "77777702-bbbb-0000-0000-0000000000d6", "77777702-cccc-0000-0000-0000000000d7"
	latest := volumeWith(
		ranked("node-a", 1, demoteUUIDOne, 1, 8), ranked("node-b", 1, demoteUUIDTwo, 1, 4), ranked("node-c", 1, demoteUUIDRebuild, 1, 6),
		ranked("node-a", 2, demoteUUIDCol, 2, 8), ranked("node-b", 2, inSyncColumnTwo, 2, 4), ranked("node-c", 2, outsideColumnTwo, 2, 6),
	)
	devices := []blkid.DeviceInfo{
		held(demoteUUIDOne, "faulty", -1, -1), held(demoteUUIDTwo, "in_sync", 1, 1),
		held(demoteUUIDCol, "in_sync", 2, 2), held(inSyncColumnTwo, "in_sync", 3, 2),
	}

	observed, _ := buildDemotionSnapshot(context.Background(), latest, devices, "md0")
	want := map[string]int64{demoteUUIDOne: 3, demoteUUIDTwo: 4, demoteUUIDRebuild: 1, demoteUUIDCol: 8, inSyncColumnTwo: 4, outsideColumnTwo: 6}
	if got := demoteRanksByUUID(observed, latest.Status.Partitions); !maps.Equal(got, want) {
		t.Fatalf("ranks = %v, want %v", got, want)
	}
}

// A partition that left the md array before any rank write saw it in one has
// rank 0 and no column. The gate takes it for the newest where the last one in
// sync is at 0 too, so it goes below the last ones in sync of every column.
func TestBuildDemotionSnapshotLowersAPartitionWithoutAColumn(t *testing.T) {
	t.Parallel()

	const lastOfColumnTwo = "77777702-bbbb-0000-0000-0000000000d6"
	failed, outside, request := ranked("node-a", 1, demoteUUIDOne, 1, 0), ranked("node-p", 1, demoteUUIDRebuild, 1, 0), ranked("node-q", 1, "", 1, 0)
	failed.State, outside.State, request.State = StateCreated, StateMissing, StateRequested
	failed.Column, outside.Column, request.Column, request.Generation = nil, nil, nil, nil
	inSyncOne, inSyncTwo := held(demoteUUIDTwo, "in_sync", 1, 1), held(lastOfColumnTwo, "in_sync", 3, 2)
	for _, tt := range []struct {
		name    string
		devices []blkid.DeviceInfo
		rankTwo int64 // of the last one in sync of column 2
		want    int64 // the rank of both
	}{
		{"the last ones in sync are known", []blkid.DeviceInfo{held(demoteUUIDOne, "faulty", -1, -1), inSyncOne, inSyncTwo}, 5, -1},
		{"column 1's cannot be named: it may be either of them", []blkid.DeviceInfo{held(demoteUUIDOne, "faulty", -1, -1), inSyncTwo}, 0, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			latest := volumeWith(failed, outside, request, ranked("node-b", 1, demoteUUIDTwo, 1, 0), ranked("node-b", 2, lastOfColumnTwo, 2, tt.rankTwo))
			latest.Spec.StripeWidth = 2
			observed, _ := buildDemotionSnapshot(context.Background(), latest, tt.devices, "md0")
			for index, state := range []string{StateCreated, StateMissing} {
				entry := observed[index]
				if GenerationValue(entry) != tt.want || entry.State != state || entry.Slot != nil || entry.Column != nil {
					t.Fatalf("%s = rank %d state %q slot %v column %v, want %d, %q and neither", entry.NodeID, GenerationValue(entry), entry.State, entry.Slot, entry.Column, tt.want, state)
				}
			}
			if observed[2].Generation != nil {
				t.Fatalf("the request = rank %d, want none: it has no partition yet", *observed[2].Generation)
			}
		})
	}
}

// A failed partition reads no slot in the md array: its missing column stays missing.
func TestBuildDemotionSnapshotRecordsNoColumnForAFailedPartition(t *testing.T) {
	t.Parallel()

	failed, fresh := ranked("node-a", 1, demoteUUIDOne, 1, 0), ranked("node-b", 1, demoteUUIDTwo, 1, 0)
	failed.Column, fresh.Column = nil, nil
	devices := []blkid.DeviceInfo{held(demoteUUIDOne, "faulty", -1, -1), held(demoteUUIDTwo, "in_sync", 1, 1)}

	observed, _ := buildDemotionSnapshot(context.Background(), volumeWith(failed, fresh), devices, "md0")
	if observed[0].Slot != nil || observed[0].Column != nil {
		t.Fatalf("failed entry = slot %v column %v, want neither", observed[0].Slot, observed[0].Column)
	}
	if observed[1].Column == nil || *observed[1].Column != 1 {
		t.Fatalf("in-sync entry column = %v, want 1", observed[1].Column)
	}
}

func TestBuildDemotionSnapshotLeavesPartitionsOutsideTheMDArrayAlone(t *testing.T) {
	t.Parallel()

	latest := volumeWith(
		ranked("node-a", 1, demoteUUIDOne, 1, 3),
		ranked("node-b", 1, demoteUUIDTwo, 1, 3),
		ranked("node-c", 1, demoteUUIDCol, 1, 3),
	)
	foreign := held(demoteUUIDTwo, "faulty", -1, -1)
	foreign.Holders = []string{"md1"}
	devices := []blkid.DeviceInfo{held(demoteUUIDOne, "in_sync", 0, 1), foreign}

	observed, lowered := buildDemotionSnapshot(context.Background(), latest, devices, "md0")
	if lowered {
		t.Fatal("lowered = true, want false (no partition of this md array failed, so nothing says that the others are older)")
	}
	for uuid, rank := range demoteRanksByUUID(observed, latest.Status.Partitions) {
		if rank != 3 {
			t.Fatalf("%s = %d, want unchanged 3", uuid, rank)
		}
	}
}

func TestBuildDemotionSnapshotLowersAReplacedStateEntryAsGenerationOnly(t *testing.T) {
	t.Parallel()

	const replacedNode = "node-a"
	replaced := ranked(replacedNode, 1, demoteUUIDOne, 1, 3)
	replaced.State = StateWantReplacement
	replaced.Slot = internalPtrInt(0)
	replaced.UpdatedAt = &metav1.Time{Time: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}
	latest := volumeWith(replaced, ranked("node-b", 1, demoteUUIDTwo, 1, 3))
	devices := []blkid.DeviceInfo{held(demoteUUIDOne, "faulty", -1, -1), held(demoteUUIDTwo, "in_sync", 1, 1)}

	observed, lowered := buildDemotionSnapshot(context.Background(), latest, devices, "md0")
	if !lowered {
		t.Fatal("lowered = false, want true")
	}
	var entry meshstorv1.MeshStorVolumePartition
	for _, partition := range observed {
		if partition.NodeID == replacedNode {
			entry = partition
		}
	}
	if entry.State != "" || entry.UpdatedAt != nil {
		t.Fatalf("replaced-state entry carries state %q / updatedAt %v, want generation-only", entry.State, entry.UpdatedAt)
	}
	if *entry.Slot != 0 || *entry.Column != 1 || GenerationValue(entry) != 2 {
		t.Fatalf("replaced-state entry = slot %v column %v generation %d, want 0, 1, 2", *entry.Slot, *entry.Column, GenerationValue(entry))
	}
}
