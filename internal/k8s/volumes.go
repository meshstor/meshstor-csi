// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package k8s

// Regenerate with: grep kubebuilder internal/k8s/volumes.go | sort -u
// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes/status,verbs=update
// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes,verbs=create
// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes,verbs=delete
// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes,verbs=get
// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes,verbs=list
// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes,verbs=update

import (
	"context"
	"fmt"
	"maps"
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
	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/pkg/csilog"
)

// Volumes defines operations on MeshStorVolume custom resources.
type Volumes interface {
	CreateVolume(ctx context.Context, volumeID string, capacityBytes int64, numberOfCopies int, drivesPerCopy int) error
	GetVolume(ctx context.Context, name string) (*meshstorv1.MeshStorVolume, error)
	DeleteVolume(ctx context.Context, name string) error
	ListVolumes(ctx context.Context) ([]meshstorv1.MeshStorVolume, error)
	ListVolumesByNodeID(ctx context.Context, nodeID string) ([]meshstorv1.MeshStorVolume, error)
	UpdateVolumeFormattedAt(ctx context.Context, volumeCR *meshstorv1.MeshStorVolume) error
	UpdateVolumeMDStats(ctx context.Context, volumeCR *meshstorv1.MeshStorVolume, mdStat *procfs.MDStat) error
	UpdateVolumePartitionStatesByMDName(ctx context.Context, volumeCR *meshstorv1.MeshStorVolume, mdDeviceName string) error
	UpdateVolumeNodeLabels(ctx context.Context, volumeCR *meshstorv1.MeshStorVolume) error
	UpdateVolumeLocalPartition(ctx context.Context, volumeCR *meshstorv1.MeshStorVolume, nodeID string, partitionUUID string, state string) (*meshstorv1.MeshStorVolume, error)
	RequestVolumePartitions(ctx context.Context, volumeCR *meshstorv1.MeshStorVolume, nodeID string, availableNodeIDs []string, partition *blkid.DeviceInfo, numberOfCopies int) error
	RequestVolumePartitionDeletion(ctx context.Context, volumeCR *meshstorv1.MeshStorVolume) error
	UpdateVolumeStatus(ctx context.Context, volumeCR *meshstorv1.MeshStorVolume) error
}

// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes,verbs=create
func (c *Client) CreateVolume(ctx context.Context, volumeID string, capacityBytes int64, numberOfCopies int, drivesPerCopy int) error {
	volumeCRList := &meshstorv1.MeshStorVolumeList{}
	err := c.inner.List(ctx, volumeCRList)
	if err != nil {
		return err
	}

	nvmeofNamespaceID, err := calculateNVMEoFNamespaceID(volumeCRList.Items, volumeID)
	if err != nil {
		return err
	}

	meshStorVolume := &meshstorv1.MeshStorVolume{
		ObjectMeta: metav1.ObjectMeta{
			Name: volumeID,
		},
		Spec: meshstorv1.MeshStorVolumeSpec{
			CapacityBytes:     capacityBytes,
			NVMEoFNamespaceID: nvmeofNamespaceID,
			NumberOfCopies:    numberOfCopies,
			DrivesPerCopy:     drivesPerCopy,
		},
		Status: meshstorv1.MeshStorVolumeStatus{
			Phase:      PhaseNew,
			Partitions: []meshstorv1.MeshStorVolumePartition{},
		},
	}

	return c.inner.Create(ctx, meshStorVolume)
}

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

// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes,verbs=delete
func (c *Client) DeleteVolume(ctx context.Context, name string) error {
	return c.inner.Delete(ctx, &meshstorv1.MeshStorVolume{ObjectMeta: metav1.ObjectMeta{Name: name}})
}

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

// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes,verbs=update
func (c *Client) UpdateVolumeFormattedAt(
	ctx context.Context,
	volumeCR *meshstorv1.MeshStorVolume,
) error {
	volumeCR.Spec.FormattedAt = &metav1.Time{Time: time.Now()}

	return c.inner.Update(ctx, volumeCR)
}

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

// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes/status,verbs=update
func (c *Client) UpdateVolumePartitionStatesByMDName(ctx context.Context, volumeCR *meshstorv1.MeshStorVolume, mdDeviceName string) error {
	devices := blkid.ProcessDependencies(ctx, mdDeviceName)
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
			case strings.Contains(device.MDState, "in_sync"):
				state = StateSynced
			case strings.Contains(device.MDState, "spare"):
				// While this seems counter-intuitive (as "spare" often implies an idle hot-spare),
				// the kernel considers any device that is not yet fully consistent (In_sync)
				// but also not failed (Faulty) to be in the spare state effectively.
				// The In_sync flag is only set after the synchronization completes.
				state = StateSyncing
			case strings.Contains(device.MDState, "faulty"):
				state = StateFaulty
				if volumeCR.Status.Phase == PhaseReplacing {
					state = StateDeleting
				}
			case strings.Contains(device.MDState, "blocked"), strings.Contains(device.MDState, "write_error"), strings.Contains(device.MDState, "external_bbl"):
				// Technically we cannot enter these states because they are specific for fake BIOS RAIDs, but lets log
				csilog.LogErrorS(ctx, nil, "unexpected MD state", "mdDeviceName", mdDeviceName, "mdState", device.MDState)
				state = StateFaulty
			default:
				csilog.LogErrorS(ctx, nil, "unexpected MD state", "mdDeviceName", mdDeviceName, "mdState", device.MDState)
				state = StateUnknown
			}
			partitionIsFound = true

			if state == StateUnknown || state == volumeCR.Status.Partitions[index].State {
				continue
			}
			volumeCR.Status.Partitions[index].State = state
			volumeCR.Status.Partitions[index].UpdatedAt = &metav1.Time{Time: time.Now()}
			csilog.LogInfoS(ctx, "updated partition state", "partitionUUID", volumeCR.Status.Partitions[index].PartitionUUID, "state", state)
		}
		if !partitionIsFound && filterActivePartitionStates(volumeCR.Status.Partitions[index].State) {
			volumeCR.Status.Partitions[index].State = StateMissing
			volumeCR.Status.Partitions[index].UpdatedAt = &metav1.Time{Time: time.Now()}
			csilog.LogInfoS(ctx, "updated partition state", "partitionUUID", volumeCR.Status.Partitions[index].PartitionUUID, "state", StateMissing)
		}
	}

	return c.inner.Status().Update(ctx, volumeCR)
}

// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes,verbs=update
func (c *Client) UpdateVolumeNodeLabels(
	ctx context.Context,
	volumeCR *meshstorv1.MeshStorVolume,
) error {
	if volumeCR.Labels == nil {
		volumeCR.Labels = make(map[string]string)
	}

	for label := range volumeCR.Labels {
		if strings.HasPrefix(label, NodeLabelPrefix) {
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

	for _, partition := range volumeCR.Status.Partitions {
		label, err := GetNodeLabelFromName(partition.NodeID)
		if err != nil {
			return err
		}
		volumeCR.Labels[label] = partition.PartitionUUID
	}

	return c.inner.Update(ctx, volumeCR)
}

// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes/status,verbs=update
func (c *Client) UpdateVolumeLocalPartition(
	ctx context.Context,
	volumeCR *meshstorv1.MeshStorVolume,
	nodeID string,
	partitionUUID string,
	state string,
) (*meshstorv1.MeshStorVolume, error) {
	// updateVolumeLocalPartition is called after long-running operations like createLocalPartition which
	// can be run in parallel on multiple nodes, so we need to fetch new volume CR to avoid race condition
	latestVolumeCR, err := c.GetVolume(ctx, volumeCR.Name)
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to get latest volume CR", "pvc", volumeCR.Name)
		return nil, err
	}

	latestVolumeCR.Status.Partitions = slices.DeleteFunc(latestVolumeCR.Status.Partitions, func(partition meshstorv1.MeshStorVolumePartition) bool {
		return partition.NodeID == nodeID
	})
	latestVolumeCR.Status.Partitions = append(latestVolumeCR.Status.Partitions, meshstorv1.MeshStorVolumePartition{
		NodeID:        nodeID,
		PartitionUUID: partitionUUID,
		State:         state,
		UpdatedAt:     &metav1.Time{Time: time.Now()},
	})

	err = c.inner.Status().Update(ctx, latestVolumeCR)
	if err != nil {
		return nil, err
	}

	return latestVolumeCR, nil
}

// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes/status,verbs=update
//
//nolint:funlen // it is just long, not complex
func (c *Client) RequestVolumePartitions(
	ctx context.Context,
	volumeCR *meshstorv1.MeshStorVolume,
	nodeID string,
	availableNodeIDs []string,
	partition *blkid.DeviceInfo,
	numberOfCopies int,
) error {
	nodesFromVolumeCR := GetNodesFromVolumeCRPartitions(volumeCR.Status.Partitions, nodeID)
	nodesToRequest := slices.Clone(availableNodeIDs)
	nodesToRequest = slices.DeleteFunc(nodesToRequest, func(node string) bool {
		return slices.Contains(nodesFromVolumeCR, node)
	})
	partitions := slices.Clone(volumeCR.Status.Partitions)

	if partition != nil {
		partitions = slices.DeleteFunc(partitions, func(partition meshstorv1.MeshStorVolumePartition) bool {
			return partition.NodeID == nodeID
		})

		partitions = append([]meshstorv1.MeshStorVolumePartition{{
			NodeID:        nodeID,
			PartitionUUID: partition.PartitionUUID,
			State:         StateCreated,
			UpdatedAt:     &metav1.Time{Time: time.Now()},
		}}, partitions...)
	}

	for _, node := range nodesToRequest {
		if len(partitions) >= numberOfCopies {
			break
		}
		partitions = append(partitions, meshstorv1.MeshStorVolumePartition{
			NodeID:    node,
			State:     StateRequested,
			UpdatedAt: &metav1.Time{Time: time.Now()},
		})
		csilog.LogInfoS(ctx, "requested partition on node", "node", node, "CRpartitionsCount", len(partitions), "numberOfCopies", numberOfCopies)
	}

	if len(partitions) < numberOfCopies {
		csilog.LogErrorS(ctx, nil, "not enough nodes to request partitions", "CRpartitionsCount", len(partitions), "numberOfCopies", numberOfCopies)
	}

	volumeCR.Status.NodeName = nodeID
	volumeCR.Status.Partitions = partitions
	volumeCR.Status.Phase = PhaseRequested
	err := c.inner.Status().Update(ctx, volumeCR)
	if err != nil {
		return err
	}

	return c.UpdateVolumeNodeLabels(ctx, volumeCR)
}

// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes/status,verbs=update
func (c *Client) RequestVolumePartitionDeletion(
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

// UpdateVolumeStatus performs a status sub-resource update on the volume CR.
// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes/status,verbs=update
func (c *Client) UpdateVolumeStatus(ctx context.Context, volumeCR *meshstorv1.MeshStorVolume) error {
	return c.inner.Status().Update(ctx, volumeCR)
}

// ExtractAvailableNodeIDs extracts node IDs from a map, excluding the given nodeID.
// This is useful when converting from map[string]NodeInfo to a plain list of available nodes.
func ExtractAvailableNodeIDs[V any](nodes map[string]V, excludeNodeID string) []string {
	delete(nodes, excludeNodeID)

	return slices.Collect(maps.Keys(nodes))
}
