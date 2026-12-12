// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume_test

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/agiledragon/gomonkey/v2"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/mdraid"
	"github.com/meshstor/meshstor-csi/internal/volume"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

// The third node's partitions of the forced start tests, a partition that held
// a slot of column 1 before the one that holds it now, and the partitions of a
// third column.
const (
	columnOneThird    = "nvme2c0n1p1"
	columnTwoThird    = "nvme2c0n2p1"
	columnOneOld      = "nvme3c0n1p1"
	columnThreeLocal  = "nvme0n3p1"
	columnThreeRemote = "nvme1c0n3p1"
	topRank           = int64(3)
	lowerRank         = int64(2)
)

// What mdadm answers when md does not start the md array, what it answers when
// it cannot raise an events counter, and a superblock read that fails.
var (
	errRefusedStart = errors.New("mdadm assemble failed: mdadm: failed to RUN_ARRAY /dev/md101: Input/output error")
	errForcedStart  = errors.New("mdadm assemble failed: mdadm: Could not re-write superblock")
	errUnreadable   = errors.New("examine: transport error")
)

// tableReading is a complete member in the slot whose superblock shows
// arrayState, in an md array of stripeWidth columns.
func tableReading(slot, events int, arrayState string, stripeWidth int) blkid.MDSuperblock {
	return blkid.MDSuperblock{
		Events: events, Role: fmt.Sprintf("Active device %d", slot), ArrayState: arrayState,
		RaidDisks: len(arrayState), Copies: len(arrayState) / stripeWidth, FeatureMap: 0x1,
	}
}

// patchRefusedStarts makes the fixture's mdadm --assemble answer as md does:
// without --force the md array does not start when a column of the volume has
// no member within one event of the newest member handed over.
func patchRefusedStarts(t *testing.T, volumeCR *meshstorv1.MeshStorVolume, readings map[string]blkid.MDSuperblock) *rankedFixture {
	t.Helper()
	fixture := patchRankedAssembly(t, volumeCR, readings)
	stripeWidth := volumeCR.Spec.StripeWidth
	_, _, raidDisks, err := mdraid.DetermineRAIDLevel(volumeCR.Spec.ReplicaCount, stripeWidth)
	if err != nil {
		t.Fatalf("DetermineRAIDLevel() returned error: %v", err)
	}
	patches := gomonkey.ApplyFunc(mdraid.Assemble, func(_ context.Context, mdDeviceName string, partitionPaths []string, force bool) error {
		fixture.calls = append(fixture.calls, assembleCall{mdDeviceName: mdDeviceName, paths: slices.Clone(partitionPaths), force: force})
		newest := 0
		for _, path := range partitionPaths {
			newest = max(newest, readings[strings.TrimPrefix(path, "/dev/")].Events)
		}
		started := make(map[int]bool, stripeWidth)
		for _, path := range partitionPaths {
			reading := readings[strings.TrimPrefix(path, "/dev/")]
			column := reading.GetSuperblockColumn(raidDisks, raidDisks/stripeWidth)
			if column != blkid.ColumnNone && reading.Events >= newest-1 {
				started[column] = true
			}
		}
		if force || len(started) == stripeWidth {
			return nil
		}

		return errRefusedStart
	})
	t.Cleanup(patches.Reset)

	return fixture
}

// startCase is one state the md array stopped in: the msvol entries, the
// superblocks at hand, the partitions handed to the assembly in order, and the
// partitions mdadm is expected to get.
type startCase struct {
	name         string
	replicaCount int
	stripeWidth  int
	entries      []meshstorv1.MeshStorVolumePartition
	readings     map[string]blkid.MDSuperblock
	atHand       []string
	started      []string
}

// topRanked are entries of the partitions at their column's top rank: the
// first half of the names in column 1, the second in column 2.
func topRanked(partitionNames ...string) []meshstorv1.MeshStorVolumePartition {
	entries := make([]meshstorv1.MeshStorVolumePartition, 0, len(partitionNames))
	for index, partitionName := range partitionNames {
		entries = append(entries, rankedEntry(partitionName, 1+2*index/len(partitionNames), topRank)) //nolint:mnd // two columns
	}

	return entries
}

// A stall on node-B (the remote node) while the local partition of column 1
// was being rebuilt: md failed the remote partition of column 2 and went on
// writing the local one's superblock, but never failed the remote partition of
// column 1, its last complete one.
func stalledLastCompletePartition() startCase {
	halfRebuilt := tableReading(0, 9, "AAA.", 2)
	halfRebuilt.RecoveryOffset, halfRebuilt.FeatureMap = true, featureFirstRebuild

	return startCase{
		name: "rc2 stall on the last complete partition of column 1", replicaCount: 2,
		entries: []meshstorv1.MeshStorVolumePartition{
			rankedEntry(columnOneLocal, 1, lowerRank), rankedEntry(columnOneRemote, 1, topRank),
			rankedEntry(columnTwoLocal, 2, topRank), rankedEntry(columnTwoRemote, 2, topRank),
		},
		readings: map[string]blkid.MDSuperblock{
			columnOneLocal: halfRebuilt, columnOneRemote: tableReading(1, 3, "AAAA", 2),
			columnTwoLocal: tableReading(2, 14, ".AA.", 2), columnTwoRemote: tableReading(3, 3, "AAAA", 2),
		},
		atHand:  []string{columnOneLocal, columnOneRemote, columnTwoLocal, columnTwoRemote},
		started: []string{columnOneRemote, columnTwoLocal},
	}
}

