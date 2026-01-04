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
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/klog"
)

const selectedBlockDevicesLabelKey = "storage.csi.meshstor.io/selected-block-devices"

var meshStorVolumeGVR = schema.GroupVersionResource{ //nolint:gochecknoglobals // it is just a constant
	Group:    "csi.meshstor.io",
	Version:  "v1alpha1",
	Resource: "meshstorvolumes",
}

type Partition struct {
	NodeID        string `json:"nodeID"`                //nolint:tagliatelle // Kubernetes core API consistently preserves "ID" as uppercase at the end of field names
	PartitionID   string `json:"partitionID,omitempty"` //nolint:tagliatelle // Kubernetes core API consistently preserves "ID" as uppercase at the end of field names
	State         string `json:"state,omitempty"`
	LastUpdatedAt string `json:"lastUpdatedAt,omitempty"`
}

func createVolumeCR(ctx context.Context, client dynamic.Interface, volumeID string, capacityBytes int64) error {
	meshStorVolume := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": meshStorVolumeGVR.Group + "/" + meshStorVolumeGVR.Version,
			"kind":       "MeshStorVolume",
			"metadata": map[string]any{
				"name": volumeID,
			},
			"spec": map[string]any{
				"capacityBytes": capacityBytes,
				"partitions":    []any{},
			},
		},
	}

	volumeClient := client.Resource(meshStorVolumeGVR)
	_, err := volumeClient.Create(ctx, meshStorVolume, metav1.CreateOptions{})
	if err != nil {
		return status.Errorf(codes.Unavailable, "Failed to create volume CR: %v", err)
	}

	return nil
}

func getVolumeCR(ctx context.Context, client dynamic.Interface, name string) (*unstructured.Unstructured, error) {
	volumeClient := client.Resource(meshStorVolumeGVR)
	volume, err := volumeClient.Get(ctx, name, metav1.GetOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return nil, status.Errorf(codes.Unavailable, "Failed to get volume CR: %v", err)
	}
	if apierrors.IsNotFound(err) {
		return nil, nil //nolint:nilnil // it is expected that the volume CR is not found
	}

	return volume, nil
}

func getVolumeCapacity(volumeCR *unstructured.Unstructured) (uint64, error) {
	capacityBytes, found, err := unstructured.NestedInt64(volumeCR.Object, "spec", "capacityBytes")
	if err != nil || !found {
		return 0, err
	}

	if capacityBytes < 0 {
		return 0, status.Errorf(codes.Internal, "Volume capacity is negative: %d", capacityBytes)
	}

	return uint64(capacityBytes), nil
}

// getPartitionsFromCR returns the array of Partition from the volume CR.
//
//nolint:revive // it is just long, not complex
func getPartitionsFromCR(volumeCR *unstructured.Unstructured) ([]Partition, error) {
	partitions, found, err := unstructured.NestedSlice(volumeCR.Object, "spec", "partitions")
	if err != nil || !found {
		return []Partition{}, err
	}
	partitionsList := make([]Partition, 0)
	for _, partition := range partitions {
		partitionMap, ok := partition.(map[string]any)
		if !ok {
			continue
		}
		var p Partition
		err := runtime.DefaultUnstructuredConverter.FromUnstructured(partitionMap, &p)
		if err != nil {
			continue
		}
		partitionsList = append(partitionsList, p)
	}

	return partitionsList, nil
}

func isPartitionUUIDExists(partitions []Partition, partitionUUID string) bool {
	for _, partition := range partitions {
		if partition.PartitionID == partitionUUID {
			return true
		}
	}

	return false
}

// getMeshStorNodes gets the meshstor nodes from the Kubernetes API.
//
//nolint:revive // it is just long, not complex
func getMeshStorNodes(ctx context.Context, client dynamic.Interface) (map[string][]string, error) {
	nodeGVR := schema.GroupVersionResource{
		Group:    "",
		Version:  "v1",
		Resource: "nodes",
	}
	nodeClient := client.Resource(nodeGVR)
	list, err := nodeClient.List(ctx, metav1.ListOptions{
		LabelSelector: selectedBlockDevicesLabelKey,
	})
	if err != nil {
		return nil, err
	}

	nodeDevices := make(map[string][]string, len(list.Items))
	for _, item := range list.Items {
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

func updateVolumeCRWithRequest(
	ctx context.Context,
	client dynamic.Interface,
	nodeID string,
	volumeID string,
	partitionID string,
) error {
	nodeDevices, err := getMeshStorNodes(ctx, client)
	if err != nil {
		return err
	}
	partitions := make([]Partition, 0, len(nodeDevices))
	partitions = append(partitions, Partition{
		NodeID:        nodeID,
		State:         "active",
		PartitionID: partitionID,
		LastUpdatedAt: time.Now().Format(time.RFC3339),
	})
	for node := range nodeDevices {
		if node == nodeID {
			continue
		}
		partitions = append(partitions, Partition{
			NodeID: node,
		})
	}
	klog.Infof("Partitions: %v", partitions)

	return nil
}
