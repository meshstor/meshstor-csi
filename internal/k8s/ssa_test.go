// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package k8s_test

import (
	"context"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/test/testenv"
)

//nolint:paralleltest // envtest apiserver is shared per-process
func TestEnvtest_IntentOwnsStateAfterApply(t *testing.T) {
	ctx := context.Background()
	cli := testenv.Start(t)
	testenv.SeedVolume(t, cli, "pvc-1")

	err := testenv.ApplyPartition(t, cli, "pvc-1", k8s.FieldManagerIntent, meshstorv1.MeshStorVolumePartition{
		NodeID: "node-a", NVMEoFNamespaceID: 1, State: k8s.StateRequested,
	}, true)
	if err != nil {
		t.Fatalf("intent apply: %v", err)
	}

	var got meshstorv1.MeshStorVolume
	err = cli.Get(ctx, client.ObjectKey{Name: "pvc-1"}, &got)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Status.Partitions[0].State != k8s.StateRequested {
		t.Fatalf("state = %q, want %q", got.Status.Partitions[0].State, k8s.StateRequested)
	}
}

//nolint:paralleltest // envtest apiserver is shared per-process
func TestEnvtest_ObservedOverridesIntentCreatedState(t *testing.T) {
	ctx := context.Background()
	cli := testenv.Start(t)
	meshstor := k8s.NewClient(cli)
	testenv.SeedVolume(t, cli, "pvc-1")

	// Intent seeds a partition with State=Created (force-owns state+updatedAt).
	err := meshstor.ApplyVolumeIntentPartition(ctx, "pvc-1", meshstorv1.MeshStorVolumePartition{
		NodeID: "node-a", NVMEoFNamespaceID: 1, State: k8s.StateCreated,
	})
	if err != nil {
		t.Fatalf("intent apply: %v", err)
	}

	// Observed transitions the entry to Synced. With ForceOwnership on the
	// observed Apply, the apiserver must accept and transfer ownership of
	// .state and .updatedAt to the observed manager.
	err = meshstor.ApplyVolumeObservedPartitions(ctx, "pvc-1", []meshstorv1.MeshStorVolumePartition{
		{NodeID: "node-a", NVMEoFNamespaceID: 1, State: k8s.StateSynced},
	})
	if err != nil {
		t.Fatalf("observed apply: %v", err)
	}

	var got meshstorv1.MeshStorVolume
	err = cli.Get(ctx, client.ObjectKey{Name: "pvc-1"}, &got)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if len(got.Status.Partitions) != 1 {
		t.Fatalf("partitions len = %d, want 1", len(got.Status.Partitions))
	}
	if got.Status.Partitions[0].State != k8s.StateSynced {
		t.Fatalf("state = %q, want %q", got.Status.Partitions[0].State, k8s.StateSynced)
	}

	// Verify managedFields ownership transferred: observed now owns state
	// for this entry.
	observedOwnsState := false
	for _, mf := range got.ManagedFields {
		if mf.Manager == k8s.FieldManagerObserved {
			observedOwnsState = true
			break
		}
	}
	if !observedOwnsState {
		t.Errorf("expected %q in managedFields after observed Apply; got managers = %v",
			k8s.FieldManagerObserved, managedFieldNames(got.ManagedFields))
	}
}

func managedFieldNames(mfs []metav1.ManagedFieldsEntry) []string {
	names := make([]string, 0, len(mfs))
	for _, mf := range mfs {
		names = append(names, mf.Manager)
	}

	return names
}

//nolint:paralleltest // envtest apiserver is shared per-process
func TestEnvtest_IntentForceOverridesObserved(t *testing.T) {
	ctx := context.Background()
	cli := testenv.Start(t)
	testenv.SeedVolume(t, cli, "pvc-1")

	_ = testenv.ApplyPartition(t, cli, "pvc-1", k8s.FieldManagerIntent, meshstorv1.MeshStorVolumePartition{
		NodeID: "node-a", NVMEoFNamespaceID: 1, State: k8s.StateCreated,
	}, false)
	_ = testenv.ApplyPartition(t, cli, "pvc-1", k8s.FieldManagerObserved, meshstorv1.MeshStorVolumePartition{
		NodeID: "node-a", NVMEoFNamespaceID: 1, State: k8s.StateSyncing,
	}, false)

	err := testenv.ApplyPartition(t, cli, "pvc-1", k8s.FieldManagerIntent, meshstorv1.MeshStorVolumePartition{
		NodeID: "node-a", NVMEoFNamespaceID: 1, State: k8s.StateReplacing,
	}, true)
	if err != nil {
		t.Fatalf("intent force apply: %v", err)
	}

	var got meshstorv1.MeshStorVolume
	err = cli.Get(ctx, client.ObjectKey{Name: "pvc-1"}, &got)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Status.Partitions[0].State != k8s.StateReplacing {
		t.Fatalf("state = %q, want %q", got.Status.Partitions[0].State, k8s.StateReplacing)
	}
}

