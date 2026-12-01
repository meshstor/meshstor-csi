// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"github.com/meshstor/meshstor-csi/internal/volumeid"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

// bucket is the classification of a single meshstor partition.
type bucket int

const (
	bucketClaimed bucket = iota
	bucketStale
	bucketUnknown
	bucketMalformed
	bucketSplitBrain
)

func (b bucket) String() string {
	switch b {
	case bucketClaimed:
		return "claimed"
	case bucketStale:
		return "stale"
	case bucketUnknown:
		return "unknown"
	case bucketMalformed:
		return "malformed"
	case bucketSplitBrain:
		return "split-brain"
	}

	return "invalid"
}

// claimKey identifies a partition slot in a MeshStorVolume CR's status.
type claimKey struct {
	nodeID        string
	partitionUUID string
}

// classification is the result of inspecting one partition.
type classification struct {
	bucket bucket
	reason string
}

// classify decides which bucket a partition falls into.
//
// The partition must already have been confirmed as a meshstor partition
// by the caller (via volumeid.IsMeshstorPartition). The classifier is
// pure: it does not read sysfs or call kube. The force flag is not
// consulted here; see shouldRetire.
func classify(
	partition blkid.DeviceInfo,
	localNodeID string,
	claims map[claimKey]string,
	volumeIDPrefixes map[string]struct{},
	_ bool,
) classification {
	key := claimKey{nodeID: localNodeID, partitionUUID: partition.PartitionUUID}
	quarantiningVolume, claimed := claims[key]
	if quarantiningVolume != "" {
		return classification{bucket: bucketSplitBrain, reason: "in MeshStorVolume status.quarantinedPartitions"}
	}
	if claimed {
		return classification{bucket: bucketClaimed, reason: "in MeshStorVolume status.partitions"}
	}

	prefix, ok := volumeid.ParseLabelVolumePrefix(partition.PartitionLabel)
	if !ok {
		return classification{bucket: bucketMalformed, reason: "label does not parse as meshstor-NNNN-pvc-..."}
	}

	if _, ok := volumeIDPrefixes[prefix]; ok {
		return classification{bucket: bucketStale, reason: "MeshStorVolume CR exists but does not claim (this node, this UUID)"}
	}

	return classification{bucket: bucketUnknown, reason: "no MeshStorVolume CR matches the label's volume prefix"}
}

// shouldRetire reports whether the planner should retire a partition in
// the given bucket under the given mode.
func shouldRetire(b bucket, force bool) bool {
	switch b {
	case bucketClaimed:
		return false
	case bucketUnknown, bucketMalformed:
		return true
	case bucketStale, bucketSplitBrain:
		return force
	}

	return false
}
