// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/network"
	"github.com/meshstor/meshstor-csi/internal/nodeinfo"
	"github.com/meshstor/meshstor-csi/internal/nvmeof"
	"github.com/meshstor/meshstor-csi/internal/volumelock"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/pkg/csilog"
)

// UnexportLocalPartitions drops every nvmet namespace that still exports one
// of this node's partitions of a volume it is about to assemble. The owner's
// own partitions never belong in the export set, but ExportPartitions drops
// them only on the next Probe tick, unordered against the assemble; a previous
// owner that still has one open over NVMe-oF would write into a member of the
// new array. nvmet drains in-flight commands before the removal returns, so
// once this returns the previous owner cannot write another byte.
func UnexportLocalPartitions(ctx context.Context, localPartitions []blkid.DeviceInfo, localNodeID string) error {
	for _, partition := range localPartitions {
		removed, err := nvmeof.RemoveNamespaceByPartitionUUID(partition.PartitionUUID)
		if err != nil {
			return fmt.Errorf("unexport local partition %s: %w", nvmeof.NicePartitionName(partition, localNodeID), err)
		}
		if removed {
			csilog.LogInfoS(ctx, "unexported local partition before assembly", "partition", nvmeof.NicePartitionName(partition, localNodeID))
		}
	}

	return nil
}

//nolint:funlen,gocognit // one linear pass: re-key, configure the desired exports, then prune, each gated by the frozen set
func ExportPartitions(
	ctx context.Context,
	partitionsForExporting []nvmeof.Partition,
	localNode nodeinfo.NodeInfo,
	volumeCRs []meshstorv1.MeshStorVolume,
	volumeLock *volumelock.Map,
	keys nvmeof.AuthenticationKeys,
) error {
	partitionToVolume := make(map[string]string)
	for _, cr := range volumeCRs {
		for _, p := range cr.Status.Partitions {
			if p.PartitionUUID != "" {
				partitionToVolume[p.PartitionUUID] = cr.Name
			}
		}
	}
	frozen := make(map[string]bool)
	passErrors := make([]error, 0)

	// A re-key failure is logged, not returned, so a failing idle entry does
	// not stop the exports to other importers. An entry of a partition being
	// exported fails again inside ConfigurePartitionExport, below.
	if keys != (nvmeof.AuthenticationKeys{}) {
		rekeyedCount, err := nvmeof.RekeyHostEntries(keys)
		if err != nil {
			csilog.LogErrorS(ctx, err, "failed to re-key some NVMe-oF host entries")
		}
		if rekeyedCount > 0 {
			csilog.LogInfoS(ctx, "re-keyed NVMe-oF host entries", "count", rekeyedCount)
		}
	}

	// Namespaces need no port: on a failed port setup the exports and the
	// prune still run, and a subsystem gets its port link on a later pass.
	portTCPIDs, portRDMAIDs, err := ConfigureExportPorts(ctx, localNode)
	if err != nil {
		passErrors = append(passErrors, err)
	}

	// The nvmet subsystems that export each partition now.
	exportingSubsystems := make(map[string][]string)
	existingPaths, _ := filepath.Glob(filepath.Join(nvmeof.TargetRootPath, "subsystems", "*", "namespaces", "*"))
	for _, namespacePath := range existingPaths {
		_, partitionUUID := enrichContextFromNamespacePath(ctx, namespacePath, partitionToVolume)
		subsystem := filepath.Base(filepath.Dir(filepath.Dir(namespacePath)))
		exportingSubsystems[partitionUUID] = append(exportingSubsystems[partitionUUID], subsystem)
	}

	namespacePaths := make([]string, 0, len(partitionsForExporting))
	for _, partition := range partitionsForExporting {
		volumeName := partitionToVolume[partition.PartitionUUID]
		volCtx := csilog.ContextEnrichPVC(ctx, volumeName)
		if volumeLock.IsLocked(volumeName) {
			frozen[volumeName] = true
			csilog.LogInfoS(volCtx, "export frozen while a CSI call holds the volume", "partition", partition.PartitionUUID+"@"+localNode.NodeID)

			continue
		}
		// This node may have taken the volume over since the pass's scan: its md
		// array then holds the partition, and an export would put the partition
		// in two md arrays at once. Without the link no new export can start.
		devicePath, err := filepath.EvalSymlinks(filepath.Join("/dev/disk/by-partuuid", partition.PartitionUUID))
		if err == nil {
			holders := blkid.GetDeviceHolders(devicePath, true)
			if len(holders) > 0 {
				csilog.LogWarningS(volCtx, "not exporting partition: a local device holds it",
					"partition", partition.PartitionUUID+"@"+localNode.NodeID, "holders", holders)

				continue
			}
		}
		// Without keys no host entry can be keyed, so nothing new is exported;
		// keeping the namespace in the desired set stops the prune below from
		// removing an export that already serves its importer.
		if keys == (nvmeof.AuthenticationKeys{}) {
			namespacePaths = append(namespacePaths, nvmeof.PartitionNamespacePath(partition, localNode.NodeID))

			continue
		}
		// A former owner may still write through its export, so the owner gets
		// the partition only once that export is gone: the prune below removes
		// it, and the next pass exports the partition.
		if slices.ContainsFunc(exportingSubsystems[partition.PartitionUUID], func(subsystem string) bool {
			return !strings.HasSuffix(subsystem, ":"+partition.RemoteNodeID)
		}) {
			csilog.LogInfoS(volCtx, "not exporting partition yet: it is still exported to another node",
				"partition", partition.PartitionUUID+"@"+localNode.NodeID, "owner", partition.RemoteNodeID)
			namespacePaths = append(namespacePaths, nvmeof.PartitionNamespacePath(partition, localNode.NodeID))

			continue
		}
		portIDs := portTCPIDs
		if partition.NVMEoFTransport == network.TransportRDMA {
			portIDs = portRDMAIDs
		}
		namespacePath, changed, err := nvmeof.ConfigurePartitionExport(partition, portIDs, localNode.NodeID, keys)
		if err != nil {
			// The partition's existing export may still serve the owner, and
			// the other partitions and the prune must not wait for this one.
			passErrors = append(passErrors, fmt.Errorf("export partition %s: %w", partition.PartitionUUID+"@"+localNode.NodeID, err))
			namespacePaths = append(namespacePaths, nvmeof.PartitionNamespacePath(partition, localNode.NodeID))

			continue
		}
		if changed {
			csilog.LogInfoS(volCtx, "exported partition", "partition", partition.PartitionUUID+"@"+localNode.NodeID, "transport", partition.NVMEoFTransport)
		}
		namespacePaths = append(namespacePaths, namespacePath)
		// A pass cut between a grow and its announcement leaves the owner at the
		// old size, so every pass announces; nvmet is silent on an unchanged size.
		err = nvmeof.RevalidatePartitionExportSize(partition, localNode.NodeID)
		if err != nil {
			passErrors = append(passErrors, fmt.Errorf("announce the size of partition %s: %w", partition.PartitionUUID+"@"+localNode.NodeID, err))
		}
	}

	filesForDeletion, _ := filepath.Glob(filepath.Join(nvmeof.TargetRootPath, "subsystems", "*", "namespaces", "*"))
	for _, namespacePath := range filesForDeletion {
		if slices.Contains(namespacePaths, namespacePath) {
			continue
		}
		volCtx, partitionUUID := enrichContextFromNamespacePath(ctx, namespacePath, partitionToVolume)
		volumeName := partitionToVolume[partitionUUID]
		if frozen[volumeName] || volumeLock.IsLocked(volumeName) {
			csilog.LogInfoS(volCtx, "unexport frozen while a CSI call holds the volume", "partition", partitionUUID+"@"+localNode.NodeID)

			continue
		}
		err := os.RemoveAll(namespacePath)
		if err != nil {
			passErrors = append(passErrors, err)

			continue
		}
		csilog.LogInfoS(volCtx, "unexported partition", "partition", partitionUUID+"@"+localNode.NodeID)
	}

	return errors.Join(passErrors...)
}

