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
	err := meshstor.UpdateVolumeNodeName(ctx, "pvc-1", "node-a")
	if err != nil {
		t.Fatalf("claim owner: %v", err)
	}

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
	err = meshstor.ApplyVolumeIntentPartition(ctx, "pvc-1", partitionA)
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
		operationalAnchor("md0"),
	})

	// Run the production path: translate kernel flags to partition
	// states and Apply them under the observed manager.
	latest, err := meshstor.GetVolume(ctx, "pvc-1")
	if err != nil {
		t.Fatalf("get volume: %v", err)
	}
	err = meshstor.UpdateVolumePartitionStatesByMDName(ctx, latest, "node-a", "md0")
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

// TestEnvtest_UpdatePartitionStates_MissingMemberMapsToMissing guards the
// coherence follow-on for the readMemberState unification: a member whose
// backing block link is gone is reported as MDState "missing" by blkid, and the
// partition-state switch must translate that to StateMissing (matching the
// !partitionFound branch), not fall through to StateUnknown.
//
//nolint:paralleltest // envtest apiserver is shared per-process; integration scenario
func TestEnvtest_UpdatePartitionStates_MissingMemberMapsToMissing(t *testing.T) {
	ctx := devicecache.NewContext(context.Background())
	cli := testenv.Start(t)
	meshstor := k8s.NewClient(cli)
	testenv.SeedVolume(t, cli, "pvc-missing")
	err := meshstor.UpdateVolumeNodeName(ctx, "pvc-missing", "node-a")
	if err != nil {
		t.Fatalf("claim owner: %v", err)
	}

	partition := meshstorv1.MeshStorVolumePartition{
		NodeID: "node-a", NVMEoFNamespaceID: 1,
		PartitionUUID: "77777770-cccc-4000-8000-000000000003",
		State:         k8s.StateCreated,
	}
	err = meshstor.ApplyVolumeIntentPartition(ctx, "pvc-missing", partition)
	if err != nil {
		t.Fatalf("intent apply: %v", err)
	}

	// Seed an observed Synced state so the entry is in MountedPartitionStates
	// and owned by the observed field manager.
	err = meshstor.ApplyVolumeObservedPartitions(ctx, "pvc-missing",
		[]meshstorv1.MeshStorVolumePartition{
			{NodeID: "node-a", NVMEoFNamespaceID: 1, State: k8s.StateSynced},
		})
	if err != nil {
		t.Fatalf("seed observed: %v", err)
	}

	// The device is still a holder of the MD array and matches by UUID
	// (partitionFound=true), but its member state is "missing" — the synthetic
	// state blkid emits when the dev-<member>/block link is gone.
	devicecache.Preload(ctx, []blkid.DeviceInfo{
		{
			Name:          "nvme0n1p1",
			PartitionUUID: "77777770-cccc-4000-8000-000000000003",
			Holders:       []string{"md0"},
			MDState:       "missing",
		},
		operationalAnchor("md0"),
	})

	latest, err := meshstor.GetVolume(ctx, "pvc-missing")
	if err != nil {
		t.Fatalf("get volume: %v", err)
	}
	err = meshstor.UpdateVolumePartitionStatesByMDName(ctx, latest, "node-a", "md0")
	if err != nil {
		t.Fatalf("update states: %v", err)
	}

	var got meshstorv1.MeshStorVolume
	err = cli.Get(ctx, client.ObjectKey{Name: "pvc-missing"}, &got)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if len(got.Status.Partitions) != 1 {
		t.Fatalf("partitions len = %d, want 1", len(got.Status.Partitions))
	}
	if got.Status.Partitions[0].State != k8s.StateMissing {
		t.Errorf("state = %q, want %q (MDState missing → StateMissing)",
			got.Status.Partitions[0].State, k8s.StateMissing)
	}
}
