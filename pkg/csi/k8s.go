/*
Copyright 2025 Mykola Marzhan.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package csi

import (
	"context"
	"fmt"
	"hash/fnv"
	"maps"
	"math"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/klog"
	"sigs.k8s.io/controller-runtime/pkg/client"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/pkg/goparted"
)

// Regenerate with: grep kubebuilder pkg/csi/k8s.go | sort -u
// +kubebuilder:rbac:groups=core,resources=nodes,verbs=list
// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstornodedevices/status,verbs=patch
// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstornodedevices,verbs=create;patch
// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes/status,verbs=update
// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes,verbs=create
// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes,verbs=delete
// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes,verbs=get
// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes,verbs=list
// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes,verbs=update

const (
	selectedBlockDevicesLabelKey = "meshstor.io/selected-block-devices"
	nodeLabelPrefix              = "meshstor.io/node-"
	meshstorAddressLabelKey      = "meshstor.io/address"
	calicoAddressLabelKey        = "projectcalico.org/IPv4Address"
)

const (
	crPhaseNew       = "New"
	crPhaseRequested = "Requested"
	crPhaseSyncing   = "Syncing"
	crPhaseSynced    = "Synced"
	crPhaseDeleting  = "Deleting"

	partitionStateRequested = "Requested"
	partitionStateCreated   = "Created"
	partitionStateSynced    = "Synced"
	partitionStateSyncing   = "Syncing"
	partitionStateDeleting  = "Deleting"
)

type Partition struct {
	NodeID        string `json:"nodeID"` //nolint:tagliatelle // Kubernetes core API consistently preserves "ID" as uppercase at the end of field names
	State         string `json:"state,omitempty"`
	PartitionUUID string `json:"partitionUUID,omitempty"` //nolint:tagliatelle // Kubernetes core API consistently preserves "UUID" as uppercase at the end of field names
	LastUpdatedAt string `json:"lastUpdatedAt,omitempty"`
}

// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes,verbs=create
func createVolumeCR(ctx context.Context, k8sClient client.Client, volumeID string, capacityBytes int64) error {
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
		},
		Status: meshstorv1.MeshStorVolumeStatus{
			Phase:      crPhaseNew,
			Partitions: []meshstorv1.MeshStorVolumePartitionStatus{},
		},
	}

	err = k8sClient.Create(ctx, meshStorVolume)
	if err != nil {
		return status.Errorf(codes.Unavailable, "Failed to create volume CR: %v", err)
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

// this function is needed for properly mocking volume size in tests.
func getVolumeCapacityBytes(volumeCR *meshstorv1.MeshStorVolume) (uint64, error) {
	if volumeCR.Spec.CapacityBytes < 0 {
		return 0, status.Errorf(codes.InvalidArgument, "Invalid volume capacityBytes: %d", volumeCR.Spec.CapacityBytes)
	}

	return uint64(volumeCR.Spec.CapacityBytes), nil //nolint:gosec // we checked value above
}

// getMeshStorNodes gets the meshstor nodes from the Kubernetes API.
// +kubebuilder:rbac:groups=core,resources=nodes,verbs=list
//
//nolint:revive // it is just long, not complex
func getMeshStorNodes(ctx context.Context, k8sClient client.Client, nodeID string) (map[string][]string, map[string]string, error) {
	nodeList := &corev1.NodeList{}
	err := k8sClient.List(ctx, nodeList)
	if err != nil {
		return nil, nil, err
	}

	networkAddresses := make(map[string]string, len(nodeList.Items))
	nodeDevices := make(map[string][]string, len(nodeList.Items))
	nodeDevices[nodeID] = []string{}
	for _, node := range nodeList.Items {
		devices, found := node.GetLabels()[selectedBlockDevicesLabelKey]
		if found && devices != "" {
			nodeDevices[node.GetName()] = parseSelectedBlockDevicesLabelValue(devices)
		}
		networkAddress, found := getNodeNetworkAddress(node)
		if found {
			networkAddresses[node.GetName()] = networkAddress
		}
	}

	return nodeDevices, networkAddresses, nil
}

func parseSelectedBlockDevicesLabelValue(selectedBlockDevicesLabelValue string) []string {
	deviceNames := make([]string, 0)
	for deviceName := range strings.SplitSeq(selectedBlockDevicesLabelValue, ",") {
		deviceName = strings.TrimSpace(deviceName)
		if deviceName == "" {
			continue
		}
		deviceNames = append(deviceNames, deviceName)
	}

	return deviceNames
}

func getNodesFromPartitionsStatus(partitionsStatus []meshstorv1.MeshStorVolumePartitionStatus, nodeID string) []string {
	nodes := make([]string, 0)
	for _, partition := range partitionsStatus {
		if partition.NodeID == nodeID {
			continue
		}
		nodes = append(nodes, partition.NodeID)
	}

	return nodes
}

func getPartitionState(partitions []meshstorv1.MeshStorVolumePartitionStatus, nodeID string) string {
	for _, partition := range partitions {
		if partition.NodeID == nodeID {
			return partition.State
		}
	}

	return ""
}

func parseRequestedReplicas(volumeContext map[string]string) (int, error) {
	const defaultReplicas = 2

	replicasString, ok := volumeContext["replicas"]
	if !ok {
		return defaultReplicas, nil
	}

	replicas, err := strconv.Atoi(replicasString)
	if err != nil {
		return defaultReplicas, status.Errorf(codes.InvalidArgument, "Failed to convert replicas to int: %v", err)
	}
	if replicas < 1 {
		return defaultReplicas, status.Errorf(codes.InvalidArgument, "Invalid replicas: %d", replicas)
	}

	return replicas, nil
}

// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes,verbs=update
// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes/status,verbs=update
//
//nolint:revive,cyclop,funlen // it is just long, not complex
func updateVolumeCRWithRequest(
	ctx context.Context,
	k8sClient client.Client,
	volumeCR *meshstorv1.MeshStorVolume,
	nodes map[string][]string,
	nodeID string,
	partition *blkid.DeviceInfo,
	volumeContext map[string]string,
) error {
	requestedReplicas, err := parseRequestedReplicas(volumeContext)
	if err != nil {
		return err
	}
	delete(nodes, nodeID)
	nodesFromPartitionsStatus := getNodesFromPartitionsStatus(volumeCR.Status.Partitions, nodeID)
	nodesToRequest := slices.Collect(maps.Keys(nodes))
	nodesToRequest = slices.DeleteFunc(nodesToRequest, func(node string) bool {
		return slices.Contains(nodesFromPartitionsStatus, node)
	})
	partitionsStatus := slices.Clone(volumeCR.Status.Partitions)

	if partition != nil {
		partitionsStatus = slices.DeleteFunc(partitionsStatus, func(partition meshstorv1.MeshStorVolumePartitionStatus) bool {
			return partition.NodeID == nodeID
		})

		partitionsStatus = append([]meshstorv1.MeshStorVolumePartitionStatus{{
			NodeID:        nodeID,
			PartitionUUID: partition.PartitionUUID,
			State:         partitionStateCreated,
			LastUpdatedAt: &metav1.Time{Time: time.Now()},
		}}, partitionsStatus...)
	}

	for _, node := range nodesToRequest {
		if len(partitionsStatus) >= requestedReplicas {
			break
		}
		partitionsStatus = append(partitionsStatus, meshstorv1.MeshStorVolumePartitionStatus{
			NodeID:        node,
			State:         partitionStateRequested,
			LastUpdatedAt: &metav1.Time{Time: time.Now()},
		})
		klog.Infof("Volume %s: requested partition on %s node (%d/%d)", volumeCR.Name, node, len(partitionsStatus), requestedReplicas)
	}

	if len(partitionsStatus) < requestedReplicas {
		klog.Errorf("Volume %s: Not enough nodes to request partitions: %d/%d", volumeCR.Name, len(partitionsStatus), requestedReplicas)
	}

	volumeCR.Status.NodeName = nodeID
	volumeCR.Status.Phase = crPhaseRequested
	volumeCR.Status.Partitions = partitionsStatus
	err = k8sClient.Status().Update(ctx, volumeCR)
	if err != nil {
		return err
	}

	err = updateVolumeCRWithCalculatedLabels(ctx, k8sClient, volumeCR)
	if err != nil {
		return err
	}

	return nil
}

// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes,verbs=update
func updateVolumeCRWithFormattedAt(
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

// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes,verbs=update
//
//nolint:revive // it is just long, not complex
func updateVolumeCRWithCalculatedLabels(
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

	for _, partition := range volumeCR.Status.Partitions {
		label, err := getNodeLabelFromName(partition.NodeID)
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

func getNodeLabelFromName(name string) (string, error) {
	hash := fnv.New64a()
	_, err := hash.Write([]byte(name))
	if err != nil {
		return "", status.Errorf(codes.Unavailable, "Failed to get node label from name: %v", err)
	}

	return fmt.Sprintf("%s%x", nodeLabelPrefix, hash.Sum64()), nil
}

// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes/status,verbs=update
func updateVolumeCRWithPartitionStatusDelete(
	ctx context.Context,
	k8sClient client.Client,
	volumeCR *meshstorv1.MeshStorVolume,
) error {
	volumeCR.Status.Phase = crPhaseDeleting
	for i := range volumeCR.Status.Partitions {
		volumeCR.Status.Partitions[i].State = partitionStateDeleting
		volumeCR.Status.Partitions[i].LastUpdatedAt = &metav1.Time{Time: time.Now()}
	}

	return k8sClient.Status().Update(ctx, volumeCR)
}

// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes/status,verbs=update
func updateVolumeCRWithLocalPartitionStatus(
	ctx context.Context,
	k8sClient client.Client,
	volumeCR *meshstorv1.MeshStorVolume,
	nodeID string,
	partitionUUID string,
	state string,
) error {
	volumeCR.Status.Partitions = slices.DeleteFunc(volumeCR.Status.Partitions, func(partition meshstorv1.MeshStorVolumePartitionStatus) bool {
		return partition.NodeID == nodeID
	})
	volumeCR.Status.Partitions = append(volumeCR.Status.Partitions, meshstorv1.MeshStorVolumePartitionStatus{
		NodeID:        nodeID,
		PartitionUUID: partitionUUID,
		State:         state,
		LastUpdatedAt: &metav1.Time{Time: time.Now()},
	})

	return k8sClient.Status().Update(ctx, volumeCR)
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
func getVolumeCRsByNodeID(ctx context.Context, k8sClient client.Client, nodeID string) ([]meshstorv1.MeshStorVolume, error) {
	label, err := getNodeLabelFromName(nodeID)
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

//nolint:revive // it is just long, not complex
func getNodeNetworkAddress(node corev1.Node) (string, bool) {
	annotations := node.GetAnnotations()
	networkAddress, found := annotations[meshstorAddressLabelKey]
	if found {
		return strings.TrimSpace(networkAddress), true
	}

	calicoAddress, found := annotations[calicoAddressLabelKey]
	if found {
		calicoAddress = strings.TrimSpace(calicoAddress)
		calicoAddressParts := strings.Split(calicoAddress, "/")
		if len(calicoAddressParts) == 0 {
			return "", true
		}

		return strings.TrimSpace(calicoAddressParts[0]), true
	}

	for _, address := range node.Status.Addresses {
		if address.Type == corev1.NodeInternalIP {
			return strings.TrimSpace(address.Address), true
		}
		if address.Type == corev1.NodeHostName {
			return strings.TrimSpace(address.Address), true
		}
	}

	return "", false
}

func calculateNVMEoFNamespaceID(ctx context.Context, k8sClient client.Client, volumeID string) (uint16, error) {
	hasher := fnv.New32a()
	_, err := hasher.Write([]byte(volumeID))
	if err != nil {
		return 0, status.Errorf(codes.Unavailable, "Failed to hash volume ID: %v", err)
	}
	namespaceID := (uint16(hasher.Sum32()) & 0x1FFF) + 1 //nolint:gosec,mnd // it is safe, result should be from 1 to 8192

	volumeCRList := &meshstorv1.MeshStorVolumeList{}
	err = k8sClient.List(ctx, volumeCRList)
	if err != nil {
		return 0, err
	}
	for _, volumeCR := range volumeCRList.Items {
		if volumeCR.Spec.NVMEoFNamespaceID == namespaceID {
			return calculateNVMEoFNamespaceID(ctx, k8sClient, volumeID+"1")
		}
	}

	return namespaceID, nil
}

func countRootDevices(devices []blkid.DeviceInfo, deviceName string) uint16 {
	count := uint16(0)
	for _, device := range devices {
		if device.ParentName != deviceName {
			continue
		}
		if strings.HasPrefix(device.PartitionUUID, partitionPrefix) {
			continue
		}
		count++
	}

	return uint16(count)
}

// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstornodedevices,verbs=create;patch
// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstornodedevices/status,verbs=patch
//
//nolint:revive,cyclop,funlen,gocognit // it is just long, not complex
func updateNodeDeviceStats(ctx context.Context, k8sClient client.Client, nodeID string) error {
	nodeDevices, _, err := getMeshStorNodes(ctx, k8sClient, nodeID)
	if err != nil {
		return err
	}

	localDevices, err := blkid.ProcessAllDevices()
	if err != nil {
		return err
	}

	preSelectedDevices := nodeDevices[nodeID]
	if len(preSelectedDevices) == 1 && preSelectedDevices[0] == "any" {
		preSelectedDevices = []string{}
		for _, device := range localDevices {
			if device.DeviceTransport != blkid.TransportNVME {
				continue
			}
			if device.DeviceType != blkid.TypeDisk {
				continue
			}
			if strings.HasPrefix(device.NVMEoFQualifiedName, blkid.NVMEoFSubsystemPrefix) {
				continue
			}
			preSelectedDevices = append(preSelectedDevices, device.Name)
		}
	}

	for _, deviceName := range preSelectedDevices {
		deviceIndex := slices.IndexFunc(localDevices, func(device blkid.DeviceInfo) bool {
			return device.Name == deviceName
		})
		if deviceIndex == -1 {
			continue
		}
		device := localDevices[deviceIndex]

		deviceCR := &meshstorv1.MeshStorNodeDevice{
			ObjectMeta: metav1.ObjectMeta{
				Name: nodeID + "-" + device.Name,
			},
			Spec: meshstorv1.MeshStorNodeDeviceSpec{
				Node:       nodeID,
				Device:     device.Name,
				Model:      device.Model,
				Serial:     device.Serial,
				Size:       formatBytesBinary(device.Size),
				MultiQueue: device.MultiQueue,
			},
		}
		deviceCR.SetGroupVersionKind(meshstorv1.GroupVersion.WithKind("MeshStorNodeDevice"))
		err = k8sClient.Patch(ctx, deviceCR, client.Apply, client.ForceOwnership, client.FieldOwner(nodeID))
		if err != nil {
			return err
		}

		biggestUsableFreeSpace, err := goparted.GetBiggestGap(filepath.Join("/dev", device.Name))
		if err != nil {
			return err
		}
		deviceStatusCR := &meshstorv1.MeshStorNodeDevice{
			ObjectMeta: metav1.ObjectMeta{
				Name: deviceCR.Name,
			},
			Status: meshstorv1.MeshStorNodeDeviceStatus{
				BiggestUsableFreeSpace: formatBytesBinary(biggestUsableFreeSpace),
				NumberOfVolumes:        countRootDevices(localDevices, device.Name),
				UpdatedAt:              &metav1.Time{Time: time.Now()},
			},
		}
		deviceStatusCR.SetGroupVersionKind(meshstorv1.GroupVersion.WithKind("MeshStorNodeDevice"))
		err = k8sClient.Status().Patch(ctx, deviceStatusCR, client.Apply, client.ForceOwnership, client.FieldOwner(nodeID))
		if err != nil {
			return err
		}
	}

	return nil
}

func formatBytesBinary(valueBytes uint64) string {
	if valueBytes < 1024 { //nolint:mnd // yes, magic number
		return fmt.Sprintf("%dB", valueBytes)
	}

	value := float64(valueBytes)
	units := []string{"Ki", "Mi", "Gi", "Ti", "Pi", "Ei"}

	valueUnit := value / 1024 //nolint:mnd // yes, magic number here too
	unitIndex := 0
	for unitIndex < len(units)-1 && valueUnit >= 1024 {
		valueUnit /= 1024
		unitIndex++
	}

	// Keep this stable and readable: 1 decimal, no trailing zeros.
	rounded := math.Round(valueUnit*10) / 10 //nolint:mnd // yes, also magic number
	if rounded == math.Trunc(rounded) {
		return fmt.Sprintf("%.0f%s", rounded, units[unitIndex])
	}

	return fmt.Sprintf("%.1f%s", rounded, units[unitIndex])
}
