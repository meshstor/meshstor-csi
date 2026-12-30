// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume //nolint:testpackage // exercises the unexported gate

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

func ptr64(v int64) *int64 { return &v }

func ptrInt(v int) *int { return &v }

var errExamine = errors.New("examine: transport error")

// Gate fixture partition UUIDs, one literal each (goconst).
const (
	uuidA = "77777701-aaaa-44a4-9b2a-07d927c803a7" // node-this, column 1
	uuidB = "77777701-bbbb-44a4-9b2a-07d927c803a7" // node-other, column 1
	uuidC = "77777702-cccc-44a4-9b2a-07d927c803a7" // node-this, column 2
	uuidD = "77777702-dddd-44a4-9b2a-07d927c803a7" // node-other, column 2
)

// fixtureCopies is the mirror depth of every fixture array: an rc=1 spec
// runs as a 2-copy array (DetermineRAIDLevel's floor).
const fixtureCopies = 2

// gateVolumeCR builds a formatted rc=1 sw=1 CR owned by node-this: the local
// member and one remote member, both Synced in column 1 — the 1c1d fork window.
func gateVolumeCR(localGen, remoteGen int64) *meshstorv1.MeshStorVolume {
	now := metav1.Now()
	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Name = "pvc-00b37c01-6223-44a4-9b2a-07d927c803a7"
	volumeCR.Spec.ReplicaCount = 1
	volumeCR.Spec.StripeWidth = 1
	volumeCR.Spec.FormattedAt = &now
	volumeCR.Status.NodeName = "node-this"
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{
			NodeID: "node-this", NVMEoFNamespaceID: 1, State: k8s.StateSynced,
			PartitionUUID: uuidA, Column: ptrInt(1), Generation: ptr64(localGen),
		},
		{
			NodeID: "node-other", NVMEoFNamespaceID: 2, State: k8s.StateSynced,
			PartitionUUID: uuidB, Column: ptrInt(1), Generation: ptr64(remoteGen),
		},
	}

	return volumeCR
}

// candidateWithUUID is a reachable partition of a stopped array: no sysfs
// position, which is what the gate must never read anyway.
func candidateWithUUID(partitionUUID string) blkid.DeviceInfo {
	return blkid.DeviceInfo{
		Name: "nvme0n1p1", DeviceType: blkid.TypePartition,
		PartitionUUID: partitionUUID, Column: blkid.ColumnNone,
	}
}

// activeMember is the superblock of a complete in_sync member of the given
// column on a stripeWidth-wide array of fixtureCopies mirrors.
func activeMember(column, stripeWidth int) blkid.MDSuperblock {
	return blkid.MDSuperblock{
		Events:    42,
		Role:      fmt.Sprintf("Active device %d", (column-1)*fixtureCopies),
		RaidDisks: fixtureCopies * stripeWidth,
		Copies:    fixtureCopies,
	}
}

// patchExamine stubs ExamineMDSuperblock with one reading per PartitionUUID;
// a candidate without a reading fails its examine. Returns the call counter.
func patchExamine(t *testing.T, readings map[string]blkid.MDSuperblock) *int {
	t.Helper()
	calls := 0
	patches := gomonkey.ApplyMethod(&blkid.DeviceInfo{}, "ExamineMDSuperblock",
		func(device *blkid.DeviceInfo, _ context.Context) (blkid.MDSuperblock, error) {
			calls++
			superblock, found := readings[device.PartitionUUID]
			if !found {
				return blkid.MDSuperblock{Events: blkid.EventsUnknown}, errExamine
			}

			return superblock, nil
		})
	t.Cleanup(patches.Reset)

	return &calls
}

// THE fork repro: the remote member holds the column's ceiling and is
// unreachable — the gate must fence instead of blessing the local copy.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestGateFencesWhenCeilingWitnessUnreachable(t *testing.T) {
	patchExamine(t, map[string]blkid.MDSuperblock{uuidA: activeMember(1, 1)})
	volumeCR := gateVolumeCR(0, 1) // remote is provably fresher

	_, err := evaluateFreshnessGate(context.Background(), volumeCR, []blkid.DeviceInfo{candidateWithUUID(uuidA)})
	if !errors.Is(err, ErrFreshnessFenced) {
		t.Fatalf("err = %v, want ErrFreshnessFenced", err)
	}
}

// NodeStage lets a blank partition of a resize pass beside one with data, so
// the gate alone keeps the volume from starting on an old copy next to it.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestGateFencesStaleCopyBesideABlankOne(t *testing.T) {
	const blankUUID = "77777701-dddd-44a4-9b2a-07d927c803a7"
	patchExamine(t, map[string]blkid.MDSuperblock{uuidA: activeMember(1, 1), blankUUID: {Events: blkid.EventsNone}})
	volumeCR := gateVolumeCR(0, 1) // remote is provably fresher

	_, err := evaluateFreshnessGate(context.Background(), volumeCR, []blkid.DeviceInfo{candidateWithUUID(uuidA), candidateWithUUID(blankUUID)})
	if !errors.Is(err, ErrFreshnessFenced) {
		t.Fatalf("err = %v, want ErrFreshnessFenced", err)
	}
}

// At a genuine tie (both copies were in_sync at the last transition) the
// reachable local member witnesses — degraded HA serving.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestGatePassesAtTieWithDataBearingLocalWitness(t *testing.T) {
	patchExamine(t, map[string]blkid.MDSuperblock{uuidA: activeMember(1, 1)})
	volumeCR := gateVolumeCR(1, 1)

	eligible, err := evaluateFreshnessGate(context.Background(), volumeCR, []blkid.DeviceInfo{candidateWithUUID(uuidA)})
	if err != nil {
		t.Fatalf("tie with data-bearing witness must pass: %v", err)
	}
	if len(eligible) != 1 {
		t.Fatalf("eligible = %d, want 1", len(eligible))
	}
}

// Rule (c), events half: an unknown counter never witnesses, even at the
// ceiling: it is neither data-bearing nor blank.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestGateRejectsUnknownWitness(t *testing.T) {
	unknown := activeMember(1, 1)
	unknown.Events = blkid.EventsUnknown
	patchExamine(t, map[string]blkid.MDSuperblock{uuidA: unknown})
	volumeCR := gateVolumeCR(1, 1)

	_, err := evaluateFreshnessGate(context.Background(), volumeCR, []blkid.DeviceInfo{candidateWithUUID(uuidA)})
	if !errors.Is(err, ErrFreshnessFenced) {
		t.Fatalf("err = %v, want ErrFreshnessFenced", err)
	}
}

// Rule (c), events half: a blank partition (NSID-reuse successor) never
// witnesses, even at the ceiling.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestGateRejectsBlankWitness(t *testing.T) {
	blank := activeMember(1, 1)
	blank.Events = 0
	patchExamine(t, map[string]blkid.MDSuperblock{uuidA: blank})
	volumeCR := gateVolumeCR(1, 1)

	_, err := evaluateFreshnessGate(context.Background(), volumeCR, []blkid.DeviceInfo{candidateWithUUID(uuidA)})
	if !errors.Is(err, ErrFreshnessFenced) {
		t.Fatalf("blank candidate must not witness: %v", err)
	}
}

// Rule (c), completeness half: a Recovery Offset marks a partial copy.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestGateRejectsPartialWitness(t *testing.T) {
	partial := activeMember(1, 1)
	partial.RecoveryOffset = true
	patchExamine(t, map[string]blkid.MDSuperblock{uuidA: partial})
	volumeCR := gateVolumeCR(1, 1)

	_, err := evaluateFreshnessGate(context.Background(), volumeCR, []blkid.DeviceInfo{candidateWithUUID(uuidA)})
	if !errors.Is(err, ErrFreshnessFenced) {
		t.Fatalf("mid-recovery candidate must not witness: %v", err)
	}
}

// An examine error disqualifies the witness (fail closed — the inverse of
// IsIncompleteReplacement's fail-open re-add convention).
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestGateRejectsUnverifiableWitness(t *testing.T) {
	patchExamine(t, map[string]blkid.MDSuperblock{}) // no reading: the examine fails
	volumeCR := gateVolumeCR(1, 1)

	_, err := evaluateFreshnessGate(context.Background(), volumeCR, []blkid.DeviceInfo{candidateWithUUID(uuidA)})
	if !errors.Is(err, ErrFreshnessFenced) {
		t.Fatalf("unverifiable candidate must not witness: %v", err)
	}
}

