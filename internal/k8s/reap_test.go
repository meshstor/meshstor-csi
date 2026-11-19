// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package k8s_test

import (
	"context"
	"math"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/test/testenv"
)

// The three members seedThreeSynced puts in place: the tests rank uuid-a in
// between and reap uuid-c.
const (
	bumpedUUID    = "uuid-a"
	bystanderUUID = "uuid-b"
	reapedUUID    = "uuid-c"
)

// seedThreeSynced puts three intent-owned Synced entries on node-a/b/c into
// the named volume.
func seedThreeSynced(t *testing.T, meshstor *k8s.Client, name string) {
	t.Helper()
	seeds := []meshstorv1.MeshStorVolumePartition{
		{NodeID: "node-a", NVMEoFNamespaceID: 1, PartitionUUID: bumpedUUID, State: k8s.StateSynced},
		{NodeID: "node-b", NVMEoFNamespaceID: 2, PartitionUUID: bystanderUUID, State: k8s.StateSynced},
		{NodeID: "node-c", NVMEoFNamespaceID: 3, PartitionUUID: reapedUUID, State: k8s.StateSynced},
	}
	for _, partition := range seeds {
		err := meshstor.ApplyVolumeIntentPartition(context.Background(), name, partition)
		if err != nil {
			t.Fatalf("seed %s: %v", partition.PartitionUUID, err)
		}
	}
}

// A write landing between the reap's read and its patch survives the reap:
// the patch carries the read's resourceVersion, so the stale attempt 409s and
// the retry recomputes the survivors from a fresh read.
//
//nolint:paralleltest // envtest apiserver is shared per-process; gomonkey patches a method
func TestEnvtest_ReapRetriesAStaleReadAndKeepsTheConcurrentBump(t *testing.T) {
	ctx := context.Background()
	cli := testenv.Start(t)
	meshstor := k8s.NewClient(cli)
	testenv.SeedVolume(t, cli, "pvc-1")
	seedThreeSynced(t, meshstor, "pvc-1")

	stale, err := meshstor.GetVolume(ctx, "pvc-1")
	if err != nil {
		t.Fatalf("read before the bump: %v", err)
	}
	// The write in between: uuid-a is ranked after the reap's first read.
	err = meshstor.ApplyVolumeObservedPartitions(ctx, "pvc-1", []meshstorv1.MeshStorVolumePartition{
		{NodeID: "node-a", NVMEoFNamespaceID: 1, State: k8s.StateSynced, Generation: ptr64(5)},
	})
	if err != nil {
		t.Fatalf("bump uuid-a: %v", err)
	}
	calls := patchStaleGetVolume(t, cli, stale, 1)

	remaining, err := meshstor.ReapVolumeStatusPartitions(ctx, "pvc-1", map[string]bool{reapedUUID: true})
	if err != nil {
		t.Fatalf("reap: %v", err)
	}
	if remaining != 2 {
		t.Errorf("remaining = %d, want 2", remaining)
	}
	if *calls != 2 {
		t.Errorf("GetVolume calls = %d, want 2 (the stale read, then the fresh one)", *calls)
	}

	var got meshstorv1.MeshStorVolume
	err = cli.Get(ctx, client.ObjectKey{Name: "pvc-1"}, &got)
	if err != nil {
		t.Fatalf("get after reap: %v", err)
	}
	if len(got.Status.Partitions) != 2 {
		t.Fatalf("partitions = %+v, want %s and %s", got.Status.Partitions, bumpedUUID, bystanderUUID)
	}
	for _, partition := range got.Status.Partitions {
		if partition.PartitionUUID == reapedUUID {
			t.Errorf("%s survived the reap: %+v", reapedUUID, partition)
		}
		if partition.PartitionUUID == bumpedUUID && (partition.Generation == nil || *partition.Generation != 5) {
			t.Errorf("%s generation = %d, want 5 (the bump landed between read and patch)", bumpedUUID, k8s.GenerationValue(partition))
		}
	}
}

// A conflict the retries cannot resolve surfaces as-is and writes nothing:
// the requested UUID stays, and so does the rank written in between.
//
//nolint:paralleltest // envtest apiserver is shared per-process; gomonkey patches a method
func TestEnvtest_ReapSurfacesAnUnresolvedConflictAndWritesNothing(t *testing.T) {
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
	patchStaleGetVolume(t, cli, stale, math.MaxInt)

	_, err = meshstor.ReapVolumeStatusPartitions(ctx, "pvc-1", map[string]bool{reapedUUID: true})
	if !apierrors.IsConflict(err) {
		t.Fatalf("err = %v, want a conflict", err)
	}

	var got meshstorv1.MeshStorVolume
	err = cli.Get(ctx, client.ObjectKey{Name: "pvc-1"}, &got)
	if err != nil {
		t.Fatalf("get after reap: %v", err)
	}
	if len(got.Status.Partitions) != 3 {
		t.Fatalf("partitions = %+v, want all three untouched", got.Status.Partitions)
	}
	for _, partition := range got.Status.Partitions {
		if partition.PartitionUUID == bumpedUUID && (partition.Generation == nil || *partition.Generation != 5) {
			t.Errorf("%s generation = %d, want 5 (nothing may be written on a conflict)", bumpedUUID, k8s.GenerationValue(partition))
		}
	}
}

