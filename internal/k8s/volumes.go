// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package k8s

// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes/status,verbs=update
// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes,verbs=delete
// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes,verbs=get
// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes,verbs=list
// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes,verbs=list;create
// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes,verbs=update

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/prometheus/procfs"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/internal/mdraid"
	"github.com/meshstor/meshstor-csi/internal/nvmeof"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/pkg/csilog"
)

var errNotEnoughNodesToRequestPartitions = errors.New("not enough nodes to request partitions")

// Volumes defines operations on MeshStorVolume custom resources.
//
//nolint:interfacebloat // slightly big
type Volumes interface {
	CreateVolume(ctx context.Context, volumeID string, capacityBytes int64, numberOfCopies int, drivesPerCopy int, memberMissingTimeout int) error
	GetVolume(ctx context.Context, name string) (*meshstorv1.MeshStorVolume, error)
	DeleteVolume(ctx context.Context, name string) error
	ListVolumes(ctx context.Context) ([]meshstorv1.MeshStorVolume, error)
	ListVolumesByNodeID(ctx context.Context, nodeID string) ([]meshstorv1.MeshStorVolume, error)
	UpdateVolumeFormattedAt(ctx context.Context, volumeCR *meshstorv1.MeshStorVolume) error
	UpdateVolumeMDStats(ctx context.Context, volumeCR *meshstorv1.MeshStorVolume, mdStat *procfs.MDStat) error
	UpdateVolumePartitionStatesByMDName(ctx context.Context, volumeCR *meshstorv1.MeshStorVolume, mdDeviceName string) error
	UpdateVolumeNodeLabels(ctx context.Context, volumeCR *meshstorv1.MeshStorVolume) error
	UpdateVolumeLocalPartition(ctx context.Context, volumeCR *meshstorv1.MeshStorVolume, nodeID string, partitionUUID string, state string, sizeBytes int64) (*meshstorv1.MeshStorVolume, error)
	RequestVolumePartitions(ctx context.Context, volumeCR *meshstorv1.MeshStorVolume,
		nodeID string, availableNodeIDs []string, localPartitions []blkid.DeviceInfo, numberOfCopies int, drivesPerCopy int) (int, error)
	RequestVolumeAllPartitionsDeletion(ctx context.Context, volumeCR *meshstorv1.MeshStorVolume) error
	RequestVolumePartitionStateUpdate(ctx context.Context, volumeCR *meshstorv1.MeshStorVolume, partitionUUID string, state string) error
	UpdateVolumeCapacity(ctx context.Context, volumeCR *meshstorv1.MeshStorVolume, newCapacityBytes int64) error
	UpdatePartitionSize(ctx context.Context, volumeCR *meshstorv1.MeshStorVolume, partitionUUID string, sizeBytes int64) error
	UpdateVolumeStatus(ctx context.Context, volumeCR *meshstorv1.MeshStorVolume) error
}

