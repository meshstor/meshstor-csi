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
	"github.com/meshstor/meshstor-csi/internal/nodeinfo"
	"github.com/meshstor/meshstor-csi/internal/nvmeof"
	"github.com/meshstor/meshstor-csi/pkg/csilog"
)

func exportPartitions(
	ctx context.Context,
	partitionsForExporting []nvmeof.Partition,
	localNode nodeinfo.NodeInfo,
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

func configureExportPorts(
	ctx context.Context,
	localNode nodeinfo.NodeInfo,
) ([]string, []string, error) {
	existingPortIDsByAddress, maxPortID, err := nvmeof.GetConfiguredPortsMap()
	if err != nil {
		return nil, nil, err
	}
	maxPortID++

	portTCPIDs, maxPortID := configurePortsForTransport(ctx, localNode.TCPAddresses, network.TransportTCP, existingPortIDsByAddress, maxPortID)
	portRDMAIDs, _ := configurePortsForTransport(ctx, localNode.RDMAAddresses, network.TransportRDMA, existingPortIDsByAddress, maxPortID)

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

func configurePortsForTransport(
	ctx context.Context,
	addresses string,
	transport string,
	existingPortIDsByAddress map[string]string,
	nextPortID int,
) ([]string, int) {
	port := nvmeof.PortForTransport(transport)
	portIDs := make([]string, 0, strings.Count(addresses, ","))
	for localAddress := range strings.SplitSeq(addresses, ",") {
		if strings.Contains(localAddress, "/") {
			localAddress = strings.Split(localAddress, "/")[0]
		}
		if localAddress == "" {
			continue
		}
		addressKey := localAddress + ":" + port
		if existingPortIDsByAddress[addressKey] != "" {
			portIDs = append(portIDs, existingPortIDsByAddress[addressKey])
			delete(existingPortIDsByAddress, addressKey)

			continue
		}
		changed, err := nvmeof.EnsurePortConfigured(strconv.Itoa(nextPortID), localAddress, transport)
		if err != nil {
			csilog.LogErrorS(ctx, err, "failed to configure address", "transport", transport, "localAddress", localAddress, "addresses", addresses)
			continue
		}
		if changed {
			csilog.LogInfoS(ctx, "configured port", "nvmeTransport", transport, "localAddress", localAddress, "portID", strconv.Itoa(nextPortID))
		}
		portIDs = append(portIDs, strconv.Itoa(nextPortID))
		nextPortID++
	}

	return portIDs, nextPortID
}