// Rule (d): a foreign superblock UUID neither witnesses nor assembles —
// witness ⊆ argv.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestGateRejectsForeignSuperblockWitness(t *testing.T) {
	patchExamine(t, map[string]blkid.MDSuperblock{uuidA: activeMember(1, 1)})
	volumeCR := gateVolumeCR(1, 1)
	candidate := candidateWithUUID(uuidA)
	candidate.MDUUID = "99999901-6223-44a4-9b2a-07d927c803a7" // another array

	_, err := evaluateFreshnessGate(context.Background(), volumeCR, []blkid.DeviceInfo{candidate})
	if !errors.Is(err, ErrFreshnessFenced) {
		t.Fatalf("foreign-superblock candidate must not witness: %v", err)
	}
}

// Rule (e): a decommission leftover tied at the ceiling neither witnesses
// nor reaches the argv, and is not even examined.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestGateExcludesDeletingCandidates(t *testing.T) {
	examined := patchExamine(t, map[string]blkid.MDSuperblock{uuidA: activeMember(1, 1)})
	volumeCR := gateVolumeCR(1, 1)
	volumeCR.Status.Partitions[0].State = k8s.StateDeleting // fail+removed leftover

	eligible, err := evaluateFreshnessGate(context.Background(), volumeCR, []blkid.DeviceInfo{candidateWithUUID(uuidA)})
	if !errors.Is(err, ErrFreshnessFenced) {
		t.Fatalf("Deleting candidate must not witness at the tie: %v", err)
	}
	if len(eligible) != 0 {
		t.Fatal("Deleting candidate leaked into the argv set")
	}
	if *examined != 0 {
		t.Fatalf("examined = %d, want 0: an excluded candidate is not probed", *examined)
	}
}

// A candidate whose UUID is any record's is dropped from the witness set and
// the argv: the gate has no holder node, and a false match only drops a
// candidate. Without the record, a candidate with no entry stays (a pin).
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestEvaluateFreshnessGate_DropsQuarantinedCandidate(t *testing.T) {
	patchExamine(t, map[string]blkid.MDSuperblock{uuidA: activeMember(1, 1), uuidB: activeMember(1, 1)})
	volumeCR := gateVolumeCR(4, 0)
	volumeCR.Status.Partitions = volumeCR.Status.Partitions[:1] // entry A only: B has no entry
	candidates := []blkid.DeviceInfo{candidateWithUUID(uuidA), candidateWithUUID(uuidB)}

	eligible, err := evaluateFreshnessGate(context.Background(), volumeCR, candidates)
	if err != nil {
		t.Fatalf("without a record: %v", err)
	}
	if !slices.Equal(partitionUUIDsOf(eligible), []string{uuidA, uuidB}) {
		t.Fatalf("without a record: eligible = %v, want [A B]", partitionUUIDsOf(eligible))
	}

	volumeCR.Status.QuarantinedPartitions = []meshstorv1.MeshStorVolumePartition{quarantineRecord("node-other", uuidB)}
	eligible, err = evaluateFreshnessGate(context.Background(), volumeCR, candidates)
	if err != nil {
		t.Fatalf("with a record: %v", err)
	}
	if !slices.Equal(partitionUUIDsOf(eligible), []string{uuidA}) {
		t.Fatalf("with a record: eligible = %v, want [A]", partitionUUIDsOf(eligible))
	}
}

// Coverage: a formatted volume whose entries carry no recorded column leaves
// column 1 unattributable and fences, even with a data-bearing candidate present.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestGateFencesWhenColumnUnattributable(t *testing.T) {
	patchExamine(t, map[string]blkid.MDSuperblock{uuidA: activeMember(1, 1)})
	volumeCR := gateVolumeCR(1, 1)
	for idx := range volumeCR.Status.Partitions {
		// No position and no rank: the backstop below stays out of the way.
		volumeCR.Status.Partitions[idx].Column = nil
		volumeCR.Status.Partitions[idx].Generation = nil
	}

	eligible, err := evaluateFreshnessGate(context.Background(), volumeCR, []blkid.DeviceInfo{candidateWithUUID(uuidA)})
	if !errors.Is(err, ErrFreshnessFenced) {
		t.Fatalf("unattributable column must fence, got err = %v", err)
	}
	if !strings.Contains(err.Error(), "no attributable CR entry") {
		t.Fatalf("want a coverage fence, got %v", err)
	}
	if len(eligible) != 0 {
		t.Fatalf("a fenced gate returns no eligible set, got %d", len(eligible))
	}
}

// stripeWidth > 1: one column without a witness fences the whole volume.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestGateFencesWholeVolumeOnOneColumn(t *testing.T) {
	patchExamine(t, map[string]blkid.MDSuperblock{uuidA: activeMember(1, 2)})
	volumeCR := gateVolumeCR(1, 1)
	volumeCR.Spec.StripeWidth = 2
	volumeCR.Status.Partitions = append(volumeCR.Status.Partitions, meshstorv1.MeshStorVolumePartition{
		NodeID: "node-other", NVMEoFNamespaceID: 3, State: k8s.StateSynced,
		PartitionUUID: uuidD, Column: ptrInt(2), Generation: ptr64(4), // column 2, unreachable
	})

	_, err := evaluateFreshnessGate(context.Background(), volumeCR, []blkid.DeviceInfo{candidateWithUUID(uuidA)})
	if !errors.Is(err, ErrFreshnessFenced) {
		t.Fatalf("column 2 has no reachable witness; whole volume must fence: %v", err)
	}
	if !strings.Contains(err.Error(), "column 2") {
		t.Fatalf("want a column-2 fence, got %v", err)
	}
}

// A reachable but stale member of a column whose ceiling is held by an
// unreachable member cannot witness its column; a healthy column 1 does not
// mask the fence.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestGateFencesStaleReachableMemberBehindUnreachableCeiling(t *testing.T) {
	patchExamine(t, map[string]blkid.MDSuperblock{uuidA: activeMember(1, 2), uuidC: activeMember(2, 2)})
	volumeCR := gateVolumeCR(1, 1)
	volumeCR.Spec.StripeWidth = 2
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{
			NodeID: "node-this", NVMEoFNamespaceID: 1, State: k8s.StateSynced,
			PartitionUUID: uuidA, Column: ptrInt(1), Generation: ptr64(7), // reachable, at the ceiling
		},
		{
			NodeID: "node-other", NVMEoFNamespaceID: 2, State: k8s.StateSynced,
			PartitionUUID: uuidB, Column: ptrInt(1), Generation: ptr64(7),
		},
		{
			NodeID: "node-this", NVMEoFNamespaceID: 3, State: k8s.StateSynced,
			PartitionUUID: uuidC, Column: ptrInt(2), Generation: ptr64(3), // reachable, STALE
		},
		{
			NodeID: "node-other", NVMEoFNamespaceID: 4, State: k8s.StateSynced,
			PartitionUUID: uuidD, Column: ptrInt(2), Generation: ptr64(7), // fresh, UNREACHABLE
		},
	}

	_, err := evaluateFreshnessGate(context.Background(), volumeCR, []blkid.DeviceInfo{candidateWithUUID(uuidA), candidateWithUUID(uuidC)})
	if !errors.Is(err, ErrFreshnessFenced) {
		t.Fatalf("stale column-2 copy must fence: err = %v", err)
	}
	if !strings.Contains(err.Error(), "column 2") || !strings.Contains(err.Error(), "generation 7") {
		t.Fatalf("want a column-2 generation-7 fence, got %v", err)
	}
}

