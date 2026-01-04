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
)

// Regenerate with: grep kubebuilder pkg/csi/k8s.go | sort -u
// +kubebuilder:rbac:groups=core,resources=nodes,verbs=list
// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes/status,verbs=update
// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes,verbs=create
// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes,verbs=get
// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes,verbs=update

const selectedBlockDevicesLabelKey = "storage.csi.meshstor.io/selected-block-devices"

const (
	partitionStateRequested = "Requested"
	partitionStateCreated   = "Created"
	partitionStateFailed    = "Failed"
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
	meshStorVolume := &meshstorv1.MeshStorVolume{
		ObjectMeta: metav1.ObjectMeta{
			Name: volumeID,
		},
		Spec: meshstorv1.MeshStorVolumeSpec{
			CapacityBytes: capacityBytes,
			Partitions:    []meshstorv1.MeshStorVolumePartitionSpec{},
		},
	}

	err := k8sClient.Create(ctx, meshStorVolume)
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

	if len(volumeCR.Spec.Partitions) == 0 && !volumeCR.Spec.FormattedAt.IsZero() {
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
func getMeshStorNodes(ctx context.Context, k8sClient client.Client) (map[string][]string, error) {
	nodeList := &corev1.NodeList{}
	err := k8sClient.List(ctx, nodeList, client.HasLabels{selectedBlockDevicesLabelKey})
	if err != nil {
		return nil, err
	}

	nodeDevices := make(map[string][]string, len(nodeList.Items))
	for _, item := range nodeList.Items {
		devices, found := item.GetLabels()[selectedBlockDevicesLabelKey]
		if !found || devices == "" {
			continue
		}
		devicesList := make([]string, 0)
		for device := range strings.SplitSeq(devices, ",") {
			device = strings.TrimSpace(device)
			if device != "" {
				devicesList = append(devicesList, device)
			}
		}
		nodeDevices[item.GetName()] = devicesList
	}

	return nodeDevices, nil
}

func getNodesToRequest(ctx context.Context, k8sClient client.Client, nodeID string) ([]string, error) {
	nodes, err := getMeshStorNodes(ctx, k8sClient)
	if err != nil {
		return []string{}, err
	}

	nodesToRequest := make([]string, 0)
	for node := range nodes {
		if node == nodeID {
			continue
		}
		nodesToRequest = append(nodesToRequest, node)
	}

	return nodesToRequest, nil
}

func getNodesFromPartitionsSpec(partitionsSpec []meshstorv1.MeshStorVolumePartitionSpec, nodeID string) []string {
	nodes := make([]string, 0)
	for _, partition := range partitionsSpec {
		if partition.NodeID == nodeID {
			continue
		}
		nodes = append(nodes, partition.NodeID)
	}

	return nodes
}

func parseRequestedReplicas(volumeContext map[string]string) (int, error) {
	const defaultReplicas = 2

	replicasString, ok := volumeContext["replicas"]
	if !ok {
		return defaultReplicas, nil
	}

	replicas, err := strconv.Atoi(replicasString)
	if err != nil {
		return 0, status.Errorf(codes.InvalidArgument, "Failed to convert replicas to int: %v", err)
	}
	if replicas < 1 {
		return 0, status.Errorf(codes.InvalidArgument, "Invalid replicas: %d", replicas)
	}

	return replicas, nil
}

func updatePartititon( //nolint:revive // helper for keeping partitions slices in sync
	partitionsSpec []meshstorv1.MeshStorVolumePartitionSpec,
	partitionsStatus []meshstorv1.MeshStorVolumePartitionStatus,
	nodeID string,
	partitionUUID string,
	state string,
) ([]meshstorv1.MeshStorVolumePartitionSpec, []meshstorv1.MeshStorVolumePartitionStatus) {
	partitionsSpec = slices.DeleteFunc(partitionsSpec, func(partition meshstorv1.MeshStorVolumePartitionSpec) bool {
		return partition.NodeID == nodeID
	})
	partitionsStatus = slices.DeleteFunc(partitionsStatus, func(partition meshstorv1.MeshStorVolumePartitionStatus) bool {
		return partition.NodeID == nodeID
	})

	partitionsSpec = append([]meshstorv1.MeshStorVolumePartitionSpec{{
		NodeID:        nodeID,
		PartitionUUID: partitionUUID,
	}}, partitionsSpec...)

	partitionsStatus = append([]meshstorv1.MeshStorVolumePartitionStatus{{
		NodeID:        nodeID,
		PartitionUUID: partitionUUID,
		State:         state,
		LastUpdatedAt: &metav1.Time{Time: time.Now()},
	}}, partitionsStatus...)

	return partitionsSpec, partitionsStatus
}

func getPartitionState(partition []meshstorv1.MeshStorVolumePartitionStatus, nodeID string) string {
	for _, partition := range partition {
		if partition.NodeID == nodeID {
			return partition.State
		}
	}

	return ""
}

// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes,verbs=update
// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstorvolumes/status,verbs=update
//
//nolint:revive,cyclop,funlen // it is just long, not complex
func updateVolumeCRWithRequest(
	ctx context.Context,
	k8sClient client.Client,
	volumeCR *meshstorv1.MeshStorVolume,
	nodeID string,
	partitionUUID string,
	volumeContext map[string]string,
) error {
	requestedReplicas, err := parseRequestedReplicas(volumeContext)
	if err != nil {
		return err
	}
	nodesFromPartitionsSpec := getNodesFromPartitionsSpec(volumeCR.Spec.Partitions, nodeID)
	nodesToRequest, err := getNodesToRequest(ctx, k8sClient, nodeID)
	if err != nil {
		return err
	}
	nodesToRequest = slices.DeleteFunc(nodesToRequest, func(node string) bool {
		return slices.Contains(nodesFromPartitionsSpec, node)
	})
	partitionsSpec := slices.Clone(volumeCR.Spec.Partitions)
	partitionsStatus := slices.Clone(volumeCR.Status.Partitions)

	if partitionUUID != "" {
		partitionsSpec, partitionsStatus = updatePartititon(
			partitionsSpec,
			partitionsStatus,
			nodeID,
			partitionUUID,
			partitionStateCreated,
		)
	}

	// remove partitions with state "failed" from partitionsSpec and partitionsStatus
	partitionsSpec = slices.DeleteFunc(partitionsSpec, func(partition meshstorv1.MeshStorVolumePartitionSpec) bool {
		state := getPartitionState(partitionsStatus, partition.NodeID)
		return state == partitionStateFailed || state == partitionStateDeleting || state == ""
	})
	partitionsStatus = slices.DeleteFunc(partitionsStatus, func(partition meshstorv1.MeshStorVolumePartitionStatus) bool {
		state := getPartitionState(partitionsStatus, partition.NodeID)
		return state == partitionStateFailed || state == partitionStateDeleting || state == ""
	})

	for _, node := range nodesToRequest {
		if len(partitionsSpec) >= requestedReplicas {
			break
		}
		partitionsSpec = append(partitionsSpec, meshstorv1.MeshStorVolumePartitionSpec{
			NodeID: node,
		})
		partitionsStatus = append(partitionsStatus, meshstorv1.MeshStorVolumePartitionStatus{
			NodeID:        node,
			State:         partitionStateRequested,
			LastUpdatedAt: &metav1.Time{Time: time.Now()},
		})
		klog.Infof("Added %s node: %d/%d", node, len(partitionsSpec), requestedReplicas)
	}

	volumeCR.Spec.Partitions = partitionsSpec
	err = k8sClient.Update(ctx, volumeCR)
	if err != nil {
		return err
	}

	volumeCR.Status.Partitions = partitionsStatus
	err = k8sClient.Status().Update(ctx, volumeCR)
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
