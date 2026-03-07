// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package csidriver

import (
	"context"
	"slices"
	"strings"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/network"
	"github.com/meshstor/meshstor-csi/internal/nodeinfo"
	"github.com/meshstor/meshstor-csi/internal/nvmeof"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/pkg/csilog"
)

//nolint:funlen // it is long, but still readable
func connectRemotePartitions(
	ctx context.Context,
	volumeCRs []meshstorv1.MeshStorVolume,
	localNodeID string,
	nodes map[string]nodeinfo.NodeInfo,
) ([]blkid.DeviceInfo, []blkid.DeviceInfo, error) {
	err := importPartitions(ctx, volumeCRs, localNodeID, nodes)
	if err != nil {
		return []blkid.DeviceInfo{}, []blkid.DeviceInfo{}, err
	}
	devicecache.Invalidate(ctx)

	crPartitionsByNamespaceID := make(map[uint16][]meshstorv1.MeshStorVolumePartition, 0)
	for _, volumeCR := range volumeCRs {
		if volumeCR.Status.NodeName != localNodeID {
			continue
		}
		for _, remotePartition := range volumeCR.Status.Partitions {
			if !slices.Contains(k8s.MountablePartitionStates, remotePartition.State) {
				continue
			}
			crPartitionsByNamespaceID[volumeCR.Spec.NVMEoFNamespaceID] = append(crPartitionsByNamespaceID[volumeCR.Spec.NVMEoFNamespaceID], remotePartition)
		}
	}

	mountedPartitions, err := devicecache.GetDevices(ctx)
	if err != nil {
		return []blkid.DeviceInfo{}, []blkid.DeviceInfo{}, err
	}
	emptyPartitions := make([]blkid.DeviceInfo, 0, len(mountedPartitions))
	nonEmptyPartitions := make([]blkid.DeviceInfo, 0, len(mountedPartitions))
	for _, mountedPartition := range mountedPartitions {
		if !strings.HasPrefix(mountedPartition.NVMEoFQualifiedName, blkid.NVMEoFSubsystemPrefix) {
			continue
		}
		crPartitions, found := crPartitionsByNamespaceID[mountedPartition.NVMEoFNamespaceID]
		if !found {
			continue
		}
		if len(mountedPartition.Holders) > 0 {
			continue
		}
		remoteNodeID := nvmeof.ParseRemoteNodeIDFromNQN(mountedPartition.NVMEoFQualifiedName)
		if remoteNodeID == "" {
			continue
		}

		found = slices.ContainsFunc(crPartitions, func(partition meshstorv1.MeshStorVolumePartition) bool {
			return partition.NodeID == remoteNodeID && partition.PartitionUUID == mountedPartition.PartitionUUID
		})
		if !found {
			continue
		}

		_, err = nvmeof.MeasureControllerLatency(ctx, mountedPartition.Name)
		if err != nil {
			csilog.LogErrorS(ctx, err, "failed to measure controller latency", "partition", mountedPartition.Name)
			continue
		}

		eventsCounter, err := mountedPartition.GetMDEventsCounter(ctx)
		if err != nil {
			csilog.LogErrorS(ctx, err, "failed to get NVMEoF partition events counter", "partition", mountedPartition.Name)
			continue
		}
		if eventsCounter == blkid.MDEventsCounterEmpty {
			emptyPartitions = append(emptyPartitions, mountedPartition)
			continue
		}

		nonEmptyPartitions = append(nonEmptyPartitions, mountedPartition)
	}

	return emptyPartitions, nonEmptyPartitions, nil
}