// enrichContextFromNamespacePath reads the device_path from a namespace config
// directory, extracts the partition UUID, and enriches the context with the
// corresponding volume name. Returns the original context and empty UUID on
// any failure.
func enrichContextFromNamespacePath(ctx context.Context, namespacePath string, partitionToVolume map[string]string) (context.Context, string) {
	devicePath, err := nvmeof.ReadConfigValue(filepath.Join(namespacePath, "device_path"))
	if err != nil {
		return ctx, ""
	}
	partitionUUID := filepath.Base(devicePath)
	volCtx := csilog.ContextEnrichPVC(ctx, partitionToVolume[partitionUUID])

	return volCtx, partitionUUID
}

func ConfigureExportPorts(
	ctx context.Context,
	localNode nodeinfo.NodeInfo,
) ([]string, []string, error) {
	existingPortIDsByAddress, maxPortID, err := nvmeof.GetConfiguredPortsMap()
	if err != nil {
		return nil, nil, err
	}
	maxPortID++

	portTCPIDs, maxPortID := ConfigurePortsForTransport(ctx, localNode.TCPAddresses, network.TransportTCP, existingPortIDsByAddress, maxPortID)
	portRDMAIDs, _ := ConfigurePortsForTransport(ctx, localNode.RDMAAddresses, network.TransportRDMA, existingPortIDsByAddress, maxPortID)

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

func ConfigurePortsForTransport(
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