// The same stall at replicaCount 3, after the third node failed earlier: its
// partitions read failed in the newest superblock although the msvol still
// ranks them with the others.
func stalledLastCompletePartitionOfThree() startCase {
	halfRebuilt := tableReading(0, 15, "AA.AA.", 2)
	halfRebuilt.RecoveryOffset, halfRebuilt.FeatureMap = true, featureFirstRebuild

	return startCase{
		name: "rc3 stall on the last complete partition of column 1", replicaCount: 3,
		entries: []meshstorv1.MeshStorVolumePartition{
			rankedEntry(columnOneLocal, 1, lowerRank), rankedEntry(columnOneRemote, 1, topRank), rankedEntry(columnOneThird, 1, topRank),
			rankedEntry(columnTwoLocal, 2, topRank), rankedEntry(columnTwoRemote, 2, topRank), rankedEntry(columnTwoThird, 2, topRank),
		},
		readings: map[string]blkid.MDSuperblock{
			columnOneLocal: halfRebuilt, columnOneRemote: tableReading(1, 10, "AA.AA.", 2), columnOneThird: tableReading(2, 1, ".AAAAA", 2),
			columnTwoLocal: tableReading(3, 20, ".A.A..", 2), columnTwoRemote: tableReading(4, 10, "AA.AA.", 2), columnTwoThird: tableReading(5, 1, ".AAAAA", 2),
		},
		atHand:  []string{columnOneLocal, columnOneRemote, columnOneThird, columnTwoLocal, columnTwoRemote, columnTwoThird},
		started: []string{columnOneRemote, columnTwoLocal},
	}
}

// Two of three columns down to their remote partition, whose drives fault one
// after the other; md then fails the remote partition of column 3.
func twoColumnsStoppedEarly() startCase {
	column := func(partitionName string, column int) meshstorv1.MeshStorVolumePartition {
		return rankedEntry(partitionName, column, topRank)
	}

	return startCase{
		name: "rc2 two of three columns stopped early", replicaCount: 2, stripeWidth: 3,
		entries: []meshstorv1.MeshStorVolumePartition{
			column(columnOneRemote, 1), column(columnTwoRemote, 2), column(columnThreeLocal, 3), column(columnThreeRemote, 3), //nolint:mnd // the third column
		},
		readings: map[string]blkid.MDSuperblock{
			columnOneRemote: tableReading(1, 3, ".A.AAA", 3), columnTwoRemote: tableReading(3, 5, ".A.AAA", 3),
			columnThreeLocal: tableReading(4, 14, ".A.AA.", 3), columnThreeRemote: tableReading(5, 6, ".A.AAA", 3),
		},
		atHand:  []string{columnOneRemote, columnTwoRemote, columnThreeLocal, columnThreeRemote},
		started: []string{columnOneRemote, columnTwoRemote, columnThreeLocal},
	}
}

