// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package k8s

// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes,verbs=delete
// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes,verbs=get
// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes,verbs=list
// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes,verbs=list;create
// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes,verbs=patch
// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes,verbs=update
// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes/status,verbs=patch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/procfs"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/internal/mdraid"
	"github.com/meshstor/meshstor-csi/internal/nvmeof"
	"github.com/meshstor/meshstor-csi/internal/volumeid"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/pkg/csilog"
)

var (
	ErrNotEnoughNodesToRequestPartitions = errors.New("not enough nodes to request partitions")
	errNoFreeNVMEoFNamespaceID           = errors.New("no free NVMe-oF namespace ID left in the volume's pool")
	errNVMEoFNamespaceIDPoolTooSmall     = errors.New("NVMe-oF namespace ID pool is smaller than stripeWidth")
)

// Volumes defines operations on MeshStorVolume custom resources.
//
//nolint:interfacebloat // slightly big
type Volumes interface {
	CreateVolume(
		ctx context.Context, volumeID string, capacityBytes int64, replicaCount int, stripeWidth int,
		memberMissingTimeout int, memberRequestedTimeout int, ownerNotReadyTimeout int, subsystem string, bitmap string, sectorSize uint16, stableWrites bool,
	) error
	GetVolume(ctx context.Context, name string) (*meshstorv1.MeshStorVolume, error)
	DeleteVolume(ctx context.Context, name string) error
	ListVolumes(ctx context.Context) ([]meshstorv1.MeshStorVolume, error)
	ListVolumesByNodeID(ctx context.Context, nodeID string) ([]meshstorv1.MeshStorVolume, error)
	UpdateVolumeFormattedAt(ctx context.Context, volumeCR *meshstorv1.MeshStorVolume) error
	UpdateVolumeMDStats(ctx context.Context, name string, mdStat *procfs.MDStat, phase string) error
	ReapVolumeStatusPartitions(ctx context.Context, name string, nodeID string, removedUUIDs map[string]bool) (int, error)
	UpdateVolumePartitionStatesByMDName(ctx context.Context, volumeCR *meshstorv1.MeshStorVolume, localNodeID string, mdDeviceName string) error
	UpdateVolumeNodeLabels(ctx context.Context, volumeCR *meshstorv1.MeshStorVolume) error
	UpdateVolumeLocalPartition(ctx context.Context, volumeCR *meshstorv1.MeshStorVolume, nodeID string, partitionUUID string, state string, sizeBytes int64) (*meshstorv1.MeshStorVolume, error)
	RequestVolumePartitions(ctx context.Context, volumeCR *meshstorv1.MeshStorVolume,
		nodeID string, availableNodeIDs []string, localPartitions []blkid.DeviceInfo, replicaCount int, stripeWidth int) (int, error)
	RequestVolumeAllPartitionsDeletion(ctx context.Context, volumeCR *meshstorv1.MeshStorVolume) error
	RequestVolumePartitionStateUpdate(ctx context.Context, volumeCR *meshstorv1.MeshStorVolume, partitionUUID string, state string) error
	UpdateVolumeCapacity(ctx context.Context, volumeCR *meshstorv1.MeshStorVolume, newCapacityBytes int64) error
	UpdatePartitionSize(ctx context.Context, volumeCR *meshstorv1.MeshStorVolume, partitionUUID string, sizeBytes int64) error
	UpdateVolumePhase(ctx context.Context, name, phase string) error
	UpdateVolumeNodeName(ctx context.Context, name, nodeID string) error
	ClearVolumeNodeName(ctx context.Context, name, nodeID string) error
	ApplyVolumeIntentPartition(ctx context.Context, name string, partition meshstorv1.MeshStorVolumePartition) error
	BumpObservedGenerations(ctx context.Context, volumeName string, localNodeID string, mdDeviceName string, retryOnConflict bool) error
	DemoteNotInSyncPartitions(ctx context.Context, volumeName string, localNodeID string, mdDeviceName string) error
}

// CreateVolume creates a new MeshStorVolume CR with the given parameters.
// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes,verbs=list;create
//
//nolint:revive // argument-limit: these map 1:1 to MeshStorVolumeSpec fields
func (c *Client) CreateVolume(
	ctx context.Context,
	volumeID string,
	capacityBytes int64,
	replicaCount int,
	stripeWidth int,
	memberMissingTimeout int,
	memberRequestedTimeout int,
	ownerNotReadyTimeout int,
	subsystem string,
	bitmap string,
	sectorSize uint16,
	stableWrites bool,
) error {
	c.createVolumeMutex.Lock()
	defer c.createVolumeMutex.Unlock()

	volumeCRList := &meshstorv1.MeshStorVolumeList{}
	err := c.inner.List(ctx, volumeCRList)
	if err != nil {
		return err
	}

	nvmeofNamespaceIDs, err := calculateNVMEoFNamespaceIDs(volumeCRList.Items, volumeID, max(stripeWidth, 1))
	if err != nil {
		return err
	}

	meshStorVolume := &meshstorv1.MeshStorVolume{
		ObjectMeta: metav1.ObjectMeta{
			Name: volumeID,
		},
		Spec: meshstorv1.MeshStorVolumeSpec{
			Capacity:               *resource.NewQuantity(capacityBytes, resource.BinarySI),
			NVMEoFNamespaceIDs:     nvmeofNamespaceIDs,
			ReplicaCount:           replicaCount,
			StripeWidth:            stripeWidth,
			MemberMissingTimeout:   memberMissingTimeout,
			MemberRequestedTimeout: memberRequestedTimeout,
			OwnerNotReadyTimeout:   ownerNotReadyTimeout,
			Subsystem:              subsystem,
			Bitmap:                 bitmap,
			SectorSize:             sectorSize,
			StableWrites:           stableWrites,
		},
		Status: meshstorv1.MeshStorVolumeStatus{
			Phase:      PhaseNew,
			Partitions: []meshstorv1.MeshStorVolumePartition{},
		},
	}

	return c.inner.Create(ctx, meshStorVolume)
}

// GetVolume retrieves a MeshStorVolume CR by name.
// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes,verbs=get
func (c *Client) GetVolume(ctx context.Context, name string) (*meshstorv1.MeshStorVolume, error) {
	volumeCR := &meshstorv1.MeshStorVolume{}
	err := c.inner.Get(ctx, types.NamespacedName{Name: name}, volumeCR)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil, status.Error(codes.NotFound, err.Error())
		}

		return nil, status.Errorf(codes.Unavailable, "Failed to get volume CR: %v", err)
	}

	if len(volumeCR.Status.Partitions) == 0 && !volumeCR.Spec.FormattedAt.IsZero() {
		return nil, status.Errorf(codes.InvalidArgument, "Volume cannot be formatted and don't have any partitions")
	}

	return volumeCR, nil
}

// DeleteVolume removes the MeshStorVolume CR with the given name.
// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes,verbs=delete
func (c *Client) DeleteVolume(ctx context.Context, name string) error {
	return c.inner.Delete(ctx, &meshstorv1.MeshStorVolume{ObjectMeta: metav1.ObjectMeta{Name: name}})
}

// ListVolumes returns all MeshStorVolume CRs sorted by name.
// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes,verbs=list
func (c *Client) ListVolumes(ctx context.Context) ([]meshstorv1.MeshStorVolume, error) {
	volumeList := &meshstorv1.MeshStorVolumeList{}
	err := c.inner.List(ctx, volumeList)
	if err != nil {
		return nil, err
	}
	items := volumeList.Items

	// Sort by name for stable pagination
	slices.SortFunc(items, func(a, b meshstorv1.MeshStorVolume) int {
		return strings.Compare(a.Name, b.Name)
	})

	return items, nil
}

