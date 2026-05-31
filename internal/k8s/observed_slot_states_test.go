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

// TestEnvtest_UpdatePartitionStates_RecordsSlot pins that the observed snapshot
// records each member's DeviceInfo.Slot, and reports -1 for an entry with no
// matching local device.
//
//nolint:paralleltest // envtest apiserver is shared per-process; integration scenario
func TestEnvtest_UpdatePartitionStates_RecordsSlot(t *testing.T) {
	ctx := devicecache.NewContext(context.Background())
	cli := testenv.Start(t)
	meshstor := k8s.NewClient(cli)
	testenv.SeedVolume(t, cli, "pvc-slotrec")

	const uuidA = "77777770-aaaa-4000-8000-000000000001"
	const uuidB = "77777770-bbbb-4000-8000-000000000002"
	err := meshstor.ApplyVolumeIntentPartition(ctx, "pvc-slotrec",
		meshstorv1.MeshStorVolumePartition{NodeID: "node-a", NVMEoFNamespaceID: 1, PartitionUUID: uuidA, State: k8s.StateCreated})
	if err != nil {
		t.Fatalf("intent apply A: %v", err)
	}
	err = meshstor.ApplyVolumeIntentPartition(ctx, "pvc-slotrec",
		meshstorv1.MeshStorVolumePartition{NodeID: "node-b", NVMEoFNamespaceID: 2, PartitionUUID: uuidB, State: k8s.StateCreated})
	if err != nil {
		t.Fatalf("intent apply B: %v", err)
	}
	err = meshstor.ApplyVolumeObservedPartitions(ctx, "pvc-slotrec",
		[]meshstorv1.MeshStorVolumePartition{
			{NodeID: "node-a", NVMEoFNamespaceID: 1, State: k8s.StateSynced},
			{NodeID: "node-b", NVMEoFNamespaceID: 2, State: k8s.StateSynced},
		})
	if err != nil {
		t.Fatalf("seed observed: %v", err)
	}

	// A matches a member device reporting slot 1; B has no matching device.
	devicecache.Preload(ctx, []blkid.DeviceInfo{
		{Name: "nvme0n1p1", PartitionUUID: uuidA, Holders: []string{"md0"}, MDState: "in_sync", Slot: 1},
	})

	latest, err := meshstor.GetVolume(ctx, "pvc-slotrec")
	if err != nil {
		t.Fatalf("get volume: %v", err)
	}
	err = meshstor.UpdateVolumePartitionStatesByMDName(ctx, latest, "md0")
	if err != nil {
		t.Fatalf("update states: %v", err)
	}

	var got meshstorv1.MeshStorVolume
	err = cli.Get(ctx, client.ObjectKey{Name: "pvc-slotrec"}, &got)
	if err != nil {
		t.Fatalf("get: %v", err)
	}

	slots := map[string]*int{}
	for _, p := range got.Status.Partitions {
		slots[p.NodeID] = p.Slot
	}
	if slots["node-a"] == nil || *slots["node-a"] != 1 {
		t.Errorf("node-a slot = %v, want 1 (matched device DeviceInfo.Slot)", slots["node-a"])
	}
	if slots["node-b"] == nil || *slots["node-b"] != -1 {
		t.Errorf("node-b slot = %v, want -1 (no matching local device)", slots["node-b"])
	}
}
