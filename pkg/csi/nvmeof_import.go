// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package csi

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/internal/network"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

var SysfsClassNVMEPath = "/sys/class/nvme" //nolint:gochecknoglobals // make path configurable for testing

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

//nolint:funlen // it is long, but still readable
func connectRemotePartitions(
	ctx context.Context,
	volumeCRs []meshstorv1.MeshStorVolume,
	localNodeID string,
	nodes map[string]NodeInfo,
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
			if !slices.Contains(mountablePartitionStates, remotePartition.State) {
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

		_, err = measureControllerLatency(ctx, mountedPartition.Name)
		if err != nil {
			logErrorS(ctx, err, "failed to measure controller latency", "partition", mountedPartition.Name)
			continue
		}

		eventsCounter, err := mountedPartition.GetMDEventsCounter(ctx)
		if err != nil {
			logErrorS(ctx, err, "failed to get NVMEoF partition events counter", "partition", mountedPartition.Name)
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
	nodes map[string]NodeInfo,
) error {
	// Get partitions for importing
	partitionsForImporting := make([]NVMEoFPartition, 0)
	for _, volumeCR := range volumeCRs {
		if volumeCR.Status.NodeName != localNodeID {
			continue
		}
		for _, remotePartition := range volumeCR.Status.Partitions {
			if remotePartition.NodeID == localNodeID {
				continue
			}
			if !slices.Contains(mountablePartitionStates, remotePartition.State) {
				continue
			}
			remoteNode, found := nodes[remotePartition.NodeID]
			if !found {
				// TODO: request new remote partition to be created here
				logWarningS(ctx, "remote node is not found, skipping partition import", "remoteNodeID", remotePartition.NodeID, "pvc", volumeCR.Name)
				continue
			}
			transport, localAddress, remoteAddress, found := network.GetTransportAndAddresses(
				nodes[localNodeID].RDMAAddresses, remoteNode.RDMAAddresses,
				nodes[localNodeID].TCPAddresses, remoteNode.TCPAddresses,
			)
			if !found {
				logErrorS(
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
		connectedNodeID := parseRemoteNodeIDFromNQN(mountedPartition.NVMEoFQualifiedName)
		if connectedNodeID == "" {
			continue
		}
		connectedNodeIDs = append(connectedNodeIDs, connectedNodeID)
	}

	// Get partitions to connect
	partitionsToConnect := make([]NVMEoFPartition, 0, len(partitionsForImporting))
	partitionsNamesToConnect := make([]string, 0, len(partitionsForImporting))
	for _, partitionForImporting := range partitionsForImporting {
		if slices.Contains(connectedNodeIDs, partitionForImporting.RemoteNodeID) {
			continue
		}
		partitionsToConnect = append(partitionsToConnect, partitionForImporting)
		partitionsNamesToConnect = append(partitionsNamesToConnect, getNiceNVMEoFPartitionName(partitionForImporting))
	}
	if len(partitionsToConnect) == 0 {
		return nil
	}
	logInfoS(ctx, "partitions to connect", "partitionsToConnect", partitionsNamesToConnect)

	// List connected subsystems
	connectedSubsystems, err := listConnectedSubsystems()
	if err != nil {
		return err
	}

	// Connect partitions
	for _, partitionForImporting := range partitionsToConnect {
		subsystemQualifiedName := fmt.Sprintf("%s:%s:%s:%s", blkid.NVMEoFSubsystemPrefix, partitionForImporting.NVMEoFTransport, partitionForImporting.RemoteNodeID, localNodeID)
		deviceName, found := connectedSubsystems[subsystemQualifiedName]
		if found {
			err = rescanSubsystems(deviceName)
			if err != nil {
				logErrorS(
					ctx,
					err,
					"failed to rescan subsystem",
					"deviceName", deviceName,
				)

				continue
			}
			logInfoS(ctx, "rescanned subsystem", "deviceName", deviceName)

			continue
		}
		nvmePort := nvmeTCPPort
		if partitionForImporting.NVMEoFTransport == network.TransportRDMA {
			nvmePort = nvmeRDMAPort
		}
		commandArgs := []string{
			"nvme", "connect",
			"--trsvcid", nvmePort,
			"--hostnqn", getHostQualifiedName(localNodeID),
			"--traddr", partitionForImporting.RemoteAddress,
			"--transport", partitionForImporting.NVMEoFTransport,
			"--nqn", subsystemQualifiedName,
			// minimal connection timeouts which works for multipath
			"--keep-alive-tmo=1",
			"--fast_io_fail_tmo=1",
			"--ctrl-loss-tmo=3",
			"--reconnect-delay=1",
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
	if len(parts) != 4 { //nolint:mnd // we have 4 parts divided by colon
		return ""
	}

	return parts[2] // source-node-id
}

func getNiceNVMEoFPartitionName(partition NVMEoFPartition) string {
	return partition.PartitionUUID + "@" + partition.RemoteNodeID
}

func getNicePartitionName(partition blkid.DeviceInfo, localNodeID string) string {
	remoteNodeID := parseRemoteNodeIDFromNQN(partition.NVMEoFQualifiedName)
	if remoteNodeID == "" {
		return localNodeID
	}

	return partition.PartitionUUID + "@" + remoteNodeID
}

func listConnectedSubsystems() (map[string]string, error) {
	files, err := os.ReadDir(SysfsClassNVMEPath)
	if err != nil {
		return nil, err
	}

	connectedSubsystems := make(map[string]string, 0)
	for _, file := range files {
		if !file.IsDir() {
			continue
		}
		subsysnqn, err := os.ReadFile(filepath.Join(SysfsClassNVMEPath, file.Name(), "subsysnqn"))
		if err != nil {
			return nil, err
		}
		if !strings.HasPrefix(strings.TrimSpace(string(subsysnqn)), blkid.NVMEoFSubsystemPrefix) {
			continue
		}
		connectedSubsystems[strings.TrimSpace(string(subsysnqn))] = file.Name()
	}

	return connectedSubsystems, nil
}

func rescanSubsystems(deviceName string) error {
	devicePath := filepath.Join(SysfsClassNVMEPath, deviceName, "rescan_controller")
	err := os.WriteFile(devicePath, []byte("1"), 0o600) //nolint:mnd // default permission is --w-------
	if err != nil {
		return err
	}

	return nil
}

func measureControllerLatency(ctx context.Context, deviceName string) (time.Duration, error) {
	ctx, cancel := context.WithTimeout(ctx, 1*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, "nvme", "id-ctrl", filepath.Join("/dev", deviceName), "-o", "json") //nolint:gosec // no user input
	start := time.Now()
	_, err := cmd.CombinedOutput()
	duration := time.Since(start)
	if err != nil {
		return duration, err
	}

	return duration, nil
}
