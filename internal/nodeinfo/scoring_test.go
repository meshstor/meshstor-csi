// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package nodeinfo_test

import (
	"context"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/nodeinfo"
)

// mustQuantity parses a human-readable size, treating "" as the zero
// Quantity (resource.MustParse panics on an empty string).
func mustQuantity(s string) resource.Quantity {
	if s == "" {
		return resource.Quantity{}
	}

	return resource.MustParse(s)
}

//nolint:funlen,gocognit // test function with many cases
func TestScoreNodes(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	nodes := map[string]nodeinfo.NodeInfo{
		"local-node": {
			NodeID:          "local-node",
			IsLocal:         true,
			IsTCPReachable:  true,
			IsRDMAReachable: true,
		},
		"rdma-node": {
			NodeID:          "rdma-node",
			Ready:           true,
			IsTCPReachable:  true,
			IsRDMAReachable: true,
			PreSelectedDevices: []meshstorv1.MeshStorNodeDevice{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "rdma-node-nvme0n1"},
					Spec:       meshstorv1.MeshStorNodeDeviceSpec{Device: "nvme0n1", Node: "rdma-node"},
					Status:     meshstorv1.MeshStorNodeDeviceStatus{BiggestUsableFreeSpace: resource.MustParse("10Gi")},
				},
				{
					ObjectMeta: metav1.ObjectMeta{Name: "rdma-node-nvme1n1"},
					Spec:       meshstorv1.MeshStorNodeDeviceSpec{Device: "nvme1n1", Node: "rdma-node"},
					Status:     meshstorv1.MeshStorNodeDeviceStatus{BiggestUsableFreeSpace: resource.MustParse("10Gi")},
				},
			},
		},
		"tcp-node": {
			NodeID:          "tcp-node",
			Ready:           true,
			IsTCPReachable:  true,
			IsRDMAReachable: false,
			PreSelectedDevices: []meshstorv1.MeshStorNodeDevice{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "tcp-node-nvme0n1"},
					Spec:       meshstorv1.MeshStorNodeDeviceSpec{Device: "nvme0n1", Node: "tcp-node"},
					Status:     meshstorv1.MeshStorNodeDeviceStatus{BiggestUsableFreeSpace: resource.MustParse("10Gi")},
				},
			},
		},
		"small-node": {
			NodeID:          "small-node",
			Ready:           true,
			IsTCPReachable:  true,
			IsRDMAReachable: false,
			PreSelectedDevices: []meshstorv1.MeshStorNodeDevice{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "small-node-nvme0n1"},
					Spec:       meshstorv1.MeshStorNodeDeviceSpec{Device: "nvme0n1", Node: "small-node"},
					Status:     meshstorv1.MeshStorNodeDeviceStatus{BiggestUsableFreeSpace: resource.MustParse("100Mi")},
				},
			},
		},
		"unreachable-node": {
			NodeID:          "unreachable-node",
			Ready:           true,
			IsTCPReachable:  false,
			IsRDMAReachable: false,
		},
		"cordoned-node": {
			NodeID:          "cordoned-node",
			Ready:           true,
			Unschedulable:   true,
			IsTCPReachable:  true,
			IsRDMAReachable: true,
			PreSelectedDevices: []meshstorv1.MeshStorNodeDevice{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "cordoned-node-nvme0n1"},
					Spec:       meshstorv1.MeshStorNodeDeviceSpec{Device: "nvme0n1", Node: "cordoned-node"},
					Status:     meshstorv1.MeshStorNodeDeviceStatus{BiggestUsableFreeSpace: resource.MustParse("10Gi")},
				},
			},
		},
		"notready-node": {
			NodeID:          "notready-node",
			Ready:           false,
			IsTCPReachable:  true,
			IsRDMAReachable: true,
			PreSelectedDevices: []meshstorv1.MeshStorNodeDevice{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "notready-node-nvme0n1"},
					Spec:       meshstorv1.MeshStorNodeDeviceSpec{Device: "nvme0n1", Node: "notready-node"},
					Status:     meshstorv1.MeshStorNodeDeviceStatus{BiggestUsableFreeSpace: resource.MustParse("10Gi")},
				},
			},
		},
	}

	t.Run("prefers_rdma_over_tcp", func(t *testing.T) {
		t.Parallel()

		capacityBytes := uint64(1 * 1024 * 1024 * 1024) // 1Gi
		scores := nodeinfo.ScoreNodes(ctx, nodes, "local-node", capacityBytes, 1, 0)
		ranked := nodeinfo.RankedNodeIDs(scores)

		if len(ranked) < 2 {
			t.Fatalf("expected at least 2 ranked nodes, got %d", len(ranked))
		}

		// RDMA node must come first
		if ranked[0] != "rdma-node" {
			t.Fatalf("expected rdma-node first, got %q; full ranking: %v", ranked[0], ranked)
		}
		if ranked[1] != "tcp-node" {
			t.Fatalf("expected tcp-node second, got %q; full ranking: %v", ranked[1], ranked)
		}
	})

	t.Run("filters_nodes_without_enough_space", func(t *testing.T) {
		t.Parallel()

		capacityBytes := uint64(1 * 1024 * 1024 * 1024) // 1Gi
		scores := nodeinfo.ScoreNodes(ctx, nodes, "local-node", capacityBytes, 1, 0)
		ranked := nodeinfo.RankedNodeIDs(scores)

		for _, nodeID := range ranked {
			if nodeID == "small-node" {
				t.Fatalf("small-node should not be in ranked nodes, got: %v", ranked)
			}
		}
	})

	t.Run("filters_unreachable_nodes", func(t *testing.T) {
		t.Parallel()

		capacityBytes := uint64(1 * 1024 * 1024 * 1024) // 1Gi
		scores := nodeinfo.ScoreNodes(ctx, nodes, "local-node", capacityBytes, 1, 0)
		ranked := nodeinfo.RankedNodeIDs(scores)

		for _, nodeID := range ranked {
			if nodeID == "unreachable-node" {
				t.Fatalf("unreachable-node should not be in ranked nodes, got: %v", ranked)
			}
		}
	})

	t.Run("filters_unschedulable_nodes", func(t *testing.T) {
		t.Parallel()

		capacityBytes := uint64(1 * 1024 * 1024 * 1024) // 1Gi
		scores := nodeinfo.ScoreNodes(ctx, nodes, "local-node", capacityBytes, 1, 0)
		ranked := nodeinfo.RankedNodeIDs(scores)

		for _, nodeID := range ranked {
			if nodeID == "cordoned-node" {
				t.Fatalf("cordoned-node should not be in ranked nodes, got: %v", ranked)
			}
		}
	})

	t.Run("filters_notready_nodes", func(t *testing.T) {
		t.Parallel()

		capacityBytes := uint64(1 * 1024 * 1024 * 1024) // 1Gi
		scores := nodeinfo.ScoreNodes(ctx, nodes, "local-node", capacityBytes, 1, 0)
		ranked := nodeinfo.RankedNodeIDs(scores)

		for _, nodeID := range ranked {
			if nodeID == "notready-node" {
				t.Fatalf("notready-node should not be in ranked nodes, got: %v", ranked)
			}
		}
	})

	t.Run("excludes_local_node", func(t *testing.T) {
		t.Parallel()

		capacityBytes := uint64(1 * 1024 * 1024 * 1024) // 1Gi
		scores := nodeinfo.ScoreNodes(ctx, nodes, "local-node", capacityBytes, 1, 0)
		ranked := nodeinfo.RankedNodeIDs(scores)

		for _, nodeID := range ranked {
			if nodeID == "local-node" {
				t.Fatalf("local-node should not be in ranked nodes, got: %v", ranked)
			}
		}
	})

	t.Run("filters_nodes_without_enough_drives_per_stripe", func(t *testing.T) {
		t.Parallel()

		capacityBytes := uint64(1 * 1024 * 1024 * 1024) // 1Gi
		// Request 2 drives per stripe - tcp-node only has 1 drive
		scores := nodeinfo.ScoreNodes(ctx, nodes, "local-node", capacityBytes, 2, 0)
		ranked := nodeinfo.RankedNodeIDs(scores)

		for _, nodeID := range ranked {
			if nodeID == "tcp-node" {
				t.Fatalf("tcp-node should not be in ranked nodes when stripeWidth=2, got: %v", ranked)
			}
		}

		// rdma-node has 2 drives, should still be present
		if len(ranked) == 0 || ranked[0] != "rdma-node" {
			t.Fatalf("expected rdma-node in ranked nodes, got: %v", ranked)
		}
	})

	t.Run("returns_empty_for_no_eligible_nodes", func(t *testing.T) {
		t.Parallel()

		capacityBytes := uint64(100 * 1024 * 1024 * 1024) // 100Gi - larger than any node
		scores := nodeinfo.ScoreNodes(ctx, nodes, "local-node", capacityBytes, 1, 0)
		ranked := nodeinfo.RankedNodeIDs(scores)

		if len(ranked) != 0 {
			t.Fatalf("expected empty ranked nodes, got: %v", ranked)
		}
	})
}

