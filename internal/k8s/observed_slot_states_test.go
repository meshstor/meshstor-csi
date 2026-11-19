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
// records each member's DeviceInfo.Slot (a reliable slot, >= 0), and leaves Slot
// absent (nil) for an entry with no matching device and no prior reliable value —
// the -1 sentinel must never be written.
//
//nolint:paralleltest // envtest apiserver is shared per-process; integration scenario
func TestEnvtest_UpdatePartitionStates_RecordsSlot(t *testing.T) {
	ctx := devicecache.NewContext(context.Background())
	cli := testenv.Start(t)
	meshstor := k8s.NewClient(cli)
	testenv.SeedVolume(t, cli, "pvc-slotrec")
	err := meshstor.UpdateVolumeNodeName(ctx, "pvc-slotrec", "node-a")
	if err != nil {
		t.Fatalf("claim owner: %v", err)
	}

	const uuidA = "77777770-aaaa-4000-8000-000000000001"
	const uuidB = "77777770-bbbb-4000-8000-000000000002"
	err = meshstor.ApplyVolumeIntentPartition(ctx, "pvc-slotrec",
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
		operationalAnchor("md0"),
	})

	latest, err := meshstor.GetVolume(ctx, "pvc-slotrec")
	if err != nil {
		t.Fatalf("get volume: %v", err)
	}
	err = meshstor.UpdateVolumePartitionStatesByMDName(ctx, latest, "node-a", "md0")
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
	if slots["node-b"] != nil {
		t.Errorf("node-b slot = %d, want nil (no matching device, no prior reliable value; the -1 sentinel must not be written)", *slots["node-b"])
	}
}

// TestEnvtest_UpdatePartitionStates_PreservesSlotOnDrop pins that a reliably-read
// Slot (>= 0) already stored in the CR is NOT dropped when a later observe tick
// reads an unreliable -1 (an unpositioned member, or one not matched this tick).
// A fresh reliable read still updates it. Mirrors
// TestEnvtest_UpdatePartitionStates_PreservesColumnOnDrop.
//
//nolint:paralleltest,dupl // envtest apiserver is shared per-process; structurally mirrors TestEnvtest_UpdatePartitionStates_PreservesColumnOnDrop
func TestEnvtest_UpdatePartitionStates_PreservesSlotOnDrop(t *testing.T) {
	ctx := devicecache.NewContext(context.Background())
	cli := testenv.Start(t)
	meshstor := k8s.NewClient(cli)
	testenv.SeedVolume(t, cli, "pvc-slotdrop")
	err := meshstor.UpdateVolumeNodeName(ctx, "pvc-slotdrop", testNodeA)
	if err != nil {
		t.Fatalf("claim owner: %v", err)
	}

	const uuidA = "77777770-aaaa-4000-8000-000000000001"
	err = meshstor.ApplyVolumeIntentPartition(ctx, "pvc-slotdrop",
		meshstorv1.MeshStorVolumePartition{NodeID: testNodeA, NVMEoFNamespaceID: 1, PartitionUUID: uuidA, State: k8s.StateCreated})
	if err != nil {
		t.Fatalf("intent apply: %v", err)
	}

	// observeSlot runs one observe tick where node-a's live member reports
	// deviceSlot, then returns the resulting CR-stored Slot for node-a.
	observeSlot := func(deviceSlot int) *int {
		devicecache.Preload(ctx, []blkid.DeviceInfo{
			{Name: "nvme0n1p1", PartitionUUID: uuidA, Holders: []string{"md0"}, MDState: "in_sync", Slot: deviceSlot},
			operationalAnchor("md0"),
		})
		latest, err := meshstor.GetVolume(ctx, "pvc-slotdrop")
		if err != nil {
			t.Fatalf("get volume: %v", err)
		}
		err = meshstor.UpdateVolumePartitionStatesByMDName(ctx, latest, testNodeA, "md0")
		if err != nil {
			t.Fatalf("update states: %v", err)
		}
		var got meshstorv1.MeshStorVolume
		err = cli.Get(ctx, client.ObjectKey{Name: "pvc-slotdrop"}, &got)
		if err != nil {
			t.Fatalf("get: %v", err)
		}
		for _, p := range got.Status.Partitions {
			if p.NodeID == testNodeA {
				return p.Slot
			}
		}
		t.Fatal("node-a partition missing from snapshot")

		return nil
	}

	got := observeSlot(1)
	if got == nil || *got != 1 {
		t.Fatalf("after first reliable read: slot = %v, want 1", got)
	}
	got = observeSlot(2)
	if got == nil || *got != 2 {
		t.Fatalf("after reliable update: slot = %v, want 2", got)
	}
	got = observeSlot(-1)
	if got == nil {
		t.Error("after unreliable read: slot = nil, want 2 preserved (must not drop a reliably-read value)")
	} else if *got != 2 {
		t.Errorf("after unreliable read: slot = %d, want 2 preserved (must not drop a reliably-read value)", *got)
	}
}