// ListVolumesByNodeID returns all MeshStorVolume CRs labeled for the given node.
// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes,verbs=list
func (c *Client) ListVolumesByNodeID(ctx context.Context, nodeID string) ([]meshstorv1.MeshStorVolume, error) {
	label, err := GetNodeLabelFromName(nodeID)
	if err != nil {
		return nil, err
	}

	volumeCRs := &meshstorv1.MeshStorVolumeList{}
	err = c.inner.List(ctx, volumeCRs, client.HasLabels{label})
	if err != nil {
		return nil, err
	}

	return volumeCRs.Items, nil
}

// UpdateVolumeFormattedAt re-fetches the volume CR and sets the FormattedAt timestamp on the volume spec.
// The update carries the read's resourceVersion, and any status write (a
// remote copy's zeroing stamp, the stats path) bumps it, so a conflict reads
// again and retries, five tries in all; the fifth conflict is returned.
// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes,verbs=update
func (c *Client) UpdateVolumeFormattedAt(
	ctx context.Context,
	volumeCR *meshstorv1.MeshStorVolume,
) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		freshCR, err := c.GetVolume(ctx, volumeCR.Name)
		if err != nil {
			return fmt.Errorf("failed to get fresh volume CR: %w", err)
		}

		freshCR.Spec.FormattedAt = &metav1.Time{Time: time.Now()}

		err = c.inner.Update(ctx, freshCR)
		if err != nil {
			return err
		}

		*volumeCR = *freshCR

		return nil
	})
}

// UpdateVolumeMDStats updates MD RAID statistics in the volume status.
// The caller is expected to pass corrected MDStat values (via mdraid.CorrectedMDStat)
// that exclude the expected "missing" placeholder slots for replicaCount=1 arrays.
// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes/status,verbs=patch
func (c *Client) UpdateVolumeMDStats(
	ctx context.Context,
	name string,
	mdStat *procfs.MDStat,
	phase string,
) error {
	if mdStat == nil {
		return nil
	}

	// Build the merge patch manually: the status counters carry `omitempty`,
	// so encoding/json would drop zero values and a client.MergeFrom patch
	// could never reset FailedDevices or DownDevices back to 0 after a
	// member recovers. RawPatch bypasses the tag and writes every field.
	body := map[string]any{
		"mdState":        mdStat.ActivityState,
		"ready":          fmt.Sprintf("%d/%d", mdStat.DisksActive, mdStat.DisksTotal),
		"degraded":       mdStat.DisksFailed + mdStat.DisksDown,
		"totalDevices":   mdStat.DisksTotal,
		"activeDevices":  mdStat.DisksActive,
		"failedDevices":  mdStat.DisksFailed,
		"downDevices":    mdStat.DisksDown,
		"syncPercentage": fmt.Sprintf("%.0f%%", mdStat.BlocksSyncedPct),
	}
	if phase != "" {
		body["phase"] = phase
	}
	raw, err := json.Marshal(map[string]any{"status": body})
	if err != nil {
		return err
	}

	obj := &meshstorv1.MeshStorVolume{ObjectMeta: metav1.ObjectMeta{Name: name}}

	return c.inner.Status().Patch(ctx, obj, client.RawPatch(types.MergePatchType, raw), client.FieldOwner(FieldManagerNonPartition))
}

// ReapVolumeStatusPartitions drops the given partition UUIDs — and every entry
// with neither UUID nor State, the observed-owned residue no reconcile can
// reach — from a fresh read of .status.partitions and writes the survivors back
// as a whole (JSON Merge Patch treats the array atomically) under the
// non-partition field manager, returning how many remain. The patch carries the read's
// resourceVersion and read, filter and patch run inside one RetryOnConflict
// closure, so a write landing in between is re-read instead of reverted.
//
// While the fresh read is Deleting, nodeID's records of removedUUIDs also go, in the same patch; in any other
// phase a stale caller's UUID may name a record made since, so records stay. Kept records count as remaining.
// At zero survivors nothing is patched: GetVolume rejects a formatted CR with no partitions. The caller
// deletes the CR only at zero remaining, so a record keeps the last CR-only entries in place until it goes.
// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes/status,verbs=patch
func (c *Client) ReapVolumeStatusPartitions(ctx context.Context, name string, nodeID string, removedUUIDs map[string]bool) (int, error) {
	remaining := 0
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		latest, err := c.GetVolume(ctx, name)
		if err != nil {
			return err
		}
		survivors := make([]meshstorv1.MeshStorVolumePartition, 0, len(latest.Status.Partitions))
		for _, partition := range latest.Status.Partitions {
			if removedUUIDs[partition.PartitionUUID] {
				continue
			}
			if partition.PartitionUUID == "" && partition.State == "" {
				continue // a legitimate entry always carries a State, a pre-UUID Requested one included
			}
			survivors = append(survivors, partition)
		}
		records := latest.Status.QuarantinedPartitions
		if latest.Status.Phase == PhaseDeleting {
			records = slices.DeleteFunc(slices.Clone(records), func(record meshstorv1.MeshStorVolumePartition) bool {
				return record.NodeID == nodeID && removedUUIDs[record.PartitionUUID]
			})
		}
		remaining = len(survivors) + len(records)
		if len(survivors) == 0 {
			return nil
		}
		patch := client.MergeFromWithOptions(latest.DeepCopy(), client.MergeFromWithOptimisticLock{})
		updated := latest.DeepCopy()
		updated.Status.Partitions = survivors
		updated.Status.QuarantinedPartitions = records

		return c.inner.Status().Patch(ctx, updated, patch, client.FieldOwner(FieldManagerNonPartition))
	})
	if err != nil {
		return 0, err
	}

	return remaining, nil
}

// RemoveVolumeExpiredRequests drops nodeID's expired requests (IsExpiredRequest)
// from a fresh read of .status.partitions and writes the survivors back as a
// whole under the non-partition field manager, returning how many it removed.
// Only the node holding the requests calls it, and on the fresh read it writes
// nothing to a volume that node owns (NodeStage fills those), to an unowned
// volume, or to a Deleting one. A request has no UUID to name it, and the empty
// UUID would match every node's pending requests, so only the node's own
// (node, NSID) entries are matched, and only while the read still shows them
// unfilled: the patch carries the read's resourceVersion and read, filter and
// patch run inside one RetryOnConflict closure, so a UUID the node fills in
// between turns the patch into a conflict and the re-read keeps the entry. An
// unconditional apply could erase that UUID and orphan a carved partition. A
// removal that would leave no entry writes nothing: GetVolume rejects a
// formatted CR with no partitions.
// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes/status,verbs=patch
func (c *Client) RemoveVolumeExpiredRequests(ctx context.Context, name string, nodeID string, cutoff time.Time) (int, error) {
	removed := 0
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		removed = 0
		latest, err := c.GetVolume(ctx, name)
		if err != nil {
			return err
		}
		if !IsAnotherNodesLiveVolume(latest, nodeID) {
			return nil
		}
		survivors := make([]meshstorv1.MeshStorVolumePartition, 0, len(latest.Status.Partitions))
		for _, partition := range latest.Status.Partitions {
			if IsExpiredRequest(partition, nodeID, cutoff) {
				removed++
				continue
			}
			survivors = append(survivors, partition)
		}
		if removed == 0 {
			return nil
		}
		if len(survivors) == 0 {
			removed = 0
			return nil
		}
		patch := client.MergeFromWithOptions(latest.DeepCopy(), client.MergeFromWithOptimisticLock{})
		updated := latest.DeepCopy()
		updated.Status.Partitions = survivors

		return c.inner.Status().Patch(ctx, updated, patch, client.FieldOwner(FieldManagerNonPartition))
	})
	if err != nil {
		return 0, err
	}

	return removed, nil
}