//nolint:paralleltest,funlen // envtest apiserver is shared per-process; integration test covers full bulk-delete flow
func TestEnvtest_RequestVolumeAllPartitionsDeletion_PreservesIntentOwnership(t *testing.T) {
	ctx := context.Background()
	cli := testenv.Start(t)
	meshstor := k8s.NewClient(cli)
	testenv.SeedVolume(t, cli, "pvc-1")

	// Seed two partitions via intent SSA.
	err := meshstor.ApplyVolumeIntentPartition(ctx, "pvc-1", meshstorv1.MeshStorVolumePartition{
		NodeID: "node-a", NVMEoFNamespaceID: 1, State: k8s.StateCreated,
	})
	if err != nil {
		t.Fatalf("apply partition a: %v", err)
	}
	err = meshstor.ApplyVolumeIntentPartition(ctx, "pvc-1", meshstorv1.MeshStorVolumePartition{
		NodeID: "node-b", NVMEoFNamespaceID: 2, State: k8s.StateCreated,
	})
	if err != nil {
		t.Fatalf("apply partition b: %v", err)
	}

	// Fetch and bulk-delete via MergeFrom (non-partition field manager).
	latest, err := meshstor.GetVolume(ctx, "pvc-1")
	if err != nil {
		t.Fatalf("get latest: %v", err)
	}
	err = meshstor.RequestVolumeAllPartitionsDeletion(ctx, latest)
	if err != nil {
		t.Fatalf("bulk delete: %v", err)
	}

	got, err := meshstor.GetVolume(ctx, "pvc-1")
	if err != nil {
		t.Fatalf("get post-bulk: %v", err)
	}

	// Assertion A: intent managers (per-partition scoped) and non-partition
	// manager both present in managedFields. Intent managers are named
	// "<FieldManagerIntent>-<nodeID>-<nsID>" so check via prefix match.
	intentCount := 0
	hasNonPartition := false
	for _, mf := range got.ManagedFields {
		if mf.Manager == k8s.FieldManagerNonPartition {
			hasNonPartition = true
		}
		if strings.HasPrefix(mf.Manager, k8s.FieldManagerIntent+"-") {
			intentCount++
		}
	}
	if intentCount < 2 {
		t.Errorf("expected >=2 per-partition intent managers after bulk delete, got %d", intentCount)
	}
	if !hasNonPartition {
		t.Error("non-partition manager must own the bulk delete")
	}

	// Side-effect checks: phase and states.
	if got.Status.Phase != k8s.PhaseDeleting {
		t.Errorf("phase = %q, want %q", got.Status.Phase, k8s.PhaseDeleting)
	}
	if len(got.Status.Partitions) != 2 {
		t.Fatalf("partitions len = %d, want 2", len(got.Status.Partitions))
	}
	for _, p := range got.Status.Partitions {
		if p.State != k8s.StateDeleting {
			t.Errorf("partition (%s,%d) state = %q, want %q",
				p.NodeID, p.NVMEoFNamespaceID, p.State, k8s.StateDeleting)
		}
	}

	// Assertion C: intent SSA still merges by list-map key.
	err = meshstor.ApplyVolumeIntentPartition(ctx, "pvc-1", meshstorv1.MeshStorVolumePartition{
		NodeID: "node-a", NVMEoFNamespaceID: 1, State: "Deleted",
	})
	if err != nil {
		t.Fatalf("intent SSA must still work after bulk delete: %v", err)
	}

	got, err = meshstor.GetVolume(ctx, "pvc-1")
	if err != nil {
		t.Fatalf("get post-reapply: %v", err)
	}
	if len(got.Status.Partitions) != 2 {
		t.Fatalf("post-reapply partitions len = %d, want 2 (intent Apply must merge by key)", len(got.Status.Partitions))
	}
	foundA := false
	for _, p := range got.Status.Partitions {
		if p.NodeID == "node-a" && p.NVMEoFNamespaceID == 1 {
			foundA = true
			if p.State != "Deleted" {
				t.Errorf("node-a state = %q, want %q", p.State, "Deleted")
			}
		}
	}
	if !foundA {
		t.Errorf("expected (node-a,1) after re-apply; partitions = %+v", got.Status.Partitions)
	}
}