//nolint:funlen,gocognit // it is long, but still readable
func importPartitions(
	ctx context.Context,
	volumeCRs []meshstorv1.MeshStorVolume,
	localNodeID string,
	nodes map[string]nodeinfo.NodeInfo,
) error {
	// Get partitions for importing
	partitionsForImporting := make([]nvmeof.Partition, 0)
	for _, volumeCR := range volumeCRs {
		if volumeCR.Status.NodeName != localNodeID {
			continue
		}
		for _, remotePartition := range volumeCR.Status.Partitions {
			if remotePartition.NodeID == localNodeID {
				continue
			}
			if !slices.Contains(k8s.MountablePartitionStates, remotePartition.State) {
				continue
			}
			remoteNode, found := nodes[remotePartition.NodeID]
			if !found {
				// TODO: request new remote partition to be created here
				csilog.LogWarningS(ctx, "remote node is not found, skipping partition import", "remoteNodeID", remotePartition.NodeID, "pvc", volumeCR.Name)
				continue
			}
			transport, localAddress, remoteAddress, found := network.GetTransportAndAddresses(
				nodes[localNodeID].RDMAAddresses, remoteNode.RDMAAddresses,
				nodes[localNodeID].TCPAddresses, remoteNode.TCPAddresses,
			)
			if !found {
				csilog.LogErrorS(
					ctx, nil, "failed to find addresses which have connectivity",
					"pvc", volumeCR.Name,
					"localNodeID", localNodeID,
					"remoteNodeID", remotePartition.NodeID,
					"localNodeRDMAAddresses", nodes[localNodeID].RDMAAddresses,
					"remoteNodeRDMAAddresses", nodes[remotePartition.NodeID].RDMAAddresses,
					"localNodeTCPAddresses", nodes[localNodeID].TCPAddresses,
					"remoteNodeTCPAddresses", nodes[remotePartition.NodeID].TCPAddresses,
				)

				continue
			}
			partitionsForImporting = append(partitionsForImporting, nvmeof.Partition{
				RemoteNodeID:      remotePartition.NodeID,
				PartitionUUID:     remotePartition.PartitionUUID,
				NVMEoFNamespaceID: volumeCR.Spec.NVMEoFNamespaceID,
				NVMEoFTransport:   transport,
				RemoteAddress:     remoteAddress,
				LocalAddress:      localAddress,
			})
		}
	}

	// Get mounted partitions
	mountedPartitions, err := devicecache.GetDevices(ctx)
	if err != nil {
		return err
	}

	// Extract connected node IDs from mounted partitions
	connectedNodeIDs := make([]string, 0, len(mountedPartitions))
	for _, mountedPartition := range mountedPartitions {
		if !strings.HasPrefix(mountedPartition.NVMEoFQualifiedName, blkid.NVMEoFSubsystemPrefix) {
			continue
		}
		connectedNodeID := nvmeof.ParseRemoteNodeIDFromNQN(mountedPartition.NVMEoFQualifiedName)
		if connectedNodeID == "" {
			continue
		}
		connectedNodeIDs = append(connectedNodeIDs, connectedNodeID)
	}

	// Get partitions to connect
	partitionsToConnect := make([]nvmeof.Partition, 0, len(partitionsForImporting))
	partitionsNamesToConnect := make([]string, 0, len(partitionsForImporting))
	for _, partitionForImporting := range partitionsForImporting {
		if slices.Contains(connectedNodeIDs, partitionForImporting.RemoteNodeID) {
			continue
		}
		partitionsToConnect = append(partitionsToConnect, partitionForImporting)
		partitionsNamesToConnect = append(partitionsNamesToConnect, nvmeof.NiceNVMEoFPartitionName(partitionForImporting))
	}
	if len(partitionsToConnect) == 0 {
		return nil
	}
	csilog.LogInfoS(ctx, "partitions to connect", "partitionsToConnect", partitionsNamesToConnect)

	// List connected subsystems
	connectedSubsystems, err := nvmeof.ListConnectedSubsystems()
	if err != nil {
		return err
	}

	// Connect partitions
	for _, partitionForImporting := range partitionsToConnect {
		subsystemQualifiedName := nvmeof.SubsystemQualifiedName(partitionForImporting.NVMEoFTransport, partitionForImporting.RemoteNodeID, localNodeID)
		deviceName, found := connectedSubsystems[subsystemQualifiedName]
		if found {
			err = nvmeof.RescanSubsystem(deviceName)
			if err != nil {
				csilog.LogErrorS(ctx, err, "failed to rescan subsystem", "deviceName", deviceName)
				continue
			}
			csilog.LogInfoS(ctx, "rescanned subsystem", "deviceName", deviceName)

			continue
		}
		nvmePort := nvmeof.PortForTransport(partitionForImporting.NVMEoFTransport)
		hostNQN := nvmeof.HostQualifiedName(localNodeID)
		err = nvmeof.Connect(ctx, partitionForImporting.NVMEoFTransport, subsystemQualifiedName, hostNQN, partitionForImporting.RemoteAddress, nvmePort)
		if err != nil {
			csilog.LogErrorS(ctx, err, "failed to connect to node", "nodeID", partitionForImporting.RemoteNodeID)
			continue
		}
		csilog.LogInfoS(ctx, "connected node", "nodeID", partitionForImporting.RemoteNodeID)
	}

	return nil
}
