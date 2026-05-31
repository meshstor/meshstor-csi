// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package nodeinfo_test

import (
	"context"
	"slices"
	"testing"

	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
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
