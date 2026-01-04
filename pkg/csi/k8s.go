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

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
)

const selectedBlockDevicesLabelKey = "storage.csi.meshstor.io/selected-block-devices"

var meshStorVolumeGVR = schema.GroupVersionResource{ //nolint:gochecknoglobals // it is just a constant
	Group:    "csi.meshstor.io",
	Version:  "v1alpha1",
	Resource: "meshstorvolumes",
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
		return nil, nil
	}

	return volume, nil
}

func isPartitionUUIDExistsInCR(ctx context.Context, client dynamic.Interface, partitionUUID string) (bool, error) {
	volumeClient := client.Resource(meshStorVolumeGVR)
	list, err := volumeClient.List(ctx, metav1.ListOptions{})
	if err != nil {
		return false, err
	}
	for _, item := range list.Items {
		partitions, found, err := unstructured.NestedSlice(item.Object, "spec", "partitions")
		if err != nil || !found {
			continue
		}

		for _, partition := range partitions {
			partitionMap, ok := partition.(map[string]any)
			if !ok {
				continue
			}

			id, found, err := unstructured.NestedString(partitionMap, "partitionID")
			if err != nil || !found {
				continue
			}

			if id == partitionUUID {
				return true, nil
			}
		}
	}

	return false, nil
}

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
