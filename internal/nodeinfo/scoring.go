// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package nodeinfo

import (
	"context"
	"slices"
	"time"

	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/network"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/pkg/csilog"
)

// NodeScore holds a node's suitability score for volume partition placement.
type NodeScore struct {
	NodeID          string
	HasEnoughSpace  bool
	DrivesWithSpace int
	StripeWidth     int
	HasRDMA         bool
	Latency         time.Duration
}

// ScoreNodes evaluates remote nodes for volume partition placement and returns
// them sorted by preference (best first). Nodes that do not meet the minimum
// requirements (enough drives with enough capacity) are filtered out.
//
//nolint:funlen // it is just long, not complex
func ScoreNodes(
	ctx context.Context,
	nodes map[string]NodeInfo,
	localNodeID string,
	capacityBytes uint64,
	stripeWidth int,
	sectorSize uint16,
) []NodeScore {
	scores := make([]NodeScore, 0, len(nodes))
	for nodeID, node := range nodes {
		if nodeID == localNodeID {
			continue
		}

		score := NodeScore{
			NodeID:      nodeID,
			StripeWidth: stripeWidth,
		}

		// Check RDMA reachability - prefer RDMA-capable nodes
		score.HasRDMA = node.IsRDMAReachable

		// Node must be Ready, schedulable, and reachable via at least one transport.
		// CanHostNewPartitions encapsulates all three so a cordoned or unhealthy
		// node can never be picked as a placement target for new partitions.
		if !node.CanHostNewPartitions() {
			csilog.LogWarningS(ctx, "node cannot host new partitions, skipping",
				"nodeID", nodeID,
				"ready", node.Ready,
				"unschedulable", node.Unschedulable,
				"tcpReachable", node.IsTCPReachable,
				"rdmaReachable", node.IsRDMAReachable,
			)

			continue
		}

		// Count drives that can host a new partition while preserving the node's
		// relocation reserve. For remote nodes we use PreSelectedDevices and their
		// BiggestUsableFreeSpace from the MeshStorNodeDevice status to avoid probing
		// remote disks.
		placeable, sectorMismatch, notEnoughSpace := CountPlaceableDrives(node, capacityBytes, sectorSize)
		score.DrivesWithSpace = placeable
		score.HasEnoughSpace = placeable >= stripeWidth

		if !score.HasEnoughSpace {
			csilog.LogWarningS(ctx, "node has too few placeable drives",
				"nodeID", nodeID,
				"placeable", placeable,
				"stripeWidth", stripeWidth,
				"sectorSize", sectorSize,
				"drivesExcludedForSectorSize", sectorMismatch,
				"drivesShortOnSpaceOrReserve", notEnoughSpace,
			)

			continue
		}

		// Estimate latency based on transport
		score.Latency = estimateLatency(node)

		scores = append(scores, score)
	}

	// Sort: RDMA first, then lowest latency, then most available drives
	slices.SortFunc(scores, func(a, b NodeScore) int {
		// 1. Prefer nodes with RDMA
		if a.HasRDMA != b.HasRDMA {
			if a.HasRDMA {
				return -1
			}

			return 1
		}

		// 2. Prefer lower latency
		if a.Latency != b.Latency {
			if a.Latency < b.Latency {
				return -1
			}

			return 1
		}

		// 3. Prefer nodes with more available drives (more headroom)
		if a.DrivesWithSpace != b.DrivesWithSpace {
			if a.DrivesWithSpace > b.DrivesWithSpace {
				return -1
			}

			return 1
		}

		// 4. Stable sort by node ID
		if a.NodeID < b.NodeID {
			return -1
		}
		if a.NodeID > b.NodeID {
			return 1
		}

		return 0
	})

	return scores
}

// RankedNodeIDs returns the node IDs from scored nodes in preference order.
func RankedNodeIDs(scores []NodeScore) []string {
	nodeIDs := make([]string, 0, len(scores))
	for _, score := range scores {
		nodeIDs = append(nodeIDs, score.NodeID)
	}

	return nodeIDs
}

// CountPlaceableDrives counts the pre-selected drives that can host a new
// partition of capacityBytes while preserving the node's relocation reserve,
// and tallies why the rest were excluded. A drive is placeable iff its sector
// size matches the volume (blkid.SectorSizeMatches) AND its free space covers
// the volume PLUS the per-drive reserve:
//
//	free >= capacityBytes + (P * drive.Spec.Size) / 100
//
// where P is node.RelocationReservePercent. P == 0 drops the reserve term,
// degrading the gate to free >= capacityBytes. Using each drive's own size
// (not the node average) keeps a small drive from being held to a reserve sized
// for a larger sibling, and the +capacityBytes term guarantees the reserve
// still holds after this placement consumes capacity.
//
// A drive whose sector size mismatches the volume's is counted under
// sectorMismatch (a 0 on either side is unconstrained and matches). A matching
// drive that lacks the free space — including one with an unparseable status,
// or an unparseable Spec.Size when P > 0 — is counted under notEnoughSpace and
// excluded individually, never vetoing the whole node.
//
// Returns (placeable, sectorMismatch, notEnoughSpace).
func CountPlaceableDrives(node NodeInfo, capacityBytes uint64, sectorSize uint16) (int, int, int) {
	placeable := 0
	sectorMismatch := 0
	notEnoughSpace := 0

	for _, device := range node.PreSelectedDevices {
		if !blkid.SectorSizeMatches(sectorSize, device.Spec.SectorSize) {
			sectorMismatch++

			continue
		}

		freeSpaceBytes, err := k8s.ParseHumanReadableSize(device.Status.BiggestUsableFreeSpace)
		if err != nil || freeSpaceBytes <= 0 {
			notEnoughSpace++

			continue
		}

		var reserve uint64
		if node.RelocationReservePercent > 0 {
			size, sizeErr := k8s.ParseHumanReadableSize(device.Spec.Size)
			if sizeErr != nil || size <= 0 {
				notEnoughSpace++

				continue
			}
			reserve = (uint64(node.RelocationReservePercent) * uint64(size)) / 100 //nolint:mnd // 100 is the percent denominator
		}

		if uint64(freeSpaceBytes) < capacityBytes+reserve {
			notEnoughSpace++

			continue
		}
		placeable++
	}

	return placeable, sectorMismatch, notEnoughSpace
}

// estimateLatency returns estimated latency for a node based on its transport.
// RDMA nodes get a lower estimated latency than TCP-only nodes.
// When actual latency measurements are available via GetNetworkLatency(),
// those are preferred.
func estimateLatency(node NodeInfo) time.Duration {
	measuredLatency := node.GetNetworkLatency()
	if measuredLatency > 0 {
		return time.Duration(measuredLatency * float64(time.Second))
	}

	// Heuristic: RDMA is typically sub-millisecond, TCP is higher
	if node.IsRDMAReachable {
		return network.EstimatedRDMALatency
	}

	return network.EstimatedTCPLatency
}
