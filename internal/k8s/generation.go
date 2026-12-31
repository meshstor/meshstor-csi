// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package k8s

// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes/status,verbs=patch

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/samber/lo"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/internal/mdraid"
	"github.com/meshstor/meshstor-csi/internal/nvmeof"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/pkg/csilog"
)

// ErrNotVolumeOwner marks a Generation write refused because Status.NodeName
// no longer names this node. Shared by every bump site: a previous owner's
// late write must never rank its stale copy above the new owner's live one.
var ErrNotVolumeOwner = errors.New("volume is not owned by this node")

// errBumpConflict marks a resourceVersion conflict on the conditioned apply.
var errBumpConflict = errors.New("generation bump lost a resourceVersion race")

var errNoLiftableMembers = errors.New("generation bump: no liftable in_sync member with a CR entry")

// errMDArrayNotOperational marks a rank or stats write refused because the md
// array is broken or a mirror column has no in-sync member.
var errMDArrayNotOperational = errors.New("md array is not operational")

// errPartitionsChanged marks a stats write refused because its device scan may
// be older than the ranks and states in the CR.
var errPartitionsChanged = errors.New("the partitions in the msvol changed since the device scan")

const BumpRetry = 3

func GenerationValue(partition meshstorv1.MeshStorVolumePartition) int64 {
	if partition.Generation == nil {
		return 0
	}

	return *partition.Generation
}

func ColMaxByColumn(partitions []meshstorv1.MeshStorVolumePartition) map[int]int64 {
	colMax := make(map[int]int64)
	for _, partition := range partitions {
		if partition.PartitionUUID == "" || partition.Column == nil || *partition.Column < 1 {
			continue
		}
		column := *partition.Column
		generation := GenerationValue(partition)
		current, seen := colMax[column]
		if !seen || generation > current {
			colMax[column] = generation
		}
	}

	return colMax
}

//nolint:revive // retryOnConflict selects the per-trigger retry policy (stage, assembly and unstage retry; decommission defers to the next probe), not a mode switch
func (c *Client) BumpObservedGenerations(ctx context.Context, volumeName string, localNodeID string, mdDeviceName string, retryOnConflict bool) error {
	var err error
	for attempt := 1; attempt <= BumpRetry; attempt++ {
		err = c.bumpObservedGenerationsOnce(ctx, volumeName, localNodeID, mdDeviceName)
		if err == nil {
			return nil
		}
		if !retryOnConflict || !errors.Is(err, errBumpConflict) || attempt == BumpRetry {
			return err
		}
		csilog.LogWarningS(ctx, "generation bump conflicted; retrying with a fresh read",
			"volume", volumeName, "attempt", attempt, "maxAttempts", BumpRetry, "error", err.Error())
	}

	return err
}

func (c *Client) bumpObservedGenerationsOnce(ctx context.Context, volumeName string, localNodeID string, mdDeviceName string) error {
	latest, err := c.GetVolume(ctx, volumeName)
	if err != nil {
		return err
	}
	if latest.Status.NodeName != localNodeID {
		return fmt.Errorf("%w: owner is %q, this node is %q", ErrNotVolumeOwner, latest.Status.NodeName, localNodeID)
	}

	devices, err := devicecache.GetDevices(ctx)
	if err != nil {
		return err
	}
	// No rank is written from an md array md calls broken or that has a column
	// with no in-sync member: its leftover copy is not trusted to be lifted.
	// The verdict and the members to lift come from the one scan the caller holds.
	mdDeviceIndex := slices.IndexFunc(devices, func(device blkid.DeviceInfo) bool { return device.Name == mdDeviceName })
	if mdDeviceIndex < 0 || !mdraid.IsMDDeviceOperational(devices[mdDeviceIndex]) {
		return fmt.Errorf("%w: %s", errMDArrayNotOperational, mdDeviceName)
	}
	observed, liftable := buildObservedSnapshot(ctx, latest, devices, mdDeviceName, true)
	if liftable == 0 {
		return fmt.Errorf("%w on %s", errNoLiftableMembers, mdDeviceName)
	}

	return c.applyObservedSnapshot(ctx, volumeName, latest.ResourceVersion, observed)
}

// DemoteNotInSyncPartitions lowers every held, not-in-sync partition's rank
// below its column's in-sync partitions, and with a failed one the partitions
// outside the md array that ranked below it, so a stale copy cannot outrank the
// survivors. It records md's verdicts as states and a survivor's missing column.
// A partition with no recorded column goes below the survivors of all columns.
// Owner only; no CR, no error.
// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes/status,verbs=patch
func (c *Client) DemoteNotInSyncPartitions(ctx context.Context, volumeName string, localNodeID string, mdDeviceName string) error {
	var err error
	for attempt := 1; attempt <= BumpRetry; attempt++ {
		err = c.demoteNotInSyncPartitionsOnce(ctx, volumeName, localNodeID, mdDeviceName)
		if err == nil || !errors.Is(err, errBumpConflict) || attempt == BumpRetry {
			return err
		}
		csilog.LogWarningS(ctx, "generation demotion conflicted; retrying with a fresh read",
			"volume", volumeName, "attempt", attempt, "maxAttempts", BumpRetry, "error", err.Error())
	}

	return err
}