//nolint:funlen // test function with many cases
func TestScoreNodesRanksByNetworkLatency(t *testing.T) {
	t.Parallel()

	node := func(latency time.Duration, driveCount int) nodeinfo.NodeInfo {
		devices := make([]meshstorv1.MeshStorNodeDevice, driveCount)
		for i := range devices {
			devices[i].Status.BiggestUsableFreeSpace = resource.MustParse("10Gi")
		}

		return nodeinfo.NodeInfo{Ready: true, IsTCPReachable: true, NetworkLatency: latency, PreSelectedDevices: devices}
	}
	rdmaNode := func(latency time.Duration, driveCount int) nodeinfo.NodeInfo {
		rdmaNode := node(latency, driveCount)
		rdmaNode.IsRDMAReachable = true

		return rdmaNode
	}

	tests := []struct {
		name        string
		stripeWidth int
		nodes       map[string]nodeinfo.NodeInfo
		want        []string
	}{
		{
			name:        "near_before_far",
			stripeWidth: 1,
			nodes: map[string]nodeinfo.NodeInfo{
				"node-b": node(500*time.Microsecond, 1),
				"node-c": node(570*time.Microsecond, 2),
				"node-d": node(1600*time.Microsecond, 4),
			},
			want: []string{"node-c", "node-b", "node-d"},
		},
		{
			name:        "near_before_far_with_two_columns",
			stripeWidth: 2,
			nodes: map[string]nodeinfo.NodeInfo{
				"node-b": node(1600*time.Microsecond, 4),
				"node-c": node(500*time.Microsecond, 2),
			},
			want: []string{"node-c", "node-b"},
		},
		{
			name:        "exactly_the_margin_is_near",
			stripeWidth: 1,
			nodes: map[string]nodeinfo.NodeInfo{
				"node-b": node(500*time.Microsecond, 1),
				"node-c": node(1000*time.Microsecond, 2),
			},
			want: []string{"node-c", "node-b"},
		},
		{
			name:        "one_limit_for_all_nodes",
			stripeWidth: 1,
			nodes: map[string]nodeinfo.NodeInfo{
				"node-b": node(500*time.Microsecond, 1),
				"node-c": node(900*time.Microsecond, 2),
				"node-d": node(1300*time.Microsecond, 3),
			},
			want: []string{"node-c", "node-b", "node-d"},
		},
		{
			name:        "unknown_is_near_and_not_the_fastest",
			stripeWidth: 1,
			nodes: map[string]nodeinfo.NodeInfo{
				"node-b": node(1600*time.Microsecond, 4),
				"node-c": node(600*time.Microsecond, 1),
				"node-d": node(0, 2),
			},
			want: []string{"node-d", "node-c", "node-b"},
		},
		{
			name:        "failing_is_behind_far_and_not_the_fastest",
			stripeWidth: 1,
			nodes: map[string]nodeinfo.NodeInfo{
				"node-b": node(1600*time.Microsecond, 1),
				"node-c": node(600*time.Microsecond, 1),
				"node-d": node(-1, 4),
				"node-e": node(0, 2),
			},
			want: []string{"node-e", "node-c", "node-b", "node-d"},
		},
		{
			name:        "failing_rdma_is_before_tcp",
			stripeWidth: 2,
			nodes: map[string]nodeinfo.NodeInfo{
				"node-b": node(100*time.Microsecond, 4),
				"node-c": rdmaNode(-1, 3),
				"node-d": rdmaNode(1200*time.Microsecond, 2),
			},
			want: []string{"node-d", "node-c", "node-b"},
		},
		{
			name:        "all_failing",
			stripeWidth: 1,
			nodes: map[string]nodeinfo.NodeInfo{
				"node-b": node(-1, 1),
				"node-c": node(-1, 2),
			},
			want: []string{"node-c", "node-b"},
		},
		{
			name:        "all_unknown",
			stripeWidth: 1,
			nodes: map[string]nodeinfo.NodeInfo{
				"node-b": node(0, 1),
				"node-c": node(0, 2),
			},
			want: []string{"node-c", "node-b"},
		},
		{
			name:        "near_rdma_then_far_rdma_then_tcp",
			stripeWidth: 1,
			nodes: map[string]nodeinfo.NodeInfo{
				"node-b": node(100*time.Microsecond, 4),
				"node-c": rdmaNode(1200*time.Microsecond, 3),
				"node-d": rdmaNode(100*time.Microsecond, 2),
			},
			want: []string{"node-d", "node-c", "node-b"},
		},
		{
			name:        "a_node_without_room_is_not_the_fastest",
			stripeWidth: 1,
			nodes: map[string]nodeinfo.NodeInfo{
				"node-b": node(500*time.Microsecond, 0),
				"node-c": node(1600*time.Microsecond, 1),
				"node-d": node(2200*time.Microsecond, 2),
			},
			want: []string{"node-c", "node-d"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			// The map gives the nodes in a random order, and none may change the ranking.
			for range 20 {
				scores := nodeinfo.ScoreNodes(context.Background(), tt.nodes, "node-a", 1<<30, tt.stripeWidth, 0)
				require.Equal(t, tt.want, nodeinfo.RankedNodeIDs(scores))
			}
		})
	}
}