// Rule (a) cross-check: a candidate whose superblock role names column 2 while
// its CR entry still records column 1 (a completed recovery whose observe tick
// never landed) must not witness column 2. Alone it fences; beside an honest
// column-2 witness it passes and stays in the argv.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestGateRecordedColumnDisagreeingWithTheRoleDisqualifies(t *testing.T) {
	patchExamine(t, map[string]blkid.MDSuperblock{
		uuidA: activeMember(1, 2),
		uuidB: activeMember(2, 2),
		uuidC: activeMember(2, 2), // the superblock says 2, the CR still says 1
	})
	volumeCR := gateVolumeCR(1, 1)
	volumeCR.Spec.StripeWidth = 2
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{
			NodeID: "node-this", NVMEoFNamespaceID: 1, State: k8s.StateSynced,
			PartitionUUID: uuidA, Column: ptrInt(1), Generation: ptr64(7),
		},
		{
			NodeID: "node-other", NVMEoFNamespaceID: 2, State: k8s.StateSynced,
			PartitionUUID: uuidB, Column: ptrInt(2), Generation: ptr64(7),
		},
		{
			NodeID: "node-other", NVMEoFNamespaceID: 3, State: k8s.StateSynced,
			PartitionUUID: uuidC, Column: ptrInt(1), Generation: ptr64(7),
		},
	}
	candidateA := candidateWithUUID(uuidA)
	candidateB := candidateWithUUID(uuidB)
	candidateC := candidateWithUUID(uuidC)

	_, err := evaluateFreshnessGate(context.Background(), volumeCR, []blkid.DeviceInfo{candidateA, candidateC})
	if !errors.Is(err, ErrFreshnessFenced) {
		t.Fatalf("a cross-checked candidate must not witness alone: %v", err)
	}
	eligible, err := evaluateFreshnessGate(context.Background(), volumeCR, []blkid.DeviceInfo{candidateA, candidateB, candidateC})
	if err != nil {
		t.Fatalf("an honest column-2 witness must pass despite the disagreeing one: %v", err)
	}
	if len(eligible) != 3 {
		t.Fatalf("eligible = %d, want 3 (witness disqualification is not argv exclusion)", len(eligible))
	}
}

// A complete replacement (Replacement device role, no Recovery Offset) is a
// full copy of its column and witnesses.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestGateCompleteReplacementWitnesses(t *testing.T) {
	replacement := activeMember(1, 1)
	replacement.Role = "Replacement device 0"
	patchExamine(t, map[string]blkid.MDSuperblock{uuidA: replacement})
	volumeCR := gateVolumeCR(1, 1)

	eligible, err := evaluateFreshnessGate(context.Background(), volumeCR, []blkid.DeviceInfo{candidateWithUUID(uuidA)})
	if err != nil {
		t.Fatalf("a complete replacement must witness: %v", err)
	}
	if len(eligible) != 1 {
		t.Fatalf("eligible = %d, want 1", len(eligible))
	}
}

// A mid-copy replacement (Replacement device role with a Recovery Offset)
// holds only part of its column and must not witness.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestGateMidCopyReplacementDoesNotWitness(t *testing.T) {
	replacement := activeMember(1, 1)
	replacement.Role = "Replacement device 0"
	replacement.RecoveryOffset = true
	patchExamine(t, map[string]blkid.MDSuperblock{uuidA: replacement})
	volumeCR := gateVolumeCR(1, 1)

	_, err := evaluateFreshnessGate(context.Background(), volumeCR, []blkid.DeviceInfo{candidateWithUUID(uuidA)})
	if !errors.Is(err, ErrFreshnessFenced) {
		t.Fatalf("a mid-copy replacement must not witness: %v", err)
	}
}

// A superblock that maps to no column (here a spare) never witnesses; as the
// sole candidate of a ranked column it fences.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestGateSpareNeverWitnesses(t *testing.T) {
	spare := activeMember(1, 1)
	spare.Role = "spare"
	patchExamine(t, map[string]blkid.MDSuperblock{uuidA: spare})
	volumeCR := gateVolumeCR(1, 1)

	_, err := evaluateFreshnessGate(context.Background(), volumeCR, []blkid.DeviceInfo{candidateWithUUID(uuidA)})
	if !errors.Is(err, ErrFreshnessFenced) {
		t.Fatalf("a candidate with no column must never witness: %v", err)
	}
}

// An unverifiable candidate is disqualified as a witness but stays in the
// argv (witness ⊆ argv) when an honest member witnesses its column.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestGateUnverifiableCandidateStaysInArgv(t *testing.T) {
	patchExamine(t, map[string]blkid.MDSuperblock{uuidB: activeMember(1, 1)}) // uuidA: no reading, the examine fails
	volumeCR := gateVolumeCR(1, 1)

	eligible, err := evaluateFreshnessGate(context.Background(), volumeCR, []blkid.DeviceInfo{candidateWithUUID(uuidA), candidateWithUUID(uuidB)})
	if err != nil {
		t.Fatalf("column 1 has an honest witness; the gate must pass: %v", err)
	}
	if len(eligible) != 2 {
		t.Fatalf("an unverifiable candidate must remain in argv: eligible = %d, want 2", len(eligible))
	}
}

// A candidate carries a stale pre-stop sysfs Column (1) while its superblock
// records column 2. The gate maps it by the superblock, never by
// DeviceInfo.Column — otherwise column 2 would lose its only witness.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestGateIgnoresCandidateColumnSnapshot(t *testing.T) {
	patchExamine(t, map[string]blkid.MDSuperblock{uuidA: activeMember(1, 2), uuidD: activeMember(2, 2)})
	volumeCR := gateVolumeCR(1, 1)
	volumeCR.Spec.StripeWidth = 2
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{
			NodeID: "node-this", NVMEoFNamespaceID: 1, State: k8s.StateSynced,
			PartitionUUID: uuidA, Column: ptrInt(1), Generation: ptr64(5),
		},
		{
			NodeID: "node-other", NVMEoFNamespaceID: 2, State: k8s.StateSynced,
			PartitionUUID: uuidD, Column: ptrInt(2), Generation: ptr64(5),
		},
	}
	candidateD := candidateWithUUID(uuidD)
	candidateD.Column = 1 // STALE pre-stop snapshot; the superblock says 2

	eligible, err := evaluateFreshnessGate(context.Background(), volumeCR, []blkid.DeviceInfo{candidateWithUUID(uuidA), candidateD})
	if err != nil {
		t.Fatalf("candidate must map by superblock (column 2), not its stale Column (1): %v", err)
	}
	if len(eligible) != 2 {
		t.Fatalf("eligible = %d, want 2", len(eligible))
	}
}

// The gate compares each superblock against the geometry the spec yields:
// rc=1 sw=2 is a 4-device 2-copy raid10. Passing Spec.ReplicaCount through as
// the mirror depth would map every reading to no column and fence. One
// examine per candidate.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestGateDerivesTheSuperblockGeometryFromTheSpec(t *testing.T) {
	examined := patchExamine(t, map[string]blkid.MDSuperblock{uuidA: activeMember(1, 2), uuidD: activeMember(2, 2)})
	volumeCR := gateVolumeCR(1, 1)
	volumeCR.Spec.StripeWidth = 2
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{
			NodeID: "node-this", NVMEoFNamespaceID: 1, State: k8s.StateSynced,
			PartitionUUID: uuidA, Column: ptrInt(1), Generation: ptr64(1),
		},
		{
			NodeID: "node-other", NVMEoFNamespaceID: 2, State: k8s.StateSynced,
			PartitionUUID: uuidD, Column: ptrInt(2), Generation: ptr64(1),
		},
	}

	_, err := evaluateFreshnessGate(context.Background(), volumeCR, []blkid.DeviceInfo{candidateWithUUID(uuidA), candidateWithUUID(uuidD)})
	if err != nil {
		t.Fatalf("rc=1 sw=2 with both columns witnessed must pass: %v", err)
	}
	if *examined != 2 {
		t.Fatalf("examined = %d, want 2: one examine per candidate", *examined)
	}
}

// A formatted column that never bumped (ceiling 0) still assembles when a
// complete reachable member is present — the upgrade-while-unmounted posture.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestGatePassesAtCeilingZeroWithCompleteCandidate(t *testing.T) {
	patchExamine(t, map[string]blkid.MDSuperblock{uuidA: activeMember(1, 1)})
	volumeCR := gateVolumeCR(0, 0)

	eligible, err := evaluateFreshnessGate(context.Background(), volumeCR, []blkid.DeviceInfo{candidateWithUUID(uuidA)})
	if err != nil {
		t.Fatalf("ceiling 0 with a complete candidate must witness: %v", err)
	}
	if len(eligible) != 1 {
		t.Fatalf("eligible = %d, want 1", len(eligible))
	}
}

