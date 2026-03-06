// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package csi

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/prometheus/procfs"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	corev1ac "k8s.io/client-go/applyconfigurations/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	k8s "github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/pkg/csilog"
)

// Regenerate with: grep kubebuilder pkg/csi/k8s.go | sort -u
// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstornodedevices/status,verbs=patch
// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstornodedevices,verbs=create;patch;list;delete
// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstornodedevices,verbs=list
// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes/status,verbs=update
// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes,verbs=create
// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes,verbs=delete
// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes,verbs=get
// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes,verbs=list
// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes,verbs=update
// +kubebuilder:rbac:groups="",resources=nodes,verbs=get
// +kubebuilder:rbac:groups="",resources=nodes,verbs=get;patch
// +kubebuilder:rbac:groups="",resources=nodes,verbs=list
// +kubebuilder:rbac:groups="",resources=persistentvolumeclaims,verbs=get
// +kubebuilder:rbac:groups="",resources=pods/eviction,verbs=create
// +kubebuilder:rbac:groups="",resources=pods,verbs=list

const (
	selectedBlockDevicesLabelKey = "meshstor.io/selected-block-devices"
	nodeLabelPrefix              = "meshstor.io/node-"
	meshstorAddressTCPLabelKey   = "meshstor.io/nvme-over-tcp-address"
	meshstorAddressRDMALabelKey  = "meshstor.io/nvme-over-rdma-address"
)

const (
	crPhaseNew       = "New"
	crPhaseRequested = "Requested"
	crPhaseSyncing   = "Syncing"
	crPhaseSynced    = "Synced"
	crPhaseReplacing = "Replacing"
	crPhaseDeleting  = "Deleting"

	partitionStateRequested = "Requested" // partition doesn't exist yet, but is requested to be created
	partitionStateCreated   = "Created"   // partition exists and not mounted yet
	partitionStateSyncing   = "Syncing"   // partition is mounted and syncing
	partitionStateSynced    = "Synced"    // partition is mounted and synced
	partitionStateFaulty    = "Faulty"    // partition is mounted and faulty
	partitionStateMissing   = "Missing"   // partition exsists, was mounted but is not mounted anymore
	partitionStateDeleting  = "Deleting"  // partition is going to be deleted
	partitionStateUnknown   = "Unknown"   // partition state is unknown
)

//nolint:gochecknoglobals // it is constant...
var (
	mountedPartitionStates   = []string{partitionStateSyncing, partitionStateSynced, partitionStateFaulty}
	mountablePartitionStates = []string{partitionStateCreated, partitionStateMissing, partitionStateSyncing, partitionStateSynced, partitionStateFaulty}
)

type Partition struct {
	NodeID        string `json:"nodeID"` //nolint:tagliatelle // Kubernetes core API consistently preserves "ID" as uppercase at the end of field names
	State         string `json:"state,omitempty"`
	PartitionUUID string `json:"partitionUUID,omitempty"` //nolint:tagliatelle // Kubernetes core API consistently preserves "UUID" as uppercase at the end of field names
	UpdatedAt     string `json:"updatedAt,omitempty"`
}

var ErrPodNotFoundOnNode = errors.New("pod not found")

// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes,verbs=create
func createVolumeCR(ctx context.Context, k8sClient client.Client, volumeID string, capacityBytes int64, numberOfCopies int, drivesPerCopy int) error {
	nvmeofNamespaceID, err := calculateNVMEoFNamespaceID(ctx, k8sClient, volumeID)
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
			Phase:      crPhaseNew,
			Partitions: []meshstorv1.MeshStorVolumePartition{},
		},
	}

	err = k8sClient.Create(ctx, meshStorVolume)
	if err != nil {
		return err
	}

	return nil
}

// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes,verbs=get
func getVolumeCR(ctx context.Context, k8sClient client.Client, name string) (*meshstorv1.MeshStorVolume, error) {
	volumeCR := &meshstorv1.MeshStorVolume{}
	err := k8sClient.Get(ctx, types.NamespacedName{Name: name}, volumeCR)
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

// getK8sNode gets the k8s node object.
// +kubebuilder:rbac:groups="",resources=nodes,verbs=get
func getK8sNode(ctx context.Context, k8sClient client.Client, nodeID string) (corev1.Node, error) {
	node := &corev1.Node{}
	err := k8sClient.Get(ctx, types.NamespacedName{Name: nodeID}, node)
	if err != nil && !apierrors.IsNotFound(err) {
		return corev1.Node{}, err
	}
	if apierrors.IsNotFound(err) {
		csilog.LogWarningS(ctx, "K8s node not found", "node", nodeID)
		return corev1.Node{}, nil
	}

	return *node, nil
}

// updateK8sNodeAnnotation updates the Kubernetes node RDMA address annotation.
// +kubebuilder:rbac:groups="",resources=nodes,verbs=get;patch
func updateK8sNodeAnnotation(ctx context.Context, k8sClient client.Client, nodeID string, rdmaAddresses []string) error {
	node := &corev1.Node{}
	err := k8sClient.Get(ctx, types.NamespacedName{Name: nodeID}, node)
	if err != nil && !apierrors.IsNotFound(err) {
		if apierrors.IsForbidden(err) {
			csilog.LogErrorS(ctx, err, "forbidden to get node, get and list permissions are mandatory", "node", nodeID)
		}

		return err
	}
	if apierrors.IsNotFound(err) {
		csilog.LogWarningS(ctx, "K8s node not found, please annotate node RDMA addresses manually", "node", nodeID)

		return nil
	}

	if node.Annotations == nil {
		node.Annotations = make(map[string]string)
	}
	foundAddresses, found := node.Annotations[meshstorAddressRDMALabelKey]
	if found {
		if foundAddresses != strings.Join(rdmaAddresses, ",") {
			csilog.LogWarningS(ctx, "node RDMA addresses found, but not matching expected addresses", "node", nodeID, meshstorAddressRDMALabelKey, foundAddresses)
		}

		return nil
	}

	patchNode := corev1ac.Node(nodeID).
		WithAnnotations(map[string]string{
			meshstorAddressRDMALabelKey: strings.Join(rdmaAddresses, ","),
		}).
		WithKind("Node").
		WithAPIVersion("v1")
	err = k8sClient.Apply(ctx, patchNode, client.ForceOwnership, client.FieldOwner(nodeID))
	if err != nil && !apierrors.IsForbidden(err) {
		return err
	}
	if apierrors.IsForbidden(err) {
		csilog.LogWarningS(ctx, "forbidden to update node annotation, please annotate node RDMA addresses manually", "node", nodeID, meshstorAddressRDMALabelKey, strings.Join(rdmaAddresses, ","))
	}

	return nil
}

// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes/status,verbs=update
//
//nolint:funlen // it is just long, not complex
func requestVolumeCRPartitions(
	ctx context.Context,
	k8sClient client.Client,
	volumeCR *meshstorv1.MeshStorVolume,
	nodeID string,
	nodes map[string]NodeInfo,
	partition *blkid.DeviceInfo,
	volumeContext map[string]string,
) error {
	numberOfCopies, err := k8s.ParseVolumeContextValue(volumeContext, numberOfCopiesContextKey)
	if err != nil {
		return err
	}
	delete(nodes, nodeID)
	nodesFromVolumeCR := k8s.GetNodesFromVolumeCRPartitions(volumeCR.Status.Partitions, nodeID)
	nodesToRequest := slices.Collect(maps.Keys(nodes))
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
			State:         partitionStateCreated,
			UpdatedAt:     &metav1.Time{Time: time.Now()},
		}}, partitions...)
	}

	for _, node := range nodesToRequest {
		if len(partitions) >= numberOfCopies {
			break
		}
		partitions = append(partitions, meshstorv1.MeshStorVolumePartition{
			NodeID:    node,
			State:     partitionStateRequested,
			UpdatedAt: &metav1.Time{Time: time.Now()},
		})
		csilog.LogInfoS(ctx, "requested partition on node", "node", node, "CRpartitionsCount", len(partitions), "numberOfCopies", numberOfCopies)
	}

	if len(partitions) < numberOfCopies {
		csilog.LogErrorS(ctx, nil, "not enough nodes to request partitions", "CRpartitionsCount", len(partitions), "numberOfCopies", numberOfCopies)
	}

	volumeCR.Status.NodeName = nodeID
	volumeCR.Status.Partitions = partitions
	volumeCR.Status.Phase = crPhaseRequested
	err = k8sClient.Status().Update(ctx, volumeCR)
	if err != nil {
		return err
	}

	err = updateVolumeCRNodeLabels(ctx, k8sClient, volumeCR)
	if err != nil {
		return err
	}

	return nil
}

// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes,verbs=update
func updateVolumeCRFormattedAt(
	ctx context.Context,
	k8sClient client.Client,
	volumeCR *meshstorv1.MeshStorVolume,
) error {
	volumeCR.Spec.FormattedAt = &metav1.Time{Time: time.Now()}

	err := k8sClient.Update(ctx, volumeCR)
	if err != nil {
		return err
	}

	return nil
}

// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes/status,verbs=update
func updateVolumeCRMDStats(
	ctx context.Context,
	k8sClient client.Client,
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

	err := k8sClient.Status().Update(ctx, volumeCR)
	if err != nil {
		return err
	}

	return nil
}

// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes/status,verbs=update
func updateVolumeCRPartitionStatesByMDName(ctx context.Context, k8sClient client.Client, volumeCR *meshstorv1.MeshStorVolume, mdDeviceName string) error {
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
				state = partitionStateSynced
			case strings.Contains(device.MDState, "spare"):
				// While this seems counter-intuitive (as "spare" often implies an idle hot-spare),
				// the kernel considers any device that is not yet fully consistent (In_sync)
				// but also not failed (Faulty) to be in the spare state effectively.
				// The In_sync flag is only set after the synchronization completes.
				state = partitionStateSyncing
			case strings.Contains(device.MDState, "faulty"):
				state = partitionStateFaulty
				if volumeCR.Status.Phase == crPhaseReplacing {
					state = partitionStateDeleting
				}
			case strings.Contains(device.MDState, "blocked"), strings.Contains(device.MDState, "write_error"), strings.Contains(device.MDState, "external_bbl"):
				// Technically we cannot enter these states because they are specific for fake BIOS RAIDs, but lets log
				csilog.LogErrorS(ctx, nil, "unexpected MD state", "mdDeviceName", mdDeviceName, "mdState", device.MDState)
				state = partitionStateFaulty
			default:
				csilog.LogErrorS(ctx, nil, "unexpected MD state", "mdDeviceName", mdDeviceName, "mdState", device.MDState)
				state = partitionStateUnknown
			}
			partitionIsFound = true

			if state == partitionStateUnknown || state == volumeCR.Status.Partitions[index].State {
				continue
			}
			volumeCR.Status.Partitions[index].State = state
			volumeCR.Status.Partitions[index].UpdatedAt = &metav1.Time{Time: time.Now()}
			csilog.LogInfoS(ctx, "updated partition state", "partitionUUID", volumeCR.Status.Partitions[index].PartitionUUID, "state", state)
		}
		if !partitionIsFound && slices.Contains(mountedPartitionStates, volumeCR.Status.Partitions[index].State) {
			volumeCR.Status.Partitions[index].State = partitionStateMissing
			volumeCR.Status.Partitions[index].UpdatedAt = &metav1.Time{Time: time.Now()}
			csilog.LogInfoS(ctx, "updated partition state", "partitionUUID", volumeCR.Status.Partitions[index].PartitionUUID, "state", partitionStateMissing)
		}
	}

	return k8sClient.Status().Update(ctx, volumeCR)
}

// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes,verbs=update
func updateVolumeCRNodeLabels(
	ctx context.Context,
	k8sClient client.Client,
	volumeCR *meshstorv1.MeshStorVolume,
) error {
	if volumeCR.Labels == nil {
		volumeCR.Labels = make(map[string]string)
	}

	for label := range volumeCR.Labels {
		if strings.HasPrefix(label, nodeLabelPrefix) {
			continue
		}
		delete(volumeCR.Labels, label)
	}

	if volumeCR.Status.NodeName != "" {
		label, err := k8s.GetNodeLabelFromName(volumeCR.Status.NodeName)
		if err != nil {
			return err
		}
		volumeCR.Labels[label] = ""
	}

	for _, partition := range volumeCR.Status.Partitions {
		label, err := k8s.GetNodeLabelFromName(partition.NodeID)
		if err != nil {
			return err
		}
		volumeCR.Labels[label] = partition.PartitionUUID
	}

	err := k8sClient.Update(ctx, volumeCR)
	if err != nil {
		return err
	}

	return nil
}

// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes/status,verbs=update
func requestVolumeCRPartitionDeletion(
	ctx context.Context,
	k8sClient client.Client,
	volumeCR *meshstorv1.MeshStorVolume,
) error {
	volumeCR.Status.Phase = crPhaseDeleting
	for index := range volumeCR.Status.Partitions {
		volumeCR.Status.Partitions[index].State = partitionStateDeleting
		volumeCR.Status.Partitions[index].UpdatedAt = &metav1.Time{Time: time.Now()}
	}

	return k8sClient.Status().Update(ctx, volumeCR)
}

// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes/status,verbs=update
func updateVolumeCRLocalPartition(
	ctx context.Context,
	k8sClient client.Client,
	volumeCR *meshstorv1.MeshStorVolume,
	nodeID string,
	partitionUUID string,
	state string,
) (*meshstorv1.MeshStorVolume, error) {
	// updateVolumeCRLocalPartition is called after long-running operations like createLocalPartition which
	// can be run in parallel on multiple nodes, so we need to fetch new volume CR to avoid race condition
	latestVolumeCR, err := getVolumeCR(ctx, k8sClient, volumeCR.Name)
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

	err = k8sClient.Status().Update(ctx, latestVolumeCR)
	if err != nil {
		return nil, err
	}

	return latestVolumeCR, nil
}

// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes,verbs=delete
func deleteVolumeCR(ctx context.Context, k8sClient client.Client, name string) error {
	err := k8sClient.Delete(ctx, &meshstorv1.MeshStorVolume{ObjectMeta: metav1.ObjectMeta{Name: name}})
	if err != nil {
		return err
	}

	return nil
}

// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes,verbs=list
func listVolumeCRsByNodeID(ctx context.Context, k8sClient client.Client, nodeID string) ([]meshstorv1.MeshStorVolume, error) {
	label, err := k8s.GetNodeLabelFromName(nodeID)
	if err != nil {
		return nil, err
	}

	volumeCRs := &meshstorv1.MeshStorVolumeList{}
	err = k8sClient.List(ctx, volumeCRs, client.HasLabels{label})
	if err != nil {
		return nil, err
	}

	return volumeCRs.Items, nil
}

// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes,verbs=list
func listVolumeCRs(ctx context.Context, k8sClient client.Client) ([]meshstorv1.MeshStorVolume, error) {
	volumeList := &meshstorv1.MeshStorVolumeList{}
	err := k8sClient.List(ctx, volumeList)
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

// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstornodedevices,verbs=list
func listNodeDeviceCRs(ctx context.Context, k8sClient client.Client) (map[string]meshstorv1.MeshStorNodeDevice, error) {
	nodeDevices := make(map[string]meshstorv1.MeshStorNodeDevice)
	nodeDeviceList := &meshstorv1.MeshStorNodeDeviceList{}
	err := k8sClient.List(ctx, nodeDeviceList)
	if err != nil {
		return nil, err
	}
	for _, nodeDevice := range nodeDeviceList.Items {
		nodeDevices[nodeDevice.Spec.Node+"-"+nodeDevice.Spec.Device] = nodeDevice
	}

	return nodeDevices, nil
}

// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstornodedevices,verbs=list
func getCapacityFromDeviceCRs(ctx context.Context, k8sClient client.Client, numberOfCopies int, drivesPerCopy int) (int64, int64, error) {
	nodeDeviceList := &meshstorv1.MeshStorNodeDeviceList{}
	err := k8sClient.List(ctx, nodeDeviceList)
	if err != nil {
		return 0, 0, status.Errorf(codes.Unavailable, "Failed to list node devices: %v", err)
	}

	nodeAllCapacities := make(map[string][]int64)
	for _, nodeDevice := range nodeDeviceList.Items {
		freeSpaceBytes, err := k8s.ParseHumanReadableSize(nodeDevice.Status.BiggestUsableFreeSpace)
		if err != nil {
			csilog.LogWarningS(ctx, "failed to parse node device free space", "nodeDevice", nodeDevice.Name, "error", err)
			continue
		}

		if freeSpaceBytes < MinimalVolumeSize {
			continue
		}

		nodeAllCapacities[nodeDevice.Spec.Node] = append(nodeAllCapacities[nodeDevice.Spec.Node], freeSpaceBytes)
	}

	fullCapacity := int64(0)
	allNodesMaxCapacity := make([]int64, 0, len(nodeAllCapacities))
	for nodeID := range nodeAllCapacities {
		if len(nodeAllCapacities[nodeID]) < drivesPerCopy {
			continue
		}

		slices.SortFunc(nodeAllCapacities[nodeID], func(a, b int64) int {
			return int(b - a) // Descending sort
		})

		allNodesMaxCapacity = append(allNodesMaxCapacity, nodeAllCapacities[nodeID][drivesPerCopy-1])
		for index := range len(nodeAllCapacities[nodeID]) {
			fullCapacity += nodeAllCapacities[nodeID][index]
		}
	}
	availableCapacity := int64(math.Round(float64(fullCapacity) / float64(numberOfCopies)))

	if len(allNodesMaxCapacity) < numberOfCopies {
		return availableCapacity, 0, status.Errorf(codes.Unavailable, "not enough nodes to create volumes with %d copies and %d drives per copy", numberOfCopies, drivesPerCopy)
	}

	slices.SortFunc(allNodesMaxCapacity, func(a, b int64) int {
		return int(b - a) // Descending sort
	})

	return availableCapacity, allNodesMaxCapacity[numberOfCopies-1], nil
}

// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstornodedevices,verbs=create;patch;list;delete
// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstornodedevices/status,verbs=patch
//
//nolint:gocognit,funlen // yes, it is complex, we need to simplify it
func updateDeviceCRStats(ctx context.Context, k8sClient client.Client, localNode NodeInfo, volumeCRs []meshstorv1.MeshStorVolume) error {
	if localNode.NodeID == "" {
		return nil
	}
	nodeID := localNode.NodeID

	selectedDevices, err := localNode.GetSelectedBlockDevicesWithStatus(ctx, volumeCRs, 0)
	if err != nil {
		return err
	}

	processedDevices := make(map[string]bool)
	for _, deviceCR := range selectedDevices {
		computedStatus := deviceCR.Status
		deviceCR.Status = meshstorv1.MeshStorNodeDeviceStatus{}
		deviceCR.ManagedFields = nil
		deviceCR.ResourceVersion = ""
		deviceCR.UID = ""
		deviceCR.SetGroupVersionKind(meshstorv1.GroupVersion.WithKind("MeshStorNodeDevice"))
		err = k8sClient.Patch(ctx, &deviceCR, client.Apply, client.ForceOwnership, client.FieldOwner(nodeID)) //nolint:staticcheck // skip for now
		if err != nil {
			return err
		}

		deviceStatusCR := &meshstorv1.MeshStorNodeDevice{
			ObjectMeta: metav1.ObjectMeta{Name: deviceCR.Name},
			Status:     computedStatus,
		}
		deviceStatusCR.SetGroupVersionKind(meshstorv1.GroupVersion.WithKind("MeshStorNodeDevice"))
		err = k8sClient.Status().Patch(ctx, deviceStatusCR, client.Apply, client.ForceOwnership, client.FieldOwner(nodeID)) //nolint:staticcheck // skip for now
		if err != nil {
			return err
		}

		processedDevices[deviceCR.Name] = true
	}

	// remove unused devices
	nodeLabel, err := k8s.GetNodeLabelFromName(nodeID)
	if err != nil {
		return err
	}

	existingDevices := &meshstorv1.MeshStorNodeDeviceList{}
	err = k8sClient.List(ctx, existingDevices, client.MatchingLabels{nodeLabel: nodeID})
	if err != nil {
		return err
	}

	for _, deviceCR := range existingDevices.Items {
		if !processedDevices[deviceCR.Name] {
			deviceCR.SetGroupVersionKind(meshstorv1.GroupVersion.WithKind("MeshStorNodeDevice"))
			err = k8sClient.Delete(ctx, &deviceCR)
			if err != nil {
				return err
			}
		}
	}

	return nil
}

// +kubebuilder:rbac:groups="",resources=pods/eviction,verbs=create
func evictPod(ctx context.Context, k8sClient client.Client, pod *corev1.Pod) error {
	eviction := &policyv1.Eviction{
		ObjectMeta: metav1.ObjectMeta{
			Name:      pod.Name,
			Namespace: pod.Namespace,
		},
		DeleteOptions: &metav1.DeleteOptions{
			GracePeriodSeconds: &[]int64{k8s.GetGracePeriodSeconds(pod)}[0],
		},
	}

	return k8sClient.SubResource("eviction").Create(ctx, pod, eviction)
}

// +kubebuilder:rbac:groups="",resources=pods,verbs=list
func getPodByUID(ctx context.Context, k8sClient client.Client, podUID string, nodeID string) (*corev1.Pod, error) {
	podList := &corev1.PodList{}
	err := k8sClient.List(ctx, podList, client.MatchingFields{"spec.nodeName": nodeID})
	if err != nil {
		return nil, err
	}

	for i := range podList.Items {
		if string(podList.Items[i].UID) == podUID {
			return &podList.Items[i], nil
		}
	}

	return nil, fmt.Errorf("%w: %s %s", ErrPodNotFoundOnNode, podUID, nodeID)
}

// +kubebuilder:rbac:groups="",resources=pods,verbs=list
func getPodByVolumeID(ctx context.Context, k8sClient client.Client, volumeID string, nodeID string) (*corev1.Pod, error) {
	podList := &corev1.PodList{}
	err := k8sClient.List(ctx, podList, client.MatchingFields{"spec.nodeName": nodeID})
	if err != nil {
		return nil, err
	}

	for index := range podList.Items {
		for _, vol := range podList.Items[index].Spec.Volumes {
			if vol.PersistentVolumeClaim != nil && vol.PersistentVolumeClaim.ClaimName != "" {
				pvc, err := getPersistentVolumeClaim(ctx, k8sClient, podList.Items[index].Namespace, vol.PersistentVolumeClaim.ClaimName)
				if err != nil {
					return nil, err
				}
				if pvc.Spec.VolumeName == volumeID {
					return &podList.Items[index], nil
				}
			}
		}
	}

	return nil, fmt.Errorf("%w: %s %s", ErrPodNotFoundOnNode, volumeID, nodeID)
}

// +kubebuilder:rbac:groups="",resources=nodes,verbs=list
func listK8sNodes(ctx context.Context, k8sClient client.Client) ([]corev1.Node, error) {
	nodeList := &corev1.NodeList{}
	err := k8sClient.List(ctx, nodeList)
	if err != nil {
		return []corev1.Node{}, err
	}

	return nodeList.Items, nil
}

// +kubebuilder:rbac:groups="",resources=persistentvolumeclaims,verbs=get
func getPersistentVolumeClaim(ctx context.Context, k8sClient client.Client, namespace string, name string) (*corev1.PersistentVolumeClaim, error) {
	pvc := &corev1.PersistentVolumeClaim{}
	err := k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, pvc)
	if err != nil {
		return nil, err
	}

	return pvc, nil
}
