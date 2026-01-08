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

	"github.com/container-storage-interface/spec/lib/go/csi"
	"k8s.io/klog"
)

// GetPluginInfo returns the name and version of the plugin.
func (d *Driver) GetPluginInfo(ctx context.Context, req *csi.GetPluginInfoRequest) (*csi.GetPluginInfoResponse, error) {
	resp := &csi.GetPluginInfoResponse{
		Name:          DriverName,
		VendorVersion: driverVersion,
	}

	return resp, nil
}

// GetPluginCapabilities returns the capabilities of the plugin.
func (d *Driver) GetPluginCapabilities(ctx context.Context, req *csi.GetPluginCapabilitiesRequest) (*csi.GetPluginCapabilitiesResponse, error) {
	resp := &csi.GetPluginCapabilitiesResponse{
		Capabilities: []*csi.PluginCapability{
			{
				Type: &csi.PluginCapability_Service_{
					Service: &csi.PluginCapability_Service{
						Type: csi.PluginCapability_Service_CONTROLLER_SERVICE,
					},
				},
			},
		},
	}

	return resp, nil
}

// Probe returns the health and readiness of the plugin.
//
//nolint:revive,cyclop,funlen,gocognit // yes, it is complex
func (d *Driver) Probe(ctx context.Context, req *csi.ProbeRequest) (*csi.ProbeResponse, error) {
	klog.Infof("Node %s: probe request received", d.nodeID)
	volumeCRs, err := getVolumeCRsByNodeID(ctx, d.k8sClient, d.nodeID)
	if err != nil {
		klog.Errorf("Node %s: failed to get volume CRs: %v", d.nodeID, err)
		return &csi.ProbeResponse{}, nil
	}
	// klog.Infof("Node %s: volume CRs: %+v", d.nodeID, volumeCRs)

	localNodeDevices, _, err := getMeshStorNodes(ctx, d.k8sClient, d.nodeID)
	if err != nil {
		klog.Errorf("Node %s: failed to get mesh stor nodes: %v", d.nodeID, err)
		return &csi.ProbeResponse{}, nil
	}

	partitionsForImporting := make([]NVMEoFPartition, 0)
	partitionsForExporting := make([]NVMEoFPartition, 0)
	for i := range volumeCRs {
		volumeCR := &volumeCRs[i]
		klog.Infof("Volume %s: checking", volumeCR.Name)

		if volumeCR.Status.NodeName == d.nodeID {
			for _, remotePartition := range volumeCR.Status.Partitions {
				if remotePartition.NodeID == d.nodeID {
					continue
				}
				partitionsForImporting = append(partitionsForImporting, NVMEoFPartition{
					RemoteNodeID:      remotePartition.NodeID,
					PartitionUUID:     remotePartition.PartitionUUID,
					NVMEoFNamespaceID: volumeCR.Spec.NVMEoFNamespaceID,
				})
			}

			continue
		}

		state := getPartitionState(volumeCR.Status.Partitions, d.nodeID)
		switch state {
		case partitionStateRequested, partitionStateCreated, partitionStateSyncing, partitionStateSynced:
			if volumeCR.Status.NodeName == "" {
				// volume is not mounted on any node, skipping
				continue
			}

			klog.Infof("Volume %s: handling volume for node %s", volumeCR.Name, volumeCR.Status.NodeName)

			localPartition, err := findPartitionByVolumeID(volumeCR.Name)
			if err != nil {
				klog.Errorf("Volume %s: failed to find partition by volume ID: %v", volumeCR.Name, err)

				continue
			}
			if localPartition == nil {
				localPartition, err = createLocalPartition(volumeCR.Name, volumeCR, localNodeDevices)
				if err != nil {
					// we are in trouble here: local partition creation failed.
					// TODO: need to increase failure count and retry
					klog.Errorf("Volume %s: local partition creation failed: %v", volumeCR.Name, err)

					continue
				}
			}
			if localPartition == nil {
				// we are in trouble here: local partition creation failed.
				// TODO: need to increase failure count and retry
				klog.Infof("Volume %s: no local partition created, increasing failure count and retrying", volumeCR.Name)

				continue
			}
			if state == partitionStateRequested {
				// Provider host can do transitions from Requested to Created.
				// All other states are handled by consumer hosts.
				err = updateVolumeCRWithLocalPartitionStatus(ctx, d.k8sClient, volumeCR, d.nodeID, localPartition.PartitionUUID, partitionStateCreated)
				if err != nil {
					klog.Errorf("Volume %s: failed to update local partition status: %v", volumeCR.Name, err)
					continue
				}
				klog.Infof("Volume %s: updated local partition status to %q", volumeCR.Name, partitionStateCreated)
			}
			partitionsForExporting = append(partitionsForExporting, NVMEoFPartition{
				RemoteNodeID:      volumeCR.Status.NodeName,
				PartitionUUID:     localPartition.PartitionUUID,
				NVMEoFNamespaceID: volumeCR.Spec.NVMEoFNamespaceID,
			})

		case partitionStateDeleting:
			klog.Infof("Volume %s: partition is deleting", volumeCR.Name)
			deleted, err := cleanupLocalVolumeCR(ctx, d.k8sClient, volumeCR.Name, d.nodeID, volumeCR)
			if err != nil {
				klog.Errorf("Volume %s: failed to cleanup local volume: %v", volumeCR.Name, err)
				continue
			}
			if !deleted {
				klog.Infof("Volume %s: waiting for remote partitions deletion", volumeCR.Name)
			}
		default:
			klog.Errorf("Volume %s: unknown partition state %q", volumeCR.Name, state)
		}
	}

	networkAddresses, err := getMeshStorNetworkAddress(ctx, d.k8sClient)
	if err != nil {
		klog.Errorf("Node %s: failed to get network addresses: %v", d.nodeID, err)
		return &csi.ProbeResponse{}, nil
	}
	if d.role == "controller" {
		return &csi.ProbeResponse{}, nil
	}

	err = exportPartitions(d.nodeID, partitionsForExporting, networkAddresses)
	if err != nil {
		klog.Errorf("Node %s: failed to export partitions: %v", d.nodeID, err)
		return &csi.ProbeResponse{}, nil
	}

	err = importPartitions(d.nodeID, partitionsForImporting, networkAddresses)
	if err != nil {
		klog.Errorf("Node %s: failed to import partitions: %v", d.nodeID, err)
		return &csi.ProbeResponse{}, nil
	}

	return &csi.ProbeResponse{}, nil
}