// CreateVolume creates a new MeshStorVolume CR with the given parameters.
// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes,verbs=list;create
func (c *Client) CreateVolume(ctx context.Context, volumeID string, capacityBytes int64, numberOfCopies int, drivesPerCopy int, memberMissingTimeout int) error {
	volumeCRList := &meshstorv1.MeshStorVolumeList{}
	err := c.inner.List(ctx, volumeCRList)
	if err != nil {
		return err
	}

	nvmeofNamespaceIDs, err := calculateNVMEoFNamespaceIDs(volumeCRList.Items, volumeID, max(drivesPerCopy, 1))
	if err != nil {
		return err
	}

	meshStorVolume := &meshstorv1.MeshStorVolume{
		ObjectMeta: metav1.ObjectMeta{
			Name: volumeID,
		},
		Spec: meshstorv1.MeshStorVolumeSpec{
			CapacityBytes:        capacityBytes,
			NVMEoFNamespaceIDs:   nvmeofNamespaceIDs,
			NumberOfCopies:       numberOfCopies,
			DrivesPerCopy:        drivesPerCopy,
			MemberMissingTimeout: memberMissingTimeout,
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

// ListVolumesByNodeID returns all MeshStorVolume CRs that have a label for the given node.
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
// It fetches the latest CR to avoid conflicts from concurrent updates.
// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes,verbs=update
func (c *Client) UpdateVolumeFormattedAt(
	ctx context.Context,
	volumeCR *meshstorv1.MeshStorVolume,
) error {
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
}

// UpdateVolumeMDStats updates MD RAID statistics in the volume status.
// The caller is expected to pass corrected MDStat values (via mdraid.CorrectedMDStat)
// that exclude the expected "missing" placeholder slots for numberOfCopies=1 arrays.
// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes/status,verbs=update
func (c *Client) UpdateVolumeMDStats(
	ctx context.Context,
	volumeCR *meshstorv1.MeshStorVolume,
	mdStat *procfs.MDStat,
) error {
	if mdStat == nil {
		return nil
	}

	volumeCR.Status.MDState = mdStat.ActivityState
	volumeCR.Status.TotalDevices = mdStat.DisksTotal
	volumeCR.Status.ActiveDevices = mdStat.DisksActive
	volumeCR.Status.FailedDevices = mdStat.DisksFailed
	volumeCR.Status.DownDevices = mdStat.DisksDown
	volumeCR.Status.SyncPercentage = fmt.Sprintf("%.0f%%", mdStat.BlocksSyncedPct)

	return c.inner.Status().Update(ctx, volumeCR)
}

// UpdateVolumePartitionStatesByMDName updates partition states in the volume status based on the MD device.
// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes/status,verbs=update
//
//nolint:funlen // it is just long, not complex
func (c *Client) UpdateVolumePartitionStatesByMDName(ctx context.Context, volumeCR *meshstorv1.MeshStorVolume, mdDeviceName string) error {
	// Re-fetch the CR to get the latest ResourceVersion. A preceding update
	// to the main object (e.g. UpdateVolumeNodeLabels) changes the RV without
	// propagating it back to the caller's pointer.
	volumeCR, err := c.GetVolume(ctx, volumeCR.Name)
	if err != nil {
		return fmt.Errorf("failed to get fresh volume CR: %w", err)
	}

	devices, err := devicecache.GetDevices(ctx)
	if err != nil {
		return err
	}
	for index := range volumeCR.Status.Partitions {
		partitionIsFound := false
		for _, device := range devices {
			if !slices.Contains(device.Holders, mdDeviceName) {
				continue
			}
			if volumeCR.Status.Partitions[index].PartitionUUID != device.PartitionUUID {
				continue
			}

			// valid states from https://github.com/torvalds/linux/blob/v6.18/drivers/md/md.c#L2984-L3024
			var state string
			switch {
			case slices.Contains(ReplacedPartitionStates, volumeCR.Status.Partitions[index].State):
				// Partitions being phased out (Replacing/Deleting) are managed by the
				// reconciler — don't let periodic stats updates overwrite their state.
			case mdraid.HasMemberStateFlag(device.MDState, mdraid.MemberStateInSync):
				state = StateSynced
			case mdraid.HasMemberStateFlag(device.MDState, mdraid.MemberStateIdleSpare):
				state = StateIdleSpare
			case mdraid.HasMemberStateFlag(device.MDState, mdraid.MemberStateSpare):
				// The kernel "spare" flag with a numeric slot means the member is
				// rebuilding to fill that slot. The In_sync flag is only set after
				// synchronization completes.
				state = StateSyncing
			case mdraid.HasMemberStateFlag(device.MDState, mdraid.MemberStateFaulty):
				state = StateFaulty
			case mdraid.HasMemberStateFlag(device.MDState, mdraid.MemberStateBlocked),
				mdraid.HasMemberStateFlag(device.MDState, mdraid.MemberStateWriteError),
				mdraid.HasMemberStateFlag(device.MDState, mdraid.MemberStateExternalBBL):
				// Technically we cannot enter these states because they are specific for fake BIOS RAIDs, but lets log
				csilog.LogErrorS(ctx, nil, "unexpected MD state", "mdState", device.MDState)
				state = StateFaulty
			default:
				csilog.LogErrorS(ctx, nil, "unexpected MD state", "mdState", device.MDState)
				state = StateUnknown
			}
			partitionIsFound = true

			if state == "" || state == StateUnknown || state == volumeCR.Status.Partitions[index].State {
				continue
			}
			volumeCR.Status.Partitions[index].State = state
			volumeCR.Status.Partitions[index].UpdatedAt = &metav1.Time{Time: time.Now()}
			csilog.LogInfoS(ctx, "updated partition state", "partition", nvmeof.NiceMeshstorPartitionName(volumeCR.Status.Partitions[index]), "state", state)
		}
		if !partitionIsFound && slices.Contains(MountedPartitionStates, volumeCR.Status.Partitions[index].State) && !slices.Contains(ReplacedPartitionStates, volumeCR.Status.Partitions[index].State) {
			volumeCR.Status.Partitions[index].State = StateMissing
			volumeCR.Status.Partitions[index].UpdatedAt = &metav1.Time{Time: time.Now()}
			csilog.LogInfoS(ctx, "updated partition state", "partition", nvmeof.NiceMeshstorPartitionName(volumeCR.Status.Partitions[index]), "state", StateMissing)
		}
	}

	return c.inner.Status().Update(ctx, volumeCR)
}

// UpdateVolumeNodeLabels re-fetches the volume CR and updates the node labels based on its partitions.
// It fetches the latest CR to avoid conflicts from concurrent updates to the status subresource.
// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes,verbs=update
func (c *Client) UpdateVolumeNodeLabels(
	ctx context.Context,
	volumeCR *meshstorv1.MeshStorVolume,
) error {
	// Re-fetch the CR to get the latest ResourceVersion. The passed-in volumeCR
	// may be stale after a preceding status subresource update or concurrent
	// modifications by other nodes.
	volumeCR, err := c.GetVolume(ctx, volumeCR.Name)
	if err != nil {
		return fmt.Errorf("failed to get fresh volume CR: %w", err)
	}

	if volumeCR.Labels == nil {
		volumeCR.Labels = make(map[string]string)
	}

	for label := range volumeCR.Labels {
		if !strings.HasPrefix(label, NodeLabelPrefix) {
			continue
		}
		delete(volumeCR.Labels, label)
	}

	if volumeCR.Status.NodeName != "" {
		label, err := GetNodeLabelFromName(volumeCR.Status.NodeName)
		if err != nil {
			return err
		}
		volumeCR.Labels[label] = ""
	}

	// With DrivesPerCopy > 1, a node can have multiple partitions.
	// Concatenate partition UUIDs with ".." separator (consistent with ParseSelectedBlockDevicesLabelValue).
	// Truncate to maxLabelValueLength (Kubernetes label value limit is 63 characters).
	nodePartitionUUIDs := make(map[string]string)
	for _, partition := range volumeCR.Status.Partitions {
		existing, found := nodePartitionUUIDs[partition.NodeID]
		if found {
			nodePartitionUUIDs[partition.NodeID] = existing + ".." + partition.PartitionUUID
		} else {
			nodePartitionUUIDs[partition.NodeID] = partition.PartitionUUID
		}
	}
	for nodeName, uuids := range nodePartitionUUIDs {
		label, err := GetNodeLabelFromName(nodeName)
		if err != nil {
			return err
		}
		if len(uuids) > maxLabelValueLength {
			uuids = uuids[:maxLabelValueLength]
		}
		volumeCR.Labels[label] = uuids
	}

	return c.inner.Update(ctx, volumeCR)
}

// UpdateVolumeLocalPartition upserts a partition entry in the volume status.
// If a partition with the same PartitionUUID exists, it is updated in place.
// If partitionUUID is empty (new request), a new entry is appended for the node.
// This preserves sibling partitions on the same node when DrivesPerCopy > 1.
// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes/status,verbs=update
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
	// updateVolumeLocalPartition is called after long-running operations like createLocalPartition which
	// can be run in parallel on multiple nodes, so we need to fetch new volume CR to avoid race condition
	latestVolumeCR, err := c.GetVolume(ctx, volumeCR.Name)
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to get latest volume CR")
		return nil, err
	}

	updated := false
	nsidUsed := make(map[uint32]bool)
	for index := range latestVolumeCR.Status.Partitions {
		entry := &latestVolumeCR.Status.Partitions[index]
		if entry.NodeID != nodeID {
			continue
		}
		nsidUsed[entry.NVMEoFNamespaceID] = true

		if partitionUUID != "" {
			// Match by exact UUID or by empty-UUID slot (Requested entry not yet filled in)
			if entry.PartitionUUID != "" && entry.PartitionUUID != partitionUUID {
				continue
			}
			entry.PartitionUUID = partitionUUID
		} else if entry.State != StateRequested || entry.PartitionUUID != "" {
			// Empty partitionUUID: match an existing Requested slot for this node (replacement request)
			continue
		}

		entry.State = state
		entry.SizeBytes = sizeBytes
		entry.UpdatedAt = &metav1.Time{Time: time.Now()}
		updated = true

		break
	}
	if !updated {
		var newNSID uint32
		for _, nsid := range volumeCR.Spec.NVMEoFNamespaceIDs {
			if nsidUsed[nsid] {
				continue
			}
			newNSID = nsid

			break
		}
		latestVolumeCR.Status.Partitions = append(latestVolumeCR.Status.Partitions, meshstorv1.MeshStorVolumePartition{
			NodeID:            nodeID,
			PartitionUUID:     partitionUUID,
			NVMEoFNamespaceID: newNSID,
			SizeBytes:         sizeBytes,
			State:             state,
			UpdatedAt:         &metav1.Time{Time: time.Now()},
		})
	}

	err = c.inner.Status().Update(ctx, latestVolumeCR)
	if err != nil {
		return nil, err
	}

	return latestVolumeCR, nil
}

// RequestVolumePartitions requests partition allocation across available nodes for the volume.
// Each node contributes drivesPerCopy partitions, and the total target is numberOfCopies * drivesPerCopy.
// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes/status,verbs=update
//
//nolint:funlen // it is just long, not complex
func (c *Client) RequestVolumePartitions(
	ctx context.Context,
	volumeCR *meshstorv1.MeshStorVolume,
	nodeID string,
	availableNodeIDs []string,
	localPartitions []blkid.DeviceInfo,
	numberOfCopies int,
	drivesPerCopy int,
) (int, error) {
	totalPartitions := numberOfCopies * drivesPerCopy
	nodesFromVolumeCR := GetNodesFromVolumeCRPartitions(volumeCR.Status.Partitions, nodeID)
	nodesToRequest := slices.Clone(availableNodeIDs)
	nodesToRequest = slices.DeleteFunc(nodesToRequest, func(node string) bool {
		return slices.Contains(nodesFromVolumeCR, node)
	})
	partitions := slices.Clone(volumeCR.Status.Partitions)

	if len(localPartitions) > 0 {
		// Remove existing local node entries and re-add with current state
		partitions = slices.DeleteFunc(partitions, func(partition meshstorv1.MeshStorVolumePartition) bool {
			return partition.NodeID == nodeID
		})

		localEntries := make([]meshstorv1.MeshStorVolumePartition, 0, len(localPartitions))
		for driveIndex, localPartition := range localPartitions {
			localEntries = append(localEntries, meshstorv1.MeshStorVolumePartition{
				NodeID:            nodeID,
				PartitionUUID:     localPartition.PartitionUUID,
				NVMEoFNamespaceID: volumeCR.Spec.NVMEoFNamespaceIDs[driveIndex],
				SizeBytes:         int64(localPartition.Size), //nolint:gosec // size is always positive
				State:             StateCreated,
				UpdatedAt:         &metav1.Time{Time: time.Now()},
			})
		}
		partitions = append(localEntries, partitions...)
	}

	requestedCount := 0
	for _, node := range nodesToRequest {
		if len(partitions) >= totalPartitions {
			break
		}
		// Request drivesPerCopy partitions per remote node, each with its own NSID
		for driveIndex := range drivesPerCopy {
			if len(partitions) >= totalPartitions {
				break
			}
			partitions = append(partitions, meshstorv1.MeshStorVolumePartition{
				NodeID:            node,
				NVMEoFNamespaceID: volumeCR.Spec.NVMEoFNamespaceIDs[driveIndex],
				State:             StateRequested,
				UpdatedAt:         &metav1.Time{Time: time.Now()},
			})
			requestedCount++
		}
		csilog.LogInfoS(ctx, "requested partitions on node", "node", node, "CRpartitionsCount", len(partitions), "totalPartitions", totalPartitions)
	}

	if len(partitions) < totalPartitions {
		return 0, fmt.Errorf("%w: have %d partitions, need %d", errNotEnoughNodesToRequestPartitions, len(partitions), totalPartitions)
	}

	volumeCR.Status.NodeName = nodeID
	volumeCR.Status.Partitions = partitions
	volumeCR.Status.Phase = PhaseRequested
	err := c.inner.Status().Update(ctx, volumeCR)
	if err != nil {
		return 0, err
	}

	return requestedCount, c.UpdateVolumeNodeLabels(ctx, volumeCR)
}

// RequestVolumeAllPartitionsDeletion marks all partitions and the volume as deleting.
// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes/status,verbs=update
func (c *Client) RequestVolumeAllPartitionsDeletion(
	ctx context.Context,
	volumeCR *meshstorv1.MeshStorVolume,
) error {
	volumeCR.Status.Phase = PhaseDeleting
	for index := range volumeCR.Status.Partitions {
		volumeCR.Status.Partitions[index].State = StateDeleting
		volumeCR.Status.Partitions[index].UpdatedAt = &metav1.Time{Time: time.Now()}
	}

	return c.inner.Status().Update(ctx, volumeCR)
}

func (c *Client) RequestVolumePartitionStateUpdate(
	ctx context.Context,
	volumeCR *meshstorv1.MeshStorVolume,
	partitionUUID string,
	state string,
) error {
	for index := range volumeCR.Status.Partitions {
		if volumeCR.Status.Partitions[index].PartitionUUID != partitionUUID {
			continue
		}
		if volumeCR.Status.Partitions[index].State == state {
			continue
		}
		volumeCR.Status.Partitions[index].State = state
		volumeCR.Status.Partitions[index].UpdatedAt = &metav1.Time{Time: time.Now()}
	}

	return c.inner.Status().Update(ctx, volumeCR)
}

// UpdateVolumeCapacity updates the capacity of a volume CR spec and sets the
// phase to Expanding. Called by ControllerExpandVolume to persist the new
// target capacity.
// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes,verbs=update
func (c *Client) UpdateVolumeCapacity(ctx context.Context, volumeCR *meshstorv1.MeshStorVolume, newCapacityBytes int64) error {
	volumeCR.Spec.CapacityBytes = newCapacityBytes
	err := c.inner.Update(ctx, volumeCR)
	if err != nil {
		return err
	}

	volumeCR.Status.Phase = PhaseExpanding

	return c.inner.Status().Update(ctx, volumeCR)
}

// UpdatePartitionSize updates the SizeBytes field for a specific partition
// in the volume CR status. Called after a partition has been grown in-place.
// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes/status,verbs=update
func (c *Client) UpdatePartitionSize(ctx context.Context, volumeCR *meshstorv1.MeshStorVolume, partitionUUID string, sizeBytes int64) error {
	latestVolumeCR, err := c.GetVolume(ctx, volumeCR.Name)
	if err != nil {
		return err
	}

	for index := range latestVolumeCR.Status.Partitions {
		if latestVolumeCR.Status.Partitions[index].PartitionUUID == partitionUUID {
			latestVolumeCR.Status.Partitions[index].SizeBytes = sizeBytes
			latestVolumeCR.Status.Partitions[index].UpdatedAt = &metav1.Time{Time: time.Now()}

			break
		}
	}

	return c.inner.Status().Update(ctx, latestVolumeCR)
}

// UpdateVolumeStatus performs a status sub-resource update on the volume CR.
// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes/status,verbs=update
func (c *Client) UpdateVolumeStatus(ctx context.Context, volumeCR *meshstorv1.MeshStorVolume) error {
	return c.inner.Status().Update(ctx, volumeCR)
}
