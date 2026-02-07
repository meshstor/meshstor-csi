// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package csi

import (
	"context"
	"fmt"
	"os/exec"
	"slices"
	"strings"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

type NVMEoFPartition struct {
	NVMEoFNamespaceID uint16 `json:"nvmeofNamespaceID"` //nolint:tagliatelle // NVME tools consistently uses "nsid" as field name
	PartitionUUID     string `json:"partitionUUID"`     //nolint:tagliatelle // Kubernetes core API consistently preserves "UUID" as uppercase at the end of field names
	RemoteNodeID      string `json:"remoteNodeID"`      //nolint:tagliatelle // Kubernetes core API consistently preserves "ID" as uppercase at the end of field names
	RemoteAddress     string `json:"remoteAddress"`
	LocalAddress      string `json:"localAddress"`
	NVMEoFTransport   string `json:"nvmeofTransport"`
}

func getHostQualifiedName(nodeID string) string {
	if nodeID == "" {
		return ""
	}

	return fmt.Sprintf("%s:%s", blkid.NVMEoFSubsystemPrefix, nodeID)
}

func connectRemotePartitions(
	ctx context.Context,
	volumeCRs []meshstorv1.MeshStorVolume,
	nodeID string,
	networkTCPAddresses map[string]string,
	networkRDMAAddresses map[string]string,
) ([]blkid.DeviceInfo, []blkid.DeviceInfo, error) {
	var emptyPartitionNames []blkid.DeviceInfo
	var connectedPartitionNames []blkid.DeviceInfo
	err := importPartitions(ctx, volumeCRs, nodeID, networkTCPAddresses, networkRDMAAddresses)
	if err != nil {
		return emptyPartitionNames, connectedPartitionNames, err
	}

	crPartitionsByNamespaceID := make(map[uint16][]meshstorv1.MeshStorVolumePartition, 0)
	for _, volumeCR := range volumeCRs {
		for _, remotePartition := range volumeCR.Status.Partitions {
			if remotePartition.State != partitionStateCreated && remotePartition.State != partitionStateSyncing && remotePartition.State != partitionStateSynced {
				continue
			}
			crPartitionsByNamespaceID[volumeCR.Spec.NVMEoFNamespaceID] = append(crPartitionsByNamespaceID[volumeCR.Spec.NVMEoFNamespaceID], remotePartition)
		}
	}

	mountedPartitions, err := blkid.ProcessAllDevices(ctx)
	if err != nil {
		return emptyPartitionNames, connectedPartitionNames, err
	}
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
		remoteNodeID := parseRemoteNodeIDFromNQN(mountedPartition.NVMEoFQualifiedName)
		if remoteNodeID == "" {
			continue
		}

		found = slices.ContainsFunc(crPartitions, func(partition meshstorv1.MeshStorVolumePartition) bool {
			return partition.NodeID == remoteNodeID && partition.PartitionUUID == mountedPartition.PartitionUUID
		})
		if !found {
			continue
		}

		eventsCounter := getMDPartitionEventsCounter(ctx, mountedPartition)
		if eventsCounter == "-1" {
			emptyPartitionNames = append(emptyPartitionNames, mountedPartition)
			continue
		}

		connectedPartitionNames = append(connectedPartitionNames, mountedPartition)
	}

	return emptyPartitionNames, connectedPartitionNames, nil
}