//nolint:paralleltest,funlen // envtest apiserver is shared per-process; integration test exercises full merge-patch flow
func TestEnvtest_ReplaceVolumeStatusPartitions(t *testing.T) {
	ctx := context.Background()
	cli := testenv.Start(t)
	meshstor := k8s.NewClient(cli)
	testenv.SeedVolume(t, cli, "pvc-1")

	// Seed three intent-owned partitions, each with a distinct PartitionUUID
	// so we can verify the caller-passes-full-structs contract post-replace.
	seeds := []meshstorv1.MeshStorVolumePartition{
		{NodeID: "node-a", NVMEoFNamespaceID: 1, PartitionUUID: "uuid-a", State: k8s.StateCreated},
		{NodeID: "node-b", NVMEoFNamespaceID: 2, PartitionUUID: "uuid-b", State: k8s.StateCreated},
		{NodeID: "node-c", NVMEoFNamespaceID: 3, PartitionUUID: "uuid-c", State: k8s.StateCreated},
	}
	var err error
	for _, p := range seeds {
		err = meshstor.ApplyVolumeIntentPartition(ctx, "pvc-1", p)
		if err != nil {
			t.Fatalf("seed partition (%s,%d): %v", p.NodeID, p.NVMEoFNamespaceID, err)
		}
	}

	// Build a 2-partition survivor set directly. We carry PartitionUUID
	// forward (full-struct contract) and mutate State so the MergeFrom
	// actually changes field values — otherwise the apiserver records no
	// new manager ownership against values that already match.
	survivors := []meshstorv1.MeshStorVolumePartition{
		{NodeID: "node-a", NVMEoFNamespaceID: 1, PartitionUUID: "uuid-a", State: k8s.StateSynced},
		{NodeID: "node-b", NVMEoFNamespaceID: 2, PartitionUUID: "uuid-b", State: k8s.StateSynced},
	}

	err = meshstor.ReplaceVolumeStatusPartitions(ctx, "pvc-1", survivors)
	if err != nil {
		t.Fatalf("replace: %v", err)
	}

	got, err := meshstor.GetVolume(ctx, "pvc-1")
	if err != nil {
		t.Fatalf("get after replace: %v", err)
	}
	if len(got.Status.Partitions) != 2 {
		t.Fatalf("partitions len = %d, want 2", len(got.Status.Partitions))
	}

	// PartitionUUIDs must survive the replace since the caller passed full structs.
	gotUUIDs := map[string]bool{}
	for _, p := range got.Status.Partitions {
		gotUUIDs[p.PartitionUUID] = true
	}
	if !gotUUIDs["uuid-a"] || !gotUUIDs["uuid-b"] {
		t.Errorf("expected uuid-a and uuid-b in partitions; got UUIDs = %v", gotUUIDs)
	}
	if gotUUIDs["uuid-c"] {
		t.Error("uuid-c should have been removed")
	}

	// non-partition manager must own .status.partitions after the merge patch.
	hasNonPartition := false
	for _, mf := range got.ManagedFields {
		if mf.Manager == k8s.FieldManagerNonPartition {
			hasNonPartition = true
			break
		}
	}
	if !hasNonPartition {
		t.Errorf("expected %q in managedFields; got managers = %v",
			k8s.FieldManagerNonPartition, managedFieldNames(got.ManagedFields))
	}
}

//nolint:paralleltest // envtest apiserver is shared per-process
func TestEnvtest_DuplicateListMapKeyRejected(t *testing.T) {
	ctx := context.Background()
	cli := testenv.Start(t)
	testenv.SeedVolume(t, cli, "pvc-1")

	// Status subresource is stripped on Create, so duplicate-key validation
	// only kicks in on a subsequent Status update. Use Status().Update with
	// two partitions sharing (nodeID, nvmeofNamespaceID) — the apiserver
	// must reject this by the CRD's x-kubernetes-list-type: map schema.
	var got meshstorv1.MeshStorVolume
	err := cli.Get(ctx, client.ObjectKey{Name: "pvc-1"}, &got)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	got.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: "node-a", NVMEoFNamespaceID: 1, State: k8s.StateCreated},
		{NodeID: "node-a", NVMEoFNamespaceID: 1, State: k8s.StateCreated},
	}
	err = cli.Status().Update(ctx, &got)
	if err == nil {
		t.Fatal("expected error for duplicate key, got nil")
	}
}
