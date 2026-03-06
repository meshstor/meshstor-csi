// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package csidriver

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/meshstor/meshstor-csi/internal/network"
	"github.com/meshstor/meshstor-csi/internal/nvmeof"
	"github.com/meshstor/meshstor-csi/pkg/csilog"
)

func exportPartitions(
	ctx context.Context,
	partitionsForExporting []nvmeof.Partition,
	localNode NodeInfo,
) error {
	portTCPIDs, portRDMAIDs, err := configureExportPorts(ctx, localNode)
	if err != nil {
		return err
	}

	namespacePaths := make([]string, 0, len(partitionsForExporting))
	for _, partition := range partitionsForExporting {
		portIDs := portTCPIDs
		if partition.NVMEoFTransport == network.TransportRDMA {
			portIDs = portRDMAIDs
		}
		namespacePath, changed, err := nvmeof.ConfigurePartitionExport(partition, portIDs, localNode.NodeID)
		if err != nil {
			return err
		}
		if changed {
			csilog.LogInfoS(ctx, "exported partition", "partitionUUID", partition.PartitionUUID, "remoteNodeID", partition.RemoteNodeID, "transport", partition.NVMEoFTransport)
		}
		namespacePaths = append(namespacePaths, namespacePath)
	}

	filesForDeletion, _ := filepath.Glob(filepath.Join(nvmeof.TargetRootPath, "subsystems", "*", "namespaces", "*"))
	for _, namespacePath := range filesForDeletion {
		if !slices.Contains(namespacePaths, namespacePath) {
			err := os.RemoveAll(namespacePath)
			if err != nil {
				return err
			}
			csilog.LogInfoS(ctx, "deleted nvmeof subsystem namespace", "namespacePath", namespacePath)
		}
	}

	return nil
}

//nolint:funlen // it is long, but still readable
func configureExportPorts(
	ctx context.Context,
	localNode NodeInfo,
) ([]string, []string, error) {
	localTCPAddresses := localNode.TCPAddresses
	localRDMAAddresses := localNode.RDMAAddresses
	existingPortIDsByAddress, maxPortID, err := nvmeof.GetConfiguredPortsMap()
	if err != nil {
		return nil, nil, err
	}
	maxPortID++

	portTCPIDs := make([]string, 0, strings.Count(localTCPAddresses, ","))
	for localAddress := range strings.SplitSeq(localTCPAddresses, ",") {
		if strings.Contains(localAddress, "/") {
			localAddress = strings.Split(localAddress, "/")[0]
		}
		if localAddress == "" {
			continue
		}
		if existingPortIDsByAddress[localAddress+":"+nvmeof.TCPPort] != "" {
			portTCPIDs = append(portTCPIDs, existingPortIDsByAddress[localAddress+":"+nvmeof.TCPPort])
			delete(existingPortIDsByAddress, localAddress+":"+nvmeof.TCPPort)

			continue
		}
		changed, err := nvmeof.EnsurePortConfigured(strconv.Itoa(maxPortID), localAddress, network.TransportTCP)
		if err != nil {
			csilog.LogErrorS(ctx, err, "failed to configure TCP address", "localAddress", localAddress, "localTCPAddresses", localTCPAddresses)
			continue
		}
		if changed {
			csilog.LogInfoS(ctx, "configured port", "nvmeTransport", network.TransportTCP, "localAddress", localAddress, "portID", strconv.Itoa(maxPortID))
		}
		portTCPIDs = append(portTCPIDs, strconv.Itoa(maxPortID))
		maxPortID++
	}

	portRDMAIDs := make([]string, 0, strings.Count(localRDMAAddresses, ","))
	for localAddress := range strings.SplitSeq(localRDMAAddresses, ",") {
		if strings.Contains(localAddress, "/") {
			localAddress = strings.Split(localAddress, "/")[0]
		}
		if localAddress == "" {
			continue
		}
		if existingPortIDsByAddress[localAddress+":"+nvmeof.RDMAPort] != "" {
			portRDMAIDs = append(portRDMAIDs, existingPortIDsByAddress[localAddress+":"+nvmeof.RDMAPort])
			delete(existingPortIDsByAddress, localAddress+":"+nvmeof.RDMAPort)

			continue
		}
		changed, err := nvmeof.EnsurePortConfigured(strconv.Itoa(maxPortID), localAddress, network.TransportRDMA)
		if err != nil {
			csilog.LogErrorS(ctx, err, "failed to configure RDMA address", "localAddress", localAddress, "localRDMAAddresses", localRDMAAddresses)
			continue
		}
		if changed {
			csilog.LogInfoS(ctx, "configured port", "nvmeTransport", network.TransportRDMA, "localAddress", localAddress, "portID", strconv.Itoa(maxPortID))
		}
		portRDMAIDs = append(portRDMAIDs, strconv.Itoa(maxPortID))
		maxPortID++
	}

	for address := range existingPortIDsByAddress {
		portID := existingPortIDsByAddress[address]
		err := os.RemoveAll(filepath.Join(nvmeof.TargetRootPath, "ports", portID))
		if err != nil {
			return nil, nil, err
		}
		csilog.LogInfoS(ctx, "deleted nvmeof port", "portID", portID)
	}

	return portTCPIDs, portRDMAIDs, nil
}
