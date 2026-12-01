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