func TestRankedNodeIDs(t *testing.T) {
	t.Parallel()

	scores := []nodeinfo.NodeScore{
		{NodeID: "node-a"},
		{NodeID: "node-b"},
		{NodeID: "node-c"},
	}
	ranked := nodeinfo.RankedNodeIDs(scores)
	expected := []string{"node-a", "node-b", "node-c"}
	for i, nodeID := range ranked {
		if nodeID != expected[i] {
			t.Fatalf("ranked[%d]=%q, want %q", i, nodeID, expected[i])
		}
	}
}

//nolint:funlen // table-driven tests
func TestCountPlaceableDrives(t *testing.T) {
	t.Parallel()

	makeDrive := func(name, size, free string) meshstorv1.MeshStorNodeDevice {
		return meshstorv1.MeshStorNodeDevice{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec:       meshstorv1.MeshStorNodeDeviceSpec{Device: name, Size: mustQuantity(size)},
			Status:     meshstorv1.MeshStorNodeDeviceStatus{BiggestUsableFreeSpace: mustQuantity(free)},
		}
	}
	makeDriveSS := func(name, size, free string, sectorSize uint16) meshstorv1.MeshStorNodeDevice {
		drive := makeDrive(name, size, free)
		drive.Spec.SectorSize = sectorSize

		return drive
	}

	const oneGi = uint64(1) << 30

	tests := []struct {
		name          string
		node          nodeinfo.NodeInfo
		capacityBytes uint64
		sectorSize    uint16
		wantPlaceable int
		wantSectorMM  int
		wantNotEnough int
		comment       string
	}{
		{
			name:          "no_drives",
			node:          nodeinfo.NodeInfo{RelocationReservePercent: 10},
			capacityBytes: oneGi,
			comment:       "empty node: all tallies zero; ScoreNodes excludes it via stripeWidth",
		},
		{
			name:          "p0_degrades_to_capacity_placeable",
			node:          nodeinfo.NodeInfo{RelocationReservePercent: 0, PreSelectedDevices: []meshstorv1.MeshStorNodeDevice{makeDrive("a", "1Ti", "300Gi")}},
			capacityBytes: oneGi,
			wantPlaceable: 1,
			comment:       "P=0: reserve term drops out; drive needs only capacity",
		},
		{
			name:          "p0_free_below_capacity",
			node:          nodeinfo.NodeInfo{RelocationReservePercent: 0, PreSelectedDevices: []meshstorv1.MeshStorNodeDevice{makeDrive("a", "1Ti", "500Mi")}},
			capacityBytes: oneGi,
			wantNotEnough: 1,
			comment:       "P=0: 500Mi < 1Gi capacity",
		},
		{
			name: "uniform_all_above_threshold",
			node: nodeinfo.NodeInfo{
				RelocationReservePercent: 20,
				PreSelectedDevices: []meshstorv1.MeshStorNodeDevice{
					makeDrive("a", "1Ti", "300Gi"),
					makeDrive("b", "1Ti", "300Gi"),
					makeDrive("c", "1Ti", "300Gi"),
					makeDrive("d", "1Ti", "300Gi"),
				},
			},
			capacityBytes: oneGi,
			wantPlaceable: 4,
			comment:       "20% of 1Ti = 204.8Gi; +1Gi cap ~= 205.8Gi; 300Gi clears it",
		},
		{
			name: "uniform_one_below_threshold",
			node: nodeinfo.NodeInfo{
				RelocationReservePercent: 20,
				PreSelectedDevices: []meshstorv1.MeshStorNodeDevice{
					makeDrive("a", "1Ti", "300Gi"),
					makeDrive("b", "1Ti", "300Gi"),
					makeDrive("c", "1Ti", "300Gi"),
					makeDrive("d", "1Ti", "100Gi"),
				},
			},
			capacityBytes: oneGi,
			wantPlaceable: 3,
			wantNotEnough: 1,
			comment:       "the 100Gi drive is below the ~205.8Gi threshold",
		},
		{
			name:    "per_drive_small_passes_large_near_full_excluded",
			comment: "per-drive: 1Ti drives clear ~205.8Gi; the 4Ti drive needs ~820.2Gi but has 300Gi",
			node: nodeinfo.NodeInfo{
				RelocationReservePercent: 20,
				PreSelectedDevices: []meshstorv1.MeshStorNodeDevice{
					makeDrive("a", "1Ti", "400Gi"),
					makeDrive("b", "1Ti", "400Gi"),
					makeDrive("c", "1Ti", "400Gi"),
					makeDrive("d", "4Ti", "300Gi"),
				},
			},
			capacityBytes: oneGi,
			wantPlaceable: 3,
			wantNotEnough: 1,
		},
		{
			name:    "mixed_sector_4096_ignores_512",
			comment: "reported bug: 512 drives are sector mismatches, not gating; the 4096 drive is placeable",
			node: nodeinfo.NodeInfo{
				RelocationReservePercent: 10,
				PreSelectedDevices: []meshstorv1.MeshStorNodeDevice{
					makeDriveSS("nvme0n1", "14Gi", "13Gi", 512),
					makeDriveSS("nvme1n1", "14Gi", "13Gi", 512),
					makeDriveSS("nvme2n1", "465Gi", "400Gi", 4096),
				},
			},
			capacityBytes: oneGi,
			sectorSize:    4096,
			wantPlaceable: 1,
			wantSectorMM:  2,
		},
		{
			name:    "mixed_sector_matching_drive_below_reserve",
			comment: "the only 4096 drive lacks its 10% reserve (46.5Gi) + 1Gi cap given 40Gi free",
			node: nodeinfo.NodeInfo{
				RelocationReservePercent: 10,
				PreSelectedDevices: []meshstorv1.MeshStorNodeDevice{
					makeDriveSS("nvme0n1", "14Gi", "13Gi", 512),
					makeDriveSS("nvme2n1", "465Gi", "40Gi", 4096),
				},
			},
			capacityBytes: oneGi,
			sectorSize:    4096,
			wantSectorMM:  1,
			wantNotEnough: 1,
		},
		{
			name:    "reserve_must_survive_placement_fails",
			comment: "free 120Gi, cap 50Gi, reserve 10% of 1000Gi = 100Gi; 120 < 150",
			node: nodeinfo.NodeInfo{
				RelocationReservePercent: 10,
				PreSelectedDevices:       []meshstorv1.MeshStorNodeDevice{makeDrive("a", "1000Gi", "120Gi")},
			},
			capacityBytes: 50 * oneGi,
			wantNotEnough: 1,
		},
		{
			name:    "reserve_must_survive_placement_passes",
			comment: "free 160Gi, cap 50Gi, reserve 100Gi; 160 >= 150",
			node: nodeinfo.NodeInfo{
				RelocationReservePercent: 10,
				PreSelectedDevices:       []meshstorv1.MeshStorNodeDevice{makeDrive("a", "1000Gi", "160Gi")},
			},
			capacityBytes: 50 * oneGi,
			wantPlaceable: 1,
		},
		{
			name:          "zero_free_not_enough",
			node:          nodeinfo.NodeInfo{RelocationReservePercent: 10, PreSelectedDevices: []meshstorv1.MeshStorNodeDevice{makeDrive("a", "1Ti", "")}},
			capacityBytes: oneGi,
			wantNotEnough: 1,
			comment:       "zero/unset free space (Value()==0) excludes just this drive",
		},
		{
			name:          "zero_size_with_reserve_not_enough",
			node:          nodeinfo.NodeInfo{RelocationReservePercent: 10, PreSelectedDevices: []meshstorv1.MeshStorNodeDevice{makeDrive("a", "", "100Gi")}},
			capacityBytes: oneGi,
			wantNotEnough: 1,
			comment:       "P>0 but size is zero/unset: can't verify reserve, exclude drive",
		},
		{
			name:          "zero_size_with_p0_placeable",
			node:          nodeinfo.NodeInfo{RelocationReservePercent: 0, PreSelectedDevices: []meshstorv1.MeshStorNodeDevice{makeDrive("a", "", "100Gi")}},
			capacityBytes: oneGi,
			wantPlaceable: 1,
			comment:       "P=0: size is never needed, so a zero/unset size is harmless",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			placeable, sectorMM, notEnough := nodeinfo.CountPlaceableDrives(tt.node, tt.capacityBytes, tt.sectorSize)
			if placeable != tt.wantPlaceable || sectorMM != tt.wantSectorMM || notEnough != tt.wantNotEnough {
				t.Fatalf("CountPlaceableDrives = (placeable=%d, sectorMM=%d, notEnough=%d), want (%d, %d, %d) (%s)",
					placeable, sectorMM, notEnough, tt.wantPlaceable, tt.wantSectorMM, tt.wantNotEnough, tt.comment)
			}
		})
	}
}

