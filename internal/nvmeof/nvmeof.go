// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package nvmeof

import (
	"fmt"
	"slices"
	"strings"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

const (
	// TCPPort is the default NVMe-oF TCP port.
	TCPPort = "4420"

	// RDMAPort is the default NVMe-oF RDMA port.
	RDMAPort = "4421"

	// ConfigDirectoryPermission is the permission for NVMe target config directories.
	ConfigDirectoryPermission = 0o755

	// ConfigFilePermission is the permission for NVMe target config files.
	ConfigFilePermission = 0o644
)

// TargetRootPath is the sysfs path for NVMe target configuration.
//
//nolint:gochecknoglobals // make path configurable for testing
var TargetRootPath = "/sys/kernel/config/nvmet"

// SysfsClassNVMEPath is the sysfs path for NVMe devices.
//
//nolint:gochecknoglobals // make path configurable for testing
var SysfsClassNVMEPath = "/sys/class/nvme"

// Partition represents an NVMe-oF partition for import/export.
type Partition struct {
	NVMEoFNamespaceID uint16 `json:"nvmeofNamespaceID"` //nolint:tagliatelle // NVME tools consistently uses "nsid" as field name
	PartitionUUID     string `json:"partitionUUID"`     //nolint:tagliatelle // Kubernetes core API consistently preserves "UUID" as uppercase at the end of field names
	RemoteNodeID      string `json:"remoteNodeID"`      //nolint:tagliatelle // Kubernetes core API consistently preserves "ID" as uppercase at the end of field names
	RemoteAddress     string `json:"remoteAddress"`
	LocalAddress      string `json:"localAddress"`
	NVMEoFTransport   string `json:"nvmeofTransport"`
}

// GetPartitionsFromVolumeCR extracts local partition UUID and remote partitions from volume CR partitions.
func GetPartitionsFromVolumeCR(partitions []meshstorv1.MeshStorVolumePartition, nvmeofNamespaceID uint16, nodeID string, mountableStates []string) (string, []Partition) {
	var localPartitionUUID string
	var remotePartitions []Partition
	for _, partition := range partitions {
		if partition.NodeID == nodeID {
			localPartitionUUID = partition.PartitionUUID
		} else if slices.Contains(mountableStates, partition.State) {
			remotePartitions = append(remotePartitions, Partition{
				RemoteNodeID:      partition.NodeID,
				PartitionUUID:     partition.PartitionUUID,
				NVMEoFNamespaceID: nvmeofNamespaceID,
			})
		}
	}

	return localPartitionUUID, remotePartitions
}

// HostQualifiedName returns the NVMe host qualified name for a node.
func HostQualifiedName(nodeID string) string {
	if nodeID == "" {
		return ""
	}

	return fmt.Sprintf("%s:%s", blkid.NVMEoFSubsystemPrefix, nodeID)
}

// SubsystemQualifiedName returns the NVMe subsystem qualified name for a
// transport between two nodes.
func SubsystemQualifiedName(transport, sourceNodeID, targetNodeID string) string {
	return fmt.Sprintf("%s:%s:%s:%s", blkid.NVMEoFSubsystemPrefix, transport, sourceNodeID, targetNodeID)
}

// ParseRemoteNodeIDFromNQN extracts the source node ID from an NVMe qualified
// name of the form "nqn.2025-12.io.meshstor:transport:source-node:target-node".
func ParseRemoteNodeIDFromNQN(nqn string) string {
	parts := strings.Split(nqn, ":")
	// nqn.2025-12.io.meshstor:tcp:source-node-id:target-node-id
	if len(parts) != 4 { //nolint:mnd // we have 4 parts divided by colon
		return ""
	}

	return parts[2] // source-node-id
}

// NicePartitionName returns a human-readable name for a partition device,
// formatted as "partitionUUID@remoteNodeID" or just the localNodeID.
func NicePartitionName(partition blkid.DeviceInfo, localNodeID string) string {
	remoteNodeID := ParseRemoteNodeIDFromNQN(partition.NVMEoFQualifiedName)
	if remoteNodeID == "" {
		return localNodeID
	}

	return partition.PartitionUUID + "@" + remoteNodeID
}

// NiceNVMEoFPartitionName returns a human-readable name for an NVMEoF partition.
func NiceNVMEoFPartitionName(partition Partition) string {
	return partition.PartitionUUID + "@" + partition.RemoteNodeID
}

// PortForTransport returns the NVMe-oF port number for the given transport.
func PortForTransport(transport string) string {
	if transport == "rdma" {
		return RDMAPort
	}

	return TCPPort
}
