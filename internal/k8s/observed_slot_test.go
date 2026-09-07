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
	"github.com/meshstor/meshstor-csi/test/testenv"
)

// slotFieldOwners returns the SSA field managers that own .slot for any
// partition entry, by scanning the managedFields fieldsV1 JSON for "f:slot".
func slotFieldOwners(mfs []metav1.ManagedFieldsEntry) []string {
	owners := make([]string, 0)
	for _, mf := range mfs {
		if mf.FieldsV1 != nil && strings.Contains(string(mf.FieldsV1.Raw), `"f:slot"`) {
			owners = append(owners, mf.Manager)
		}
	}

	return owners
}

// TestEnvtest_IntentApply_DoesNotClaimSlot pins that an intent apply which
// re-applies a CR-read partition (carrying the observed-written slot) does NOT
// seize .slot ownership from the observed manager.
//
//nolint:paralleltest,dupl // envtest apiserver is shared per-process; structurally mirrors TestEnvtest_IntentApply_DoesNotClaimColumn
func TestEnvtest_IntentApply_DoesNotClaimSlot(t *testing.T) {
	ctx := devicecache.NewContext(context.Background())
	cli := testenv.Start(t)
	meshstor := k8s.NewClient(cli)
	testenv.SeedVolume(t, cli, "pvc-slot")

	const uuid = "77777770-aaaa-4000-8000-000000000001"
	err := meshstor.ApplyVolumeIntentPartition(ctx, "pvc-slot",
		meshstorv1.MeshStorVolumePartition{
			NodeID: "node-a", NVMEoFNamespaceID: 1,
			PartitionUUID: uuid, State: k8s.StateCreated,
		})
	if err != nil {
		t.Fatalf("intent apply: %v", err)
	}

	// observed claims .slot = 2.
	slot := 2
	err = meshstor.ApplyVolumeObservedPartitions(ctx, "pvc-slot",
		[]meshstorv1.MeshStorVolumePartition{
			{NodeID: "node-a", NVMEoFNamespaceID: 1, State: k8s.StateSynced, Slot: &slot},
		})
	if err != nil {
		t.Fatalf("seed observed: %v", err)
	}

	// Intent re-applies a partition READ FROM THE CR (it carries Slot=2).
	latest, err := meshstor.GetVolume(ctx, "pvc-slot")
	if err != nil {
		t.Fatalf("get volume: %v", err)
	}
	if latest.Status.Partitions[0].Slot == nil {
		t.Fatal("precondition: observed slot not persisted")
	}
	err = meshstor.UpdatePartitionSize(ctx, latest, uuid, 6*1024*1024*1024)
	if err != nil {
		t.Fatalf("update size: %v", err)
	}

	var got meshstorv1.MeshStorVolume
	err = cli.Get(ctx, client.ObjectKey{Name: "pvc-slot"}, &got)
	if err != nil {
		t.Fatalf("get: %v", err)
	}

	owners := slotFieldOwners(got.GetManagedFields())
	foundObserved := false
	for _, owner := range owners {
		if owner == k8s.FieldManagerObserved {
			foundObserved = true
		}
		if strings.HasPrefix(owner, k8s.FieldManagerIntent+"-") {
			t.Errorf("intent manager %q claimed .slot; it must stay observed-only", owner)
		}
	}
	if !foundObserved {
		t.Errorf(".slot owners = %v, want the observed manager %q to own it", owners, k8s.FieldManagerObserved)
	}
	if got.Status.Partitions[0].Slot == nil || *got.Status.Partitions[0].Slot != 2 {
		t.Errorf("slot value = %v, want 2 (observed value must survive the intent apply)", got.Status.Partitions[0].Slot)
	}
}
