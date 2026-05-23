// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package nodeinfo_test

import (
	"context"
	"slices"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/nodeinfo"
)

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
					Status:     meshstorv1.MeshStorNodeDeviceStatus{BiggestUsableFreeSpace: "10Gi"},
				},
				{
					ObjectMeta: metav1.ObjectMeta{Name: "rdma-node-nvme1n1"},
					Spec:       meshstorv1.MeshStorNodeDeviceSpec{Device: "nvme1n1", Node: "rdma-node"},
					Status:     meshstorv1.MeshStorNodeDeviceStatus{BiggestUsableFreeSpace: "10Gi"},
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
					Status:     meshstorv1.MeshStorNodeDeviceStatus{BiggestUsableFreeSpace: "10Gi"},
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
					Status:     meshstorv1.MeshStorNodeDeviceStatus{BiggestUsableFreeSpace: "100Mi"},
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
					Status:     meshstorv1.MeshStorNodeDeviceStatus{BiggestUsableFreeSpace: "10Gi"},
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
					Status:     meshstorv1.MeshStorNodeDeviceStatus{BiggestUsableFreeSpace: "10Gi"},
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
func TestHasRelocationReserve(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	makeDrive := func(name, size, free string) meshstorv1.MeshStorNodeDevice {
		return meshstorv1.MeshStorNodeDevice{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec:       meshstorv1.MeshStorNodeDeviceSpec{Device: name, Size: size},
			Status:     meshstorv1.MeshStorNodeDeviceStatus{BiggestUsableFreeSpace: free},
		}
	}
	makeDriveSS := func(name, size, free string, sectorSize uint16) meshstorv1.MeshStorNodeDevice {
		drive := makeDrive(name, size, free)
		drive.Spec.SectorSize = sectorSize

		return drive
	}

	tests := []struct {
		name       string
		node       nodeinfo.NodeInfo
		sectorSize uint16
		wantOK     bool
		comment    string
	}{
		{
			name:    "P0_disabled_passes_even_with_full_drives",
			node:    nodeinfo.NodeInfo{RelocationReservePercent: 0, PreSelectedDevices: []meshstorv1.MeshStorNodeDevice{makeDrive("a", "1Ti", "1Mi")}},
			wantOK:  true,
			comment: "P=0 means gate disabled; helper short-circuits to true",
		},
		{
			name:    "no_drives_passes_helper",
			node:    nodeinfo.NodeInfo{RelocationReservePercent: 10, PreSelectedDevices: nil},
			wantOK:  true,
			comment: "N=0: helper defers to next filter (countDrivesWithCapacity will exclude this node)",
		},
		{
			name: "uniform_drives_all_above_trigger_pass",
			node: nodeinfo.NodeInfo{
				RelocationReservePercent: 20,
				PreSelectedDevices: []meshstorv1.MeshStorNodeDevice{
					makeDrive("a", "1Ti", "300Gi"),
					makeDrive("b", "1Ti", "300Gi"),
					makeDrive("c", "1Ti", "300Gi"),
					makeDrive("d", "1Ti", "300Gi"),
				},
			},
			wantOK: true,
		},
		{
			name: "uniform_drives_one_below_trigger_fails",
			node: nodeinfo.NodeInfo{
				NodeID:                   "uniform-fail",
				RelocationReservePercent: 20,
				PreSelectedDevices: []meshstorv1.MeshStorNodeDevice{
					makeDrive("a", "1Ti", "300Gi"),
					makeDrive("b", "1Ti", "300Gi"),
					makeDrive("c", "1Ti", "300Gi"),
					makeDrive("d", "1Ti", "100Gi"),
				},
			},
			wantOK: false,
		},
		{
			name:    "non_uniform_each_above_its_own_reserve_passes",
			comment: "per-drive: 1Ti drives need 200Gi (have 400); 4Ti drive needs 800Gi (have 900)",
			node: nodeinfo.NodeInfo{
				RelocationReservePercent: 20,
				PreSelectedDevices: []meshstorv1.MeshStorNodeDevice{
					makeDrive("a", "1Ti", "400Gi"),
					makeDrive("b", "1Ti", "400Gi"),
					makeDrive("c", "1Ti", "400Gi"),
					makeDrive("d", "4Ti", "900Gi"),
				},
			},
			wantOK: true,
		},
		{
			name:    "non_uniform_small_drive_below_own_reserve_fails",
			comment: "per-drive: small 1Ti drive needs 200Gi but has 150Gi; large drive is fine",
			node: nodeinfo.NodeInfo{
				NodeID:                   "non-uniform-small-fail",
				RelocationReservePercent: 20,
				PreSelectedDevices: []meshstorv1.MeshStorNodeDevice{
					makeDrive("a", "1Ti", "150Gi"),
					makeDrive("b", "1Ti", "400Gi"),
					makeDrive("c", "1Ti", "400Gi"),
					makeDrive("d", "4Ti", "1Ti"),
				},
			},
			wantOK: false,
		},
		{
			name:    "non_uniform_large_drive_below_own_reserve_fails",
			comment: "per-drive: 4Ti drive needs 800Gi but has 300Gi",
			node: nodeinfo.NodeInfo{
				NodeID:                   "non-uniform-large-fail",
				RelocationReservePercent: 20,
				PreSelectedDevices: []meshstorv1.MeshStorNodeDevice{
					makeDrive("a", "1Ti", "400Gi"),
					makeDrive("b", "1Ti", "400Gi"),
					makeDrive("c", "1Ti", "400Gi"),
					makeDrive("d", "4Ti", "300Gi"),
				},
			},
			wantOK: false,
		},
		{
			name:    "mixed_sector_4096_volume_ignores_512_drives",
			comment: "the reported bug: a 4096 volume must not be gated by the small 512 drives",
			node: nodeinfo.NodeInfo{
				NodeID:                   "mixed-sector-ok",
				RelocationReservePercent: 10,
				PreSelectedDevices: []meshstorv1.MeshStorNodeDevice{
					makeDriveSS("nvme0n1", "14Gi", "13Gi", 512),
					makeDriveSS("nvme1n1", "14Gi", "13Gi", 512),
					makeDriveSS("nvme2n1", "465Gi", "400Gi", 4096),
				},
			},
			sectorSize: 4096,
			wantOK:     true,
		},
		{
			name:    "mixed_sector_matching_drive_below_own_reserve_fails",
			comment: "4096 volume; the matching 4096 drive itself lacks its 10% reserve",
			node: nodeinfo.NodeInfo{
				NodeID:                   "mixed-sector-fail",
				RelocationReservePercent: 10,
				PreSelectedDevices: []meshstorv1.MeshStorNodeDevice{
					makeDriveSS("nvme0n1", "14Gi", "13Gi", 512),
					makeDriveSS("nvme2n1", "465Gi", "40Gi", 4096),
				},
			},
			sectorSize: 4096,
			wantOK:     false,
		},
		{
			name:    "unconstrained_volume_considers_all_drives",
			comment: "sectorSize 0 (legacy/unconstrained): the small 512 drive below its own reserve fails the node",
			node: nodeinfo.NodeInfo{
				NodeID:                   "unconstrained-small-fail",
				RelocationReservePercent: 10,
				PreSelectedDevices: []meshstorv1.MeshStorNodeDevice{
					makeDriveSS("nvme0n1", "14Gi", "1Gi", 512),
					makeDriveSS("nvme2n1", "465Gi", "400Gi", 4096),
				},
			},
			sectorSize: 0,
			wantOK:     false,
		},
		{
			name: "unparseable_free_fails_gate",
			node: nodeinfo.NodeInfo{
				NodeID:                   "bad-free",
				RelocationReservePercent: 10,
				PreSelectedDevices: []meshstorv1.MeshStorNodeDevice{
					makeDrive("a", "1Ti", "garbage"),
				},
			},
			wantOK: false,
		},
		{
			name: "unparseable_size_fails_gate",
			node: nodeinfo.NodeInfo{
				NodeID:                   "bad-size",
				RelocationReservePercent: 10,
				PreSelectedDevices: []meshstorv1.MeshStorNodeDevice{
					makeDrive("a", "garbage", "100Gi"),
				},
			},
			wantOK: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := nodeinfo.HasRelocationReserve(ctx, tt.node, tt.sectorSize)
			if got != tt.wantOK {
				t.Fatalf("HasRelocationReserve = %v, want %v (%s)", got, tt.wantOK, tt.comment)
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
					Spec:       meshstorv1.MeshStorNodeDeviceSpec{Device: "nvme0n1", Size: "1Ti"},
					Status:     meshstorv1.MeshStorNodeDeviceStatus{BiggestUsableFreeSpace: "500Gi"},
				},
			},
		},
		// Has reserve, but the single drive is below the trigger — should be excluded.
		// P=20, N=1, S=1Ti → T=204.8Gi. Free=100Gi < T.
		"low-reserve-node": {
			NodeID:                   "low-reserve-node",
			Ready:                    true,
			IsTCPReachable:           true,
			RelocationReservePercent: 20,
			PreSelectedDevices: []meshstorv1.MeshStorNodeDevice{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "low-reserve-node-nvme0n1"},
					Spec:       meshstorv1.MeshStorNodeDeviceSpec{Device: "nvme0n1", Size: "1Ti"},
					Status:     meshstorv1.MeshStorNodeDeviceStatus{BiggestUsableFreeSpace: "100Gi"},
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
					Spec:       meshstorv1.MeshStorNodeDeviceSpec{Device: "nvme0n1", Size: "1Ti"},
					Status:     meshstorv1.MeshStorNodeDeviceStatus{BiggestUsableFreeSpace: "50Gi"},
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
			Status:     meshstorv1.MeshStorNodeDeviceStatus{BiggestUsableFreeSpace: "10Gi"},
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