//nolint:funlen // table fixtures expand the function length
func TestScoreNodesRespectsRelocationReserve(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	nodes := map[string]nodeinfo.NodeInfo{
		"local-node": {
			NodeID:          "local-node",
			IsLocal:         true,
			IsTCPReachable:  true,
			IsRDMAReachable: true,
		},
		// Has reserve, well above trigger — should be picked.
		"good-node": {
			NodeID:                   "good-node",
			Ready:                    true,
			IsTCPReachable:           true,
			RelocationReservePercent: 20,
			PreSelectedDevices: []meshstorv1.MeshStorNodeDevice{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "good-node-nvme0n1"},
					Spec:       meshstorv1.MeshStorNodeDeviceSpec{Device: "nvme0n1", Size: resource.MustParse("1Ti")},
					Status:     meshstorv1.MeshStorNodeDeviceStatus{BiggestUsableFreeSpace: resource.MustParse("500Gi")},
				},
			},
		},
		// Has reserve, but the single drive lacks capacity+reserve headroom — excluded.
		// P=20, S=1Ti → reserve 204.8Gi; +10Gi cap ~= 214.8Gi. Free=100Gi < threshold.
		"low-reserve-node": {
			NodeID:                   "low-reserve-node",
			Ready:                    true,
			IsTCPReachable:           true,
			RelocationReservePercent: 20,
			PreSelectedDevices: []meshstorv1.MeshStorNodeDevice{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "low-reserve-node-nvme0n1"},
					Spec:       meshstorv1.MeshStorNodeDeviceSpec{Device: "nvme0n1", Size: resource.MustParse("1Ti")},
					Status:     meshstorv1.MeshStorNodeDeviceStatus{BiggestUsableFreeSpace: resource.MustParse("100Gi")},
				},
			},
		},
		// P=0 → gate disabled even with very low free space (relative to drive size).
		"reserve-disabled-node": {
			NodeID:                   "reserve-disabled-node",
			Ready:                    true,
			IsTCPReachable:           true,
			RelocationReservePercent: 0,
			PreSelectedDevices: []meshstorv1.MeshStorNodeDevice{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "reserve-disabled-node-nvme0n1"},
					Spec:       meshstorv1.MeshStorNodeDeviceSpec{Device: "nvme0n1", Size: resource.MustParse("1Ti")},
					Status:     meshstorv1.MeshStorNodeDeviceStatus{BiggestUsableFreeSpace: resource.MustParse("50Gi")},
				},
			},
		},
	}

	capacityBytes := uint64(10 * 1024 * 1024 * 1024) // 10Gi — well below 50Gi free
	scores := nodeinfo.ScoreNodes(ctx, nodes, "local-node", capacityBytes, 1, 0)
	ranked := nodeinfo.RankedNodeIDs(scores)

	contains := func(id string) bool {
		return slices.Contains(ranked, id)
	}

	if !contains("good-node") {
		t.Errorf("good-node should be in ranked nodes; got %v", ranked)
	}
	if !contains("reserve-disabled-node") {
		t.Errorf("reserve-disabled-node (P=0) should be in ranked nodes; got %v", ranked)
	}
	if contains("low-reserve-node") {
		t.Errorf("low-reserve-node should be filtered out by reserve gate; got %v", ranked)
	}
}

