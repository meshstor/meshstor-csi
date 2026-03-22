// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package reconciler

import (
	"context"
	"slices"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/network"
	"github.com/meshstor/meshstor-csi/internal/nodeinfo"
	"github.com/meshstor/meshstor-csi/internal/nvmeof"
	"github.com/meshstor/meshstor-csi/internal/volume"
	"github.com/meshstor/meshstor-csi/internal/volumeid"
	"github.com/meshstor/meshstor-csi/internal/volumelock"
	"github.com/meshstor/meshstor-csi/pkg/csilog"
)

func ReconcileNode(ctx context.Context, k8sClient *k8s.Client, nodeID string, volumeLock *volumelock.Map) {
	volumeCRs, err := k8sClient.ListVolumesByNodeID(ctx, nodeID)
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to get volume CRs")
		return
	}

	err = volume.StopMDDevices(ctx, nodeID, k8sClient, volumeLock, volumeCRs)
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to stop MD devices")
	}

	nodes, err := nodeinfo.ListNodes(ctx, k8sClient, nodeID)
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to get nodes info")
		return
	}

	partitionsForExporting := CollectPartitionsForExporting(ctx, k8sClient, nodeID, volumeLock, volumeCRs, nodes)

	err = volume.ExportPartitions(ctx, partitionsForExporting, nodes[nodeID])
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to export partitions")
	}

	ProcessDeletingPartitions(ctx, k8sClient, nodeID, volumeLock, volumeCRs)

	err = volume.AddImportedPartitions(ctx, volumeCRs, nodeID, nodes)
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to add imported partitions")
	}

	localNode := nodes[nodeID]
	selectedDevices, err := localNode.GetSelectedBlockDevicesWithStatus(ctx, volumeCRs, 0)
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to get selected block devices with status")
	} else {
		err = k8sClient.UpdateDeviceStats(ctx, localNode.NodeID, selectedDevices)
		if err != nil {
			csilog.LogErrorS(ctx, err, "failed to update node device stats")
		}
	}
}

//nolint:funlen // it is long, but still readable
func CollectPartitionsForExporting(
	ctx context.Context,
	k8sClient *k8s.Client,
	nodeID string,
	volumeLock *volumelock.Map,
	volumeCRs []meshstorv1.MeshStorVolume,
	nodes map[string]nodeinfo.NodeInfo,
) []nvmeof.Partition {
	partitionsForExporting := make([]nvmeof.Partition, 0)
	for index := range volumeCRs {
		volumeCR := &volumeCRs[index]
		if volumeCR.Status.NodeName == nodeID || volumeCR.Status.NodeName == "" {
			continue
		}
		state, ok := k8s.GetPartitionState(volumeCR.Status.Partitions, nodeID)
		if !ok {
			continue
		}
		if state != k8s.StateRequested && !slices.Contains(k8s.MountablePartitionStates, state) {
			continue
		}

		localPartitions, err := volumeid.FindPartitionsByVolumeID(ctx, volumeCR.Name)
		if err != nil {
			csilog.LogErrorS(ctx, err, "failed to find partitions by volume ID", "pvc", volumeCR.Name)

			continue
		}
		var localPartition *blkid.DeviceInfo
		if len(localPartitions) > 0 {
			localPartition = &localPartitions[0]
		}
		if !volume.HasAllLocalPartitions(volumeCR, localPartitions) {
			err := volumeLock.Lock(volumeCR.Name)
			if err != nil {
				continue
			}

			createdPartitions, createErr := volume.CreateLocalPartitions(ctx, volumeCR, nodes[nodeID])
			volumeLock.Unlock(volumeCR.Name)
			if createErr != nil || len(createdPartitions) == 0 {
				// we are in trouble here: local partition creation failed.
				// TODO: need to increase failure count and retry
				csilog.LogErrorS(ctx, createErr, "local partition creation failed", "pvc", volumeCR.Name)

				continue
			}
			localPartition = createdPartitions[0]
		}
		if state == k8s.StateRequested {
			// Provider host can do transitions from Requested to Created.
			// All other states are handled by consumer hosts.
			updatedVolumeCR, err := k8sClient.UpdateVolumeLocalPartition(ctx, volumeCR, nodeID, localPartition.PartitionUUID, k8s.StateCreated)
			if err != nil {
				csilog.LogErrorS(ctx, err, "failed to update local partition status", "pvc", volumeCR.Name)
				continue
			}
			*volumeCR = *updatedVolumeCR
			csilog.LogInfoS(ctx, "updated local partition status", "pvc", volumeCR.Name, "status", k8s.StateCreated)
		}

		transport, localAddress, remoteAddress, found := network.GetTransportAndAddresses(
			nodes[nodeID].RDMAAddresses, nodes[volumeCR.Status.NodeName].RDMAAddresses,
			nodes[nodeID].TCPAddresses, nodes[volumeCR.Status.NodeName].TCPAddresses,
		)
		if !found {
			csilog.LogErrorS(
				ctx, nil, "failed to find addresses which have connectivity",
				"pvc", volumeCR.Name,
				"localNodeID", nodeID,
				"remoteNodeID", volumeCR.Status.NodeName,
				"localNodeRDMAAddresses", nodes[nodeID].RDMAAddresses,
				"remoteNodeRDMAAddresses", nodes[volumeCR.Status.NodeName].RDMAAddresses,
				"localNodeTCPAddresses", nodes[nodeID].TCPAddresses,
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

func ProcessDeletingPartitions(ctx context.Context, k8sClient *k8s.Client, nodeID string, volumeLock *volumelock.Map, volumeCRs []meshstorv1.MeshStorVolume) {
	for index := range volumeCRs {
		volumeCR := &volumeCRs[index]
		if volumeCR.Status.NodeName == nodeID {
			continue
		}
		state, ok := k8s.GetPartitionState(volumeCR.Status.Partitions, nodeID)
		if !ok || state != k8s.StateDeleting {
			continue
		}

		err := volumeLock.Lock(volumeCR.Name)
		if err != nil {
			continue
		}

		localPartitions, err := volumeid.FindPartitionsByVolumeID(ctx, volumeCR.Name)
		if err != nil {
			volumeLock.Unlock(volumeCR.Name)
			continue
		}

		var removedPartitions []blkid.DeviceInfo
		for _, partition := range localPartitions {
			err = volume.RemoveLocalPartition(ctx, &partition, nodeID, volumeCR)
			if err != nil {
				csilog.LogErrorS(ctx, err, "failed to remove local partition", "pvc", volumeCR.Name, "partitionUUID", partition.PartitionUUID)
			} else {
				removedPartitions = append(removedPartitions, partition)
			}
		}
		volumeLock.Unlock(volumeCR.Name)

		deleted, err := volume.CleanupLocalVolumeCR(ctx, k8sClient, volumeCR.Name, nodeID, volumeCR, removedPartitions)
		if err != nil {
			csilog.LogErrorS(ctx, err, "failed to cleanup local volume", "pvc", volumeCR.Name)
			continue
		}
		if !deleted {
			csilog.LogInfoS(ctx, "waiting for remote partitions deletion", "pvc", volumeCR.Name)
		}
	}
}
