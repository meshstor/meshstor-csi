// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package k8s

// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstornodedevices/status,verbs=patch
// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstornodedevices,verbs=create;patch;list;delete
// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstornodedevices,verbs=list

import (
	"context"
	"encoding/json"
	"math"
	"slices"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/pkg/csilog"
)

// NodeDevices defines operations on MeshStorNodeDevice custom resources.
type NodeDevices interface {
	ListNodeDevices(ctx context.Context) (map[string]meshstorv1.MeshStorNodeDevice, error)
	GetDeviceCapacity(ctx context.Context, replicaCount int, stripeWidth int, minVolumeSize int64) (availableCapacity int64, maximumVolumeSize int64, err error)
	UpdateDeviceStats(ctx context.Context, nodeID string, selectedDevices []meshstorv1.MeshStorNodeDevice) error
}

// ListNodeDevices lists all MeshStorNodeDevice CRs indexed by node-device key.
// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstornodedevices,verbs=list
func (c *Client) ListNodeDevices(ctx context.Context) (map[string]meshstorv1.MeshStorNodeDevice, error) {
	nodeDevices := make(map[string]meshstorv1.MeshStorNodeDevice)
	nodeDeviceList := &meshstorv1.MeshStorNodeDeviceList{}
	err := c.inner.List(ctx, nodeDeviceList)
	if err != nil {
		return nil, err
	}
	for _, nodeDevice := range nodeDeviceList.Items {
		nodeDevices[nodeDevice.Spec.Node+"-"+nodeDevice.Spec.Device] = nodeDevice
	}

	return nodeDevices, nil
}

// GetDeviceCapacity returns available and maximum volume capacity across node devices.
// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstornodedevices,verbs=list
func (c *Client) GetDeviceCapacity(ctx context.Context, replicaCount int, stripeWidth int, minVolumeSize int64) (int64, int64, error) {
	nodeDeviceList := &meshstorv1.MeshStorNodeDeviceList{}
	err := c.inner.List(ctx, nodeDeviceList)
	if err != nil {
		return 0, 0, status.Errorf(codes.Unavailable, "Failed to list node devices: %v", err)
	}

	nodeAllCapacities := make(map[string][]int64)
	for _, nodeDevice := range nodeDeviceList.Items {
		freeSpaceBytes, err := ParseHumanReadableSize(nodeDevice.Status.BiggestUsableFreeSpace)
		if err != nil {
			csilog.LogWarningS(ctx, "failed to parse node device free space", "nodeDevice", nodeDevice.Name, "error", err)
			continue
		}

		if freeSpaceBytes < minVolumeSize {
			continue
		}

		nodeAllCapacities[nodeDevice.Spec.Node] = append(nodeAllCapacities[nodeDevice.Spec.Node], freeSpaceBytes)
	}

	fullCapacity := int64(0)
	allNodesMaxCapacity := make([]int64, 0, len(nodeAllCapacities))
	for nodeID := range nodeAllCapacities {
		if len(nodeAllCapacities[nodeID]) < stripeWidth {
			continue
		}

		slices.SortFunc(nodeAllCapacities[nodeID], func(a, b int64) int {
			return int(b - a) // Descending sort
		})

		allNodesMaxCapacity = append(allNodesMaxCapacity, nodeAllCapacities[nodeID][stripeWidth-1])
		for index := range len(nodeAllCapacities[nodeID]) {
			fullCapacity += nodeAllCapacities[nodeID][index]
		}
	}
	availableCapacity := int64(math.Round(float64(fullCapacity) / float64(replicaCount)))

	if len(allNodesMaxCapacity) < replicaCount {
		return availableCapacity, 0, status.Errorf(codes.Unavailable, "not enough nodes to create volumes with %d replicas and %d drives per stripe", replicaCount, stripeWidth)
	}

	slices.SortFunc(allNodesMaxCapacity, func(a, b int64) int {
		return int(b - a) // Descending sort
	})

	return availableCapacity, allNodesMaxCapacity[replicaCount-1], nil
}