func (c *Client) demoteNotInSyncPartitionsOnce(ctx context.Context, volumeName string, localNodeID string, mdDeviceName string) error {
	latest, err := c.GetVolume(ctx, volumeName)
	if status.Code(err) == codes.NotFound {
		return nil
	}
	if err != nil {
		return err
	}
	if latest.Status.NodeName != localNodeID {
		return fmt.Errorf("%w: owner is %q, this node is %q", ErrNotVolumeOwner, latest.Status.NodeName, localNodeID)
	}

	devices, err := devicecache.GetDevices(ctx)
	if err != nil {
		return err
	}
	observed, changed := buildDemotionSnapshot(ctx, latest, devices, mdDeviceName)
	if !changed {
		return nil
	}

	return c.applyObservedSnapshot(ctx, volumeName, latest.ResourceVersion, observed)
}

// buildDemotionSnapshot returns the full observed body and whether it changed.
// In a column with a named in-sync partition, a not-in-sync one goes below it
// (never raised; -1 below a fresh one's 0) and md's faulty and in-sync verdicts
// become states. An entry outside the md array that ranked below a failed one
// may lack writes the failed one had, which the in-sync one has too: it keeps
// its distance below the failed one.
// One with no recorded column goes below the last in-sync ones of all columns,
// if every column has a named one.
// An in-sync partition with no recorded column gets its own.
//
//nolint:funlen,gocognit,gocyclo // one rule after another for each entry
func buildDemotionSnapshot(
	ctx context.Context,
	latest *meshstorv1.MeshStorVolume,
	devices []blkid.DeviceInfo,
	mdDeviceName string,
) ([]meshstorv1.MeshStorVolumePartition, bool) {
	lowestInSync := make(map[int]int64)
	highestFailed := make(map[int]int64) // by the recorded column: a failed partition reads no live one
	for _, entry := range latest.Status.Partitions {
		member, held := matchLiveMember(devices, mdDeviceName, entry.PartitionUUID)
		if !held {
			continue
		}
		generation := GenerationValue(entry)
		if entry.Column != nil && mdraid.HasMemberStateFlag(member.MDState, mdraid.MemberStateFaulty) {
			highest, seen := highestFailed[*entry.Column]
			if !seen || generation > highest {
				highestFailed[*entry.Column] = generation
			}
		}
		if !mdraid.IsPositionedInSyncMember(member) {
			continue
		}
		lowest, seen := lowestInSync[member.Column]
		if !seen || generation < lowest {
			lowestInSync[member.Column] = generation
		}
	}

	now := metav1.Time{Time: time.Now()}
	changed := false
	observed := make([]meshstorv1.MeshStorVolumePartition, 0, len(latest.Status.Partitions))
	for _, entry := range latest.Status.Partitions {
		replaced := slices.Contains(ReplacedPartitionStates, entry.State)
		if !replaced && entry.State == "" {
			continue
		}
		generation := entry.Generation
		member, held := matchLiveMember(devices, mdDeviceName, entry.PartitionUUID)
		// The column is the live reading's, else the one the CR records.
		column := member.Column
		if column < 1 && entry.Column != nil {
			column = *entry.Column
		}
		lowest, found := lowestInSync[column]
		target := lowest - 1
		highest, hasFailed := highestFailed[column]
		older := !held && hasFailed && GenerationValue(entry) < highest
		if older {
			target -= highest - GenerationValue(entry)
		}
		lower := (held || older) && found
		if column < 1 && entry.PartitionUUID != "" {
			target = lo.Min(lo.Values(lowestInSync)) - 1
			lower = len(lowestInSync) == max(latest.Spec.StripeWidth, 1)
		}
		if lower && !mdraid.HasMemberStateFlag(member.MDState, mdraid.MemberStateInSync) && target < GenerationValue(entry) {
			csilog.LogWarningS(ctx, "lowering the generation of a partition that is not in sync",
				"partition", nvmeof.NiceMeshstorPartitionName(entry),
				"generation", GenerationValue(entry), "loweredTo", target)
			generation = &target
			changed = true
		}
		// A rank counts only in a recorded column, and a partition rebuilt
		// between two stats calls has none yet.
		recordedSlot, recordedColumn := entry.Slot, entry.Column
		if recordedColumn == nil && held && mdraid.IsPositionedInSyncMember(member) {
			recordedSlot, recordedColumn = &member.Slot, &member.Column
			changed = true
		}
		if replaced {
			observed = append(observed, meshstorv1.MeshStorVolumePartition{
				NodeID: entry.NodeID, NVMEoFNamespaceID: entry.NVMEoFNamespaceID,
				Slot: recordedSlot, Column: recordedColumn, Generation: generation,
			})

			continue
		}
		// A column without a named in-sync partition gets no state either.
		state, updatedAt := entry.State, entry.UpdatedAt
		verdict := state
		switch {
		case held && found && mdraid.IsPositionedInSyncMember(member):
			verdict = StateSynced
		case held && found && mdraid.HasMemberStateFlag(member.MDState, mdraid.MemberStateFaulty):
			verdict = StateFaulty
		default: // spare and rebuilding states belong to the stats write
		}
		if verdict != state {
			csilog.LogInfoS(ctx, "updated partition state", "partition", nvmeof.NiceMeshstorPartitionName(entry), "state", verdict)
			state, updatedAt = verdict, &now
			changed = true
		}
		observed = append(observed, meshstorv1.MeshStorVolumePartition{
			NodeID: entry.NodeID, NVMEoFNamespaceID: entry.NVMEoFNamespaceID, State: state,
			Slot: recordedSlot, Column: recordedColumn, Generation: generation, UpdatedAt: updatedAt,
		})
	}

	return observed, changed
}
