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
	"github.com/meshstor/meshstor-csi/internal/k8s"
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
