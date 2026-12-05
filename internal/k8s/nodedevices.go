// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package k8s

// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstornodedevices,verbs=create;patch;list;delete
// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstornodedevices,verbs=list
// +kubebuilder:rbac:groups=csi.meshstor.io,resources=meshstornodedevices/status,verbs=patch

import (
	"context"
	"encoding/json"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
)

// NodeDevices defines operations on MeshStorNodeDevice custom resources.
type NodeDevices interface {
	ListNodeDevices(ctx context.Context) (map[string]meshstorv1.MeshStorNodeDevice, error)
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
			"splitBrainPartitions":   computedStatus.SplitBrainPartitions,
			"module":                 computedStatus.Module,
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