// A recorded column outside 1..stripeWidth is impossible geometry — a corrupt
// or hand-edited status — and fences.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestGateFencesOnImpossibleColumn(t *testing.T) {
	patchExamine(t, map[string]blkid.MDSuperblock{uuidA: activeMember(1, 2)})
	volumeCR := gateVolumeCR(1, 1)
	volumeCR.Spec.StripeWidth = 2
	volumeCR.Status.Partitions[1].Column = ptrInt(7) // column 7 on a 2-wide volume

	_, err := evaluateFreshnessGate(context.Background(), volumeCR, []blkid.DeviceInfo{candidateWithUUID(uuidA)})
	if !errors.Is(err, ErrFreshnessFenced) {
		t.Fatalf("an out-of-range recorded column must fence: %v", err)
	}
	if !strings.Contains(err.Error(), "impossible column 7") {
		t.Fatalf("want a range fence, got %v", err)
	}
}

// A ranked identity-carrying entry with no recorded column violates the
// rank-with-position invariant and fences. The same entry without identity
// is exempt: it can neither block a column nor witness one.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestGateFencesOnRankWithoutColumn(t *testing.T) {
	patchExamine(t, map[string]blkid.MDSuperblock{uuidA: activeMember(1, 1)})

	volumeCR := gateVolumeCR(1, 1)
	volumeCR.Status.Partitions[1].Column = nil
	volumeCR.Status.Partitions[1].Generation = ptr64(5)
	_, err := evaluateFreshnessGate(context.Background(), volumeCR, []blkid.DeviceInfo{candidateWithUUID(uuidA)})
	if !errors.Is(err, ErrFreshnessFenced) {
		t.Fatalf("a ranked entry with no column must fence: %v", err)
	}
	if !strings.Contains(err.Error(), "generation 5") || !strings.Contains(err.Error(), "no recorded column") {
		t.Fatalf("want a rank-without-column fence, got %v", err)
	}

	exemptCR := gateVolumeCR(1, 1)
	exemptCR.Status.Partitions[1].PartitionUUID = ""
	exemptCR.Status.Partitions[1].Column = nil
	exemptCR.Status.Partitions[1].Generation = ptr64(5)
	eligible, err := evaluateFreshnessGate(context.Background(), exemptCR, []blkid.DeviceInfo{candidateWithUUID(uuidA)})
	if err != nil {
		t.Fatalf("an identity-less ranked ghost must not fence: %v", err)
	}
	if len(eligible) != 1 {
		t.Fatalf("eligible = %d, want 1 (the ghost neither blocks nor witnesses)", len(eligible))
	}
}

// A spec that cannot describe its own array (ReplicaCount 0) fails closed.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestGateFencesOnUndecidableGeometry(t *testing.T) {
	patchExamine(t, map[string]blkid.MDSuperblock{uuidA: activeMember(1, 1)})
	volumeCR := gateVolumeCR(1, 1)
	volumeCR.Spec.ReplicaCount = 0

	_, err := evaluateFreshnessGate(context.Background(), volumeCR, []blkid.DeviceInfo{candidateWithUUID(uuidA)})
	if !errors.Is(err, ErrFreshnessFenced) {
		t.Fatalf("an undecidable geometry must fence: %v", err)
	}
	if !strings.Contains(err.Error(), "geometry") {
		t.Fatalf("want a geometry fence, got %v", err)
	}
}

// noEntry marks a split-fixture copy the msvol has no entry for.
const noEntry = -1

// splitCopy is one copy of a split fixture: its msvol rank and recorded
// column, its reading (nil: the examine fails), and whether it is reachable.
type splitCopy struct {
	uuid       string
	generation int64
	column     int
	superblock *blkid.MDSuperblock
	mdUUID     string
	absent     bool
	state      string // the entry's state; "": Synced
	slot       *int   // the entry's recorded slot; nil: never observed positioned
}

// splitMember is the reading of a data-bearing copy in raid slot `slot`.
func splitMember(events, slot, copies int, arrayState string) *blkid.MDSuperblock {
	return &blkid.MDSuperblock{
		Events: events, Role: fmt.Sprintf("Active device %d", slot),
		ArrayState: arrayState, RaidDisks: len(arrayState), Copies: copies,
	}
}

// splitGate builds the CR and the candidates of a split fixture and stubs
// the examine with the copies' readings.
func splitGate(t *testing.T, replicaCount, stripeWidth int, copies []splitCopy) (*meshstorv1.MeshStorVolume, []blkid.DeviceInfo) {
	t.Helper()
	volumeCR := gateVolumeCR(0, 0)
	volumeCR.Spec.ReplicaCount = replicaCount
	volumeCR.Spec.StripeWidth = stripeWidth
	volumeCR.Status.Partitions = nil
	readings := make(map[string]blkid.MDSuperblock, len(copies))
	candidates := make([]blkid.DeviceInfo, 0, len(copies))
	for idx, fixtureCopy := range copies {
		if fixtureCopy.generation != noEntry {
			volumeCR.Status.Partitions = append(volumeCR.Status.Partitions, meshstorv1.MeshStorVolumePartition{
				NodeID: "node-" + fixtureCopy.uuid, NVMEoFNamespaceID: uint32(idx + 1), State: k8s.StateSynced, //nolint:gosec // a handful of fixture copies
				PartitionUUID: fixtureCopy.uuid, Column: ptrInt(fixtureCopy.column), Generation: ptr64(fixtureCopy.generation),
			})
			entry := &volumeCR.Status.Partitions[len(volumeCR.Status.Partitions)-1]
			entry.Slot = fixtureCopy.slot
			if fixtureCopy.state != "" {
				entry.State = fixtureCopy.state
			}
			// An entry never observed positioned records no column either.
			if fixtureCopy.column < 1 {
				entry.Column = nil
			}
		}
		if fixtureCopy.superblock != nil {
			readings[fixtureCopy.uuid] = *fixtureCopy.superblock
		}
		if fixtureCopy.absent {
			continue
		}
		candidate := candidateWithUUID(fixtureCopy.uuid)
		candidate.MDUUID = fixtureCopy.mdUUID
		candidates = append(candidates, candidate)
	}
	patchExamine(t, readings)

	return volumeCR, candidates
}

