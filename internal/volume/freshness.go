// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume

import (
	"context"
	"errors"
	"fmt"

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
// scans keep it, and its export can outlive the move by one prune tick).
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
// superblock witnesses nothing but stays argv-eligible.
//
// Fenced before witnessing: an undecidable spec geometry; an identity-carrying
// entry ranked without a recorded column; a recorded column outside
// 1..stripeWidth. The never-formatted bypass is the caller's job.
//
//nolint:gocognit,funlen // one fail-closed pipeline: geometry, backstops, exclusion, witnesses, coverage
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
	for idx := range eligible {
		candidate := &eligible[idx] // by pointer: the reading is memoized on the DeviceInfo the caller assembles from
		superblock, examineErr := candidate.ExamineMDSuperblock(ctx)
		if examineErr != nil {
			csilog.LogWarningS(ctx, "gate: candidate superblock unreadable; disqualified as witness",
				"partitionUUID", candidate.PartitionUUID, "error", examineErr.Error())

			continue
		}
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

	return eligible, nil
}