// A state-less entry without identity carries only the fields the observed
// manager owns. No reconcile can reach it — the reap keys on UUID, the member
// match refuses a blank identity — and with the array stopped no observe tick
// runs to release it, so the reap drops it or the CR never converges to empty.
//
//nolint:paralleltest // envtest apiserver is shared per-process
func TestEnvtest_ReapDropsZombieEntries(t *testing.T) {
	const deletingUUID = "77777701-aaaa-0000-0000-000000000001"
	ctx := context.Background()
	cli := testenv.Start(t)
	meshstor := k8s.NewClient(cli)
	testenv.SeedVolume(t, cli, "pvc-1")

	// A real Deleting entry and a zombie: generation only, no UUID, no state.
	err := meshstor.ApplyVolumeIntentPartition(ctx, "pvc-1", meshstorv1.MeshStorVolumePartition{
		NodeID: "node-a", NVMEoFNamespaceID: 1, State: k8s.StateDeleting, PartitionUUID: deletingUUID,
	})
	if err != nil {
		t.Fatalf("seed deleting: %v", err)
	}
	err = meshstor.ApplyVolumeObservedPartitions(ctx, "pvc-1", []meshstorv1.MeshStorVolumePartition{
		{NodeID: "node-a", NVMEoFNamespaceID: 2, Generation: ptr64(9)},
	})
	if err != nil {
		t.Fatalf("seed zombie: %v", err)
	}

	remaining, err := meshstor.ReapVolumeStatusPartitions(ctx, "pvc-1", map[string]bool{deletingUUID: true})
	if err != nil {
		t.Fatalf("reap: %v", err)
	}
	if remaining != 0 {
		var got meshstorv1.MeshStorVolume
		_ = cli.Get(ctx, client.ObjectKey{Name: "pvc-1"}, &got)
		t.Fatalf("remaining = %d, want 0 (the zombie must be dropped); partitions: %+v", remaining, got.Status.Partitions)
	}
}

// The benign path the reap never sees: on a healthy owner one observe tick
// drops a state-less generation-only entry by itself. buildObservedSnapshot
// omits it from the observed apply body, so the SSA list-map release removes
// it, while the live full member observed beside it keeps its state.
//
//nolint:paralleltest,funlen // envtest apiserver is shared per-process; integration scenario
func TestEnvtest_ObserveDropsMountedZombie(t *testing.T) {
	const fullUUID = "77777770-abcd-4000-8000-000000000001"
	ctx := devicecache.NewContext(context.Background())
	cli := testenv.Start(t)
	meshstor := k8s.NewClient(cli)
	testenv.SeedVolume(t, cli, "pvc-heal")

	// This node owns the volume, so the ownership-conditioned observed apply
	// is not skipped.
	err := meshstor.UpdateVolumeNodeName(ctx, "pvc-heal", "node-this")
	if err != nil {
		t.Fatalf("claim owner: %v", err)
	}

	// A live, mounted full member: intent owns its UUID, observed its Synced
	// state. Beside it, the zombie.
	err = meshstor.ApplyVolumeIntentPartition(ctx, "pvc-heal", meshstorv1.MeshStorVolumePartition{
		NodeID: "node-this", NVMEoFNamespaceID: 1, PartitionUUID: fullUUID, State: k8s.StateCreated,
	})
	if err != nil {
		t.Fatalf("seed full member: %v", err)
	}
	err = meshstor.ApplyVolumeObservedPartitions(ctx, "pvc-heal", []meshstorv1.MeshStorVolumePartition{
		{NodeID: "node-this", NVMEoFNamespaceID: 1, State: k8s.StateSynced},
		{NodeID: "node-this", NVMEoFNamespaceID: 2, Generation: ptr64(9)},
	})
	if err != nil {
		t.Fatalf("seed observed (full + zombie): %v", err)
	}

	// Live MD: exactly one member, matching the full entry by UUID, in sync.
	// The zombie (nsid 2) has no live member.
	devicecache.Preload(ctx, []blkid.DeviceInfo{
		{
			Name:          "nvme0n1p1",
			PartitionUUID: fullUUID,
			Holders:       []string{"ms0"},
			MDState:       "in_sync",
		},
		operationalAnchor("ms0"),
	})

	latest, err := meshstor.GetVolume(ctx, "pvc-heal")
	if err != nil {
		t.Fatalf("get volume: %v", err)
	}
	err = meshstor.UpdateVolumePartitionStatesByMDName(ctx, latest, "node-this", "ms0")
	if err != nil {
		t.Fatalf("observe tick: %v", err)
	}

	var got meshstorv1.MeshStorVolume
	err = cli.Get(ctx, client.ObjectKey{Name: "pvc-heal"}, &got)
	if err != nil {
		t.Fatalf("get after observe: %v", err)
	}
	if len(got.Status.Partitions) != 1 {
		t.Fatalf("partitions len = %d, want 1 (the zombie must self-heal away); partitions: %+v", len(got.Status.Partitions), got.Status.Partitions)
	}
	survivor := got.Status.Partitions[0]
	if survivor.NVMEoFNamespaceID != 1 || survivor.PartitionUUID != fullUUID {
		t.Fatalf("survivor is not the full member: %+v", survivor)
	}
	if survivor.State != k8s.StateSynced {
		t.Errorf("survivor state = %q, want %q (the full member keeps its state)", survivor.State, k8s.StateSynced)
	}
}