// columnsStoppedApart are the states in which a column stopped two or more
// events before the newest superblock and one partition at hand is proven to
// hold every write the column acknowledged.
//
//nolint:funlen // one state per entry
func columnsStoppedApart() []startCase {
	raisedFirst := twoColumnsStoppedEarly()
	raisedFirst.name = "rc2 two of three columns stopped early, after mdadm raised one and was killed"
	raisedFirst.readings[columnTwoRemote] = tableReading(3, 14, ".A.AA.", 3)
	raisedByAnother := twoColumnsStoppedEarly()
	raisedByAnother.name = "rc2 two of three columns stopped early, after another mdadm raised one and was killed"
	raisedByAnother.readings[columnTwoRemote] = tableReading(3, 14, ".A.AAA", 3)

	return []startCase{
		stalledLastCompletePartition(),
		stalledLastCompletePartitionOfThree(),
		twoColumnsStoppedEarly(),
		raisedFirst,
		raisedByAnother,
		{
			// One drive's passing fault: each partition is its column's last.
			name: "rc1 passing fault on the partition of column 2", replicaCount: 1,
			entries: topRanked(columnOneLocal, columnTwoLocal),
			readings: map[string]blkid.MDSuperblock{
				columnOneLocal: tableReading(0, 4, "A.A.", 2), columnTwoLocal: tableReading(2, 2, "A.A.", 2),
			},
			atHand:  []string{columnOneLocal, columnTwoLocal},
			started: []string{columnOneLocal, columnTwoLocal},
		},
		{
			// The remote partition of column 1 failed, then the local one: both
			// stand at the same events and rank, and only the local one, which md
			// never failed, holds the last writes.
			name: "rc2 both partitions of column 1 failed one after the other", replicaCount: 2,
			entries: topRanked(columnOneLocal, columnOneRemote, columnTwoLocal, columnTwoRemote),
			readings: map[string]blkid.MDSuperblock{
				columnOneLocal: tableReading(0, 1, "AAAA", 2), columnOneRemote: tableReading(1, 1, "AAAA", 2),
				columnTwoLocal: tableReading(2, 5, "A.AA", 2), columnTwoRemote: tableReading(3, 5, "A.AA", 2),
			},
			atHand:  []string{columnOneLocal, columnOneRemote, columnTwoLocal, columnTwoRemote},
			started: []string{columnOneLocal, columnTwoLocal, columnTwoRemote},
		},
		{
			name: "rc3 all partitions of column 1 failed one after the other", replicaCount: 3,
			entries: topRanked(columnOneLocal, columnOneRemote, columnOneThird, columnTwoLocal, columnTwoRemote, columnTwoThird),
			readings: map[string]blkid.MDSuperblock{
				columnOneLocal: tableReading(0, 1, "AAAAAA", 2), columnOneRemote: tableReading(1, 1, "AAAAAA", 2), columnOneThird: tableReading(2, 1, "AAAAAA", 2),
				columnTwoLocal: tableReading(3, 5, "A..AAA", 2), columnTwoRemote: tableReading(4, 5, "A..AAA", 2), columnTwoThird: tableReading(5, 5, "A..AAA", 2),
			},
			atHand:  []string{columnOneLocal, columnOneRemote, columnOneThird, columnTwoLocal, columnTwoRemote, columnTwoThird},
			started: []string{columnOneLocal, columnTwoLocal, columnTwoRemote, columnTwoThird},
		},
		{
			// A partition that failed long ago is still at hand beside the one
			// seated in its slot since: the newer of the two is the column's last.
			name: "rc2 an earlier holder of the slot beside the column's last partition", replicaCount: 2,
			entries: []meshstorv1.MeshStorVolumePartition{
				rankedEntry(columnOneOld, 1, lowerRank), rankedEntry(columnOneLocal, 1, topRank),
				rankedEntry(columnTwoLocal, 2, topRank), rankedEntry(columnTwoRemote, 2, topRank),
			},
			readings: map[string]blkid.MDSuperblock{
				columnOneOld: tableReading(0, 2, "AAAA", 2), columnOneLocal: tableReading(0, 8, "A.AA", 2),
				columnTwoLocal: tableReading(2, 20, "A.AA", 2), columnTwoRemote: tableReading(3, 20, "A.AA", 2),
			},
			atHand:  []string{columnOneOld, columnOneLocal, columnTwoLocal, columnTwoRemote},
			started: []string{columnOneLocal, columnTwoLocal, columnTwoRemote},
		},
		{
			name: "rc1 an earlier holder of the slot beside the column's last partition", replicaCount: 1,
			entries: []meshstorv1.MeshStorVolumePartition{
				rankedEntry(columnOneOld, 1, lowerRank), rankedEntry(columnOneLocal, 1, topRank), rankedEntry(columnTwoLocal, 2, topRank),
			},
			readings: map[string]blkid.MDSuperblock{
				columnOneOld: tableReading(0, 2, "A.A.", 2), columnOneLocal: tableReading(0, 8, "A.A.", 2), columnTwoLocal: tableReading(2, 20, "A.A.", 2),
			},
			atHand:  []string{columnOneOld, columnOneLocal, columnTwoLocal},
			started: []string{columnOneLocal, columnTwoLocal},
		},
		{
			// The remote partition of column 2 failed long ago, at the events the
			// one of column 1 stopped at, and the newest superblock shows its slot
			// active for the partition seated there since. mdadm would raise both.
			name: "rc2 an earlier holder of a slot in the column that did not stop", replicaCount: 2,
			entries: []meshstorv1.MeshStorVolumePartition{
				rankedEntry(columnOneRemote, 1, topRank), rankedEntry(columnTwoLocal, 2, topRank), rankedEntry(columnTwoRemote, 2, lowerRank),
			},
			readings: map[string]blkid.MDSuperblock{
				columnOneRemote: tableReading(1, 10, ".AAA", 2),
				columnTwoLocal:  tableReading(2, 20, ".AAA", 2), columnTwoRemote: tableReading(3, 10, ".AAA", 2),
			},
			atHand:  []string{columnOneRemote, columnTwoLocal, columnTwoRemote},
			started: []string{columnOneRemote, columnTwoLocal},
		},
		{
			// md failed the remote partition of column 2 in its last superblock
			// write: one event behind, it lacks the writes that followed.
			name: "rc2 a partition one event behind that the newest superblock shows failed", replicaCount: 2,
			entries: topRanked(columnOneLocal, columnOneRemote, columnTwoLocal, columnTwoRemote)[1:],
			readings: map[string]blkid.MDSuperblock{
				columnOneRemote: tableReading(1, 10, ".AAA", 2),
				columnTwoLocal:  tableReading(2, 20, ".AA.", 2), columnTwoRemote: tableReading(3, 19, ".AAA", 2),
			},
			atHand:  []string{columnOneRemote, columnTwoLocal, columnTwoRemote},
			started: []string{columnOneRemote, columnTwoLocal},
		},
		{
			// The remote partition of column 2 only missed the last superblock
			// write: it stays, as in a plain start.
			name: "rc2 a partition one event behind that the newest superblock shows active", replicaCount: 2,
			entries: topRanked(columnOneLocal, columnOneRemote, columnTwoLocal, columnTwoRemote)[1:],
			readings: map[string]blkid.MDSuperblock{
				columnOneRemote: tableReading(1, 10, ".AAA", 2),
				columnTwoLocal:  tableReading(2, 20, ".AAA", 2), columnTwoRemote: tableReading(3, 19, ".AAA", 2),
			},
			atHand:  []string{columnOneRemote, columnTwoLocal, columnTwoRemote},
			started: []string{columnOneRemote, columnTwoLocal, columnTwoRemote},
		},
	}
}