// A copy below its column's ceiling that reads as the column's last while
// every top-ranked copy of the column names its role missing is the old
// owner's side of a split and stays out of the argv; every other shape keeps
// the argv whole. A is the old owner's copy, B and C the new owner's;
// generation 1 is below the ceiling, 2 at it.
//
// Without the "names it missing" or the "last" test a copy mdadm needs stays
// out; without the leave-out, mdadm serves the old side's higher counter.
//
// An older table: a top-ranked copy that md failed before the new owner's
// first superblock write still shows A active. Another top-ranked copy shows
// that copy's slot missing while it shows the other's active, so its table
// was written earlier and does not vouch for A.
//
// A reused slot: once the new owner seats a copy L into A's slot, every table
// shows that slot active again. A's entry is Missing since the new owner's md
// array started without it, so "active" there vouches for A only while no
// other entry may hold the slot: one observed in place at it, or one that is
// not in place by the msvol and may have been seated since the last snapshot.
//
//nolint:paralleltest,funlen,maintidx // gomonkey rewrites process-global symbols; one table of shapes
func TestGateLeavesTheOldSideOfASplitOut(t *testing.T) {
	foreignMDUUID := "99999901-6223-44a4-9b2a-07d927c803a7"
	rebuilding := splitMember(42, 0, 2, "A.")
	rebuilding.RecoveryOffset = true
	seatedL := splitMember(6, 0, 2, "AA")
	seatedL.RecoveryOffset = true
	repinnedC := splitMember(38, 0, 3, "AA.")
	repinnedC.RecoveryOffset = true
	tests := []struct {
		name         string
		replicaCount int
		stripeWidth  int
		copies       []splitCopy
		wantArgv     []string
		wantFenced   bool
	}{
		{
			name: "split rc3: the old owner's copy stays out", replicaCount: 3, stripeWidth: 1,
			copies: []splitCopy{
				{uuid: "A", generation: 1, column: 1, superblock: splitMember(44, 0, 3, "A..")},
				{uuid: "B", generation: 2, column: 1, superblock: splitMember(8, 1, 3, ".AA")},
				{uuid: "C", generation: 2, column: 1, superblock: splitMember(8, 2, 3, ".AA")},
			},
			wantArgv: []string{"B", "C"},
		},
		{
			name: "split rc2", replicaCount: 2, stripeWidth: 1,
			copies: []splitCopy{
				{uuid: "A", generation: 1, column: 1, superblock: splitMember(44, 0, 2, "A.")},
				{uuid: "B", generation: 2, column: 1, superblock: splitMember(8, 1, 2, ".A")},
			},
			wantArgv: []string{"B"},
		},
		{
			name: "split raid10 sw2", replicaCount: 2, stripeWidth: 2,
			copies: []splitCopy{
				{uuid: "A1", generation: 1, column: 1, superblock: splitMember(44, 0, 2, "A.A.")},
				{uuid: "A2", generation: 1, column: 2, superblock: splitMember(44, 2, 2, "A.A.")},
				{uuid: "B1", generation: 2, column: 1, superblock: splitMember(8, 1, 2, ".A.A")},
				{uuid: "B2", generation: 2, column: 2, superblock: splitMember(8, 3, 2, ".A.A")},
			},
			wantArgv: []string{"B1", "B2"},
		},
		{
			name: "the new owner started but wrote nothing: A kept", replicaCount: 3, stripeWidth: 1,
			copies: []splitCopy{
				{uuid: "A", generation: 1, column: 1, superblock: splitMember(44, 0, 3, "A..")},
				{uuid: "B", generation: 2, column: 1, superblock: splitMember(8, 1, 3, "AAA")},
				{uuid: "C", generation: 2, column: 1, superblock: splitMember(8, 2, 3, "AAA")},
			},
			wantArgv: []string{"A", "B", "C"},
		},
		{
			name: "rank lag: the top-ranked copy names the lagging last copy active", replicaCount: 2, stripeWidth: 1,
			copies: []splitCopy{
				{uuid: "Y", generation: 1, column: 1, superblock: splitMember(15, 1, 2, ".A")},
				{uuid: "X", generation: 2, column: 1, superblock: splitMember(11, 0, 2, "AA")},
			},
			wantArgv: []string{"Y", "X"},
		},
		{
			name: "rank lag: the lagging copy is not last", replicaCount: 2, stripeWidth: 1,
			copies: []splitCopy{
				{uuid: "N", generation: 1, column: 1, superblock: splitMember(42, 0, 2, "AA")},
				{uuid: "X", generation: 2, column: 1, superblock: splitMember(42, 1, 2, "RA")},
			},
			wantArgv: []string{"N", "X"},
		},
		{
			name: "rank lag sw2: the lagging copies are not last", replicaCount: 2, stripeWidth: 2,
			copies: []splitCopy{
				{uuid: "N1", generation: 1, column: 1, superblock: splitMember(42, 0, 2, "AAAA")},
				{uuid: "N2", generation: 1, column: 2, superblock: splitMember(42, 2, 2, "AAAA")},
				{uuid: "X1", generation: 2, column: 1, superblock: splitMember(42, 1, 2, "RARA")},
				{uuid: "X2", generation: 2, column: 2, superblock: splitMember(42, 3, 2, "RARA")},
			},
			wantArgv: []string{"N1", "N2", "X1", "X2"},
		},
		{
			name: "rc3: a lagging copy that names another active is not last", replicaCount: 3, stripeWidth: 1,
			copies: []splitCopy{
				{uuid: "Q", generation: 1, column: 1, superblock: splitMember(42, 0, 3, "A.A")},
				{uuid: "P", generation: 2, column: 1, superblock: splitMember(42, 1, 3, ".A.")},
			},
			wantArgv: []string{"Q", "P"},
		},
		{
			name: "a third copy that rebuilt X names it active", replicaCount: 3, stripeWidth: 1,
			copies: []splitCopy{
				{uuid: "X", generation: 1, column: 1, superblock: splitMember(42, 1, 3, ".A.")},
				{uuid: "W", generation: 2, column: 1, superblock: splitMember(42, 0, 3, "A.A")},
				{uuid: "Z", generation: 2, column: 1, superblock: splitMember(42, 2, 3, ".AA")},
			},
			wantArgv: []string{"X", "W", "Z"},
		},
		{
			name: "the third copy that rebuilt X is unreachable: X stays out (accepted hole)", replicaCount: 3, stripeWidth: 1,
			copies: []splitCopy{
				{uuid: "X", generation: 1, column: 1, superblock: splitMember(42, 1, 3, ".A.")},
				{uuid: "W", generation: 2, column: 1, superblock: splitMember(42, 0, 3, "A.A")},
				{uuid: "Z", generation: 2, column: 1, superblock: splitMember(42, 2, 3, ".AA"), absent: true},
			},
			wantArgv: []string{"W"},
		},
		{
			name: "rc3: one top-ranked copy names A active", replicaCount: 3, stripeWidth: 1,
			copies: []splitCopy{
				{uuid: "A", generation: 1, column: 1, superblock: splitMember(44, 0, 3, "A..")},
				{uuid: "B", generation: 2, column: 1, superblock: splitMember(8, 1, 3, ".AA")},
				{uuid: "C", generation: 2, column: 1, superblock: splitMember(8, 2, 3, "AAA")},
			},
			wantArgv: []string{"A", "B", "C"},
		},
		{
			name: "sw2: only the split column's copy stays out", replicaCount: 2, stripeWidth: 2,
			copies: []splitCopy{
				{uuid: "A1", generation: 1, column: 1, superblock: splitMember(44, 0, 2, "A.AA")},
				{uuid: "A2", generation: 2, column: 2, superblock: splitMember(42, 2, 2, "AAAA")},
				{uuid: "B1", generation: 2, column: 1, superblock: splitMember(8, 1, 2, ".AAA")},
				{uuid: "B2", generation: 2, column: 2, superblock: splitMember(42, 3, 2, "AAAA")},
			},
			wantArgv: []string{"A2", "B1", "B2"},
		},
		{
			name: "raid10, column 2 tied: A2 stays and only A1 is left out (mdadm then refuses)", replicaCount: 2, stripeWidth: 2,
			copies: []splitCopy{
				{uuid: "A1", generation: 1, column: 1, superblock: splitMember(44, 0, 2, "A.A.")},
				{uuid: "A2", generation: 2, column: 2, superblock: splitMember(44, 2, 2, "A.A.")},
				{uuid: "B1", generation: 2, column: 1, superblock: splitMember(8, 1, 2, ".A.A")},
				{uuid: "B2", generation: 2, column: 2, superblock: splitMember(8, 3, 2, ".A.A")},
			},
			wantArgv: []string{"A2", "B1", "B2"},
		},
		{
			name: "below-ceiling spare is not judged", replicaCount: 2, stripeWidth: 1,
			copies: []splitCopy{
				{uuid: "S", generation: 1, column: 1, superblock: &blkid.MDSuperblock{Events: 42, Role: "spare", ArrayState: ".A", RaidDisks: 2, Copies: 2}},
				{uuid: "B", generation: 2, column: 1, superblock: splitMember(42, 1, 2, ".A")},
			},
			wantArgv: []string{"S", "B"},
		},
		{
			name: "below-ceiling rebuilding copy is kept", replicaCount: 2, stripeWidth: 1,
			copies: []splitCopy{
				{uuid: "R", generation: 1, column: 1, superblock: rebuilding},
				{uuid: "B", generation: 2, column: 1, superblock: splitMember(42, 1, 2, ".A")},
			},
			wantArgv: []string{"R", "B"},
		},
		{
			name: "below-ceiling incomplete replacement is kept", replicaCount: 2, stripeWidth: 1,
			copies: []splitCopy{
				{uuid: "I", generation: 1, column: 1, superblock: &blkid.MDSuperblock{
					Events: 42, Role: "Replacement device 0", ArrayState: "R.", RaidDisks: 2, Copies: 2, RecoveryOffset: true,
				}},
				{uuid: "B", generation: 2, column: 1, superblock: splitMember(42, 1, 2, ".A")},
			},
			wantArgv: []string{"I", "B"},
		},
		{
			name: "never-run copy is not judged", replicaCount: 2, stripeWidth: 1,
			copies: []splitCopy{
				{uuid: "E", generation: 1, column: 1, superblock: &blkid.MDSuperblock{Events: 0, Role: "Active device 0", ArrayState: "A.", RaidDisks: 2, Copies: 2}},
				{uuid: "B", generation: 2, column: 1, superblock: splitMember(42, 1, 2, ".A")},
			},
			wantArgv: []string{"E", "B"},
		},
		{
			name: "copy of another geometry maps to no column", replicaCount: 2, stripeWidth: 1,
			copies: []splitCopy{
				{uuid: "G", generation: 1, column: 1, superblock: splitMember(42, 0, 3, "A..")},
				{uuid: "B", generation: 2, column: 1, superblock: splitMember(42, 1, 2, ".A")},
			},
			wantArgv: []string{"G", "B"},
		},
		{
			name: "a top-ranked copy with a short Array State cannot judge", replicaCount: 2, stripeWidth: 1,
			copies: []splitCopy{
				{uuid: "A", generation: 1, column: 1, superblock: splitMember(42, 0, 2, "A.")},
				{uuid: "B", generation: 2, column: 1, superblock: &blkid.MDSuperblock{Events: 42, Role: "Active device 1", ArrayState: ".", RaidDisks: 2, Copies: 2}},
			},
			wantArgv: []string{"A", "B"},
		},
		{
			name: "a copy whose own role reads missing is undecided", replicaCount: 2, stripeWidth: 1,
			copies: []splitCopy{
				{uuid: "A", generation: 1, column: 1, superblock: splitMember(42, 0, 2, ".A")},
				{uuid: "B", generation: 2, column: 1, superblock: splitMember(42, 1, 2, ".A")},
			},
			wantArgv: []string{"A", "B"},
		},
		{
			name: "an entry-less last copy is judged and stays out", replicaCount: 2, stripeWidth: 1,
			copies: []splitCopy{
				{uuid: "A", generation: noEntry, superblock: splitMember(42, 0, 2, "A.")},
				{uuid: "B", generation: 2, column: 1, superblock: splitMember(42, 1, 2, ".A")},
			},
			wantArgv: []string{"B"},
		},
		{
			name: "a top-ranked last copy is never judged", replicaCount: 2, stripeWidth: 1,
			copies: []splitCopy{
				{uuid: "A", generation: 2, column: 1, superblock: splitMember(42, 0, 2, "A.")},
				{uuid: "B", generation: 2, column: 1, superblock: splitMember(42, 1, 2, ".A")},
			},
			wantArgv: []string{"A", "B"},
		},
		{
			name: "an unreadable below-ceiling copy fences", replicaCount: 2, stripeWidth: 1,
			copies: []splitCopy{
				{uuid: "A", generation: 1, column: 1},
				{uuid: "B", generation: 2, column: 1, superblock: splitMember(42, 1, 2, ".A")},
			},
			wantFenced: true,
		},
		{
			name: "an unreadable entry-less copy fences", replicaCount: 2, stripeWidth: 1,
			copies: []splitCopy{
				{uuid: "A", generation: noEntry},
				{uuid: "B", generation: 2, column: 1, superblock: splitMember(42, 1, 2, ".A")},
			},
			wantFenced: true,
		},
		{
			name: "an unreadable foreign copy is not judged", replicaCount: 2, stripeWidth: 1,
			copies: []splitCopy{
				{uuid: "A", generation: noEntry, mdUUID: foreignMDUUID},
				{uuid: "B", generation: 2, column: 1, superblock: splitMember(42, 1, 2, ".A")},
			},
			wantArgv: []string{"A", "B"},
		},
		{
			name: "an unreadable top-ranked copy stays", replicaCount: 2, stripeWidth: 1,
			copies: []splitCopy{
				{uuid: "A", generation: 2, column: 1},
				{uuid: "B", generation: 2, column: 1, superblock: splitMember(42, 1, 2, ".A")},
			},
			wantArgv: []string{"A", "B"},
		},
		{
			name: "split rc3 with a top-ranked copy unreadable fences", replicaCount: 3, stripeWidth: 1,
			copies: []splitCopy{
				{uuid: "A", generation: 1, column: 1, superblock: splitMember(44, 0, 3, "A..")},
				{uuid: "B", generation: 2, column: 1, superblock: splitMember(8, 1, 3, ".AA")},
				{uuid: "C", generation: 2, column: 1},
			},
			wantFenced: true,
		},
		{
			name: "an unreadable top-ranked copy fences even when another names A active", replicaCount: 3, stripeWidth: 1,
			copies: []splitCopy{
				{uuid: "A", generation: 1, column: 1, superblock: splitMember(44, 0, 3, "A..")},
				{uuid: "B", generation: 2, column: 1, superblock: splitMember(8, 1, 3, "AAA")},
				{uuid: "C", generation: 2, column: 1},
			},
			wantFenced: true,
		},
		{
			name: "a copy of another array at the ceiling vouches for nothing", replicaCount: 2, stripeWidth: 1,
			copies: []splitCopy{
				{uuid: "A", generation: 1, column: 1, superblock: splitMember(44, 0, 2, "A.")},
				{uuid: "B", generation: 2, column: 1, superblock: splitMember(8, 1, 2, ".A")},
				{uuid: "F", generation: 2, column: 1, superblock: splitMember(42, 0, 2, "AA"), mdUUID: foreignMDUUID},
			},
			wantArgv: []string{"B", "F"},
		},
		{
			name: "the third copy that may name X active is unreadable: fences", replicaCount: 3, stripeWidth: 1,
			copies: []splitCopy{
				{uuid: "X", generation: 1, column: 1, superblock: splitMember(42, 1, 3, ".A.")},
				{uuid: "W", generation: 2, column: 1, superblock: splitMember(42, 0, 3, "A.A")},
				{uuid: "Z", generation: 2, column: 1},
			},
			wantFenced: true,
		},
		{
			name: "an unreadable top-ranked copy where nobody stays out does not fence", replicaCount: 3, stripeWidth: 1,
			copies: []splitCopy{
				{uuid: "A", generation: 1, column: 1, superblock: splitMember(42, 0, 3, "AAA")},
				{uuid: "B", generation: 2, column: 1, superblock: splitMember(42, 1, 3, "AAA")},
				{uuid: "C", generation: 2, column: 1},
			},
			wantArgv: []string{"A", "B", "C"},
		},
		{
			name: "older table: C failed before the new owner's first superblock write", replicaCount: 3, stripeWidth: 1,
			copies: []splitCopy{
				{uuid: "A", generation: 1, column: 1, superblock: splitMember(45, 0, 3, "A..")},
				{uuid: "B", generation: 2, column: 1, superblock: splitMember(10, 1, 3, ".A.")},
				{uuid: "C", generation: 2, column: 1, superblock: splitMember(1, 2, 3, "AAA")},
			},
			wantArgv: []string{"B", "C"},
		},
		{
			name: "older table: B failed as the new owner started", replicaCount: 3, stripeWidth: 1,
			copies: []splitCopy{
				{uuid: "A", generation: 1, column: 1, superblock: splitMember(45, 0, 3, "A..")},
				{uuid: "B", generation: 2, column: 1, superblock: splitMember(1, 1, 3, "AAA")},
				{uuid: "C", generation: 2, column: 1, superblock: splitMember(10, 2, 3, "..A")},
			},
			wantArgv: []string{"B", "C"},
		},
		{
			name: "two top-ranked copies that show each other missing both count", replicaCount: 3, stripeWidth: 1,
			copies: []splitCopy{
				{uuid: "X", generation: 1, column: 1, superblock: splitMember(42, 0, 3, "A..")},
				{uuid: "U", generation: 2, column: 1, superblock: splitMember(42, 1, 3, "AA.")},
				{uuid: "W", generation: 2, column: 1, superblock: splitMember(42, 2, 3, "A.A")},
			},
			wantArgv: []string{"X", "U", "W"},
		},
		{
			name: "older table: a third copy that both copies of such a pair show missing", replicaCount: 4, stripeWidth: 1,
			copies: []splitCopy{
				{uuid: "X", generation: 1, column: 1, superblock: splitMember(42, 0, 4, "A...")},
				{uuid: "U", generation: 2, column: 1, superblock: splitMember(42, 1, 4, ".A..")},
				{uuid: "W", generation: 2, column: 1, superblock: splitMember(42, 2, 4, "..A.")},
				{uuid: "T", generation: 2, column: 1, superblock: splitMember(8, 3, 4, "AAAA")},
			},
			wantArgv: []string{"U", "W", "T"},
		},
		{
			name: "a table that cannot be judged is not older and still vouches", replicaCount: 3, stripeWidth: 1,
			copies: []splitCopy{
				{uuid: "X", generation: 1, column: 1, superblock: splitMember(42, 0, 3, "A..")},
				{uuid: "U", generation: 2, column: 1, superblock: splitMember(42, 1, 3, ".A.")},
				{uuid: "W", generation: 2, column: 1, superblock: &blkid.MDSuperblock{Events: 42, Role: "Active device 2", ArrayState: ".", RaidDisks: 3, Copies: 3}},
			},
			wantArgv: []string{"X", "U", "W"},
		},
		{
			name: "raid10: a copy of the other column makes no table older", replicaCount: 2, stripeWidth: 2,
			copies: []splitCopy{
				{uuid: "A1", generation: 1, column: 1, superblock: splitMember(44, 0, 2, "A.A.")},
				{uuid: "A2", generation: 2, column: 2, superblock: splitMember(44, 2, 2, "A.A.")},
				{uuid: "B1", generation: 2, column: 1, superblock: splitMember(8, 1, 2, "AAAA")},
				{uuid: "B2", generation: 2, column: 2, superblock: splitMember(8, 3, 2, "AAAA")},
			},
			wantArgv: []string{"A1", "A2", "B1", "B2"},
		},
		{
			name: "reused slot rc2: the copy seated into A's slot does not vouch for A", replicaCount: 2, stripeWidth: 1,
			copies: []splitCopy{
				{uuid: "A", generation: 1, column: 1, state: k8s.StateMissing, slot: ptrInt(0), superblock: splitMember(42, 0, 2, "A.")},
				{uuid: "B", generation: 2, column: 1, slot: ptrInt(1), superblock: splitMember(21, 1, 2, "AA")},
				{uuid: "L", generation: 2, column: 1, slot: ptrInt(0), superblock: splitMember(21, 0, 2, "AA")},
			},
			wantArgv: []string{"B", "L"},
		},
		{
			name: "reused slot: L still rebuilds", replicaCount: 2, stripeWidth: 1,
			copies: []splitCopy{
				{uuid: "A", generation: 1, column: 1, state: k8s.StateMissing, slot: ptrInt(0), superblock: splitMember(43, 0, 2, "A.")},
				{uuid: "B", generation: 2, column: 1, slot: ptrInt(1), superblock: splitMember(6, 1, 2, "AA")},
				{uuid: "L", generation: 0, column: 1, state: k8s.StateSyncing, slot: ptrInt(0), superblock: seatedL},
			},
			wantArgv: []string{"B", "L"},
		},
		{
			name: "reused slot: L was seated and never observed, so its entry records no slot", replicaCount: 2, stripeWidth: 1,
			copies: []splitCopy{
				{uuid: "A", generation: 1, column: 1, state: k8s.StateMissing, slot: ptrInt(0), superblock: splitMember(43, 0, 2, "A.")},
				{uuid: "B", generation: 2, column: 1, slot: ptrInt(1), superblock: splitMember(6, 1, 2, "AA")},
				{uuid: "L", generation: 0, state: k8s.StateCreated, superblock: seatedL},
			},
			wantArgv: []string{"B", "L"},
		},
		{
			name: "reused slot rc3", replicaCount: 3, stripeWidth: 1,
			copies: []splitCopy{
				{uuid: "A", generation: 1, column: 1, state: k8s.StateMissing, slot: ptrInt(0), superblock: splitMember(44, 0, 3, "A..")},
				{uuid: "B", generation: 2, column: 1, slot: ptrInt(1), superblock: splitMember(38, 1, 3, "AAA")},
				{uuid: "C", generation: 2, column: 1, slot: ptrInt(2), superblock: splitMember(38, 2, 3, "AAA")},
				{uuid: "L", generation: 2, column: 1, slot: ptrInt(0), superblock: splitMember(38, 0, 3, "AAA")},
			},
			wantArgv: []string{"B", "C", "L"},
		},
		{
			name: "reused slot: L then ran alone below the ceiling and B still vouches for L", replicaCount: 2, stripeWidth: 1,
			copies: []splitCopy{
				{uuid: "A", generation: 1, column: 1, state: k8s.StateMissing, slot: ptrInt(0), superblock: splitMember(42, 0, 2, "A.")},
				{uuid: "B", generation: 2, column: 1, slot: ptrInt(1), superblock: splitMember(21, 1, 2, "AA")},
				{uuid: "L", generation: 1, column: 1, slot: ptrInt(0), superblock: splitMember(25, 0, 2, "A.")},
			},
			wantArgv: []string{"B", "L"},
		},
		{
			name: "reused slot raid10: one column refilled, the other not yet", replicaCount: 2, stripeWidth: 2,
			copies: []splitCopy{
				{uuid: "A1", generation: 1, column: 1, state: k8s.StateMissing, slot: ptrInt(0), superblock: splitMember(44, 0, 2, "A.A.")},
				{uuid: "A2", generation: 1, column: 2, state: k8s.StateMissing, slot: ptrInt(2), superblock: splitMember(44, 2, 2, "A.A.")},
				{uuid: "B1", generation: 2, column: 1, slot: ptrInt(1), superblock: splitMember(28, 1, 2, "AA.A")},
				{uuid: "B2", generation: 2, column: 2, slot: ptrInt(3), superblock: splitMember(28, 3, 2, "AA.A")},
				{uuid: "N1", generation: 2, column: 1, slot: ptrInt(0), superblock: splitMember(28, 0, 2, "AA.A")},
			},
			wantArgv: []string{"B1", "B2", "N1"},
		},
		{
			name: "reused slot: an entry-less A", replicaCount: 2, stripeWidth: 1,
			copies: []splitCopy{
				{uuid: "A", generation: noEntry, superblock: splitMember(42, 0, 2, "A.")},
				{uuid: "B", generation: 2, column: 1, slot: ptrInt(1), superblock: splitMember(21, 1, 2, "AA")},
				{uuid: "L", generation: 2, column: 1, slot: ptrInt(0), superblock: splitMember(21, 0, 2, "AA")},
			},
			wantArgv: []string{"B", "L"},
		},
		{
			name: "A is Missing and no other entry records its slot: the vouch counts", replicaCount: 3, stripeWidth: 1,
			copies: []splitCopy{
				{uuid: "A", generation: 1, column: 1, state: k8s.StateMissing, slot: ptrInt(0), superblock: splitMember(44, 0, 3, "A..")},
				{uuid: "B", generation: 2, column: 1, slot: ptrInt(1), superblock: splitMember(8, 1, 3, "AAA")},
				{uuid: "C", generation: 2, column: 1, slot: ptrInt(2), superblock: splitMember(8, 2, 3, "AAA")},
			},
			wantArgv: []string{"A", "B", "C"},
		},
		{
			name: "raid10: a slot recorded in the other column is not A1's", replicaCount: 2, stripeWidth: 2,
			copies: []splitCopy{
				{uuid: "A1", generation: 1, column: 1, state: k8s.StateMissing, slot: ptrInt(0), superblock: splitMember(44, 0, 2, "A.AA")},
				{uuid: "A2", generation: 2, column: 2, slot: ptrInt(2), superblock: splitMember(8, 2, 2, "AAAA")},
				{uuid: "B1", generation: 2, column: 1, slot: ptrInt(1), superblock: splitMember(8, 1, 2, "AAAA")},
				{uuid: "B2", generation: 2, column: 2, slot: ptrInt(3), superblock: splitMember(8, 3, 2, "AAAA")},
			},
			wantArgv: []string{"A1", "A2", "B1", "B2"},
		},
		{
			name: "an entry that is Deleting or Requested holds no slot", replicaCount: 2, stripeWidth: 1,
			copies: []splitCopy{
				{uuid: "A", generation: 1, column: 1, state: k8s.StateMissing, slot: ptrInt(0), superblock: splitMember(42, 0, 2, "A.")},
				{uuid: "B", generation: 2, column: 1, slot: ptrInt(1), superblock: splitMember(21, 1, 2, "AA")},
				{uuid: "D", generation: 0, column: 1, state: k8s.StateDeleting, slot: ptrInt(0), absent: true},
				{uuid: "Q", generation: 0, state: k8s.StateRequested, absent: true},
			},
			wantArgv: []string{"A", "B"},
		},
		{
			name: "reused slot: L reads Syncing and no snapshot recorded its slot yet", replicaCount: 2, stripeWidth: 1,
			copies: []splitCopy{
				{uuid: "A", generation: 1, column: 1, state: k8s.StateMissing, slot: ptrInt(0), superblock: splitMember(43, 0, 2, "A.")},
				{uuid: "B", generation: 2, column: 1, slot: ptrInt(1), superblock: splitMember(6, 1, 2, "AA")},
				{uuid: "L", generation: 0, state: k8s.StateSyncing, superblock: seatedL},
			},
			wantArgv: []string{"B", "L"},
		},
		{
			name: "reused slot: L was never observed, then ran alone: it is not Missing, so B still vouches for it", replicaCount: 2, stripeWidth: 1,
			copies: []splitCopy{
				{uuid: "A", generation: 1, column: 1, state: k8s.StateMissing, slot: ptrInt(0), superblock: splitMember(42, 0, 2, "A.")},
				{uuid: "B", generation: 2, column: 1, slot: ptrInt(1), superblock: splitMember(21, 1, 2, "AA")},
				{uuid: "L", generation: 0, state: k8s.StateCreated, superblock: splitMember(25, 0, 2, "A.")},
			},
			wantArgv: []string{"B", "L"},
		},
		{
			name: "reused slot: L was seated while its entry still reads Creating", replicaCount: 2, stripeWidth: 1,
			copies: []splitCopy{
				{uuid: "A", generation: 1, column: 1, state: k8s.StateMissing, slot: ptrInt(0), superblock: splitMember(43, 0, 2, "A.")},
				{uuid: "B", generation: 2, column: 1, slot: ptrInt(1), superblock: splitMember(6, 1, 2, "AA")},
				{uuid: "L", generation: 0, state: k8s.StateCreating, superblock: seatedL},
			},
			wantArgv: []string{"B", "L"},
		},
		{
			name: "reused slot: a returning copy pinned into A's slot still reads Missing at its old slot", replicaCount: 3, stripeWidth: 1,
			copies: []splitCopy{
				{uuid: "A", generation: 1, column: 1, state: k8s.StateMissing, slot: ptrInt(0), superblock: splitMember(44, 0, 3, "A..")},
				{uuid: "B", generation: 2, column: 1, slot: ptrInt(1), superblock: splitMember(38, 1, 3, "AA.")},
				{uuid: "C", generation: 1, column: 1, state: k8s.StateMissing, slot: ptrInt(2), superblock: repinnedC},
			},
			wantArgv: []string{"B", "C"},
		},
		{
			name: "reused slot: a failed copy pinned into A's slot still reads Faulty at its old slot", replicaCount: 3, stripeWidth: 1,
			copies: []splitCopy{
				{uuid: "A", generation: 1, column: 1, state: k8s.StateMissing, slot: ptrInt(0), superblock: splitMember(44, 0, 3, "A..")},
				{uuid: "B", generation: 2, column: 1, slot: ptrInt(1), superblock: splitMember(38, 1, 3, "AA.")},
				{uuid: "C", generation: 1, column: 1, state: k8s.StateFaulty, slot: ptrInt(2), superblock: repinnedC},
			},
			wantArgv: []string{"B", "C"},
		},
		{
			name: "reused slot: an idle spare md may have activated still reads Spare at its old slot", replicaCount: 3, stripeWidth: 1,
			copies: []splitCopy{
				{uuid: "A", generation: 1, column: 1, state: k8s.StateMissing, slot: ptrInt(0), superblock: splitMember(44, 0, 3, "A..")},
				{uuid: "B", generation: 2, column: 1, slot: ptrInt(1), superblock: splitMember(38, 1, 3, "AA.")},
				{uuid: "C", generation: 1, column: 1, state: k8s.StateIdleSpare, slot: ptrInt(2), superblock: repinnedC},
			},
			wantArgv: []string{"B", "C"},
		},
		{
			name: "a copy being replaced that is recorded at another slot holds none of A's", replicaCount: 3, stripeWidth: 1,
			copies: []splitCopy{
				{uuid: "A", generation: 1, column: 1, state: k8s.StateMissing, slot: ptrInt(0), superblock: splitMember(44, 0, 3, "A..")},
				{uuid: "B", generation: 2, column: 1, state: k8s.StateWantReplacement, slot: ptrInt(1), superblock: splitMember(8, 1, 3, "AAA")},
				{uuid: "C", generation: 2, column: 1, state: k8s.StateReplacing, slot: ptrInt(2), superblock: splitMember(8, 2, 3, "AAA")},
			},
			wantArgv: []string{"A", "B", "C"},
		},
		{
			name: "raid10: a Missing copy of the other column holds none of A1's slots", replicaCount: 2, stripeWidth: 2,
			copies: []splitCopy{
				{uuid: "A1", generation: 1, column: 1, state: k8s.StateMissing, slot: ptrInt(0), superblock: splitMember(44, 0, 2, "A.A.")},
				{uuid: "A2", generation: 1, column: 2, state: k8s.StateMissing, slot: ptrInt(2), superblock: splitMember(44, 2, 2, "A.A.")},
				{uuid: "B1", generation: 2, column: 1, slot: ptrInt(1), superblock: splitMember(8, 1, 2, "AAAA")},
				{uuid: "B2", generation: 2, column: 2, slot: ptrInt(3), superblock: splitMember(8, 3, 2, "AAAA")},
			},
			wantArgv: []string{"A1", "A2", "B1", "B2"},
		},
		{
			name: "reused slot: a table that cannot be judged does not vouch either", replicaCount: 2, stripeWidth: 1,
			copies: []splitCopy{
				{uuid: "A", generation: 1, column: 1, state: k8s.StateMissing, slot: ptrInt(0), superblock: splitMember(42, 0, 2, "A.")},
				{uuid: "B", generation: 2, column: 1, slot: ptrInt(1), superblock: &blkid.MDSuperblock{Events: 21, Role: "Active device 1", ArrayState: ".", RaidDisks: 2, Copies: 2}},
				{uuid: "L", generation: 2, column: 1, slot: ptrInt(0), superblock: splitMember(21, 0, 2, "AA")},
			},
			wantArgv: []string{"B", "L"},
		},
		{
			name: "A marked for replacement is not Missing: the gate keeps the vouch", replicaCount: 2, stripeWidth: 1,
			copies: []splitCopy{
				{uuid: "A", generation: 1, column: 1, state: k8s.StateWantReplacement, slot: ptrInt(0), superblock: splitMember(42, 0, 2, "A.")},
				{uuid: "B", generation: 2, column: 1, slot: ptrInt(1), superblock: splitMember(21, 1, 2, "AA")},
				{uuid: "L", generation: 2, column: 1, slot: ptrInt(0), superblock: splitMember(21, 0, 2, "AA")},
			},
			wantArgv: []string{"A", "B", "L"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			volumeCR, candidates := splitGate(t, tt.replicaCount, tt.stripeWidth, tt.copies)

			eligible, err := evaluateFreshnessGate(context.Background(), volumeCR, candidates)
			if tt.wantFenced {
				if !errors.Is(err, ErrFreshnessFenced) {
					t.Fatalf("err = %v, want ErrFreshnessFenced", err)
				}

				return
			}
			if err != nil {
				t.Fatalf("gate errored: %v", err)
			}
			argv := partitionUUIDsOf(eligible)
			if !slices.Equal(argv, tt.wantArgv) {
				t.Fatalf("argv = %v, want %v", argv, tt.wantArgv)
			}
		})
	}
}