//nolint:funlen // it is long, but still readable
func importPartitions(
	ctx context.Context,
	volumeCRs []meshstorv1.MeshStorVolume,
	nodeID string,
	networkTCPAddresses map[string]string,
	networkRDMAAddresses map[string]string,
) error {
	// Get partitions for importing
	partitionsForImporting := make([]NVMEoFPartition, 0)
	for _, volumeCR := range volumeCRs {
		if volumeCR.Status.NodeName != nodeID {
			continue
		}
		for _, remotePartition := range volumeCR.Status.Partitions {
			if remotePartition.NodeID == nodeID {
				continue
			}
			if remotePartition.State != partitionStateCreated && remotePartition.State != partitionStateSynced && remotePartition.State != partitionStateSyncing {
				continue
			}
			transport, localAddress, remoteAddress, found := getTransportAndAddresses(
				networkTCPAddresses,
				networkRDMAAddresses,
				nodeID,
				remotePartition.NodeID,
			)
			if !found {
				logErrorS(
					ctx, nil, "failed to find addresses which have connectivity",
					"pvc", volumeCR.Name,
					"networkTCPAddresses", networkTCPAddresses,
					"networkRDMAAddresses", networkRDMAAddresses,
					"nodeID", nodeID,
					"remoteNodeID", volumeCR.Status.NodeName,
				)

				continue
			}
			partitionsForImporting = append(partitionsForImporting, NVMEoFPartition{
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
	mountedPartitions, err := blkid.ProcessAllDevices(ctx)
	if err != nil {
		return err
	}

	// Extract connected node IDs from mounted partitions
	connectedNodeIDs := make([]string, 0, len(mountedPartitions))
	for _, mountedPartition := range mountedPartitions {
		if !strings.HasPrefix(mountedPartition.NVMEoFQualifiedName, blkid.NVMEoFSubsystemPrefix) {
			continue
		}
		connectedNodeID := parseRemoteNodeIDFromNQN(mountedPartition.NVMEoFQualifiedName)
		if connectedNodeID == "" {
			continue
		}
		connectedNodeIDs = append(connectedNodeIDs, connectedNodeID)
	}
	logInfoS(ctx, "connected node IDs", "connectedNodeIDs", connectedNodeIDs)

	// Get partitions to connect
	partitionsToConnect := make([]NVMEoFPartition, 0, len(partitionsForImporting))
	for _, partitionForImporting := range partitionsForImporting {
		if slices.Contains(connectedNodeIDs, partitionForImporting.RemoteNodeID) {
			continue
		}
		partitionsToConnect = append(partitionsToConnect, partitionForImporting)
	}
	if len(partitionsToConnect) == 0 {
		return nil
	}
	logInfoS(ctx, "partitions to connect", "partitionsToConnect", partitionsToConnect)

	// Connect partitions
	for _, partitionForImporting := range partitionsToConnect {
		nvmePort := nvmeTCPPort
		if partitionForImporting.NVMEoFTransport == nvmeTransportRDMA {
			nvmePort = nvmeRDMAPort
		}
		commandArgs := []string{
			"nvme", "connect",
			"--trsvcid", nvmePort,
			"--hostnqn", getHostQualifiedName(nodeID),
			"--traddr", partitionForImporting.RemoteAddress,
			"--transport", partitionForImporting.NVMEoFTransport,
			"--nqn", fmt.Sprintf("%s:%s:%s:%s", blkid.NVMEoFSubsystemPrefix, partitionForImporting.NVMEoFTransport, partitionForImporting.RemoteNodeID, nodeID),
		}
		cmd := exec.CommandContext(ctx, commandArgs[0], commandArgs[1:]...) //nolint:gosec // ignore security risk, no user input
		output, err := cmd.CombinedOutput()
		if err != nil {
			logErrorS(
				ctx,
				err,
				"failed to connect to node",
				"nodeID", partitionForImporting.RemoteNodeID,
				"output", strings.TrimSuffix(string(output), "\n"),
				"commandArgs", strings.Join(commandArgs, " "),
			)

			continue
		}
		logInfoS(ctx, "connected node", "nodeID", partitionForImporting.RemoteNodeID)
	}

	return nil
}

func parseRemoteNodeIDFromNQN(nqn string) string {
	parts := strings.Split(nqn, ":")
	// nqn.2025-12.io.meshstor:tcp:source-node-id:target-node-id
	if len(parts) != 4 { //nolint:mnd // yes, magic number
		return ""
	}

	return parts[2] // source-node-id
}