func TestScoreNodesFiltersBySectorSize(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	dev := func(name string, size uint16) meshstorv1.MeshStorNodeDevice {
		return meshstorv1.MeshStorNodeDevice{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec:       meshstorv1.MeshStorNodeDeviceSpec{Device: "nvme0n1", SectorSize: size},
			Status:     meshstorv1.MeshStorNodeDeviceStatus{BiggestUsableFreeSpace: resource.MustParse("10Gi")},
		}
	}
	nodes := map[string]nodeinfo.NodeInfo{
		"node-4k":   {NodeID: "node-4k", Ready: true, IsTCPReachable: true, PreSelectedDevices: []meshstorv1.MeshStorNodeDevice{dev("node-4k-d", 4096)}},
		"node-512":  {NodeID: "node-512", Ready: true, IsTCPReachable: true, PreSelectedDevices: []meshstorv1.MeshStorNodeDevice{dev("node-512-d", 512)}},
		"node-0lbs": {NodeID: "node-0lbs", Ready: true, IsTCPReachable: true, PreSelectedDevices: []meshstorv1.MeshStorNodeDevice{dev("node-0lbs-d", 0)}},
	}
	// A 4096 volume keeps only node-4k. node-512 (known mismatch) and node-0lbs
	// (unconfirmable LBS) are both excluded — declared sectorSize is authoritative.
	ranked := nodeinfo.RankedNodeIDs(nodeinfo.ScoreNodes(ctx, nodes, "local-node", 1<<20, 1, 4096))
	if slices.Contains(ranked, "node-512") || slices.Contains(ranked, "node-0lbs") {
		t.Fatalf("node-512 and node-0lbs must be excluded by a 4096 volume; got %v", ranked)
	}
	if !slices.Contains(ranked, "node-4k") {
		t.Fatalf("node-4k (match) must be kept; got %v", ranked)
	}
}

