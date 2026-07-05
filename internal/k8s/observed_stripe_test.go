// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package k8s_test

import (
	"context"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/test/testenv"
)

// stripeFieldOwners returns the SSA field managers that own .stripe for any
// partition entry, by scanning the managedFields fieldsV1 JSON for "f:stripe".
func stripeFieldOwners(mfs []metav1.ManagedFieldsEntry) []string {
	owners := make([]string, 0)
	for _, mf := range mfs {
		if mf.FieldsV1 != nil && strings.Contains(string(mf.FieldsV1.Raw), `"f:stripe"`) {
			owners = append(owners, mf.Manager)
		}
	}

	return owners
}

// TestEnvtest_UpdatePartitionStates_RecordsStripe pins that the observed snapshot
// records each member's DeviceInfo.Stripe, and reports -1 for an entry with no
// matching local device. Mirrors TestEnvtest_UpdatePartitionStates_RecordsSlot.
//
//nolint:paralleltest // envtest apiserver is shared per-process; integration scenario
func TestEnvtest_UpdatePartitionStates_RecordsStripe(t *testing.T) {
	ctx := devicecache.NewContext(context.Background())
	cli := testenv.Start(t)
	meshstor := k8s.NewClient(cli)
	testenv.SeedVolume(t, cli, "pvc-striperec")

	const uuidA = "77777770-aaaa-4000-8000-000000000001"
	const uuidB = "77777770-bbbb-4000-8000-000000000002"
	err := meshstor.ApplyVolumeIntentPartition(ctx, "pvc-striperec",
		meshstorv1.MeshStorVolumePartition{NodeID: "node-a", NVMEoFNamespaceID: 1, PartitionUUID: uuidA, State: k8s.StateCreated})
	if err != nil {
		t.Fatalf("intent apply A: %v", err)
	}
	err = meshstor.ApplyVolumeIntentPartition(ctx, "pvc-striperec",
		meshstorv1.MeshStorVolumePartition{NodeID: "node-b", NVMEoFNamespaceID: 2, PartitionUUID: uuidB, State: k8s.StateCreated})
	if err != nil {
		t.Fatalf("intent apply B: %v", err)
	}
	err = meshstor.ApplyVolumeObservedPartitions(ctx, "pvc-striperec",
		[]meshstorv1.MeshStorVolumePartition{
			{NodeID: "node-a", NVMEoFNamespaceID: 1, State: k8s.StateSynced},
			{NodeID: "node-b", NVMEoFNamespaceID: 2, State: k8s.StateSynced},
		})
	if err != nil {
		t.Fatalf("seed observed: %v", err)
	}

	// A matches a member device reporting column 2; B has no matching device.
	devicecache.Preload(ctx, []blkid.DeviceInfo{
		{Name: "nvme0n1p1", PartitionUUID: uuidA, Holders: []string{"md0"}, MDState: "in_sync", Slot: 3, Stripe: 2},
	})

	latest, err := meshstor.GetVolume(ctx, "pvc-striperec")
	if err != nil {
		t.Fatalf("get volume: %v", err)
	}
	err = meshstor.UpdateVolumePartitionStatesByMDName(ctx, latest, "md0")
	if err != nil {
		t.Fatalf("update states: %v", err)
	}

	var got meshstorv1.MeshStorVolume
	err = cli.Get(ctx, client.ObjectKey{Name: "pvc-striperec"}, &got)
	if err != nil {
		t.Fatalf("get: %v", err)
	}

	stripes := map[string]*int{}
	for _, p := range got.Status.Partitions {
		stripes[p.NodeID] = p.Stripe
	}
	if stripes["node-a"] == nil || *stripes["node-a"] != 2 {
		t.Errorf("node-a stripe = %v, want 2 (matched device DeviceInfo.Stripe)", stripes["node-a"])
	}
	if stripes["node-b"] == nil || *stripes["node-b"] != -1 {
		t.Errorf("node-b stripe = %v, want -1 (no matching local device)", stripes["node-b"])
	}
}

// TestEnvtest_IntentApply_DoesNotClaimStripe pins that an intent apply which
// re-applies a CR-read partition (carrying the observed-written stripe) does NOT
// seize .stripe ownership from the observed manager. Mirrors
// TestEnvtest_IntentApply_DoesNotClaimSlot.
//
//nolint:paralleltest,dupl // envtest apiserver is shared per-process; structurally mirrors TestEnvtest_IntentApply_DoesNotClaimSlot
func TestEnvtest_IntentApply_DoesNotClaimStripe(t *testing.T) {
	ctx := devicecache.NewContext(context.Background())
	cli := testenv.Start(t)
	meshstor := k8s.NewClient(cli)
	testenv.SeedVolume(t, cli, "pvc-stripe")

	const uuid = "77777770-aaaa-4000-8000-000000000001"
	err := meshstor.ApplyVolumeIntentPartition(ctx, "pvc-stripe",
		meshstorv1.MeshStorVolumePartition{
			NodeID: "node-a", NVMEoFNamespaceID: 1,
			PartitionUUID: uuid, State: k8s.StateCreated,
		})
	if err != nil {
		t.Fatalf("intent apply: %v", err)
	}

	// observed claims .stripe = 2.
	stripe := 2
	err = meshstor.ApplyVolumeObservedPartitions(ctx, "pvc-stripe",
		[]meshstorv1.MeshStorVolumePartition{
			{NodeID: "node-a", NVMEoFNamespaceID: 1, State: k8s.StateSynced, Stripe: &stripe},
		})
	if err != nil {
		t.Fatalf("seed observed: %v", err)
	}

	// Intent re-applies a partition READ FROM THE CR (it carries Stripe=2).
	latest, err := meshstor.GetVolume(ctx, "pvc-stripe")
	if err != nil {
		t.Fatalf("get volume: %v", err)
	}
	if latest.Status.Partitions[0].Stripe == nil {
		t.Fatal("precondition: observed stripe not persisted")
	}
	err = meshstor.UpdatePartitionSize(ctx, latest, uuid, 6*1024*1024*1024)
	if err != nil {
		t.Fatalf("update size: %v", err)
	}

	var got meshstorv1.MeshStorVolume
	err = cli.Get(ctx, client.ObjectKey{Name: "pvc-stripe"}, &got)
	if err != nil {
		t.Fatalf("get: %v", err)
	}

	owners := stripeFieldOwners(got.GetManagedFields())
	foundObserved := false
	for _, owner := range owners {
		if owner == k8s.FieldManagerObserved {
			foundObserved = true
		}
		if strings.HasPrefix(owner, k8s.FieldManagerIntent+"-") {
			t.Errorf("intent manager %q claimed .stripe; it must stay observed-only", owner)
		}
	}
	if !foundObserved {
		t.Errorf(".stripe owners = %v, want the observed manager %q to own it", owners, k8s.FieldManagerObserved)
	}
	if got.Status.Partitions[0].Stripe == nil || *got.Status.Partitions[0].Stripe != 2 {
		t.Errorf("stripe value = %v, want 2 (observed value must survive the intent apply)", got.Status.Partitions[0].Stripe)
	}
}
