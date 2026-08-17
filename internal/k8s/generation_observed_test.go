// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package k8s_test

import (
	"context"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/test/testenv"
)

// A generation-only entry (replaced state) keeps its Generation
// alive through the observed apply WITHOUT touching .state or .updatedAt —
// the updatedAt stamp exclusion is what keeps crOnlyDeleteSettleDelay running.
//
//nolint:paralleltest // envtest apiserver is shared per-process
func TestEnvtest_GenerationOnlyEmissionKeepsRankAndTimer(t *testing.T) {
	ctx := context.Background()
	cli := testenv.Start(t)
	meshstor := k8s.NewClient(cli)
	testenv.SeedVolume(t, cli, "pvc-1")

	// Intent creates a Deleting entry with a known UpdatedAt. Truncate to
	// whole seconds: NewVolumeStatusApplyObj serializes RFC3339 (second
	// precision), so a nanosecond-bearing fixture could never round-trip.
	past := metav1.Time{Time: time.Now().Add(-2 * time.Minute).Truncate(time.Second)}
	err := meshstor.ApplyVolumeIntentPartition(ctx, "pvc-1", meshstorv1.MeshStorVolumePartition{
		NodeID: "node-a", NVMEoFNamespaceID: 1, State: k8s.StateDeleting,
		PartitionUUID: "77777701-aaaa-0000-0000-000000000001", UpdatedAt: &past,
	})
	if err != nil {
		t.Fatalf("intent: %v", err)
	}
	// Observed previously ranked it (before it became Deleting).
	five := int64(5)
	err = meshstor.ApplyVolumeObservedPartitions(ctx, "pvc-1", []meshstorv1.MeshStorVolumePartition{
		{NodeID: "node-a", NVMEoFNamespaceID: 1, Generation: &five}, // generation-only: State == ""
	})
	if err != nil {
		t.Fatalf("observed generation-only: %v", err)
	}

	var got meshstorv1.MeshStorVolume
	err = cli.Get(ctx, client.ObjectKey{Name: "pvc-1"}, &got)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	entry := got.Status.Partitions[0]
	if entry.Generation == nil || *entry.Generation != 5 {
		t.Fatalf("generation-only emission lost rank: %v", entry.Generation)
	}
	if entry.State != k8s.StateDeleting {
		t.Fatalf("generation-only emission touched state: %q", entry.State)
	}
	if entry.UpdatedAt == nil || entry.UpdatedAt.Unix() != past.Unix() {
		t.Fatalf("generation-only emission refreshed updatedAt (timer reset): %v", entry.UpdatedAt)
	}
}