// TestCheckCapacity pins the CreateVolume and ControllerExpandVolume preflight
// to the placement predicate (CountPlaceableDrives): replicaCount nodes with
// stripeWidth drives that hold a partition, and, with keepRemoteReserve, the
// remote copies on nodes other than the owner that hold it while each drive
// keeps its relocation reserve. An owner with room carves its local copy, which
// may use its reserve, so replicaCount-1 copies are remote; an owner without
// room, or an unknown one, leaves all replicaCount copies remote. The SN7100
// drives mirror the live cluster: 488386584Ki raw, 420228100Ki (400.8 GiB)
// free, so a 10% reserve leaves room for 354 GiB.
//
//nolint:funlen,maintidx // table fixtures expand the function length
func TestCheckCapacity(t *testing.T) {
	t.Parallel()

	type drive struct {
		node, size, free string
		sectorSize       uint16
	}
	sn7100 := func(node string) drive {
		return drive{node: node, size: "488386584Ki", free: "420228100Ki", sectorSize: 4096}
	}
	const gib = int64(1) << 30
	// Node b keeps its reserve for a 10Gi copy; a and c hold one only inside
	// their reserve.
	oneKeeper := []drive{
		{node: "a", size: "100Gi", free: "15Gi", sectorSize: 4096},
		{node: "b", size: "100Gi", free: "50Gi", sectorSize: 4096},
		{node: "c", size: "100Gi", free: "15Gi", sectorSize: 4096},
	}

	tests := []struct {
		name              string
		reserveValue      string
		drives            []drive
		replicaCount      int
		stripeWidth       int
		capacityBytes     int64
		keepRemoteReserve bool
		owner             string
		wantErr           codes.Code
	}{
		{
			name:         "remote copy that keeps the reserve is admitted",
			reserveValue: "10",
			drives:       []drive{sn7100("a"), sn7100("b"), sn7100("c")},
			replicaCount: 2, stripeWidth: 1, capacityBytes: 354 * gib, keepRemoteReserve: true, owner: "a",
			wantErr: codes.OK,
		},
		{
			name:         "remote copy that would eat the reserve is refused",
			reserveValue: "10",
			drives:       []drive{sn7100("a"), sn7100("b"), sn7100("c")},
			replicaCount: 2, stripeWidth: 1, capacityBytes: 355 * gib, keepRemoteReserve: true, owner: "a",
			wantErr: codes.FailedPrecondition,
		},
		{
			name:         "without keepRemoteReserve the reserve does not apply",
			reserveValue: "10",
			drives:       []drive{sn7100("a"), sn7100("b"), sn7100("c")},
			replicaCount: 2, stripeWidth: 1, capacityBytes: 355 * gib, keepRemoteReserve: false,
			wantErr: codes.OK,
		},
		{
			name:         "drives fuller than the reserve admit no remote copy at all",
			reserveValue: "10",
			drives: []drive{
				{node: "a", size: "100Gi", free: "9Gi", sectorSize: 4096},
				{node: "b", size: "100Gi", free: "9Gi", sectorSize: 4096},
				{node: "c", size: "100Gi", free: "9Gi", sectorSize: 4096},
			},
			replicaCount: 2, stripeWidth: 1, capacityBytes: gib, keepRemoteReserve: true, owner: "a",
			wantErr: codes.FailedPrecondition,
		},
		{
			name:         "an owner with room needs replicaCount-1 other nodes keeping their reserve",
			reserveValue: "10",
			drives:       oneKeeper,
			replicaCount: 2, stripeWidth: 1, capacityBytes: 10 * gib, keepRemoteReserve: true, owner: "a",
			wantErr: codes.OK,
		},
		{
			name:         "an owner keeping its reserve takes no remote copy",
			reserveValue: "10",
			drives:       oneKeeper,
			replicaCount: 2, stripeWidth: 1, capacityBytes: 10 * gib, keepRemoteReserve: true, owner: "b",
			wantErr: codes.FailedPrecondition,
		},
		{
			name:         "an owner without room needs replicaCount other nodes keeping their reserve",
			reserveValue: "10",
			drives: []drive{
				{node: "a", size: "100Gi", free: "50Gi", sectorSize: 4096},
				{node: "b", size: "100Gi", free: "15Gi", sectorSize: 4096},
				{node: "c", size: "100Gi", free: "5Gi", sectorSize: 4096},
			},
			replicaCount: 2, stripeWidth: 1, capacityBytes: 10 * gib, keepRemoteReserve: true, owner: "c",
			wantErr: codes.FailedPrecondition,
		},
		{
			name:         "an owner without room is admitted when replicaCount other nodes keep their reserve",
			reserveValue: "10",
			drives: []drive{
				{node: "a", size: "100Gi", free: "50Gi", sectorSize: 4096},
				{node: "b", size: "100Gi", free: "50Gi", sectorSize: 4096},
				{node: "c", size: "100Gi", free: "5Gi", sectorSize: 4096},
			},
			replicaCount: 2, stripeWidth: 1, capacityBytes: 10 * gib, keepRemoteReserve: true, owner: "c",
			wantErr: codes.OK,
		},
		{
			name:         "an owner without drives needs replicaCount other nodes keeping their reserve",
			reserveValue: "10",
			drives:       oneKeeper,
			replicaCount: 2, stripeWidth: 1, capacityBytes: 10 * gib, keepRemoteReserve: true, owner: "compute",
			wantErr: codes.FailedPrecondition,
		},
		{
			name:         "an unknown owner needs replicaCount nodes keeping their reserve",
			reserveValue: "10",
			drives:       oneKeeper,
			replicaCount: 2, stripeWidth: 1, capacityBytes: 10 * gib, keepRemoteReserve: true,
			wantErr: codes.FailedPrecondition,
		},
		{
			name:         "an unknown owner is admitted when replicaCount nodes keep their reserve",
			reserveValue: "10",
			drives:       []drive{sn7100("a"), sn7100("b"), sn7100("c")},
			replicaCount: 2, stripeWidth: 1, capacityBytes: 354 * gib, keepRemoteReserve: true,
			wantErr: codes.OK,
		},
		{
			name:         "replicaCount 3 needs two other nodes keeping their reserve",
			reserveValue: "10",
			drives:       oneKeeper,
			replicaCount: 3, stripeWidth: 1, capacityBytes: 10 * gib, keepRemoteReserve: true, owner: "a",
			wantErr: codes.FailedPrecondition,
		},
		{
			name:         "replicaCount nodes with room are needed even when the reserve holds",
			reserveValue: "10",
			drives:       []drive{{node: "a", size: "100Gi", free: "50Gi", sectorSize: 4096}},
			replicaCount: 2, stripeWidth: 1, capacityBytes: 10 * gib, keepRemoteReserve: true, owner: "a",
			wantErr: codes.FailedPrecondition,
		},
		{
			name:         "a node counts only with stripeWidth drives keeping the reserve",
			reserveValue: "10",
			drives: []drive{
				{node: "a", size: "100Gi", free: "50Gi", sectorSize: 4096},
				{node: "a", size: "100Gi", free: "15Gi", sectorSize: 4096},
				{node: "b", size: "100Gi", free: "50Gi", sectorSize: 4096},
				{node: "b", size: "100Gi", free: "15Gi", sectorSize: 4096},
			},
			replicaCount: 2, stripeWidth: 2, capacityBytes: 2 * 10 * gib, keepRemoteReserve: true, owner: "a",
			wantErr: codes.FailedPrecondition,
		},
		{
			name:         "a node counts only with stripeWidth drives that hold the partition",
			reserveValue: "0",
			drives: []drive{
				{node: "a", size: "100Gi", free: "768Mi", sectorSize: 4096},
				{node: "a", size: "100Gi", free: "768Mi", sectorSize: 4096},
				{node: "b", size: "100Gi", free: "768Mi", sectorSize: 4096},
				{node: "b", size: "100Gi", free: "768Mi", sectorSize: 4096},
			},
			replicaCount: 2, stripeWidth: 2, capacityBytes: 2 * gib, keepRemoteReserve: false,
			wantErr: codes.FailedPrecondition,
		},
		{
			name:         "drives of another sector size do not count",
			reserveValue: "10",
			drives: []drive{
				{node: "a", size: "100Gi", free: "50Gi", sectorSize: 512},
				{node: "b", size: "100Gi", free: "50Gi", sectorSize: 512},
			},
			replicaCount: 2, stripeWidth: 1, capacityBytes: gib, keepRemoteReserve: false,
			wantErr: codes.FailedPrecondition,
		},
		{
			name:         "drives of an unknown sector size do not count",
			reserveValue: "10",
			drives: []drive{
				{node: "a", size: "100Gi", free: "50Gi", sectorSize: 0},
				{node: "b", size: "100Gi", free: "50Gi", sectorSize: 0},
			},
			replicaCount: 2, stripeWidth: 1, capacityBytes: gib, keepRemoteReserve: false,
			wantErr: codes.FailedPrecondition,
		},
		{
			name:         "a reserve label of 0 disables the reserve",
			reserveValue: "0",
			drives:       []drive{sn7100("a"), sn7100("b"), sn7100("c")},
			replicaCount: 2, stripeWidth: 1, capacityBytes: 399 * gib, keepRemoteReserve: true, owner: "a",
			wantErr: codes.OK,
		},
		{
			name:         "a single-copy volume whose owner has room has no remote copy",
			reserveValue: "10",
			drives:       []drive{sn7100("a")},
			replicaCount: 1, stripeWidth: 1, capacityBytes: 399 * gib, keepRemoteReserve: true, owner: "a",
			wantErr: codes.OK,
		},
		{
			name:         "a single-copy volume whose owner lacks room needs a node keeping its reserve",
			reserveValue: "10",
			drives:       []drive{sn7100("a"), sn7100("b")},
			replicaCount: 1, stripeWidth: 1, capacityBytes: 399 * gib, keepRemoteReserve: true, owner: "compute",
			wantErr: codes.FailedPrecondition,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			scheme := runtime.NewScheme()
			require.NoError(t, corev1.AddToScheme(scheme))
			require.NoError(t, meshstorv1.AddToScheme(scheme))
			builder := fake.NewClientBuilder().WithScheme(scheme)
			nodeNames := map[string]bool{}
			for i, nodeDrive := range tt.drives {
				device := "nvme" + strconv.Itoa(i) + "n1"
				builder = builder.WithObjects(&meshstorv1.MeshStorNodeDevice{
					ObjectMeta: metav1.ObjectMeta{Name: nodeDrive.node + "-" + device},
					Spec: meshstorv1.MeshStorNodeDeviceSpec{
						Node: nodeDrive.node, Device: device, SectorSize: nodeDrive.sectorSize, Size: resource.MustParse(nodeDrive.size),
					},
					Status: meshstorv1.MeshStorNodeDeviceStatus{BiggestUsableFreeSpace: resource.MustParse(nodeDrive.free)},
				})
				if nodeNames[nodeDrive.node] {
					continue
				}
				nodeNames[nodeDrive.node] = true
				builder = builder.WithObjects(&corev1.Node{ObjectMeta: metav1.ObjectMeta{
					Name:        nodeDrive.node,
					Annotations: map[string]string{k8s.RelocationReservePercentAnnotationKey: tt.reserveValue},
				}})
			}
			cli := k8s.NewClient(builder.Build())

			err := nodeinfo.CheckCapacity(context.Background(), cli, tt.replicaCount, tt.stripeWidth, tt.capacityBytes, 4096, tt.keepRemoteReserve, tt.owner)
			require.Equal(t, tt.wantErr, status.Code(err), "error: %v", err)
		})
	}
}