// StampVolumeCreatingPartition moves the UpdatedAt of nodeID's Creating entry
// of partitionUUID to now and reports whether it did. The stamp is the
// zeroing worker's sign of life: it keeps the volume owner counting the copy
// (IsStaleCreating). It is written only over what a fresh read shows as
// Creating on a volume that is not being deleted, and the apply carries that
// read's resourceVersion, so any write that lands in between turns it into a
// conflict instead of an entry written back to Creating. On a conflict it
// reads and checks again, three tries in all: a delete or a promotion then
// leaves the entry alone, and another node's worker stamping its own copy in
// the same second (two workers that started together stamp in lock-step)
// does not cost this copy a whole interval. The third conflict is returned.
// The body is the entry's intent body, as ApplyVolumeIntentPartition builds
// it.
// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes/status,verbs=patch
func (c *Client) StampVolumeCreatingPartition(ctx context.Context, name string, nodeID string, partitionUUID string) (bool, error) {
	stamped := false
	backoff := retry.DefaultRetry
	backoff.Steps = 3
	err := retry.RetryOnConflict(backoff, func() error {
		latest, err := c.GetVolume(ctx, name)
		if err != nil {
			return err
		}
		if latest.Status.Phase == PhaseDeleting {
			return nil
		}
		index := slices.IndexFunc(latest.Status.Partitions, func(partition meshstorv1.MeshStorVolumePartition) bool {
			return partition.NodeID == nodeID && partition.PartitionUUID == partitionUUID && partition.State == StateCreating
		})
		if index < 0 {
			return nil
		}

		entry := latest.Status.Partitions[index]
		entry.Generation = nil
		if needsGenerationZero(latest.Status.Partitions, entry) {
			zero := int64(0)
			entry.Generation = &zero
		}
		entry.Slot = nil
		entry.Column = nil
		entry.UpdatedAt = &metav1.Time{Time: time.Now()}

		applyObj := NewVolumeStatusApplyObj(name, []meshstorv1.MeshStorVolumePartition{entry})
		applyObj.SetResourceVersion(latest.ResourceVersion)
		err = c.inner.Status().Apply(
			ctx,
			client.ApplyConfigurationFromUnstructured(applyObj),
			client.FieldOwner(intentManagerForPartition(entry)),
			client.ForceOwnership,
		)
		if err != nil {
			return err
		}
		stamped = true

		return nil
	})
	if err != nil {
		return false, err
	}

	return stamped, nil
}

// FilterObservedPartitions drops entries whose current state is in
// ReplacedPartitionStates. Exported so the observed Apply body never
// claims ownership of intent-owned state transitions. Filtered entries are
// not lost: buildObservedSnapshot re-admits each one as a generation-only
// entry ({NodeID, NVMEoFNamespaceID, Slot, Column, Generation}, State == "")
// so observed keeps ownership of its rank and column without touching
// intent's .state.
func FilterObservedPartitions(partitions []meshstorv1.MeshStorVolumePartition) []meshstorv1.MeshStorVolumePartition {
	filtered := make([]meshstorv1.MeshStorVolumePartition, 0, len(partitions))
	for _, p := range partitions {
		if slices.Contains(ReplacedPartitionStates, p.State) {
			continue
		}
		filtered = append(filtered, p)
	}

	return filtered
}

func isSameRankAndState(before, latest meshstorv1.MeshStorVolumePartition) bool {
	return before.PartitionUUID == latest.PartitionUUID && before.State == latest.State && GenerationValue(before) == GenerationValue(latest)
}

// UpdateVolumePartitionStatesByMDName translates kernel-observed MD member
// states to partition states and applies them via SSA under the observed
// field manager. Entries whose current state is in ReplacedPartitionStates
// are filtered out of the full-entry body so intent stays authoritative for
// replacement flows, then re-enter as generation-only carry-forward entries.
// The apply is conditioned on the read's resourceVersion, so a status write
// in between (a remote copy's zeroing stamp) conflicts; it then reads and
// builds the snapshot again, three tries in all, and the third conflict is
// returned. The caller read volumeCR before its device scan: a rank or state
// that changed since may be newer than the scan, so nothing is written.
// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes/status,verbs=patch
func (c *Client) UpdateVolumePartitionStatesByMDName(ctx context.Context, volumeCR *meshstorv1.MeshStorVolume, localNodeID string, mdDeviceName string) error {
	backoff := retry.DefaultRetry
	backoff.Steps = 3

	return retry.RetryOnConflict(backoff, func() error {
		latest, err := c.GetVolume(ctx, volumeCR.Name)
		if err != nil {
			return fmt.Errorf("failed to get fresh volume CR: %w", err)
		}
		if latest.Status.NodeName != localNodeID {
			return ErrNotVolumeOwner
		}
		if !slices.EqualFunc(volumeCR.Status.Partitions, latest.Status.Partitions, isSameRankAndState) {
			return errPartitionsChanged
		}
		devices, err := devicecache.GetDevices(ctx)
		if err != nil {
			return err
		}

		// The states are not written from an md array md calls broken or that
		// has a column with no in-sync member. The scan is the caller's own.
		mdDeviceIndex := slices.IndexFunc(devices, func(device blkid.DeviceInfo) bool { return device.Name == mdDeviceName })
		if mdDeviceIndex < 0 || !mdraid.IsMDDeviceOperational(devices[mdDeviceIndex]) {
			return fmt.Errorf("%w: %s", errMDArrayNotOperational, mdDeviceName)
		}

		observed, _ := buildObservedSnapshot(ctx, latest, devices, mdDeviceName, false)

		for _, device := range collectMirrorDivergences(devices, mdDeviceName, &c.divergenceWarned) {
			csilog.LogWarningS(ctx, "mirror-column divergence: physical MD slot disagrees with GPT UUID-YY (GPT corruption or misassembly)",
				"device", device.Name, "column", device.Column, "partitionUUID", device.PartitionUUID)
		}

		return c.applyObservedSnapshot(ctx, volumeCR.Name, latest.ResourceVersion, observed)
	})
}

// applyObservedSnapshot applies a full observed snapshot under the observed
// field manager, conditioned on the resourceVersion of the fresh read the
// snapshot was built from: a write that landed in between surfaces as
// errBumpConflict instead of being clobbered by a body computed against a
// superseded CR. Shared by the stats path and BumpObservedGenerations so both
// carry identical stamp and conflict semantics. An empty snapshot is not
// applied — it would only release observed's ownership of nothing.
func (c *Client) applyObservedSnapshot(ctx context.Context, volumeName string, resourceVersion string, observed []meshstorv1.MeshStorVolumePartition) error {
	if len(observed) == 0 {
		return nil
	}
	applyObj := NewVolumeStatusApplyObj(volumeName, stampFullEntries(observed))
	applyObj.SetResourceVersion(resourceVersion)
	err := c.inner.Status().Apply(
		ctx,
		client.ApplyConfigurationFromUnstructured(applyObj),
		client.FieldOwner(FieldManagerObserved),
		client.ForceOwnership,
	)
	if apierrors.IsConflict(err) {
		return fmt.Errorf("%w: %w", errBumpConflict, err)
	}

	return err
}