// md does not start a raid10 whose columns stopped two or more events apart.
// The column that stopped early is started with --force from the one partition
// that md never failed, beside the partitions a plain start keeps; a partition
// that md failed is not handed to mdadm, which would raise it too.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestAssembleMDDevice_ForcesAColumnThatStoppedEarly(t *testing.T) {
	for _, state := range columnsStoppedApart() {
		t.Run(state.name, func(t *testing.T) {
			fixture := patchRefusedStarts(t, formattedVolumeCR(state.replicaCount, max(state.stripeWidth, 2), state.entries...), state.readings)

			mdDeviceName, err := assembleFrom(rankedDevices(state.atHand...))
			if err != nil {
				t.Fatalf("AssembleMDDevice() returned error: %v", err)
			}
			assertCalls(t, fixture.calls, assembleCall{mdDeviceName: plainMDName, paths: devicePaths(state.started...), force: true})
			if mdDeviceName != plainMDName || !slices.Equal(fixture.rankWrites, []string{plainMDName}) {
				t.Fatalf("returned %q with rank writes %v, want %s for both", mdDeviceName, fixture.rankWrites, plainMDName)
			}
		})
	}
}

// partitionsThatMayLackWrites are the states in which the column that stopped
// early has no partition proven to hold every write it acknowledged.
//
//nolint:funlen // one state per entry
func partitionsThatMayLackWrites() []startCase {
	return []startCase{
		{
			// The stall at replicaCount 3 with the last complete partition out of
			// reach: the third node's partition failed earlier and lacks writes,
			// though the msvol still ranks it with the one out of reach.
			name: "rc3 only a partition that failed earlier is at hand", replicaCount: 3,
			entries: []meshstorv1.MeshStorVolumePartition{
				rankedEntry(columnOneRemote, 1, topRank), rankedEntry(columnOneThird, 1, topRank), rankedEntry(columnTwoLocal, 2, topRank),
			},
			readings: map[string]blkid.MDSuperblock{
				columnOneThird: tableReading(2, 1, ".AAAAA", 2), columnTwoLocal: tableReading(3, 20, ".A.A..", 2),
			},
			atHand:  []string{columnOneThird, columnTwoLocal},
			started: []string{columnOneThird, columnTwoLocal},
		},
		{
			// A split: the old pod wrote to the local partitions while a new pod
			// ran from the remote ones. The gate drops the local partition of
			// column 1; the one of column 2 stays, its rank still at the top.
			name: "rc2 the two sides of a split", replicaCount: 2,
			entries: []meshstorv1.MeshStorVolumePartition{
				rankedEntry(columnOneLocal, 1, lowerRank), rankedEntry(columnOneRemote, 1, topRank),
				rankedEntry(columnTwoLocal, 2, topRank), rankedEntry(columnTwoRemote, 2, topRank),
			},
			readings: map[string]blkid.MDSuperblock{
				columnOneLocal: tableReading(0, 44, "A.A.", 2), columnOneRemote: tableReading(1, 13, ".A.A", 2),
				columnTwoLocal: tableReading(2, 44, "A.A.", 2), columnTwoRemote: tableReading(3, 13, ".A.A", 2),
			},
			atHand:  []string{columnOneLocal, columnOneRemote, columnTwoLocal, columnTwoRemote},
			started: []string{columnOneRemote, columnTwoLocal, columnTwoRemote},
		},
		{
			name: "rc3 the two sides of a split", replicaCount: 3,
			entries: []meshstorv1.MeshStorVolumePartition{
				rankedEntry(columnOneLocal, 1, lowerRank), rankedEntry(columnOneRemote, 1, topRank), rankedEntry(columnOneThird, 1, topRank),
				rankedEntry(columnTwoLocal, 2, topRank), rankedEntry(columnTwoRemote, 2, topRank), rankedEntry(columnTwoThird, 2, topRank),
			},
			readings: map[string]blkid.MDSuperblock{
				columnOneLocal: tableReading(0, 44, "A..A..", 2), columnOneRemote: tableReading(1, 13, ".AA.AA", 2), columnOneThird: tableReading(2, 13, ".AA.AA", 2),
				columnTwoLocal: tableReading(3, 44, "A..A..", 2), columnTwoRemote: tableReading(4, 13, ".AA.AA", 2), columnTwoThird: tableReading(5, 13, ".AA.AA", 2),
			},
			atHand:  []string{columnOneLocal, columnOneRemote, columnOneThird, columnTwoLocal, columnTwoRemote, columnTwoThird},
			started: []string{columnOneRemote, columnOneThird, columnTwoLocal, columnTwoRemote, columnTwoThird},
		},
		{
			// A split in which the old pod's md array broke at once, so its
			// superblock never showed the remote partitions failed: only theirs
			// show that they ran without the local partition of column 2.
			name: "rc2 a split that only the older superblock shows", replicaCount: 2,
			entries: topRanked(columnOneLocal, columnOneRemote, columnTwoLocal, columnTwoRemote)[1:],
			readings: map[string]blkid.MDSuperblock{
				columnOneRemote: tableReading(1, 12, ".A.A", 2),
				columnTwoLocal:  tableReading(2, 20, ".AA.", 2), columnTwoRemote: tableReading(3, 12, ".A.A", 2),
			},
			atHand:  []string{columnOneRemote, columnTwoLocal, columnTwoRemote},
			started: []string{columnOneRemote, columnTwoLocal, columnTwoRemote},
		},
		{
			// A partition failed long ago and another one, now out of reach, was
			// seated in its slot: the newest superblock shows the slot active for
			// that one. The msvol ranks the old partition below the column's
			// other one, which md failed at the end.
			name: "rc2 a partition whose slot another one holds since", replicaCount: 2,
			entries: []meshstorv1.MeshStorVolumePartition{
				rankedEntry(columnOneOld, 1, lowerRank), rankedEntry(columnOneRemote, 1, topRank),
				rankedEntry(columnTwoLocal, 2, topRank), rankedEntry(columnTwoRemote, 2, topRank),
			},
			readings: map[string]blkid.MDSuperblock{
				columnOneOld: tableReading(0, 5, "AAAA", 2), columnOneRemote: tableReading(1, 5, "AAAA", 2),
				columnTwoLocal: tableReading(2, 20, "A.AA", 2), columnTwoRemote: tableReading(3, 20, "A.AA", 2),
			},
			atHand:  []string{columnOneOld, columnOneRemote, columnTwoLocal, columnTwoRemote},
			started: []string{columnOneOld, columnOneRemote, columnTwoLocal, columnTwoRemote},
		},
		{
			name: "rc3 a partition whose slot another one holds since", replicaCount: 3,
			entries: []meshstorv1.MeshStorVolumePartition{
				rankedEntry(columnOneOld, 1, lowerRank), rankedEntry(columnOneRemote, 1, topRank),
				rankedEntry(columnTwoLocal, 2, topRank), rankedEntry(columnTwoRemote, 2, topRank),
			},
			readings: map[string]blkid.MDSuperblock{
				columnOneOld: tableReading(0, 5, "AAAAAA", 2), columnOneRemote: tableReading(1, 5, "AAAAAA", 2),
				columnTwoLocal: tableReading(3, 20, "A..AA.", 2), columnTwoRemote: tableReading(4, 20, "A..AA.", 2),
			},
			atHand:  []string{columnOneOld, columnOneRemote, columnTwoLocal, columnTwoRemote},
			started: []string{columnOneOld, columnOneRemote, columnTwoLocal, columnTwoRemote},
		},
		{
			// md failed the remote partition of column 1 after the local one
			// stopped: the column went on without the local one, whatever it ranks.
			name: "rc2 a newer partition of the column that md failed", replicaCount: 2,
			entries: topRanked(columnOneLocal, columnOneRemote, columnTwoLocal, columnTwoRemote),
			readings: map[string]blkid.MDSuperblock{
				columnOneLocal: tableReading(0, 3, "AAAA", 2), columnOneRemote: tableReading(1, 9, "AAAA", 2),
				columnTwoLocal: tableReading(2, 20, "A.AA", 2), columnTwoRemote: tableReading(3, 20, "A.AA", 2),
			},
			atHand:  []string{columnOneLocal, columnOneRemote, columnTwoLocal, columnTwoRemote},
			started: []string{columnOneLocal, columnOneRemote, columnTwoLocal, columnTwoRemote},
		},
		{
			// md was replacing the remote partition of column 1 when it stopped
			// writing its superblock: its own table shows the slot shared, and the
			// newest one shows the slot active for the replacement.
			name: "rc2 a partition that was being replaced", replicaCount: 2,
			entries: topRanked(columnOneLocal, columnOneRemote, columnTwoLocal, columnTwoRemote)[1:],
			readings: map[string]blkid.MDSuperblock{
				columnOneRemote: tableReading(1, 10, ".RAA", 2),
				columnTwoLocal:  tableReading(2, 20, ".AAA", 2), columnTwoRemote: tableReading(3, 20, ".AAA", 2),
			},
			atHand:  []string{columnOneRemote, columnTwoLocal, columnTwoRemote},
			started: []string{columnOneRemote, columnTwoLocal, columnTwoRemote},
		},
		{
			// md was replacing the remote partition of column 2 when the remote
			// one of column 1 was last written. Whichever of the pair left since,
			// the raised superblock would still show it active.
			name: "rc2 a replacement in flight in the other column", replicaCount: 2,
			entries: topRanked(columnOneLocal, columnOneRemote, columnTwoLocal, columnTwoRemote)[1:],
			readings: map[string]blkid.MDSuperblock{
				columnOneRemote: tableReading(1, 10, ".AAR", 2), columnTwoLocal: tableReading(2, 20, ".AAA", 2),
			},
			atHand:  []string{columnOneRemote, columnTwoLocal},
			started: []string{columnOneRemote, columnTwoLocal},
		},
		{
			// The newest superblock shows a second partition seated in column 1,
			// out of reach: it, not the one at hand, may be the column's last.
			name: "rc2 a column with another partition seated", replicaCount: 2,
			entries: topRanked(columnOneLocal, columnOneRemote, columnTwoLocal, columnTwoRemote),
			readings: map[string]blkid.MDSuperblock{
				columnOneLocal: tableReading(0, 2, "AAAA", 2),
				columnTwoLocal: tableReading(2, 20, "AAAA", 2), columnTwoRemote: tableReading(3, 20, "AAAA", 2),
			},
			atHand:  []string{columnOneLocal, columnTwoLocal, columnTwoRemote},
			started: []string{columnOneLocal, columnTwoLocal, columnTwoRemote},
		},
		{
			// Two partitions at hand claim the one slot the newest superblock
			// shows active in column 1, at the same events and rank.
			name: "rc2 two partitions that claim the last slot of column 1", replicaCount: 2,
			entries: topRanked(columnOneOld, columnOneLocal, columnTwoLocal, columnTwoRemote),
			readings: map[string]blkid.MDSuperblock{
				columnOneOld: tableReading(0, 8, "A.AA", 2), columnOneLocal: tableReading(0, 8, "A.AA", 2),
				columnTwoLocal: tableReading(2, 20, "A.AA", 2), columnTwoRemote: tableReading(3, 20, "A.AA", 2),
			},
			atHand:  []string{columnOneOld, columnOneLocal, columnTwoLocal, columnTwoRemote},
			started: []string{columnOneOld, columnOneLocal, columnTwoLocal, columnTwoRemote},
		},
		{
			// mdadm raised the remote partition of column 1 with the newest list
			// and was killed; the local one of column 2 is out of reach since. The
			// remote one of column 2, which md failed one event ago, stays out.
			name: "rc2 only a partition that the raised superblock shows failed", replicaCount: 2,
			entries: topRanked(columnOneLocal, columnOneRemote, columnTwoLocal, columnTwoRemote)[1:],
			readings: map[string]blkid.MDSuperblock{
				columnOneRemote: tableReading(1, 14, ".AA.", 2), columnTwoRemote: tableReading(3, 13, "AAAA", 2),
			},
			atHand:  []string{columnOneRemote, columnTwoRemote},
			started: []string{columnOneRemote},
		},
		{
			// The two partitions of column 2 stand at the newest events and show
			// each other failed: neither is the column's proven state.
			name: "rc2 the newest partitions show each other failed", replicaCount: 2,
			entries: topRanked(columnOneLocal, columnOneRemote, columnTwoLocal, columnTwoRemote)[1:],
			readings: map[string]blkid.MDSuperblock{
				columnOneRemote: tableReading(1, 10, ".AAA", 2),
				columnTwoLocal:  tableReading(2, 20, ".AA.", 2), columnTwoRemote: tableReading(3, 20, ".A.A", 2),
			},
			atHand:  []string{columnOneRemote, columnTwoLocal, columnTwoRemote},
			started: []string{columnOneRemote, columnTwoLocal, columnTwoRemote},
		},
		{
			// The local partition of column 2 shows the remote one failed at the
			// very events the remote one stands at: partitions tied at the newest
			// events are started together or not at all.
			name: "rc2 a newest partition that another newest one shows failed", replicaCount: 2,
			entries: topRanked(columnOneLocal, columnOneRemote, columnTwoLocal, columnTwoRemote)[1:],
			readings: map[string]blkid.MDSuperblock{
				columnOneRemote: tableReading(1, 10, ".AAA", 2),
				columnTwoLocal:  tableReading(2, 20, ".AA.", 2), columnTwoRemote: tableReading(3, 20, ".AAA", 2),
			},
			atHand:  []string{columnOneRemote, columnTwoLocal, columnTwoRemote},
			started: []string{columnOneRemote, columnTwoLocal, columnTwoRemote},
		},
	}
}

