// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"slices"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/volumeid"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

// volumePrefixLength is the volume-ID prefix length embedded in a partition label.
// "pvc-" (4) + 8 hex + "-" (1) + 4 hex = 17.
const volumePrefixLength = 17

// buildClaims indexes (nodeID, partitionUUID) tuples that are actively
// claimed by some MeshStorVolume CR's status. A status.quarantinedPartitions
// record maps to its volume's name, a status.partitions entry to "".
func buildClaims(volumes []meshstorv1.MeshStorVolume) map[claimKey]string {
	claims := make(map[claimKey]string)
	for _, vol := range volumes {
		records := vol.Status.QuarantinedPartitions
		// Entries are written after records: a partition counted in status.partitions
		// is never erased, even if both lists held it.
		for index, partition := range slices.Concat(records, vol.Status.Partitions) {
			if partition.PartitionUUID == "" {
				continue
			}
			quarantiningVolume := ""
			if index < len(records) {
				quarantiningVolume = vol.Name
			}
			claims[claimKey{nodeID: partition.NodeID, partitionUUID: partition.PartitionUUID}] = quarantiningVolume
		}
	}

	return claims
}

// buildVolumePrefixes returns the 17-byte volume-ID prefix of every
// MeshStorVolume CR present in the cluster.
func buildVolumePrefixes(volumes []meshstorv1.MeshStorVolume) map[string]struct{} {
	prefixes := make(map[string]struct{}, len(volumes))
	for _, vol := range volumes {
		if len(vol.Name) < volumePrefixLength {
			continue
		}
		prefixes[vol.Name[:volumePrefixLength]] = struct{}{}
	}

	return prefixes
}

// localDriveNames returns the device names from the msnd map that
// belong to the given local node, sorted for stable output.
func localDriveNames(devices map[string]meshstorv1.MeshStorNodeDevice, localNodeID string) []string {
	names := make([]string, 0)
	for _, d := range devices {
		if d.Spec.Node != localNodeID {
			continue
		}
		names = append(names, d.Spec.Device)
	}
	slices.Sort(names)

	return names
}

// listMeshstorPartitions enumerates the meshstor partitions on a single
// parent device. It uses the same dependency-walking primitive that
// blkid uses elsewhere in the project.
func listMeshstorPartitions(ctx context.Context, parentName string) []blkid.DeviceInfo {
	deps := blkid.ProcessDependencies(ctx, parentName)
	out := make([]blkid.DeviceInfo, 0, len(deps))
	for _, d := range deps {
		if !volumeid.IsMeshstorPartition(d) {
			continue
		}
		out = append(out, d)
	}

	return out
}