// buildObservedSnapshot converts the latest CR + live device view into the
// full observed apply body: full entries for non-replaced partitions (state
// translation, slot/column observation, carry-forward) followed by
// generation-only entries ({NodeID, NVMEoFNamespaceID, Slot, Column,
// Generation}, everything else zero/nil) for replaced-state partitions, so SSA
// ownership of their Generation and column is retained without touching
// intent's .state. Generation is carried forward for EVERY entry from the
// latest read — unlike Slot/Column it is never overwritten for unreachable
// members; that retention is what lets colMax see them. The one exception is
// a member observed in another mirror column than the one recorded beside its
// rank: the rank was minted in that column and is voided on the move, and the
// void counts as a transition so the same snapshot re-ranks the member.
//
//nolint:funlen,gocognit,revive // it is just long, not complex; forceLift selects the bump's unconditional lift, not a mode switch
func buildObservedSnapshot(
	ctx context.Context,
	latest *meshstorv1.MeshStorVolume,
	devices []blkid.DeviceInfo,
	mdDeviceName string,
	forceLift bool,
) ([]meshstorv1.MeshStorVolumePartition, int) {
	now := metav1.Time{Time: time.Now()}
	transitioned := false
	observed := make([]meshstorv1.MeshStorVolumePartition, 0, len(latest.Status.Partitions))
	members := make([]blkid.DeviceInfo, 0, len(latest.Status.Partitions))
	for _, entry := range FilterObservedPartitions(latest.Status.Partitions) {
		slot, column := entry.Slot, entry.Column
		newState := ""
		member, partitionFound := matchLiveMember(devices, mdDeviceName, entry.PartitionUUID)
		if partitionFound {
			slot = carryForwardObserved(member.Slot, entry.Slot, 0)
			column = carryForwardObserved(member.Column, entry.Column, 1)
			newState = observedMemberState(ctx, mdDeviceName, member.MDState)
		}
		if !partitionFound && slices.Contains(MountedPartitionStates, entry.State) {
			newState = StateMissing
		}

		// Carry current state forward when no new state is determinable.
		// Observed Apply must send a full snapshot of non-replaced
		// partitions; omitting an entry here would release
		// meshstor-csi-observed's ownership of its .state/.updatedAt,
		// and the apiserver would then remove those fields from the CR.
		if newState == "" || newState == StateUnknown {
			newState = entry.State
		}
		if newState == "" {
			continue
		}
		// A stats call can be late, and a partition the CR has Faulty may have
		// failed again since its scan without a trace in the CR. It is Syncing
		// first: md's faulty member then changes the CR. The next call ranks it.
		if !forceLift && entry.State == StateFaulty && newState == StateSynced {
			newState = StateSyncing
			member = blkid.DeviceInfo{}
		}

		updatedAt := entry.UpdatedAt
		if newState != entry.State {
			transitioned = true
			updatedAt = &now
			csilog.LogInfoS(ctx, "updated partition state",
				"partition", nvmeof.NiceMeshstorPartitionName(entry),
				"state", newState)
		}

		generation := entry.Generation
		if movedColumn(column, entry.Column) {
			// A rank is written together with its column; a rank whose column changes is void.
			generation = nil
			transitioned = true
			csilog.LogWarningS(ctx, "member moved mirror columns; voiding its carried generation",
				"partition", nvmeof.NiceMeshstorPartitionName(entry),
				"recordedColumn", *entry.Column, "observedColumn", *column)
		}

		members = append(members, member)
		observed = append(observed, meshstorv1.MeshStorVolumePartition{
			NodeID:            entry.NodeID,
			NVMEoFNamespaceID: entry.NVMEoFNamespaceID,
			State:             newState,
			Slot:              slot,
			Column:            column,
			Generation:        generation,
			UpdatedAt:         updatedAt,
		})
	}

	// Replaced-state partitions are excluded from the full-entry body above
	// (FilterObservedPartitions) so intent keeps authority over their .state.
	// They must still re-enter the snapshot as generation-only entries: a full
	// observed apply that omitted them would release observed's ownership of
	// their .generation/.slot/.column and the apiserver would delete the
	// fields — dropping the rank that survives the replaced state AND the
	// column it is ranked in. Ranks are bucketed by the recorded Column, so an
	// entry stripped of its column could no longer BLOCK that column's ceiling
	// until the decommission bump lifts the survivors past it. Their position
	// is observed through the same holder-scoped match as full entries — a
	// WantReplacement or Deleting member still in the array is a live,
	// liftable member — and carries the stored tuple forward when the member
	// is not found this tick.
	for _, entry := range latest.Status.Partitions {
		if !slices.Contains(ReplacedPartitionStates, entry.State) {
			continue
		}
		slot, column := entry.Slot, entry.Column
		member, partitionFound := matchLiveMember(devices, mdDeviceName, entry.PartitionUUID)
		if partitionFound {
			slot = carryForwardObserved(member.Slot, entry.Slot, 0)
			column = carryForwardObserved(member.Column, entry.Column, 1)
		}
		generation := entry.Generation
		if movedColumn(column, entry.Column) {
			// A rank is written together with its column; a rank whose column changes is void.
			generation = nil
			transitioned = true
			csilog.LogWarningS(ctx, "member moved mirror columns; voiding its carried generation",
				"partition", nvmeof.NiceMeshstorPartitionName(entry),
				"recordedColumn", *entry.Column, "observedColumn", *column)
		}

		members = append(members, member)
		observed = append(observed, meshstorv1.MeshStorVolumePartition{
			NodeID:            entry.NodeID,
			NVMEoFNamespaceID: entry.NVMEoFNamespaceID,
			Slot:              slot,
			Column:            column,
			Generation:        generation,
		})
	}

	liftable := 0
	colMax := ColMaxByColumn(latest.Status.Partitions)
	for idx, member := range members {
		if !mdraid.IsPositionedInSyncMember(member) {
			continue
		}
		liftable++
		if !forceLift && !transitioned {
			continue
		}
		// Above a fresh partition's 0, even in a column whose top rank is below 0.
		lifted := max(colMax[member.Column], 0) + 1
		if lifted <= GenerationValue(observed[idx]) {
			continue
		}
		observed[idx].Generation = &lifted
	}

	return observed, liftable
}

func matchLiveMember(devices []blkid.DeviceInfo, mdDeviceName string, partitionUUID string) (blkid.DeviceInfo, bool) {
	if partitionUUID == "" {
		return blkid.DeviceInfo{}, false
	}
	for _, device := range devices {
		if device.PartitionUUID == partitionUUID && slices.Contains(device.Holders, mdDeviceName) {
			return device, true
		}
	}

	return blkid.DeviceInfo{}, false
}

// observedMemberState translates a live member's kernel MD state into the CR
// partition state observed owns. Valid states from
// https://github.com/torvalds/linux/blob/v6.18/drivers/md/md.c#L2984-L3024.
func observedMemberState(ctx context.Context, mdDeviceName string, mdState string) string {
	switch {
	case mdraid.HasMemberStateFlag(mdState, mdraid.MemberStateInSync):
		return StateSynced
	case mdraid.HasMemberStateFlag(mdState, mdraid.MemberStateIdleSpare):
		return StateIdleSpare
	case mdState == mdraid.MemberStateMissing:
		// blkid emits the synthetic "missing" state when a member's
		// dev-<member>/block link is gone. Mirror the not-found branch of
		// buildObservedSnapshot so CR status stays coherent.
		return StateMissing
	case mdraid.HasMemberStateFlag(mdState, mdraid.MemberStateSpare):
		// The kernel "spare" flag with a numeric slot means the member is
		// rebuilding to fill that slot. The In_sync flag is only set after
		// synchronization completes.
		return StateSyncing
	case mdraid.HasMemberStateFlag(mdState, mdraid.MemberStateFaulty):
		return StateFaulty
	case mdraid.HasMemberStateFlag(mdState, mdraid.MemberStateBlocked),
		mdraid.HasMemberStateFlag(mdState, mdraid.MemberStateWriteError),
		mdraid.HasMemberStateFlag(mdState, mdraid.MemberStateExternalBBL):
		// Technically we cannot enter these states because they are specific for fake BIOS RAIDs, but lets log
		csilog.LogErrorS(ctx, nil, "unexpected MD state", "mdDeviceName", mdDeviceName, "mdState", mdState)

		return StateFaulty
	default:
		csilog.LogErrorS(ctx, nil, "unexpected MD state", "mdDeviceName", mdDeviceName, "mdState", mdState)

		return StateUnknown
	}
}

// carryForwardObserved picks the pointer to write for an observed-only,
// carried-forward partition field (Slot, Column). A fresh reading >= minReliable
// is authoritative and written as-is (reliable -> reliable updates are fine). An
// unreliable fresh reading (< minReliable — the -1 sentinel from an unpositioned,
// syncing, or unreadable-geometry member) must never overwrite a stored reliable
// value: the stored value is carried forward when it holds one, otherwise the
// field clears to nil/absent. Slots are 0-based (minReliable=0); mirror
// columns are 1-based (minReliable=1).
func carryForwardObserved(fresh int, stored *int, minReliable int) *int {
	if fresh >= minReliable {
		return &fresh
	}
	if stored != nil && *stored >= minReliable {
		v := *stored

		return &v
	}

	return nil
}