// Where the column that stopped early has no partition proven to hold every
// write it acknowledged, the md array is not started with --force: mdadm runs
// once, without it, its error is returned and no rank is written.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestAssembleMDDevice_NeverForcesAPartitionThatMayLackWrites(t *testing.T) {
	for _, state := range partitionsThatMayLackWrites() {
		t.Run(state.name, func(t *testing.T) {
			fixture := patchRefusedStarts(t, formattedVolumeCR(state.replicaCount, 2, state.entries...), state.readings)

			_, err := assembleFrom(rankedDevices(state.atHand...))
			assertRefused(t, fixture, err, state.started...)
		})
	}
}

// The msvol rank that lets a partition two or more events behind start its
// column is the rank of its own entry in that column: an entry recorded in
// another column, or one with no partition UUID beside a partition whose own
// did not read, proves nothing about it.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestAssembleMDDevice_NeverForcesWithoutTheColumnsTopRank(t *testing.T) {
	readings := map[string]blkid.MDSuperblock{
		columnOneLocal: tableReading(0, 2, "AAAA", 2), columnOneRemote: tableReading(1, 2, "AAAA", 2),
		columnTwoLocal: tableReading(2, 20, "A.AA", 2), columnTwoRemote: tableReading(3, 20, "A.AA", 2),
	}
	rest := topRanked(columnOneLocal, columnOneRemote, columnTwoLocal, columnTwoRemote)[1:]
	recordedElsewhere := rankedEntry(columnOneLocal, 2, topRank)
	noUUID := rankedEntry(columnOneLocal, 1, topRank)
	noUUID.PartitionUUID = ""
	unidentified := rankedDevices(columnOneLocal, columnOneRemote, columnTwoLocal, columnTwoRemote)
	unidentified[0].PartitionUUID = ""
	for name, state := range map[string]struct {
		entry  meshstorv1.MeshStorVolumePartition
		atHand []blkid.DeviceInfo
	}{
		"entry recorded in another column":                {recordedElsewhere, rankedDevices(columnOneLocal, columnOneRemote, columnTwoLocal, columnTwoRemote)},
		"partition UUID that did not read, entry without": {noUUID, unidentified},
	} {
		t.Run(name, func(t *testing.T) {
			fixture := patchRefusedStarts(t, formattedVolumeCR(2, 2, append([]meshstorv1.MeshStorVolumePartition{state.entry}, rest...)...), readings)

			_, err := assembleFrom(state.atHand)
			assertRefused(t, fixture, err, columnOneLocal, columnOneRemote, columnTwoLocal, columnTwoRemote)
		})
	}
}

