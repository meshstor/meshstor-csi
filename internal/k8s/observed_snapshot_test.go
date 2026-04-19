// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package k8s_test

import (
	"context"
	"testing"

	"sigs.k8s.io/controller-runtime/pkg/client"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/test/testenv"
)

// TestEnvtest_UpdatePartitionStates_PreservesSiblingState guards the
// observed-Apply snapshot contract: when one partition's state changes,
// a sibling whose state is unchanged must not be wiped. A prior diff-only
// payload dropped sibling .state ownership via SSA list-map semantics.
//
//nolint:paralleltest,funlen // envtest apiserver is shared per-process; integration scenario
func TestEnvtest_UpdatePartitionStates_PreservesSiblingState(t *testing.T) {
	ctx := devicecache.NewContext(context.Background())
	cli := testenv.Start(t)
	meshstor := k8s.NewClient(cli)
	testenv.SeedVolume(t, cli, "pvc-1")

	// Seed two partitions via intent SSA so entries exist with their
	// nodeID/nvmeofNamespaceID/partitionUUID owned by per-partition
	// intent managers.
	partitionA := meshstorv1.MeshStorVolumePartition{
		NodeID: "node-a", NVMEoFNamespaceID: 1,
		PartitionUUID: "77777770-aaaa-4000-8000-000000000001",
		State:         k8s.StateCreated,
	}
	partitionB := meshstorv1.MeshStorVolumePartition{
		NodeID: "node-b", NVMEoFNamespaceID: 2,
		PartitionUUID: "77777770-bbbb-4000-8000-000000000002",
		State:         k8s.StateCreated,
	}
	err := meshstor.ApplyVolumeIntentPartition(ctx, "pvc-1", partitionA)
	if err != nil {
		t.Fatalf("intent apply A: %v", err)
	}
	err = meshstor.ApplyVolumeIntentPartition(ctx, "pvc-1", partitionB)
	if err != nil {
		t.Fatalf("intent apply B: %v", err)
	}

	// First observed Apply: both partitions Synced. This claims
	// meshstor-csi-observed ownership of .state/.updatedAt for both.
	err = meshstor.ApplyVolumeObservedPartitions(ctx, "pvc-1",
		[]meshstorv1.MeshStorVolumePartition{
			{NodeID: "node-a", NVMEoFNamespaceID: 1, State: k8s.StateSynced},
			{NodeID: "node-b", NVMEoFNamespaceID: 2, State: k8s.StateSynced},
		})
	if err != nil {
		t.Fatalf("seed observed: %v", err)
	}

	// Preload devices: B reports in_sync (state unchanged — would be a
	// diff skip), A reports spare (state would change to Syncing). Only
	// devices whose Holders contain the MD name are considered.
	devicecache.Preload(ctx, []blkid.DeviceInfo{
		{
			Name:          "nvme0n1p1",
			PartitionUUID: "77777770-aaaa-4000-8000-000000000001",
			Holders:       []string{"md0"},
			MDState:       "spare",
		},
		{
			Name:          "nvme0n2p1",
			PartitionUUID: "77777770-bbbb-4000-8000-000000000002",
			Holders:       []string{"md0"},
			MDState:       "in_sync",
		},
	})

	// Run the production path: translate kernel flags to partition
	// states and Apply them under the observed manager.
	latest, err := meshstor.GetVolume(ctx, "pvc-1")
	if err != nil {
		t.Fatalf("get volume: %v", err)
	}
	err = meshstor.UpdateVolumePartitionStatesByMDName(ctx, latest, "md0")
	if err != nil {
		t.Fatalf("update states: %v", err)
	}

	// Fetch fresh CR and assert BOTH partitions retain their state.
	var got meshstorv1.MeshStorVolume
	err = cli.Get(ctx, client.ObjectKey{Name: "pvc-1"}, &got)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if len(got.Status.Partitions) != 2 {
		t.Fatalf("partitions len = %d, want 2", len(got.Status.Partitions))
	}

	states := map[string]string{}
	for _, p := range got.Status.Partitions {
		states[p.NodeID] = p.State
	}
	if states["node-a"] != k8s.StateSyncing {
		t.Errorf("node-a state = %q, want %q (kernel reported spare → Syncing)",
			states["node-a"], k8s.StateSyncing)
	}
	if states["node-b"] != k8s.StateSynced {
		t.Errorf("node-b state = %q, want %q (unchanged sibling must not be wiped)",
			states["node-b"], k8s.StateSynced)
	}
}