// movedColumn reports a column about to be written that differs from the one
// recorded beside the entry's rank. Either side missing is not a move.
func movedColumn(written *int, recorded *int) bool {
	return written != nil && recorded != nil && *written != *recorded
}

type mirrorDivergence struct {
	column        int
	partitionUUID string
}

// collectMirrorDivergences returns the members of mdDeviceName whose physical mirror
// column diverges from their GPT UUID-YY and whose divergence is new or changed since
// the last observe tick.
func collectMirrorDivergences(devices []blkid.DeviceInfo, mdDeviceName string, warned *sync.Map) []blkid.DeviceInfo {
	var diverged []blkid.DeviceInfo
	for _, device := range devices {
		if !slices.Contains(device.Holders, mdDeviceName) {
			continue
		}
		if device.MediaUnreadable && device.PartitionUUID == "" {
			continue
		}
		if _, isDiverged, _ := volumeid.MirrorColumn(device); !isDiverged {
			warned.Delete(device.Name)
			continue
		}
		current := mirrorDivergence{column: device.Column, partitionUUID: device.PartitionUUID}
		prev, wasWarned := warned.Load(device.Name)
		if wasWarned && prev == current {
			continue
		}
		warned.Store(device.Name, current)
		diverged = append(diverged, device)
	}

	return diverged
}

// UpdateVolumeNodeLabels sets the volume CR's node labels from its
// partitions and its records: a record's node stays labelled with no entry
// left, or it would stop listing the volume and never handle the record.
// Other writers update the CR's status at any time, such as a provider node
// carving its requested partition: the read, the label computation and the
// update run inside one RetryOnConflict closure, so a write landing between
// the read and the update re-reads the CR and recomputes the labels from it
// instead of failing the caller. The passed-in volumeCR names the volume; its
// contents may be stale.
// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes,verbs=update
func (c *Client) UpdateVolumeNodeLabels(
	ctx context.Context,
	volumeCR *meshstorv1.MeshStorVolume,
) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		latest, err := c.GetVolume(ctx, volumeCR.Name)
		if err != nil {
			return fmt.Errorf("failed to get fresh volume CR: %w", err)
		}

		if latest.Labels == nil {
			latest.Labels = make(map[string]string)
		}

		for label := range latest.Labels {
			if !strings.HasPrefix(label, NodeLabelPrefix) {
				continue
			}
			delete(latest.Labels, label)
		}

		if latest.Status.NodeName != "" {
			label, err := GetNodeLabelFromName(latest.Status.NodeName)
			if err != nil {
				return err
			}
			latest.Labels[label] = ""
		}

		// With StripeWidth > 1, a node can have multiple partitions. Record each
		// partition by the 4-char random XXXX fragment of its UUID (777777YY-XXXX-...),
		// joined with ".." -- compact enough that the value never approaches the
		// Kubernetes 63-char label limit. Skip partitions with no fragment: a remote
		// replica starts life as a Requested partition with an empty PartitionUUID,
		// and joining empties would yield ".." (or a leading/trailing ".."), which the
		// apiserver rejects as a label value. The node still gets a registered key
		// (possibly with an empty value) so reconciler discovery -- which keys off the
		// label key, not its value -- finds the volume even before any partition UUID
		// is known.
		nodePartitionFragments := make(map[string][]string)
		for _, partition := range slices.Concat(latest.Status.Partitions, latest.Status.QuarantinedPartitions) {
			_, registered := nodePartitionFragments[partition.NodeID]
			if !registered {
				nodePartitionFragments[partition.NodeID] = nil
			}
			fragment := volumeid.PartitionUUIDFragment(partition.PartitionUUID)
			if fragment == "" {
				continue
			}
			nodePartitionFragments[partition.NodeID] = append(nodePartitionFragments[partition.NodeID], fragment)
		}
		for nodeName, fragments := range nodePartitionFragments {
			label, err := GetNodeLabelFromName(nodeName)
			if err != nil {
				return err
			}
			value := strings.Join(fragments, "..")
			if len(value) > maxLabelValueLength {
				value = value[:maxLabelValueLength]
			}
			latest.Labels[label] = value
		}

		return c.inner.Update(ctx, latest)
	})
}

// UpdateVolumeLocalPartition upserts a partition entry for the local node.
// Fetches the latest CR to pick a free NSID for new entries, then applies
// the resulting partition via SSA under the intent field manager. UpdatedAt
// moves only when the recorded state changes (one without it is stamped), so
// a caller that re-registers a partition on every retry keeps its age.
// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes/status,verbs=patch
//
//nolint:funlen // it is just long, not complex
func (c *Client) UpdateVolumeLocalPartition(
	ctx context.Context,
	volumeCR *meshstorv1.MeshStorVolume,
	nodeID string,
	partitionUUID string,
	state string,
	sizeBytes int64,
) (*meshstorv1.MeshStorVolume, error) {
	latest, err := c.GetVolume(ctx, volumeCR.Name)
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to get latest volume CR")
		return nil, err
	}

	var target meshstorv1.MeshStorVolumePartition
	matched := false
	requestedSlots := make([]uint32, 0, len(latest.Status.Partitions))
	slotByNSID := make(map[uint32]meshstorv1.MeshStorVolumePartition, len(latest.Status.Partitions))
	for _, entry := range latest.Status.Partitions {
		if entry.NodeID != nodeID {
			continue
		}
		slotByNSID[entry.NVMEoFNamespaceID] = entry
		if entry.PartitionUUID == "" && entry.State == StateRequested {
			requestedSlots = append(requestedSlots, entry.NVMEoFNamespaceID)
		}
		if partitionUUID != "" && entry.PartitionUUID == partitionUUID {
			target = entry
			matched = true
		}
	}

	if !matched {
		nsid, freeErr := freeNVMEoFNamespaceID(volumeCR.Spec.NVMEoFNamespaceIDs, requestedSlots, slotByNSID, nil)
		if freeErr != nil {
			return nil, freeErr
		}
		slot, isSlot := slotByNSID[nsid]
		if !isSlot {
			slot = meshstorv1.MeshStorVolumePartition{NodeID: nodeID, NVMEoFNamespaceID: nsid}
		}
		target = slot
	}

	if target.State != state {
		target.UpdatedAt = &metav1.Time{Time: time.Now()}
	}
	target.State = state
	target.PartitionUUID = partitionUUID
	target.Size = *resource.NewQuantity(sizeBytes, resource.BinarySI)

	err = c.ApplyVolumeIntentPartition(ctx, volumeCR.Name, target)
	if err != nil {
		return nil, err
	}

	return c.GetVolume(ctx, volumeCR.Name)
}