// refuseEveryStart makes every mdadm --assemble of the fixture fail, whatever
// it is handed.
func refuseEveryStart(t *testing.T, fixture *rankedFixture) {
	t.Helper()
	patches := gomonkey.ApplyFunc(mdraid.Assemble, func(_ context.Context, mdDeviceName string, partitionPaths []string, force bool) error {
		fixture.calls = append(fixture.calls, assembleCall{mdDeviceName: mdDeviceName, paths: slices.Clone(partitionPaths), force: force})

		return errRefusedStart
	})
	t.Cleanup(patches.Reset)
}

// assertRefused fails unless the assembly ran mdadm once, without --force, on
// the partitions, returned its refusal and wrote no rank.
func assertRefused(t *testing.T, fixture *rankedFixture, err error, partitionNames ...string) {
	t.Helper()
	if !errors.Is(err, errRefusedStart) {
		t.Fatalf("err = %v, want mdadm's refusal", err)
	}
	assertCalls(t, fixture.calls, assembleCall{mdDeviceName: plainMDName, paths: devicePaths(partitionNames...)})
	if len(fixture.rankWrites) != 0 {
		t.Fatalf("rank writes = %v, want none", fixture.rankWrites)
	}
}

// A refusal that is not a column two or more events behind is not answered
// with --force, and the start is left as it was: columns that stopped
// together, a raid1, a volume never formatted (the gate did not run) and a
// partition of another geometry.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestAssembleMDDevice_NeverForcesAnotherRefusal(t *testing.T) {
	stalled := stalledLastCompletePartition()

	t.Run("columns that stopped together", func(t *testing.T) {
		readings := map[string]blkid.MDSuperblock{
			columnOneRemote: tableReading(1, 20, ".AAA", 2),
			columnTwoLocal:  tableReading(2, 20, ".AAA", 2), columnTwoRemote: tableReading(3, 19, ".AAA", 2),
		}
		fixture := patchRankedAssembly(t, formattedVolumeCR(2, 2, stalled.entries...), readings)
		refuseEveryStart(t, fixture)

		_, err := assembleFrom(rankedDevices(columnOneRemote, columnTwoLocal, columnTwoRemote))
		assertRefused(t, fixture, err, columnOneRemote, columnTwoLocal, columnTwoRemote)
	})
	t.Run("raid1", func(t *testing.T) {
		// md failed the remote partition one event ago: a raid1 is never started
		// with --force, so its start hands mdadm what it always did.
		readings := map[string]blkid.MDSuperblock{columnOneLocal: tableReading(0, 14, "A.", 1), columnOneRemote: tableReading(1, 13, "AA", 1)}
		volumeCR := formattedVolumeCR(2, 1, rankedEntry(columnOneLocal, 1, topRank), rankedEntry(columnOneRemote, 1, topRank))
		fixture := patchRankedAssembly(t, volumeCR, readings)
		refuseEveryStart(t, fixture)

		_, err := assembleFrom(rankedDevices(columnOneLocal, columnOneRemote))
		assertRefused(t, fixture, err, columnOneLocal, columnOneRemote)
	})
	t.Run("volume never formatted", func(t *testing.T) {
		volumeCR := formattedVolumeCR(2, 2, stalled.entries...)
		volumeCR.Spec.FormattedAt = nil
		fixture := patchRefusedStarts(t, volumeCR, stalled.readings)

		_, err := assembleFrom(rankedDevices(stalled.atHand...))
		assertRefused(t, fixture, err, columnOneRemote, columnTwoLocal, columnTwoRemote)
	})
	t.Run("partition of another geometry", func(t *testing.T) {
		// A superblock of a six-slot md array stands at the newest events in
		// the slot of the volume's own partition of column 2.
		readings := map[string]blkid.MDSuperblock{
			columnOneLocal: tableReading(0, 10, "A.A.", 2), columnTwoLocal: tableReading(2, 10, "A.A.", 2),
			columnTwoThird: tableReading(2, 50, "A.A...", 2),
		}
		fixture := patchRefusedStarts(t, formattedVolumeCR(1, 2, topRanked(columnOneLocal, columnTwoLocal)...), readings)

		_, err := assembleFrom(rankedDevices(columnOneLocal, columnTwoLocal, columnTwoThird))
		assertRefused(t, fixture, err, columnOneLocal, columnTwoLocal, columnTwoThird)
	})
}

