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

// A rank written between the read and the whole-array Deleting rewrite
// survives it: the patch carries the read's resourceVersion, so the stale
// attempt 409s and the retry re-reads before marking.
//
//nolint:paralleltest // envtest apiserver is shared per-process; gomonkey patches a method
func TestEnvtest_RequestVolumeAllPartitionsDeletion_RetriesAStaleRead(t *testing.T) {
	ctx := context.Background()
	cli := testenv.Start(t)
	meshstor := k8s.NewClient(cli)
	testenv.SeedVolume(t, cli, "pvc-1")
	seedThreeSynced(t, meshstor, "pvc-1")

	stale, err := meshstor.GetVolume(ctx, "pvc-1")
	if err != nil {
		t.Fatalf("read before the bump: %v", err)
	}
	err = meshstor.ApplyVolumeObservedPartitions(ctx, "pvc-1", []meshstorv1.MeshStorVolumePartition{
		{NodeID: "node-a", NVMEoFNamespaceID: 1, State: k8s.StateSynced, Generation: ptr64(5)},
	})
	if err != nil {
		t.Fatalf("bump uuid-a: %v", err)
	}
	calls := patchStaleGetVolume(t, cli, stale, 1)

	err = meshstor.RequestVolumeAllPartitionsDeletion(ctx, stale)
	if err != nil {
		t.Fatalf("request deletion: %v", err)
	}
	if *calls != 2 {
		t.Errorf("GetVolume calls = %d, want 2 (the stale read, then the fresh one)", *calls)
	}

	var got meshstorv1.MeshStorVolume
	err = cli.Get(ctx, client.ObjectKey{Name: "pvc-1"}, &got)
	if err != nil {
		t.Fatalf("get after request: %v", err)
	}
	if got.Status.Phase != k8s.PhaseDeleting {
		t.Errorf("phase = %q, want %q", got.Status.Phase, k8s.PhaseDeleting)
	}
	for _, partition := range got.Status.Partitions {
		if partition.State != k8s.StateDeleting {
			t.Errorf("%s state = %q, want %q", partition.PartitionUUID, partition.State, k8s.StateDeleting)
		}
		if partition.PartitionUUID == bumpedUUID && (partition.Generation == nil || *partition.Generation != 5) {
			t.Errorf("%s generation = %d, want 5 (the bump landed between read and patch)", bumpedUUID, k8s.GenerationValue(partition))
		}
	}
}

// The survivor contract: entries not in removedUUIDs ride the reap untouched —
// UUID, state and the observed-owned generation — while the reaped entry is
// gone. Distinct generations tell the two survivors apart.
//
//nolint:paralleltest,funlen // envtest apiserver is shared per-process; integration test exercises the full reap flow
func TestEnvtest_ReapVolumeStatusPartitions(t *testing.T) {
	ctx := context.Background()
	cli := testenv.Start(t)
	meshstor := k8s.NewClient(cli)
	testenv.SeedVolume(t, cli, "pvc-1")

	// Seed three intent-owned partitions, each with a distinct PartitionUUID.
	seeds := []meshstorv1.MeshStorVolumePartition{
		{NodeID: "node-a", NVMEoFNamespaceID: 1, PartitionUUID: "uuid-a", State: k8s.StateSynced},
		{NodeID: "node-b", NVMEoFNamespaceID: 2, PartitionUUID: "uuid-b", State: k8s.StateSynced},
		{NodeID: "node-c", NVMEoFNamespaceID: 3, PartitionUUID: "uuid-c", State: k8s.StateSynced},
	}
	var err error
	for _, p := range seeds {
		err = meshstor.ApplyVolumeIntentPartition(ctx, "pvc-1", p)
		if err != nil {
			t.Fatalf("seed partition (%s,%d): %v", p.NodeID, p.NVMEoFNamespaceID, err)
		}
	}

	// Stamp distinct observed generations on the two survivors so the pin can
	// prove generation rides the reap untouched (and discriminate them).
	err = meshstor.ApplyVolumeObservedPartitions(ctx, "pvc-1", []meshstorv1.MeshStorVolumePartition{
		{NodeID: "node-a", NVMEoFNamespaceID: 1, State: k8s.StateSynced, Generation: ptr64(5)},
		{NodeID: "node-b", NVMEoFNamespaceID: 2, State: k8s.StateSynced, Generation: ptr64(6)},
	})
	if err != nil {
		t.Fatalf("seed generations: %v", err)
	}

	// Reap uuid-c only; uuid-a and uuid-b are survivors.
	remaining, err := meshstor.ReapVolumeStatusPartitions(ctx, "pvc-1", "node-c", map[string]bool{"uuid-c": true})
	if err != nil {
		t.Fatalf("reap: %v", err)
	}
	if remaining != 2 {
		t.Fatalf("remaining = %d, want 2", remaining)
	}

	got, err := meshstor.GetVolume(ctx, "pvc-1")
	if err != nil {
		t.Fatalf("get after reap: %v", err)
	}
	if len(got.Status.Partitions) != 2 {
		t.Fatalf("partitions len = %d, want 2", len(got.Status.Partitions))
	}

	byUUID := map[string]meshstorv1.MeshStorVolumePartition{}
	for _, p := range got.Status.Partitions {
		byUUID[p.PartitionUUID] = p
	}
	survivorA, okA := byUUID["uuid-a"]
	survivorB, okB := byUUID["uuid-b"]
	if !okA || !okB {
		t.Fatalf("expected uuid-a and uuid-b to survive; got %+v", got.Status.Partitions)
	}
	if _, gone := byUUID["uuid-c"]; gone {
		t.Error("uuid-c should have been reaped")
	}
	// State survives.
	if survivorA.State != k8s.StateSynced || survivorB.State != k8s.StateSynced {
		t.Errorf("survivor state not preserved: a=%q b=%q", survivorA.State, survivorB.State)
	}
	// Generation survives — and the two survivors keep their DISTINCT ranks.
	if survivorA.Generation == nil || *survivorA.Generation != 5 {
		t.Errorf("survivor uuid-a generation = %v, want %d", survivorA.Generation, 5)
	}
	if survivorB.Generation == nil || *survivorB.Generation != 6 {
		t.Errorf("survivor uuid-b generation = %v, want %d", survivorB.Generation, 6)
	}

	// non-partition manager must own .status.partitions after the reap patch.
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
