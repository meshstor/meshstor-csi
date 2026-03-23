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
	"github.com/meshstor/meshstor-csi/pkg/blkid"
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

	ProcessMemberReplacements(ctx, k8sClient, nodeID, volumeLock, volumeCRs, nodes)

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

//nolint:funlen,gocognit // it is long, but still readable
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
		hasExportablePartition := false
		for _, p := range volumeCR.Status.Partitions {
			if p.NodeID == nodeID && (p.State == k8s.StateRequested || slices.Contains(k8s.MountablePartitionStates, p.State)) {
				hasExportablePartition = true

				break
			}
		}
		if !hasExportablePartition {
			continue
		}

		localPartitions, err := volumeid.FindPartitionsByVolumeID(ctx, volumeCR.Name)
		if err != nil {
			csilog.LogErrorS(ctx, err, "failed to find partitions by volume ID", "pvc", volumeCR.Name)

			continue
		}
		if !volume.HasAllLocalPartitions(volumeCR, localPartitions) {
			err := volumeLock.Lock(volumeCR.Name)
			if err != nil {
				continue
			}

			localPartitions, createErr := volume.CreateLocalPartitions(ctx, volumeCR, nodes[nodeID])
			volumeLock.Unlock(volumeCR.Name)
			if createErr != nil || !volume.HasAllLocalPartitions(volumeCR, localPartitions) {
				// we are in trouble here: local partition creation failed.
				// TODO: need to increase failure count and retry
				csilog.LogErrorS(ctx, createErr, "local partition creation failed", "pvc", volumeCR.Name)
				continue
			}
		}

		hasRequestedPartition := false
		for _, p := range volumeCR.Status.Partitions {
			if p.NodeID == nodeID && p.State == k8s.StateRequested {
				hasRequestedPartition = true

				break
			}
		}
		if hasRequestedPartition {
			// Provider host can do transitions from Requested to Created.
			// All other states are handled by consumer hosts.
			for _, localPartition := range localPartitions {
				updatedVolumeCR, updateErr := k8sClient.UpdateVolumeLocalPartition(ctx, volumeCR, nodeID, localPartition.PartitionUUID, k8s.StateCreated)
				if updateErr != nil {
					csilog.LogErrorS(ctx, updateErr, "failed to update local partition status", "pvc", volumeCR.Name, "partitionUUID", localPartition.PartitionUUID)

					continue
				}
				*volumeCR = *updatedVolumeCR
			}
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

		exportableUUIDs := make(map[string]bool)
		for _, p := range volumeCR.Status.Partitions {
			if p.NodeID == nodeID && p.PartitionUUID != "" && (p.State == k8s.StateRequested || slices.Contains(k8s.MountablePartitionStates, p.State)) {
				exportableUUIDs[p.PartitionUUID] = true
			}
		}

		nsidMap := matchPartitionNSIDs(volumeCR.Status.Partitions, nodeID, localPartitions)
		for _, localPartition := range localPartitions {
			if !exportableUUIDs[lp.PartitionUUID] {
				continue
			}
			nsid := nsidMap[localPartition.PartitionUUID]
			if nsid == 0 {
				csilog.LogErrorS(ctx, nil, "no NSID found for partition, skipping export", "pvc", volumeCR.Name, "partitionUUID", localPartition.PartitionUUID)

				continue
			}
			partitionsForExporting = append(partitionsForExporting, nvmeof.Partition{
				RemoteNodeID:      volumeCR.Status.NodeName,
				PartitionUUID:     localPartition.PartitionUUID,
				NVMEoFNamespaceID: nsid,
				RemoteAddress:     remoteAddress,
				LocalAddress:      localAddress,
				NVMEoFTransport:   transport,
			})
		}
	}

	return partitionsForExporting
}

// matchPartitionNSIDs maps each local partition UUID to its NVMEoFNamespaceID from the CR status.
// First pass: exact match by partitionUUID. Second pass: assigns unmatched local partitions to
// Requested entries (empty UUID) in order, tracking used indices to avoid reuse.
func matchPartitionNSIDs(crPartitions []meshstorv1.MeshStorVolumePartition, nodeID string, localPartitions []blkid.DeviceInfo) map[string]uint32 {
	result := make(map[string]uint32, len(localPartitions))

	// First pass: exact match by partitionUUID
	for _, localPartition := range localPartitions {
		for _, p := range crPartitions {
			if p.NodeID == nodeID && p.PartitionUUID == localPartition.PartitionUUID {
				result[localPartition.PartitionUUID] = p.NVMEoFNamespaceID

				break
			}
		}
	}

	// Second pass: assign unmatched local partitions to Requested entries in order
	usedIndices := make(map[int]bool)
	for _, localPartition := range localPartitions {
		if _, ok := result[localPartition.PartitionUUID]; ok {
			continue
		}
		for idx, p := range crPartitions {
			if p.NodeID == nodeID && p.PartitionUUID == "" && !usedIndices[idx] {
				result[localPartition.PartitionUUID] = p.NVMEoFNamespaceID
				usedIndices[idx] = true

				break
			}
		}
	}

	return result
}

func ProcessDeletingPartitions(ctx context.Context, k8sClient *k8s.Client, nodeID string, volumeLock *volumelock.Map, volumeCRs []meshstorv1.MeshStorVolume) {
	for index := range volumeCRs {
		volumeCR := &volumeCRs[index]
		if volumeCR.Status.NodeName == nodeID {
			continue
		}
		deletingUUIDs := make(map[string]bool)
		for _, p := range volumeCR.Status.Partitions {
			if p.NodeID == nodeID && p.State == k8s.StateDeleting {
				deletingUUIDs[p.PartitionUUID] = true
			}
		}
		if len(deletingUUIDs) == 0 {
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
			if !deletingUUIDs[partition.PartitionUUID] {
				continue
			}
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

