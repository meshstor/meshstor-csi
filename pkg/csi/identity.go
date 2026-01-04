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

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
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
//nolint:revive,cyclop // yes, it is complex
func (d *Driver) Probe(ctx context.Context, req *csi.ProbeRequest) (*csi.ProbeResponse, error) {
	klog.Infof("Node %s: probe request received", d.nodeID)
	volumeCRs, err := getVolumeCRsByNodeID(ctx, d.k8sClient, d.nodeID)
	if err != nil {
		return nil, err
	}
	klog.Infof("Node %s: volume CRs: %+v", d.nodeID, volumeCRs)

	localNodeDevices, _, err := getMeshStorNodes(ctx, d.k8sClient, d.nodeID)
	if err != nil {
		return nil, err
	}

	for i := range volumeCRs {
		volumeCR := &volumeCRs[i]
		klog.Infof("Volume %s: checking", volumeCR.Name)
		state := getPartitionState(volumeCR.Status.Partitions, d.nodeID)

		switch state {
		case partitionStateRequested:
			klog.Infof("Volume %s: partition is requested", volumeCR.Name)
			err = d.handleRequestedPartition(ctx, volumeCR, localNodeDevices)
			if err != nil {
				return nil, err
			}
		case partitionStateDeleting:
			klog.Infof("Volume %s: partition is deleting", volumeCR.Name)
			deleted, err := cleanupLocalVolumeCR(ctx, d.k8sClient, volumeCR.Name, d.nodeID, volumeCR)
			if err != nil {
				return nil, err
			}
			if !deleted {
				klog.Infof("Volume %s: waiting for remote partitions deletion", volumeCR.Name)
			}
		case partitionStateCreated, partitionStateSyncing, partitionStateSynced:
			if volumeCR.Status.NodeName == d.nodeID {
				klog.Infof("Volume %s: mounting remote block devices", volumeCR.Name)
				klog.Infof("Volume %s: updating md device status", volumeCR.Name)
			} else {
				klog.Infof("Volume %s: checking nvme export status", volumeCR.Name)
			}
		case partitionStateFailed:
			klog.Infof("Volume %s: partition is failed", volumeCR.Name)
			// TODO: think more about this
		default:
			klog.Errorf("Volume %s: unknown partition state %q", volumeCR.Name, state)
		}
	}

	return &csi.ProbeResponse{}, nil
}

func (d *Driver) handleRequestedPartition(ctx context.Context, volumeCR *meshstorv1.MeshStorVolume, localNodeDevices []string) error {
	partition, err := findPartitionByVolumeID(volumeCR.Name)
	if err != nil {
		return err
	}
	if partition != nil {
		klog.Infof("Volume %s: existing local partition %q with UUID %q", volumeCR.Name, partition.Name, partition.PartitionUUID)
	} else {
		partition, err = createLocalPartitionIfMissing(volumeCR.Name, volumeCR, localNodeDevices)
		if err != nil {
			return err
		}
		if partition == nil {
			klog.Infof("Volume %s: waiting for local block devices to create partition", volumeCR.Name)
			return nil
		}
	}

	err = updateVolumeCRWithLocalPartitionStatus(ctx, d.k8sClient, volumeCR, d.nodeID, partition.PartitionUUID, partitionStateCreated)
	if err != nil {
		return err
	}
	klog.Infof("Volume %s: updated local partition status to %q", volumeCR.Name, partitionStateCreated)

	return nil
}
