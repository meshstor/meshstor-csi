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
//nolint:funlen,gocognit,gocyclo // yes, it is complex, we need to simplify it
func (d *Driver) Probe(ctx context.Context, req *csi.ProbeRequest) (*csi.ProbeResponse, error) {
	if d.role == "controller" {
		return &csi.ProbeResponse{}, nil
	}

	volumeCRs, err := getVolumeCRsByNodeID(ctx, d.k8sClient, d.nodeID)
	if err != nil {
		logErrorS(ctx, err, "failed to get volume CRs")
		return &csi.ProbeResponse{}, nil
	}

	err = stopMDDevices(ctx, volumeCRs, d.nodeID)
	if err != nil {
		logErrorS(ctx, err, "failed to stop MD devices")
	}

	nodeDevices, networkTCPAddresses, networkRDMAAddresses, err := getMeshStorNodes(ctx, d.k8sClient, d.nodeID)
	if err != nil {
		logErrorS(ctx, err, "failed to get mesh stor nodes")
		return &csi.ProbeResponse{}, nil
	}
	localNodeDevices := nodeDevices[d.nodeID]

	partitionsForExporting := make([]NVMEoFPartition, 0)
	for i := range volumeCRs {
		volumeCR := &volumeCRs[i]
		if volumeCR.Status.NodeName == d.nodeID || volumeCR.Status.NodeName == "" {
			continue
		}
		state, ok := getPartitionState(volumeCR.Status.Partitions, d.nodeID)
		if !ok {
			continue
		}
		if state != partitionStateRequested && state != partitionStateCreated && state != partitionStateSyncing && state != partitionStateSynced {
			continue
		}
		logInfoS(ctx, "handling volume for node", "pvc", volumeCR.Name, "node", volumeCR.Status.NodeName)

		localPartition, err := findPartitionByVolumeID(ctx, volumeCR.Name) // TODO: REFACTOR we call ProcessAllDevices amount of VolumeCRs times
		if err != nil {
			logErrorS(ctx, err, "failed to find partition by volume ID", "pvc", volumeCR.Name)

			continue
		}
		if localPartition == nil {
			err := d.lockVolume(volumeCR.Name)
			if err != nil {
				continue
			}

			localPartition, err = createLocalPartition(ctx, volumeCR.Name, volumeCR, localNodeDevices)
			d.unlockVolume(volumeCR.Name)
			if err != nil || localPartition == nil {
				// we are in trouble here: local partition creation failed.
				// TODO: need to increase failure count and retry
				logErrorS(ctx, err, "local partition creation failed", "pvc", volumeCR.Name)

				continue
			}
		}
		if state == partitionStateRequested {
			// Provider host can do transitions from Requested to Created.
			// All other states are handled by consumer hosts.
			err = updateVolumeCRWithLocalPartitionStatus(ctx, d.k8sClient, volumeCR, d.nodeID, localPartition.PartitionUUID, partitionStateCreated)
			if err != nil {
				logErrorS(ctx, err, "failed to update local partition status", "pvc", volumeCR.Name)
				continue
			}
			logInfoS(ctx, "updated local partition status", "pvc", volumeCR.Name, "status", partitionStateCreated)
		}

		transport, localAddress, remoteAddress, found := getTransportAndAddresses(
			networkTCPAddresses,
			networkRDMAAddresses,
			d.nodeID,
			volumeCR.Status.NodeName,
		)
		if !found {
			logErrorS(
				ctx, nil, "failed to find addresses which have connectivity",
				"pvc", volumeCR.Name,
				"networkTCPAddresses", networkTCPAddresses,
				"networkRDMAAddresses", networkRDMAAddresses,
				"nodeID", d.nodeID,
				"remoteNodeID", volumeCR.Status.NodeName,
			)

			continue
		}

		partitionsForExporting = append(partitionsForExporting, NVMEoFPartition{
			RemoteNodeID:      volumeCR.Status.NodeName,
			PartitionUUID:     localPartition.PartitionUUID,
			NVMEoFNamespaceID: volumeCR.Spec.NVMEoFNamespaceID,
			RemoteAddress:     remoteAddress,
			LocalAddress:      localAddress,
			NVMEoFTransport:   transport,
		})
	}

	err = exportPartitions(ctx, partitionsForExporting, d.nodeID, networkTCPAddresses, networkRDMAAddresses)
	if err != nil {
		logErrorS(ctx, err, "failed to export partitions")
	}

	for i := range volumeCRs {
		volumeCR := &volumeCRs[i]
		if volumeCR.Status.NodeName == d.nodeID {
			continue
		}
		state, ok := getPartitionState(volumeCR.Status.Partitions, d.nodeID)
		if !ok || state != partitionStateDeleting {
			continue
		}
		logInfoS(ctx, "partition is deleting", "pvc", volumeCR.Name)

		err := d.lockVolume(volumeCR.Name)
		if err != nil {
			continue
		}

		localPartition, err := removeLocalPartition(ctx, volumeCR.Name, d.nodeID, volumeCR)
		d.unlockVolume(volumeCR.Name)
		if err != nil {
			logErrorS(ctx, err, "failed to remove local partition", "pvc", volumeCR.Name)
			continue
		}

		deleted, err := cleanupLocalVolumeCR(ctx, d.k8sClient, volumeCR.Name, d.nodeID, volumeCR, localPartition)
		if err != nil {
			logErrorS(ctx, err, "failed to cleanup local volume", "pvc", volumeCR.Name)
			continue
		}
		if !deleted {
			logInfoS(ctx, "waiting for remote partitions deletion", "pvc", volumeCR.Name)
		}
	}

	err = addImportedPartitions(ctx, volumeCRs, d.nodeID, networkTCPAddresses, networkRDMAAddresses)
	if err != nil {
		logErrorS(ctx, err, "failed to add imported partitions")
	}

	err = updateNodeDeviceStats(ctx, d.k8sClient, d.nodeID, volumeCRs)
	if err != nil {
		logErrorS(ctx, err, "failed to update node device stats")
	}

	return &csi.ProbeResponse{}, nil
}
