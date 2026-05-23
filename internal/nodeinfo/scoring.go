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

		if !HasRelocationReserve(ctx, node, sectorSize) {
			continue
		}

		// Count drives with sufficient free space.
		// For remote nodes we use PreSelectedDevices and their BiggestUsableFreeSpace
		// from the MeshStorNodeDevice status to avoid probing remote disks.
		drivesWithSpace, sectorMismatch := countDrivesWithCapacity(node, capacityBytes, sectorSize)
		score.DrivesWithSpace = drivesWithSpace
		score.HasEnoughSpace = drivesWithSpace >= stripeWidth

		if !score.HasEnoughSpace {
			csilog.LogWarningS(ctx, "node does not have enough drives with sufficient space",
				"nodeID", nodeID,
				"drivesWithSpace", drivesWithSpace,
				"stripeWidth", stripeWidth,
				"sectorSize", sectorSize,
				"drivesExcludedForSectorSize", sectorMismatch,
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

// countDrivesWithCapacity counts the pre-selected drives on a node that have
// enough free space for the requested volume capacity AND a matching sector
// size (see blkid.SectorSizeMatches — a 0 on either side is treated as
// unconstrained/unknown and matches). It also returns how many otherwise-
// spacious drives were excluded solely for a sector-size mismatch, so callers
// can log a distinct, actionable reason instead of a generic capacity shortfall.
func countDrivesWithCapacity(node NodeInfo, capacityBytes uint64, sectorSize uint16) (int, int) {
	withSpace := 0
	sectorMismatch := 0
	for _, device := range node.PreSelectedDevices {
		freeSpaceBytes, err := k8s.ParseHumanReadableSize(device.Status.BiggestUsableFreeSpace)
		if err != nil || freeSpaceBytes <= 0 || uint64(freeSpaceBytes) < capacityBytes {
			continue
		}
		if !blkid.SectorSizeMatches(sectorSize, device.Spec.SectorSize) {
			sectorMismatch++

			continue
		}
		withSpace++
	}

	return withSpace, sectorMismatch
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

// HasRelocationReserve reports whether the node still satisfies its
// relocation-reserve threshold for drives this volume can actually use. The
// check is PER-DRIVE against each drive's OWN size: a drive fails the gate if
// its BiggestUsableFreeSpace falls below
//
//	T = (P * drive.Spec.Size) / 100
//
// where P is RelocationReservePercent. Using each drive's own size (not the
// node average) keeps a small drive from being held to a reserve sized for a
// larger sibling — otherwise a node with one big and several small drives is
// wrongly excluded.
//
// Only drives whose sector size matches the volume's are considered (see
// blkid.SectorSizeMatches): a wrong-sector-size drive the volume can never use
// must not gate the node. A 0 sectorSize (unconstrained/legacy volume) matches
// every drive.
//
// Unparseable Spec.Size or BiggestUsableFreeSpace fails the gate (we err on the
// strict side). P == 0 disables the gate; a node with no considered drive
// returns true and lets the next filter (countDrivesWithCapacity) exclude it.
// On a breach the function emits a structured warning naming the failing drive.
func HasRelocationReserve(ctx context.Context, node NodeInfo, sectorSize uint16) bool {
	if node.RelocationReservePercent == 0 {
		return true
	}

	for _, drive := range node.PreSelectedDevices {
		if !blkid.SectorSizeMatches(sectorSize, drive.Spec.SectorSize) {
			continue
		}

		size, err := k8s.ParseHumanReadableSize(drive.Spec.Size)
		if err != nil || size <= 0 {
			csilog.LogWarningS(ctx, "node lacks relocation reserve, skipping",
				"nodeID", node.NodeID,
				"reservePercent", node.RelocationReservePercent,
				"reason", "unparseable drive size",
				"failingDrive", drive.Spec.Device,
				"driveSize", drive.Spec.Size,
			)

			return false
		}

		// Per-drive reserve: each usable drive must keep P% of its OWN size free.
		trigger := (int64(node.RelocationReservePercent) * size) / 100 //nolint:mnd // 100 is the percent denominator

		freeSpace, err := k8s.ParseHumanReadableSize(drive.Status.BiggestUsableFreeSpace)
		if err != nil {
			csilog.LogWarningS(ctx, "node lacks relocation reserve, skipping",
				"nodeID", node.NodeID,
				"reservePercent", node.RelocationReservePercent,
				"reason", "unparseable free space",
				"failingDrive", drive.Spec.Device,
				"freeSpaceRaw", drive.Status.BiggestUsableFreeSpace,
			)

			return false
		}
		if freeSpace < trigger {
			csilog.LogWarningS(ctx, "node lacks relocation reserve, skipping",
				"nodeID", node.NodeID,
				"reservePercent", node.RelocationReservePercent,
				"trigger", trigger,
				"failingDrive", drive.Spec.Device,
				"driveSize", size,
				"freeBytes", freeSpace,
			)

			return false
		}
	}

	return true
}