// CheckCapacity verifies that enough free space exists across nodes for the
// requested volume capacity. It computes the per-partition size
// (capacityBytes / stripeWidth) and checks that at least replicaCount
// nodes each have stripeWidth drives with BiggestUsableFreeSpace >=
// that per-partition size. When ownerNodeID is non-empty, the owner node
// is required to be among the qualifying nodes (used for expansion where
// the volume is already attached). When ownerNodeID is empty, any qualifying
// nodes are accepted (used for volume creation before a node is assigned).
// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstornodedevices,verbs=list
func (c *Client) CheckCapacity(ctx context.Context, ownerNodeID string, replicaCount int, stripeWidth int, capacityBytes int64, sectorSize uint16) error {
	partitionSize := PartitionSizeBytes(capacityBytes, stripeWidth)

	nodeDeviceList := &meshstorv1.MeshStorNodeDeviceList{}
	err := c.inner.List(ctx, nodeDeviceList)
	if err != nil {
		return status.Errorf(codes.Unavailable, "Failed to list node devices: %v", err)
	}

	// Group drives by node, counting how many have enough free space AND a
	// matching sector size (see blkid.SectorSizeMatches). Filtering by sector
	// size here keeps the create-time preflight consistent with the placement
	// filter (nodeinfo.ScoreNodes), so an LBS-incompatible volume fails loudly
	// at CreateVolume instead of binding and then stranding at NodeStage.
	nodeDrivesWithSpace := make(map[string]int)
	for _, nodeDevice := range nodeDeviceList.Items {
		freeSpaceBytes, parseErr := ParseHumanReadableSize(nodeDevice.Status.BiggestUsableFreeSpace)
		if parseErr != nil || freeSpaceBytes < partitionSize {
			continue
		}
		if !blkid.SectorSizeMatches(sectorSize, nodeDevice.Spec.SectorSize) {
			continue
		}
		nodeDrivesWithSpace[nodeDevice.Spec.Node]++
	}

	// When an owner node is specified, verify it has enough drives
	if ownerNodeID != "" && nodeDrivesWithSpace[ownerNodeID] < stripeWidth {
		return status.Errorf(codes.FailedPrecondition,
			"Owner node %s does not have enough drives with %d bytes free space and sectorSize %d (has %d, need %d)",
			ownerNodeID, partitionSize, sectorSize, nodeDrivesWithSpace[ownerNodeID], stripeWidth)
	}

	// Count nodes with enough drives
	nodesWithSpace := 0
	for _, driveCount := range nodeDrivesWithSpace {
		if driveCount >= stripeWidth {
			nodesWithSpace++
		}
	}
	if nodesWithSpace < replicaCount {
		return status.Errorf(codes.FailedPrecondition,
			"Not enough nodes with %d bytes free space and sectorSize %d for %d replicas (have %d nodes, need %d)",
			partitionSize, sectorSize, replicaCount, nodesWithSpace, replicaCount)
	}

	return nil
}

// UpdateDeviceStats reconciles MeshStorNodeDevice CRs for the given node.
// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstornodedevices,verbs=create;patch;list;delete
// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstornodedevices/status,verbs=patch
//
//nolint:gocognit,funlen // yes, it is complex, we need to simplify it
func (c *Client) UpdateDeviceStats(ctx context.Context, nodeID string, selectedDevices []meshstorv1.MeshStorNodeDevice) error {
	if nodeID == "" {
		return nil
	}

	processedDevices := make(map[string]bool)
	for _, deviceCR := range selectedDevices {
		computedStatus := deviceCR.Status
		deviceCR.Status = meshstorv1.MeshStorNodeDeviceStatus{}
		deviceCR.ManagedFields = nil
		deviceCR.ResourceVersion = ""
		deviceCR.UID = ""
		deviceCR.SetGroupVersionKind(meshstorv1.GroupVersion.WithKind("MeshStorNodeDevice"))
		err := c.inner.Patch(ctx, &deviceCR, client.Apply, client.ForceOwnership, client.FieldOwner(nodeID)) //nolint:staticcheck // skip for now
		if err != nil {
			return err
		}

		// Build an explicit merge patch: status fields carry `omitempty`,
		// so client.Apply would drop zero values via encoding/json and
		// never reset counters back to 0 after a volume is deleted.
		// RawPatch bypasses the tag and writes every field verbatim.
		body := map[string]any{
			"biggestUsableFreeSpace": computedStatus.BiggestUsableFreeSpace,
			"localPartitions":        computedStatus.LocalPartitions,
			"remotePartitions":       computedStatus.RemotePartitions,
			"unknownPartitions":      computedStatus.UnknownPartitions,
			"updatedAt":              computedStatus.UpdatedAt,
		}
		raw, err := json.Marshal(map[string]any{"status": body})
		if err != nil {
			return err
		}
		statusCR := &meshstorv1.MeshStorNodeDevice{ObjectMeta: metav1.ObjectMeta{Name: deviceCR.Name}}
		err = c.inner.Status().Patch(ctx, statusCR,
			client.RawPatch(types.MergePatchType, raw),
			client.FieldOwner(nodeID))
		if err != nil {
			return err
		}

		processedDevices[deviceCR.Name] = true
	}

	// remove unused devices
	nodeLabel, err := GetNodeLabelFromName(nodeID)
	if err != nil {
		return err
	}

	existingDevices := &meshstorv1.MeshStorNodeDeviceList{}
	err = c.inner.List(ctx, existingDevices, client.MatchingLabels{nodeLabel: nodeID})
	if err != nil {
		return err
	}

	for _, deviceCR := range existingDevices.Items {
		if !processedDevices[deviceCR.Name] {
			deviceCR.SetGroupVersionKind(meshstorv1.GroupVersion.WithKind("MeshStorNodeDevice"))
			err = c.inner.Delete(ctx, &deviceCR)
			if err != nil {
				return err
			}
		}
	}

	return nil
}
