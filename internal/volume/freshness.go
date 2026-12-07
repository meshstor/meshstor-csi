// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/samber/lo"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/mdraid"
	"github.com/meshstor/meshstor-csi/internal/volumeid"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/pkg/csilog"
)

// ErrFreshnessFenced is the fail-closed gate verdict. Retryable everywhere:
// the fresher copy may become reachable on the next attempt.
var ErrFreshnessFenced = errors.New("freshness gate fenced the assembly")

// evaluateFreshnessGate decides whether the caller's reachable candidates may
// be assembled: a stale copy must never become the array's authority while a
// provably fresher copy exists but is unreachable. It returns the argv-eligible
// candidates (a Deleting entry's candidate is dropped from the witness set AND
// the argv: a decommission leftover can stay tied at the ceiling until the
// survivors are bumped past it; so is a quarantined candidate: the reassembly
// scans keep it, and its export can outlive the move by one prune tick; and so
// is the old owner's side of a split, below).
//
// Columns are physical on both sides: CR entries bucket by their recorded
// Column (k8s.ColMaxByColumn); a candidate's column comes from its own MD
// superblock (GetSuperblockColumn over the Device Role under the spec's
// geometry) — never from DeviceInfo.Column, a pre-stop snapshot that may be
// stale, and never from the GPT UUID, which names the column the member was
// intended for, not the one the kernel mirrored its data in.
//
// Every column 1..stripeWidth needs an attributable CR entry AND a witness:
// a reachable candidate whose superblock maps to the column, whose CR entry
// agrees (or records no column) and is at the column's generation ceiling,
// whose superblock is this volume's, and whose copy is data-bearing (events
// counter not empty) and complete (no Recovery Offset). An unreadable
// superblock witnesses nothing; it stays argv-eligible only when top-ranked or
// of another array, and fences otherwise.
//
// Fenced before witnessing: an undecidable spec geometry; an identity-carrying
// entry ranked without a recorded column; a recorded column outside
// 1..stripeWidth. The never-formatted bypass is the caller's job.
//
//nolint:gocognit,gocyclo,funlen,maintidx // one fail-closed pipeline: geometry, backstops, exclusion, witnesses, coverage, split leave-out
func evaluateFreshnessGate(ctx context.Context, volumeCR *meshstorv1.MeshStorVolume, candidates []blkid.DeviceInfo) ([]blkid.DeviceInfo, error) {
	stripeWidth := max(volumeCR.Spec.StripeWidth, 1)
	_, _, raidDisks, err := mdraid.DetermineRAIDLevel(volumeCR.Spec.ReplicaCount, stripeWidth)
	if err != nil {
		return nil, fmt.Errorf("%w: undecidable geometry: %w", ErrFreshnessFenced, err)
	}
	copies := raidDisks / stripeWidth
	mdDeviceUUID := volumeid.GetMDDeviceUUID(volumeCR.Name)

	entryByUUID := make(map[string]meshstorv1.MeshStorVolumePartition, len(volumeCR.Status.Partitions))
	for _, entry := range volumeCR.Status.Partitions {
		if entry.PartitionUUID == "" {
			continue
		}
		if k8s.GenerationValue(entry) >= 1 && (entry.Column == nil || *entry.Column < 1) {
			return nil, fmt.Errorf("%w: entry %s/%d carries generation %d with no recorded column",
				ErrFreshnessFenced, entry.NodeID, entry.NVMEoFNamespaceID, k8s.GenerationValue(entry))
		}
		entryByUUID[entry.PartitionUUID] = entry
	}

	colMax := k8s.ColMaxByColumn(volumeCR.Status.Partitions)
	for column := range colMax {
		if column < 1 || column > stripeWidth {
			return nil, fmt.Errorf("%w: impossible column %d for stripeWidth %d", ErrFreshnessFenced, column, stripeWidth)
		}
	}

	// A record is matched by UUID alone: the gate has no holder node, and a
	// false match only drops a candidate.
	quarantinedUUIDs := lo.SliceToMap(volumeCR.Status.QuarantinedPartitions, func(record meshstorv1.MeshStorVolumePartition) (string, bool) { return record.PartitionUUID, true })

	eligible := make([]blkid.DeviceInfo, 0, len(candidates))
	for _, candidate := range candidates {
		if quarantinedUUIDs[candidate.PartitionUUID] {
			csilog.LogWarningS(ctx, "gate: excluding a quarantined candidate from the witness set and the assemble argv",
				"partitionUUID", candidate.PartitionUUID)

			continue
		}
		entry, known := entryByUUID[candidate.PartitionUUID]
		if known && entry.State == k8s.StateDeleting {
			csilog.LogWarningS(ctx, "gate: excluding a Deleting candidate from the witness set and the assemble argv",
				"partitionUUID", candidate.PartitionUUID)

			continue
		}
		eligible = append(eligible, candidate)
	}

	witnessed := make(map[int]bool, stripeWidth)
	readings := make([]*blkid.MDSuperblock, len(eligible)) // nil: unreadable, examineErrs says why
	examineErrs := make([]error, len(eligible))
	for idx := range eligible {
		candidate := &eligible[idx] // by pointer: the reading is memoized on the DeviceInfo the caller assembles from
		superblock, examineErr := candidate.ExamineMDSuperblock(ctx)
		if examineErr != nil {
			csilog.LogWarningS(ctx, "gate: candidate superblock unreadable; disqualified as witness",
				"partitionUUID", candidate.PartitionUUID, "error", examineErr.Error())
			examineErrs[idx] = examineErr

			continue
		}
		readings[idx] = &superblock
		column := superblock.GetSuperblockColumn(raidDisks, copies)
		if column == blkid.ColumnNone {
			if superblock.Events > 0 {
				csilog.LogWarningS(ctx, "gate: data-bearing candidate maps to no column; witnesses nothing",
					"partitionUUID", candidate.PartitionUUID, "role", superblock.Role, "raidDisks", superblock.RaidDisks, "copies", superblock.Copies)
			}

			continue
		}
		entry, known := entryByUUID[candidate.PartitionUUID]
		if !known || k8s.GenerationValue(entry) != colMax[column] {
			continue
		}
		if entry.Column != nil && *entry.Column >= 1 && *entry.Column != column {
			csilog.LogErrorS(ctx, nil, "gate: recorded column disagrees with the superblock role; disqualified as witness",
				"partitionUUID", candidate.PartitionUUID, "recordedColumn", *entry.Column, "superblockColumn", column)

			continue
		}
		if candidate.MDUUID != "" && !volumeid.IsMDUUIDMatch(candidate.MDUUID, mdDeviceUUID) {
			continue
		}
		if superblock.Events <= 0 || superblock.RecoveryOffset {
			continue
		}
		witnessed[column] = true
	}

	for column := 1; column <= stripeWidth; column++ {
		ceiling, attributed := colMax[column]
		if !attributed {
			return nil, fmt.Errorf("%w: column %d has no attributable CR entry", ErrFreshnessFenced, column)
		}
		if !witnessed[column] {
			return nil, fmt.Errorf("%w: column %d requires a reachable complete member at generation %d", ErrFreshnessFenced, column, ceiling)
		}
	}

	// A copy below its column's ceiling that reads as the column's last while
	// every top-ranked copy of the column names its role missing ran in another
	// md array: the old owner's side of a split. mdadm would pick it by its
	// higher events counter, so it stays out and the split-brain check judges it.
	columns := make([]int, len(eligible)) // readable: by its superblock; unreadable: by its recorded column
	topRanked := make([]bool, len(eligible))
	foreign := make([]bool, len(eligible))
	for idx, candidate := range eligible {
		foreign[idx] = candidate.MDUUID != "" && !volumeid.IsMDUUIDMatch(candidate.MDUUID, mdDeviceUUID)
		entry, known := entryByUUID[candidate.PartitionUUID]
		columns[idx] = blkid.ColumnNone
		if readings[idx] != nil {
			columns[idx] = readings[idx].GetSuperblockColumn(raidDisks, copies)
		} else if known && entry.Column != nil {
			columns[idx] = *entry.Column
		}
		ceiling, attributed := colMax[columns[idx]]
		topRanked[idx] = !foreign[idx] && known && attributed && k8s.GenerationValue(entry) == ceiling
	}
	argv := make([]blkid.DeviceInfo, 0, len(eligible))
	for idx, candidate := range eligible {
		superblock := readings[idx]
		if foreign[idx] || topRanked[idx] {
			argv = append(argv, candidate)

			continue
		}
		// Unjudged, the assembly loop's second read could hand it to mdadm.
		if superblock == nil {
			return nil, fmt.Errorf("%w: candidate %s is unreadable and not top-ranked: %w", ErrFreshnessFenced, candidate.PartitionUUID, examineErrs[idx])
		}
		slot := superblock.GetSuperblockSlot()
		last, decided := superblock.LastOfColumn()
		if superblock.Events <= 0 || slot < 0 || columns[idx] == blkid.ColumnNone || !last || !decided {
			argv = append(argv, candidate)

			continue
		}
		// Every top-ranked copy of the column must show the slot missing. An
		// unreadable one fences (it may name the copy active); an undecidable table keeps it.
		vouched, witnesses := false, []string{}
		for other := range eligible {
			if !topRanked[other] || columns[other] != columns[idx] {
				continue
			}
			witness := readings[other]
			if witness == nil {
				return nil, fmt.Errorf("%w: judging %s, top-ranked %s of column %d is unreadable: %w",
					ErrFreshnessFenced, candidate.PartitionUUID, eligible[other].PartitionUUID, columns[idx], examineErrs[other])
			}
			witnesses = append(witnesses, fmt.Sprintf("%s events=%d arrayState=%s", eligible[other].PartitionUUID, witness.Events, witness.ArrayState))
			// An older table is not counted: another top-ranked copy of the column
			// shows this one's slot missing while this one shows that copy's active,
			// so this one was last written before it left and its view is stale.
			older := false
			for newer := range eligible {
				if topRanked[newer] && columns[newer] == columns[idx] && readings[newer] != nil {
					seen := shownAt(witness, readings[newer].GetSuperblockSlot())
					older = older || (shownAt(readings[newer], witness.GetSuperblockSlot()) == '.' && seen != '.' && seen != 0)
				}
			}
			if older {
				witnesses[len(witnesses)-1] += " (older table, not counted)"

				continue
			}
			if len(witness.ArrayState) != witness.RaidDisks || slot >= len(witness.ArrayState) || witness.ArrayState[slot] != '.' {
				vouched = true
			}
		}
		// A Missing entry's copy was outside an owner's md array. Once another
		// copy may hold its slot, a table that shows the slot active no longer
		// names this copy, so nothing vouches for it. A copy last observed in
		// place holds its recorded slot; any other with a partition may have
		// been seated since the last observed snapshot, anywhere in its column.
		entry, known := entryByUUID[candidate.PartitionUUID]
		if !known || entry.State == k8s.StateMissing {
			for _, other := range volumeCR.Status.Partitions {
				if other.PartitionUUID == candidate.PartitionUUID || other.State == k8s.StateDeleting || other.State == k8s.StateRequested {
					continue
				}
				inPlace := slices.Contains([]string{k8s.StateSyncing, k8s.StateSynced, k8s.StateWantReplacement, k8s.StateReplacing}, other.State)
				if (inPlace && other.Slot != nil && *other.Slot != slot) || (!inPlace && other.Column != nil && *other.Column != columns[idx]) {
					continue
				}
				vouched = false
				csilog.LogWarningS(ctx, "gate: another copy may hold this copy's slot; a table that shows the slot active does not vouch for it",
					"partitionUUID", candidate.PartitionUUID, "slot", slot, "slotHolder", other.PartitionUUID, "slotHolderState", other.State)
			}
		}
		if vouched || len(witnesses) == 0 {
			argv = append(argv, candidate)

			continue
		}
		csilog.LogWarningS(ctx, "gate: leaving a split copy out of the assemble argv; the split-brain check judges it",
			"partitionUUID", candidate.PartitionUUID, "events", superblock.Events, "arrayState", superblock.ArrayState,
			"rank", k8s.GenerationValue(entryByUUID[candidate.PartitionUUID]), "ceiling", colMax[columns[idx]], "witnesses", witnesses)
	}

	return argv, nil
}

// shownAt returns what a copy's Array State shows at a raid slot ('A', 'R' or
// '.'), or 0 when the table cannot be judged.
func shownAt(superblock *blkid.MDSuperblock, slot int) byte {
	if len(superblock.ArrayState) != superblock.RaidDisks || slot < 0 || slot >= len(superblock.ArrayState) {
		return 0
	}

	return superblock.ArrayState[slot]
}
