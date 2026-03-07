// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package csidriver

import (
	"context"
	"slices"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/network"
	"github.com/meshstor/meshstor-csi/internal/nodeinfo"
	"github.com/meshstor/meshstor-csi/internal/nvmeof"
	"github.com/meshstor/meshstor-csi/internal/volume"
	"github.com/meshstor/meshstor-csi/internal/volumeid"
	"github.com/meshstor/meshstor-csi/pkg/csilog"
)

const (
	probeTimeout   = 30 * time.Second
	probeQueueSize = 5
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
func (d *Driver) Probe(ctx context.Context, req *csi.ProbeRequest) (*csi.ProbeResponse, error) {
	if d.role == "node" {
		select {
		case d.taskQueue <- func() {
			ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), probeTimeout)
			defer cancel()
			d.reconcileNode(ctx)
		}:
		default:
			return nil, status.Error(codes.ResourceExhausted, "task queue is full")
		}
	}

	return &csi.ProbeResponse{}, nil
}

func (d *Driver) reconcileNode(ctx context.Context) {
	volumeCRs, err := d.k8sClient.ListVolumesByNodeID(ctx, d.nodeID)
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to get volume CRs")
		return
	}

	err = volume.StopMDDevices(ctx, d.nodeID, d.k8sClient, &d.volumeLock, volumeCRs)
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to stop MD devices")
	}

	nodes, err := nodeinfo.ListNodes(ctx, d.k8sClient, d.nodeID)
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to get nodes info")
		return
	}

	partitionsForExporting := collectPartitionsForExporting(ctx, d, volumeCRs, nodes)

	err = volume.ExportPartitions(ctx, partitionsForExporting, nodes[d.nodeID])
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to export partitions")
	}

	processDeletingPartitions(ctx, d, volumeCRs)

	err = volume.AddImportedPartitions(ctx, volumeCRs, d.nodeID, nodes)
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to add imported partitions")
	}

	localNode := nodes[d.nodeID]
	selectedDevices, err := localNode.GetSelectedBlockDevicesWithStatus(ctx, volumeCRs, 0)
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to get selected block devices with status")
	} else {
		err = d.k8sClient.UpdateDeviceStats(ctx, localNode.NodeID, selectedDevices)
		if err != nil {
			csilog.LogErrorS(ctx, err, "failed to update node device stats")
		}
	}
}

func collectPartitionsForExporting(ctx context.Context, d *Driver, volumeCRs []meshstorv1.MeshStorVolume, nodes map[string]nodeinfo.NodeInfo) []nvmeof.Partition {
	partitionsForExporting := make([]nvmeof.Partition, 0)
	for index := range volumeCRs {
		volumeCR := &volumeCRs[index]
		if volumeCR.Status.NodeName == d.nodeID || volumeCR.Status.NodeName == "" {
			continue
		}
		state, ok := k8s.GetPartitionState(volumeCR.Status.Partitions, d.nodeID)
		if !ok {
			continue
		}
		if state != k8s.StateRequested && !slices.Contains(k8s.MountablePartitionStates, state) {
			continue
		}

		localPartition, err := volumeid.FindPartitionByVolumeID(ctx, volumeCR.Name)
		if err != nil {
			csilog.LogErrorS(ctx, err, "failed to find partition by volume ID", "pvc", volumeCR.Name)

			continue
		}
		if localPartition == nil {
			err := d.volumeLock.Lock(volumeCR.Name)
			if err != nil {
				continue
			}

			localPartition, err = volume.CreateLocalPartition(ctx, volumeCR, nodes[d.nodeID])
			d.volumeLock.Unlock(volumeCR.Name)
			if err != nil || localPartition == nil {
				// we are in trouble here: local partition creation failed.
				// TODO: need to increase failure count and retry
				csilog.LogErrorS(ctx, err, "local partition creation failed", "pvc", volumeCR.Name)

				continue
			}
		}
		if state == k8s.StateRequested {
			// Provider host can do transitions from Requested to Created.
			// All other states are handled by consumer hosts.
			updatedVolumeCR, err := d.k8sClient.UpdateVolumeLocalPartition(ctx, volumeCR, d.nodeID, localPartition.PartitionUUID, k8s.StateCreated)
			if err != nil {
				csilog.LogErrorS(ctx, err, "failed to update local partition status", "pvc", volumeCR.Name)
				continue
			}
			*volumeCR = *updatedVolumeCR
			csilog.LogInfoS(ctx, "updated local partition status", "pvc", volumeCR.Name, "status", k8s.StateCreated)
		}

		transport, localAddress, remoteAddress, found := network.GetTransportAndAddresses(
			nodes[d.nodeID].RDMAAddresses, nodes[volumeCR.Status.NodeName].RDMAAddresses,
			nodes[d.nodeID].TCPAddresses, nodes[volumeCR.Status.NodeName].TCPAddresses,
		)
		if !found {
			csilog.LogErrorS(
				ctx, nil, "failed to find addresses which have connectivity",
				"pvc", volumeCR.Name,
				"localNodeID", d.nodeID,
				"remoteNodeID", volumeCR.Status.NodeName,
				"localNodeRDMAAddresses", nodes[d.nodeID].RDMAAddresses,
				"remoteNodeRDMAAddresses", nodes[volumeCR.Status.NodeName].RDMAAddresses,
				"localNodeTCPAddresses", nodes[d.nodeID].TCPAddresses,
				"remoteNodeTCPAddresses", nodes[volumeCR.Status.NodeName].TCPAddresses,
			)

			continue
		}

		partitionsForExporting = append(partitionsForExporting, nvmeof.Partition{
			RemoteNodeID:      volumeCR.Status.NodeName,
			PartitionUUID:     localPartition.PartitionUUID,
			NVMEoFNamespaceID: volumeCR.Spec.NVMEoFNamespaceID,
			RemoteAddress:     remoteAddress,
			LocalAddress:      localAddress,
			NVMEoFTransport:   transport,
		})
	}

	return partitionsForExporting
}

func processDeletingPartitions(ctx context.Context, d *Driver, volumeCRs []meshstorv1.MeshStorVolume) {
	for index := range volumeCRs {
		volumeCR := &volumeCRs[index]
		if volumeCR.Status.NodeName == d.nodeID {
			continue
		}
		state, ok := k8s.GetPartitionState(volumeCR.Status.Partitions, d.nodeID)
		if !ok || state != k8s.StateDeleting {
			continue
		}
		csilog.LogInfoS(ctx, "partition is deleting", "pvc", volumeCR.Name)

		err := d.volumeLock.Lock(volumeCR.Name)
		if err != nil {
			continue
		}

		localPartition, err := volume.RemoveLocalPartition(ctx, volumeCR.Name, d.nodeID, volumeCR)
		d.volumeLock.Unlock(volumeCR.Name)
		if err != nil {
			csilog.LogErrorS(ctx, err, "failed to remove local partition", "pvc", volumeCR.Name)
			continue
		}

		deleted, err := volume.CleanupLocalVolumeCR(ctx, d.k8sClient, volumeCR.Name, d.nodeID, volumeCR, localPartition)
		if err != nil {
			csilog.LogErrorS(ctx, err, "failed to cleanup local volume", "pvc", volumeCR.Name)
			continue
		}
		if !deleted {
			csilog.LogInfoS(ctx, "waiting for remote partitions deletion", "pvc", volumeCR.Name)
		}
	}
}