// A column with no complete partition at hand and a superblock that does not
// read stop the assembly before mdadm, as they did: nothing is there to force.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestAssembleMDDevice_NeverForcesWhatItDoesNotHandToMdadm(t *testing.T) {
	stalled := stalledLastCompletePartition()

	t.Run("column with no complete partition at hand", func(t *testing.T) {
		fixture := patchRefusedStarts(t, formattedVolumeCR(2, 2, stalled.entries...), stalled.readings)

		_, err := assembleFrom(rankedDevices(columnOneLocal, columnTwoLocal, columnTwoRemote))
		if !errors.Is(err, volume.ErrFreshnessFenced) {
			t.Fatalf("err = %v, want ErrFreshnessFenced", err)
		}
		assertCalls(t, fixture.calls)
	})
	t.Run("superblock that does not read", func(t *testing.T) {
		fixture := patchRefusedStarts(t, formattedVolumeCR(2, 2, stalled.entries...), stalled.readings)
		patches := gomonkey.ApplyMethod(reflect.TypeFor[*blkid.DeviceInfo](), "ExamineMDSuperblock",
			func(device *blkid.DeviceInfo, _ context.Context) (blkid.MDSuperblock, error) {
				if device.Name == columnTwoRemote {
					return blkid.MDSuperblock{Events: blkid.EventsUnknown}, errUnreadable
				}

				return stalled.readings[device.Name], nil
			})
		t.Cleanup(patches.Reset)

		_, err := assembleFrom(rankedDevices(stalled.atHand...))
		if !errors.Is(err, errUnreadable) {
			t.Fatalf("err = %v, want the read error", err)
		}
		assertCalls(t, fixture.calls)
	})
}

