// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package nodeinfo

import (
	"context"
	"slices"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/pkg/csilog"
)

// farLatencyMargin is how much slower than the fastest candidate a node must be
// to rank behind it. Equal nodes on one LAN already differ by about 150 us.
const farLatencyMargin = 500 * time.Microsecond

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
//nolint:funlen,gocognit // it is just long, not complex
func ScoreNodes(
	ctx context.Context,
	nodes map[string]NodeInfo,
	localNodeID string,
	capacityBytes uint64,
	stripeWidth int,
	sectorSize uint16,
) []NodeScore {
	scores := make([]NodeScore, 0, len(nodes))
	fastestLatency := time.Duration(0)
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

		score.Latency = node.NetworkLatency
		if score.Latency > 0 && (fastestLatency == 0 || score.Latency < fastestLatency) {
			fastestLatency = score.Latency
		}

		scores = append(scores, score)
	}

	// One limit for all nodes, not a comparison of two, keeps the order
	// consistent.
	farLatency := fastestLatency + farLatencyMargin

	// Sort: RDMA first, then the best network path, then most available drives
	slices.SortFunc(scores, func(a, b NodeScore) int {
		// 1. Prefer nodes with RDMA
		if a.HasRDMA != b.HasRDMA {
			if a.HasRDMA {
				return -1
			}

			return 1
		}

		// 2. Prefer near nodes, then far ones, then those whose connects fail
		rankOrder := latencyRank(a.Latency, farLatency) - latencyRank(b.Latency, farLatency)
		if rankOrder != 0 {
			return rankOrder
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

	farNodes := make([]string, 0)
	failingNodes := make([]string, 0)
	for _, score := range scores {
		if score.Latency > farLatency {
			farNodes = append(farNodes, score.NodeID+"="+score.Latency.String())
		}
		if score.Latency < 0 {
			failingNodes = append(failingNodes, score.NodeID)
		}
	}
	if len(farNodes) > 0 {
		csilog.LogInfoS(ctx, "nodes with a slower network path rank behind near nodes of the same transport", "farNodes", farNodes, "fastestLatency", fastestLatency)
	}
	if len(failingNodes) > 0 {
		csilog.LogWarningS(ctx, "nodes whose TCP connects on the storage network fail rank last of the same transport", "failingNodes", failingNodes)
	}

	return scores
}

// latencyRank is 0 for a near node, 1 for a far one and 2 for one whose
// connects fail. A node that is not measured yet, latency 0, counts as near.
func latencyRank(latency time.Duration, farLatency time.Duration) int {
	switch {
	case latency < 0:
		return 2 //nolint:mnd // the rank after near and far
	case latency > farLatency:
		return 1
	default:
		return 0
	}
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

		freeSpaceBytes := device.Status.BiggestUsableFreeSpace.Value()
		if freeSpaceBytes <= 0 {
			notEnoughSpace++

			continue
		}

		var reserve uint64
		if node.RelocationReservePercent > 0 {
			size := device.Spec.Size.Value()
			if size <= 0 {
				notEnoughSpace++

				continue
			}
			reserve = (uint64(node.RelocationReservePercent) * uint64(size)) / 100 //nolint:gosec,mnd // size > 0 checked above; 100 is the percent denominator
		}

		if uint64(freeSpaceBytes) < capacityBytes+reserve {
			notEnoughSpace++

			continue
		}
		placeable++
	}

	return placeable, sectorMismatch, notEnoughSpace
}

// CheckCapacity is the CreateVolume and ControllerExpandVolume preflight for
// the full (new) volume capacity. It requires replicaCount nodes that each have
// stripeWidth drives able to hold a partition (totalCapacityBytes /
// stripeWidth), counted by CountPlaceableDrives without a reserve: the sector
// size and free space rule placement applies, so a volume that cannot be
// placed fails here instead of binding and then stranding at NodeStage.
//
// keepRemoteReserve adds the relocation reserve for the copies NodeStage places
// on remote nodes. NodeStage carves one copy on the owner, the node the pod
// runs on, when the owner has stripeWidth drives with room, and that local copy
// may use the owner's reserve: the reserve is the room kept so a pod that moves
// to a node can carve its local copy there. ScoreNodes places every other copy
// on another node and only on drives that keep their reserve, under the reserve
// each node resolves from its label or the cluster default. So the nodes other
// than ownerNodeID must take replicaCount-1 remote copies when the owner has
// room, and replicaCount when it has none or ownerNodeID is empty (the owner is
// not known). Expansion carves each member's spare on that member's node, so
// ControllerExpandVolume leaves the reserve out.
//
// A refusal is OutOfRange: the external resizer tries again later and takes a
// smaller size at once. After FailedPrecondition it never calls again while a
// pod uses the volume, after ResourceExhausted it ignores the smaller size.
//
//nolint:revive // keepRemoteReserve is a control flag
func CheckCapacity(ctx context.Context, k8sClient *k8s.Client, replicaCount int, stripeWidth int, totalCapacityBytes int64, sectorSize uint16, keepRemoteReserve bool, ownerNodeID string) error {
	partitionSize := uint64(k8s.PartitionSizeBytes(totalCapacityBytes, stripeWidth)) //nolint:gosec // both callers refuse a non-positive capacity first

	nodeDevices, err := k8sClient.ListNodeDevices(ctx)
	if err != nil {
		return status.Errorf(codes.Unavailable, "Failed to list node devices: %v", err)
	}

	// Placement reads a node's reserve from its Node object, so a node without
	// one takes no remote copy.
	reservePercentByNode := make(map[string]uint8)
	if keepRemoteReserve {
		nodes, err := k8sClient.ListNodes(ctx)
		if err != nil {
			return status.Errorf(codes.Unavailable, "Failed to list nodes: %v", err)
		}
		for _, node := range nodes {
			reservePercentByNode[node.GetName()] = resolveRelocationReservePercent(ctx, node.GetAnnotations(), defaultRelocationReservePercent, node.GetName())
		}
	}

	nodesWithSpace := 0
	nodesKeepingReserve := 0
	ownerHasSpace := false
	for nodeName, devices := range groupDevicesByNode(nodeDevices) {
		placeable, _, _ := CountPlaceableDrives(NodeInfo{PreSelectedDevices: devices}, partitionSize, sectorSize)
		if placeable < stripeWidth {
			continue
		}
		nodesWithSpace++

		// ScoreNodes never places a remote copy on the owner.
		if nodeName == ownerNodeID {
			ownerHasSpace = true

			continue
		}
		reservePercent, ok := reservePercentByNode[nodeName]
		if !ok {
			continue
		}
		placeable, _, _ = CountPlaceableDrives(NodeInfo{RelocationReservePercent: reservePercent, PreSelectedDevices: devices}, partitionSize, sectorSize)
		if placeable >= stripeWidth {
			nodesKeepingReserve++
		}
	}
	if nodesWithSpace < replicaCount {
		return status.Errorf(codes.OutOfRange,
			"Not enough nodes with %d bytes free space and sectorSize %d for %d replicas (have %d nodes, need %d)",
			partitionSize, sectorSize, replicaCount, nodesWithSpace, replicaCount)
	}
	remoteCopyCount := 0
	if keepRemoteReserve {
		remoteCopyCount = replicaCount
		if ownerHasSpace {
			remoteCopyCount = replicaCount - 1
		}
	}
	if nodesKeepingReserve < remoteCopyCount {
		return status.Errorf(codes.OutOfRange,
			"Not enough nodes with %d bytes free beyond the relocation reserve and sectorSize %d for %d remote copies off owner node %q (have %d nodes, need %d)",
			partitionSize, sectorSize, remoteCopyCount, ownerNodeID, nodesKeepingReserve, remoteCopyCount)
	}

	return nil
}