// RequestVolumePartitions assembles the target partition layout and applies
// the entries it builds (the local node's and the new requests) via SSA under
// the intent field manager, then patches Status.Phase via MergeFrom.
// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes/status,verbs=patch
//
//nolint:funlen,gocognit // one linear plan-then-apply pass, split steps would share all its locals
func (c *Client) RequestVolumePartitions(
	ctx context.Context,
	volumeCR *meshstorv1.MeshStorVolume,
	nodeID string,
	availableNodeIDs []string,
	localPartitions []blkid.DeviceInfo,
	replicaCount int,
	stripeWidth int,
) (int, error) {
	totalPartitions := replicaCount * stripeWidth
	nodesFromVolumeCR := GetNodesFromVolumeCRPartitions(volumeCR.Status.Partitions, nodeID)
	nodesToRequest := slices.Clone(availableNodeIDs)
	nodesToRequest = slices.DeleteFunc(nodesToRequest, func(node string) bool {
		return slices.Contains(nodesFromVolumeCR, node)
	})

	nsidsPerNode := stripeWidth * 2 //nolint:mnd // mirrors calculateNVMEoFNamespaceIDs
	if len(volumeCR.Spec.NVMEoFNamespaceIDs) < nsidsPerNode {
		return 0, fmt.Errorf("%w: have %d, need %d", errNVMEoFNamespaceIDPoolTooSmall, len(volumeCR.Spec.NVMEoFNamespaceIDs), nsidsPerNode)
	}

	planned := slices.Clone(volumeCR.Status.Partitions)
	// Only the entries this stage builds are written. The other nodes' entries
	// are theirs: the intent manager is named after the entry, not the writer,
	// so re-applying the Stage's earlier copy would put back what a node wrote
	// since, such as the size a provider grew during a resize.
	toApply := make([]meshstorv1.MeshStorVolumePartition, 0, len(localPartitions))
	if len(localPartitions) > 0 {
		nsids, err := resolveLocalPartitionNSIDs(volumeCR, nodeID, localPartitions)
		if err != nil {
			return 0, err
		}
		priorByUUID := make(map[string]meshstorv1.MeshStorVolumePartition, len(planned))
		for _, entry := range planned {
			if entry.NodeID != nodeID || entry.PartitionUUID == "" || entry.State == "" {
				continue
			}
			priorByUUID[entry.PartitionUUID] = entry
		}
		planned = slices.DeleteFunc(planned, func(p meshstorv1.MeshStorVolumePartition) bool {
			return p.NodeID == nodeID
		})
		for driveIndex, localPartition := range localPartitions {
			entry := meshstorv1.MeshStorVolumePartition{
				NodeID:            nodeID,
				PartitionUUID:     localPartition.PartitionUUID,
				NVMEoFNamespaceID: nsids[driveIndex],
				Size:              *resource.NewQuantity(int64(localPartition.Size), resource.BinarySI), //nolint:gosec // size is always positive
				State:             LocalPartitionState(localPartition),
			}
			// A prior state is carried forward. Creating ends only on a positive ready read of the media:
			// an unknown type must not make a partition that may still be half zeroed exportable.
			prior, found := priorByUUID[localPartition.PartitionUUID]
			zeroingFinished := prior.State == StateCreating && localPartition.IsZeroed()
			if found && !zeroingFinished {
				entry.State, entry.UpdatedAt = prior.State, prior.UpdatedAt
			}
			planned = append(planned, entry)
			toApply = append(toApply, entry)
		}
	}

	requestedCount := 0
	for _, node := range nodesToRequest {
		if len(planned) >= totalPartitions {
			break
		}
		for driveIndex := range stripeWidth {
			entry := meshstorv1.MeshStorVolumePartition{
				NodeID:            node,
				NVMEoFNamespaceID: volumeCR.Spec.NVMEoFNamespaceIDs[driveIndex],
				State:             StateRequested,
			}
			planned = append(planned, entry)
			toApply = append(toApply, entry)
			requestedCount++
		}
		csilog.LogInfoS(ctx, "requested partitions on node", "node", node, "CRpartitionsCount", len(planned), "totalPartitions", totalPartitions)
	}

	if len(planned) < totalPartitions {
		// The md array may already serve every column, and the stage that carved
		// these partitions may go on to add them, so its own entries are recorded.
		for _, partition := range toApply {
			if partition.NodeID != nodeID {
				continue
			}
			err := c.ApplyVolumeIntentPartition(ctx, volumeCR.Name, partition)
			if err != nil {
				return 0, fmt.Errorf("apply partition for node %s nsid %d: %w", partition.NodeID, partition.NVMEoFNamespaceID, err)
			}
		}

		return 0, fmt.Errorf("%w: have %d partitions, need %d", ErrNotEnoughNodesToRequestPartitions, len(planned), totalPartitions)
	}

	for _, partition := range toApply {
		err := c.ApplyVolumeIntentPartition(ctx, volumeCR.Name, partition)
		if err != nil {
			return 0, fmt.Errorf("apply partition for node %s nsid %d: %w", partition.NodeID, partition.NVMEoFNamespaceID, err)
		}
	}

	// A stage during a PVC resize must not erase PhaseExpanding: it records
	// that the md/XFS grow is still owed. Requested is display-only, nothing
	// reads it. The phase here is the Stage's earlier read, so NodeExpandVolume
	// re-asserts Expanding when it finds the array short of target.
	if volumeCR.Status.Phase != PhaseExpanding {
		err := c.UpdateVolumePhase(ctx, volumeCR.Name, PhaseRequested)
		if err != nil {
			return 0, err
		}
	}

	// UpdateVolumeNodeLabels re-fetches the CR internally to pick up the
	// NodeName just written above; no explicit GetVolume is needed here.
	return requestedCount, c.UpdateVolumeNodeLabels(ctx, volumeCR)
}

// resolveLocalPartitionNSIDs returns the NVMe-oF namespace ID each on-disk local
// partition must carry in the CR, one per localPartitions entry, in the same order.
func resolveLocalPartitionNSIDs(
	volumeCR *meshstorv1.MeshStorVolume,
	nodeID string,
	localPartitions []blkid.DeviceInfo,
) ([]uint32, error) {
	requestedSlots := make([]uint32, 0, len(volumeCR.Status.Partitions))
	recordedNSID := make(map[string]uint32, len(volumeCR.Status.Partitions))
	slotByNSID := make(map[uint32]meshstorv1.MeshStorVolumePartition, len(volumeCR.Status.Partitions))
	for _, entry := range volumeCR.Status.Partitions {
		if entry.NodeID != nodeID {
			continue
		}
		slotByNSID[entry.NVMEoFNamespaceID] = entry
		if entry.PartitionUUID != "" {
			recordedNSID[entry.PartitionUUID] = entry.NVMEoFNamespaceID
		}
		if entry.PartitionUUID == "" && entry.State == StateRequested {
			requestedSlots = append(requestedSlots, entry.NVMEoFNamespaceID)
		}
	}

	// A pool NSID is never 0 (hashNVMEoFNamespaceID draws from [1, 8192]), so a
	// zero entry here means "not resolved yet".
	nsids := make([]uint32, len(localPartitions))
	for idx, localPartition := range localPartitions {
		nsid, recorded := recordedNSID[localPartition.PartitionUUID]
		if !recorded || nsid == 0 {
			continue
		}
		nsids[idx] = nsid
	}

	taken := make(map[uint32]bool, len(localPartitions))
	for idx := range localPartitions {
		if nsids[idx] != 0 {
			continue
		}
		nsid, err := freeNVMEoFNamespaceID(volumeCR.Spec.NVMEoFNamespaceIDs, requestedSlots, slotByNSID, taken)
		if err != nil {
			return nil, err
		}
		nsids[idx] = nsid
		taken[nsid] = true
	}

	return nsids, nil
}

// freeNVMEoFNamespaceID picks an NSID for a partition the CR does not record yet:
// an empty-UUID Requested slot already opened for this node first, so a planned
// placeholder is filled rather than duplicated, then the lowest unoccupied pool ID.
func freeNVMEoFNamespaceID(pool []uint32, requestedSlots []uint32, occupied map[uint32]meshstorv1.MeshStorVolumePartition, taken map[uint32]bool) (uint32, error) {
	for _, nsid := range requestedSlots {
		if !taken[nsid] {
			return nsid, nil
		}
	}
	for _, nsid := range pool {
		_, exists := occupied[nsid]
		if !exists && !taken[nsid] {
			return nsid, nil
		}
	}

	return 0, errNoFreeNVMEoFNamespaceID
}

// RequestVolumeAllPartitionsDeletion marks every partition as Deleting and
// sets Phase=Deleting. The list is replaced as an atomic JSON field (MergeFrom
// treats arrays as opaque), so the patch carries the read's resourceVersion
// and read and patch run inside one RetryOnConflict closure: a write landing
// in between is re-read instead of reverted, and no entry escapes marking.
//
// DeleteVolume calls this on every retry until the CR is gone. Each retry
// marks entries written since the last one, but an entry already Deleting
// keeps its UpdatedAt (one without it is stamped): the node's CR-only cleanup
// waits on its age, and a stamp moved on every retry would restart that wait
// for as long as the retries come faster than it.
// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes/status,verbs=patch
func (c *Client) RequestVolumeAllPartitionsDeletion(
	ctx context.Context,
	volumeCR *meshstorv1.MeshStorVolume,
) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		latest, err := c.GetVolume(ctx, volumeCR.Name)
		if err != nil {
			return err
		}
		patch := client.MergeFromWithOptions(latest.DeepCopy(), client.MergeFromWithOptimisticLock{})
		updated := latest.DeepCopy()
		updated.Status.Phase = PhaseDeleting
		now := metav1.Time{Time: time.Now()}
		for idx := range updated.Status.Partitions {
			entry := &updated.Status.Partitions[idx]
			if entry.State == StateDeleting && entry.UpdatedAt != nil {
				continue
			}
			entry.State = StateDeleting
			entry.UpdatedAt = &now
		}

		return c.inner.Status().Patch(ctx, updated, patch, client.FieldOwner(FieldManagerNonPartition))
	})
}