// A forced start that mdadm refuses answers with mdadm's error, and a repeated
// call decides the same from the same superblocks.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestAssembleMDDevice_ForcedStartRefusedByMdadm(t *testing.T) {
	stalled := stalledLastCompletePartition()
	fixture := patchRankedAssembly(t, formattedVolumeCR(2, 2, stalled.entries...), stalled.readings)
	patches := gomonkey.ApplyFunc(mdraid.Assemble, func(_ context.Context, mdDeviceName string, partitionPaths []string, force bool) error {
		fixture.calls = append(fixture.calls, assembleCall{mdDeviceName: mdDeviceName, paths: slices.Clone(partitionPaths), force: force})

		return errForcedStart
	})
	t.Cleanup(patches.Reset)

	for range 2 {
		_, err := assembleFrom(rankedDevices(stalled.atHand...))
		if !errors.Is(err, errForcedStart) {
			t.Fatalf("err = %v, want the forced start's refusal", err)
		}
	}
	assertCalls(t, fixture.calls,
		assembleCall{mdDeviceName: plainMDName, paths: devicePaths(stalled.started...), force: true},
		assembleCall{mdDeviceName: "md102", paths: devicePaths(stalled.started...), force: true}) // the fixture's next name
	if len(fixture.rankWrites) != 0 {
		t.Fatalf("rank writes = %v, want none", fixture.rankWrites)
	}
}

// mdadm --force writes the newest events onto the partition it raises: the
// image's mdadm with the newest list of partitions, another mdadm with the
// partition's older list. A start that finds it so, after mdadm was killed or
// the node went down before md wrote a superblock, is a plain one. It leaves
// out a partition one event behind that a newest superblock shows failed: the
// kernel would take that partition's role from an older list, which shows it
// active.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestAssembleMDDevice_StartsPlainAfterAnInterruptedForcedStart(t *testing.T) {
	stalled := stalledLastCompletePartition()
	for name, state := range map[string]struct {
		columnOneRemote, columnTwoLocal, columnTwoRemote blkid.MDSuperblock
		started                                          []string
	}{
		"the partition raised with the newest list beside one that md failed one event ago": {
			tableReading(1, 14, ".AA.", 2), tableReading(2, 14, ".AA.", 2), tableReading(3, 13, "AAAA", 2),
			[]string{columnOneRemote, columnTwoLocal},
		},
		"the raised partition beside one two or more events behind": {
			tableReading(1, 14, "AAAA", 2), tableReading(2, 14, ".AA.", 2), tableReading(3, 3, "AAAA", 2),
			[]string{columnOneRemote, columnTwoLocal, columnTwoRemote},
		},
		"the raised partition beside one that md failed one event ago": {
			tableReading(1, 14, "AAAA", 2), tableReading(2, 14, ".AA.", 2), tableReading(3, 13, "AAAA", 2),
			[]string{columnOneRemote, columnTwoLocal},
		},
		"the raised partition beside one that missed the last superblock write": {
			tableReading(1, 14, "AAAA", 2), tableReading(2, 14, ".AAA", 2), tableReading(3, 13, "AAAA", 2),
			[]string{columnOneRemote, columnTwoLocal, columnTwoRemote},
		},
	} {
		t.Run(name, func(t *testing.T) {
			readings := map[string]blkid.MDSuperblock{
				columnOneRemote: state.columnOneRemote, columnTwoLocal: state.columnTwoLocal, columnTwoRemote: state.columnTwoRemote,
			}
			fixture := patchRefusedStarts(t, formattedVolumeCR(2, 2, stalled.entries...), readings)

			_, err := assembleFrom(rankedDevices(columnOneRemote, columnTwoLocal, columnTwoRemote))
			if err != nil {
				t.Fatalf("AssembleMDDevice() returned error: %v", err)
			}
			assertCalls(t, fixture.calls, assembleCall{mdDeviceName: plainMDName, paths: devicePaths(state.started...)})
		})
	}
}