// needsGenerationZero reports whether an intent apply must carry an explicit
// generation:0, seizing the field from observed, instead of omitting it.
// Entries are keyed by (nodeID, nvmeofNamespaceID), so the answer turns on the
// PartitionUUID already at that key:
//
//   - ranked, same UUID: omit — the rank is this member's own, and NodeStage
//     re-applies from a pre-bump snapshot that would revert it.
//   - ranked, different UUID (an empty one included): zero — the key is being
//     reused, and the newcomer must not inherit its predecessor's rank.
//   - unranked or absent: zero once the apply carries a real State (not
//     Requested) and, at a key the CR has never seen, a UUID.
//
// Leaving a Requested placeholder rank-free is safe: with no decodable UUID it is
// invisible to ColMaxByColumn, so a rank parked at its key can neither witness nor
// block until a real UUID lands there — and that apply zeroes it.
func needsGenerationZero(partitions []meshstorv1.MeshStorVolumePartition, newPartition meshstorv1.MeshStorVolumePartition) bool {
	for _, partition := range partitions {
		// find the partition by nodeID and nvmeofNamespaceID.
		if partition.NodeID != newPartition.NodeID || partition.NVMEoFNamespaceID != newPartition.NVMEoFNamespaceID {
			continue
		}

		// reset generation if partition is replaced by a new partition. avoid generation inheritance.
		if partition.Generation != nil && partition.PartitionUUID != newPartition.PartitionUUID {
			return true
		}

		// change generation from nil -> 0 if partition is created.
		if partition.Generation == nil && newPartition.State != "" && newPartition.State != StateRequested {
			return true
		}

		return false
	}

	// partition is a new unknown partition.
	// if partition is not created yet (no UUID), keep generation nil.
	if newPartition.PartitionUUID == "" {
		return false
	}

	// if partition is created, set generation to 0.
	return newPartition.State != "" && newPartition.State != StateRequested
}

// findPartitionByUUID returns the entry whose PartitionUUID matches uuid.
// Returns (zero-value, false) when no entry matches or uuid is empty.
func findPartitionByUUID(partitions []meshstorv1.MeshStorVolumePartition, uuid string) (meshstorv1.MeshStorVolumePartition, bool) {
	if uuid == "" {
		return meshstorv1.MeshStorVolumePartition{}, false
	}
	for _, partition := range partitions {
		if partition.PartitionUUID == uuid {
			return partition, true
		}
	}

	return meshstorv1.MeshStorVolumePartition{}, false
}

// RequestVolumePartitionStateUpdate applies a state transition for the
// partition identified by partitionUUID via SSA under the intent field
// manager with ForceOwnership. It writes through ApplyVolumeIntentPartition,
// so it can return ErrPartitionQuarantined or that apply's fifth conflict.
// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes/status,verbs=patch
func (c *Client) RequestVolumePartitionStateUpdate(
	ctx context.Context,
	volumeCR *meshstorv1.MeshStorVolume,
	partitionUUID string,
	state string,
) error {
	target, found := findPartitionByUUID(volumeCR.Status.Partitions, partitionUUID)
	if !found {
		return nil
	}
	if target.State == state {
		return nil
	}

	target.State = state
	target.UpdatedAt = &metav1.Time{Time: time.Now()}

	return c.ApplyVolumeIntentPartition(ctx, volumeCR.Name, target)
}

// UpdateVolumeCapacity patches the spec capacity and the status phase in two
// separate MergeFrom patches (the spec and status subresources are
// independent). Neither patch carries a ResourceVersion, so they cannot 409.
// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes,verbs=patch
// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes/status,verbs=patch
func (c *Client) UpdateVolumeCapacity(ctx context.Context, volumeCR *meshstorv1.MeshStorVolume, newCapacityBytes int64) error {
	specBase := &meshstorv1.MeshStorVolume{ObjectMeta: metav1.ObjectMeta{Name: volumeCR.Name}}
	specBase.Spec.Capacity = volumeCR.Spec.Capacity
	specPatch := client.MergeFrom(specBase.DeepCopy())

	specUpdated := specBase.DeepCopy()
	specUpdated.Spec.Capacity = *resource.NewQuantity(newCapacityBytes, resource.BinarySI)

	err := c.inner.Patch(ctx, specUpdated, specPatch, client.FieldOwner(FieldManagerNonPartition))
	if err != nil {
		return err
	}

	return c.UpdateVolumePhase(ctx, volumeCR.Name, PhaseExpanding)
}

// UpdatePartitionSize applies the new SizeBytes for the partition identified
// by partitionUUID via SSA under the intent field manager. Preserves State
// and other fields owned by intent.
// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes/status,verbs=patch
func (c *Client) UpdatePartitionSize(ctx context.Context, volumeCR *meshstorv1.MeshStorVolume, partitionUUID string, sizeBytes int64) error {
	target, found := findPartitionByUUID(volumeCR.Status.Partitions, partitionUUID)
	if !found {
		return nil
	}

	target.Size = *resource.NewQuantity(sizeBytes, resource.BinarySI)
	target.UpdatedAt = &metav1.Time{Time: time.Now()}

	return c.ApplyVolumeIntentPartition(ctx, volumeCR.Name, target)
}

// UpdateVolumePhase patches Status.Phase via JSON Merge Patch.
// MergeFrom carries no ResourceVersion; this call cannot return a
// 409 "object has been modified" conflict.
// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes/status,verbs=patch
func (c *Client) UpdateVolumePhase(ctx context.Context, name, phase string) error {
	base := &meshstorv1.MeshStorVolume{ObjectMeta: metav1.ObjectMeta{Name: name}}
	patch := client.MergeFrom(base.DeepCopy())

	updated := base.DeepCopy()
	updated.Status.Phase = phase

	return c.inner.Status().Patch(ctx, updated, patch, client.FieldOwner(FieldManagerNonPartition))
}

// UpdateVolumeNodeName claims ownership of the volume by setting
// Status.NodeName to nodeID — unless another node holds it that Kubernetes has
// not given up on, the rule the owner-release wait applies: only an absent
// owner, or one out of service (IsNodeOutOfService), which will never run
// NodeUnstage, may be claimed over.
//
// Two nodes that stage one volume at once both read it unowned. Claimed
// unconditionally, both claims landed and the overwritten node went on to
// create partitions too, deadlocking the first stage of a never-formatted
// volume on an over-populated column. The re-fetch refuses a live owner, the
// optimistic-lock patch closes the window between the read and the patch,
// and RetryOnConflict re-reads on a concurrent write, so the loser gets
// ErrNotVolumeOwner naming the winner.
// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes/status,verbs=patch
func (c *Client) UpdateVolumeNodeName(ctx context.Context, name, nodeID string) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		latest, err := c.GetVolume(ctx, name)
		if err != nil {
			return err
		}
		if latest.Status.NodeName == nodeID {
			return nil
		}
		if latest.Status.NodeName != "" {
			owner, err := c.GetNode(ctx, latest.Status.NodeName)
			if err != nil {
				return err
			}
			if owner.Name != "" && !IsNodeOutOfService(owner, GetOwnerNotReadyTimeout(latest)) {
				return fmt.Errorf("%w: owner is %q, this node is %q", ErrNotVolumeOwner, latest.Status.NodeName, nodeID)
			}
		}

		patch := client.MergeFromWithOptions(latest.DeepCopy(), client.MergeFromWithOptimisticLock{})
		updated := latest.DeepCopy()
		updated.Status.NodeName = nodeID

		return c.inner.Status().Patch(ctx, updated, patch, client.FieldOwner(FieldManagerNonPartition))
	})
}

// ClearVolumeNodeName releases ownership of the volume by emptying
// Status.NodeName — but only while it is still nodeID (compare-and-swap).
//
// A node CLAIMS ownership only when no live node holds it
// (UpdateVolumeNodeName), and it MUST only RELEASE ownership it still holds.
// During a rapid relocation X→Y, Y's NodeStageVolume eagerly claims NodeName=Y
// while X's NodeUnstageVolume is still tearing down. An unconditional clear
// here clobbers Y's claim and strands NodeName="" — which orphans the volume:
// remote nodes stop exporting partitions (CollectPartitionsForExporting gates
// on NodeName != ""), and the host node skips every heal path
// (ProcessPartitionReplacement / RequestMissingPartitions / ConnectRemotePartitions
// all gate on NodeName == localNodeID), wedging a degraded array forever.
//
// The re-fetch + match check skips the clear when another node already owns the
// volume; the optimistic-lock patch closes the residual window between the read
// and the patch, and RetryOnConflict re-evaluates ownership on a concurrent write.
// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes/status,verbs=patch
func (c *Client) ClearVolumeNodeName(ctx context.Context, name, nodeID string) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		latest, err := c.GetVolume(ctx, name)
		if err != nil {
			return err
		}
		if latest.Status.NodeName != nodeID {
			return nil // another node owns the volume now; nothing to release
		}

		patch := client.MergeFromWithOptions(latest.DeepCopy(), client.MergeFromWithOptimisticLock{})
		updated := latest.DeepCopy()
		updated.Status.NodeName = ""

		return c.inner.Status().Patch(ctx, updated, patch, client.FieldOwner(FieldManagerNonPartition))
	})
}

// ApplyVolumeIntentPartition applies a single partition entry under a
// per-partition intent field manager with ForceOwnership. The partition is
// merged by its composite key (nodeID, nvmeofNamespaceID); existing entries
// are updated in place and missing entries are created.
//
// The manager name is scoped per (nodeID, nvmeofNamespaceID) so that separate
// intent Apply calls for different partitions do not release each other's
// ownership. SSA list-type=map treats each Apply under the same manager as
// "these are the complete entries I own"; without per-partition scoping,
// applying partition B would drop partition A from the list.
//
// Slot and Column are observed-only; intent unconditionally nils both so
// callers re-applying entries copied from a CR read
// (RequestVolumePartitionStateUpdate, UpdatePartitionSize, reconciler re-adds)
// can never seize or replay them into the intent apply body.
//
// An entry whose (nodeID, partitionUUID) is quarantined is refused with
// ErrPartitionQuarantined. The apply carries the read's resourceVersion, so a
// write computed from a read before the move conflicts, re-reads and is refused.
// The fifth conflict is returned.
// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes/status,verbs=patch
func (c *Client) ApplyVolumeIntentPartition(
	ctx context.Context,
	name string,
	partition meshstorv1.MeshStorVolumePartition,
) error {
	partition.Slot = nil
	partition.Column = nil
	if partition.UpdatedAt == nil {
		now := metav1.Time{Time: time.Now()}
		partition.UpdatedAt = &now
	}

	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		latest, err := c.GetVolume(ctx, name)
		if err != nil {
			return err
		}
		quarantinedUUIDs, _ := GetPartitionsFromVolumeCR(latest.Status.QuarantinedPartitions, partition.NodeID)
		if partition.PartitionUUID != "" && slices.Contains(quarantinedUUIDs, partition.PartitionUUID) {
			return fmt.Errorf("%w: %s on node %s", ErrPartitionQuarantined, partition.PartitionUUID, partition.NodeID)
		}

		partition.Generation = nil
		if needsGenerationZero(latest.Status.Partitions, partition) {
			zero := int64(0)
			partition.Generation = &zero
		}

		applyObj := NewVolumeStatusApplyObj(name, []meshstorv1.MeshStorVolumePartition{partition})
		applyObj.SetResourceVersion(latest.ResourceVersion)

		return c.inner.Status().Apply(
			ctx,
			client.ApplyConfigurationFromUnstructured(applyObj),
			client.FieldOwner(intentManagerForPartition(partition)),
			client.ForceOwnership,
		)
	})
}

// intentManagerForPartition returns the field-manager name scoped to the
// partition's composite key. Callers that need to match intent-owned
// entries in managedFields should prefix-match FieldManagerIntent + "-".
func intentManagerForPartition(partition meshstorv1.MeshStorVolumePartition) string {
	return fmt.Sprintf("%s-%s-%d", FieldManagerIntent, partition.NodeID, partition.NVMEoFNamespaceID)
}

// stampFullEntries returns observed with UpdatedAt stamped to now on every
// FULL entry (State != "") that carries no timestamp, leaving generation-only
// entries (State == "", the replaced-state carve-out) untouched:
// those are rebuilt with nil UpdatedAt on every poll, and stamping would seize
// .updatedAt from intent with a fresh value each time — perpetually resetting
// the crOnlyDeleteSettleDelay reap timer (the stuck-PV class). Used by the
// resourceVersion-conditioned stats path (UpdateVolumePartitionStatesByMDName);
// factored out so the observed-apply test seam emits identical stamp semantics.
func stampFullEntries(observed []meshstorv1.MeshStorVolumePartition) []meshstorv1.MeshStorVolumePartition {
	now := metav1.Time{Time: time.Now()}
	entries := make([]meshstorv1.MeshStorVolumePartition, 0, len(observed))
	for _, p := range observed {
		if p.UpdatedAt == nil && p.State != "" {
			p.UpdatedAt = &now
		}
		entries = append(entries, p)
	}

	return entries
}

// NewVolumeStatusApplyObj builds a minimal unstructured MeshStorVolume that
// contains only the status.partitions field. Using unstructured lets us send
// an Apply body that claims exactly the fields we care about — keeping the
// intent/observed field-manager split intact and letting real apiservers
// (and our envtest suite) enforce it. Typed objects with zero-valued Spec
// would otherwise serialize the whole spec block and force us to claim all
// of it under the intent manager. Exported so tests in test/testenv can
// share the same payload shape.
func NewVolumeStatusApplyObj(name string, partitions []meshstorv1.MeshStorVolumePartition) *unstructured.Unstructured {
	items := make([]any, 0, len(partitions))
	for _, partition := range partitions {
		entry := map[string]any{
			"nodeID":            partition.NodeID,
			"nvmeofNamespaceID": int64(partition.NVMEoFNamespaceID),
		}
		if partition.PartitionUUID != "" {
			entry["partitionUUID"] = partition.PartitionUUID
		}
		if partition.State != "" {
			entry["state"] = partition.State
		}
		if !partition.Size.IsZero() {
			// unstructured.SetNestedSlice deep-copies via runtime.DeepCopyJSONValue,
			// which accepts only JSON primitives and would panic on a resource.Quantity
			// struct (it does not invoke MarshalJSON). Reduce to the string form.
			entry["size"] = partition.Size.String()
		}
		if partition.Slot != nil {
			entry["slot"] = int64(*partition.Slot)
		}
		if partition.Column != nil {
			entry["column"] = int64(*partition.Column)
		}
		if partition.Generation != nil {
			entry["generation"] = *partition.Generation
		}
		if partition.UpdatedAt != nil {
			entry["updatedAt"] = partition.UpdatedAt.UTC().Format(time.RFC3339)
		}
		items = append(items, entry)
	}

	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(meshstorv1.GroupVersion.WithKind("MeshStorVolume"))
	obj.SetName(name)
	_ = unstructured.SetNestedSlice(obj.Object, items, "status", "partitions")

	return obj
}
