// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package k8s_test

import (
	"context"
	"testing"

	"sigs.k8s.io/controller-runtime/pkg/client"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/test/testenv"
)

// Generation on the intent path is decided inside ApplyVolumeIntentPartition
// against a live CR read: an identity new to the node lands an explicit
// generation:0, a re-apply of a known identity leaves the observed-owned rank
// untouched, and a Generation value carried in by the caller is never
// written.
//
//nolint:paralleltest // envtest apiserver is shared per-process
func TestEnvtest_IntentZeroesNewIdentitiesAndPreservesKnownRanks(t *testing.T) {
	ctx := context.Background()
	cli := testenv.Start(t)
	meshstor := k8s.NewClient(cli)
	testenv.SeedVolume(t, cli, "pvc-1")

	// A brand-new identity: the apply itself must seize generation to 0.
	err := meshstor.ApplyVolumeIntentPartition(ctx, "pvc-1", meshstorv1.MeshStorVolumePartition{
		NodeID: "node-a", NVMEoFNamespaceID: 1, State: k8s.StateCreated,
		PartitionUUID: "77777701-aaaa-0000-0000-000000000001",
	})
	if err != nil {
		t.Fatalf("new-identity apply: %v", err)
	}
	var got meshstorv1.MeshStorVolume
	err = cli.Get(ctx, client.ObjectKey{Name: "pvc-1"}, &got)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Status.Partitions[0].Generation == nil || *got.Status.Partitions[0].Generation != 0 {
		t.Fatalf("new identity did not zero generation: %v", got.Status.Partitions[0].Generation)
	}

	// Observed bumps the member's rank to 7.
	seven := int64(7)
	err = meshstor.ApplyVolumeObservedPartitions(ctx, "pvc-1", []meshstorv1.MeshStorVolumePartition{
		{NodeID: "node-a", NVMEoFNamespaceID: 1, State: k8s.StateSynced, Generation: &seven},
	})
	if err != nil {
		t.Fatalf("observed apply: %v", err)
	}

	// Re-apply of the SAME identity carrying a stale ptr(99) — the shape a
	// caller produces by cloning an entry from an old CR read. The carry must
	// be discarded (99 lands ⇒ carried values seize the field) and the known
	// identity must not be re-zeroed (0 lands ⇒ the new-identity test broke);
	// only 7 may survive.
	ninetyNine := int64(99)
	err = meshstor.ApplyVolumeIntentPartition(ctx, "pvc-1", meshstorv1.MeshStorVolumePartition{
		NodeID: "node-a", NVMEoFNamespaceID: 1, State: k8s.StateSynced,
		PartitionUUID: "77777701-aaaa-0000-0000-000000000001", Generation: &ninetyNine,
	})
	if err != nil {
		t.Fatalf("re-apply: %v", err)
	}
	err = cli.Get(ctx, client.ObjectKey{Name: "pvc-1"}, &got)
	if err != nil {
		t.Fatalf("get 2: %v", err)
	}
	if got.Status.Partitions[0].Generation == nil || *got.Status.Partitions[0].Generation != 7 {
		t.Fatalf("re-apply of a known identity changed generation: %v", got.Status.Partitions[0].Generation)
	}

	// A NEW UUID at the same key is a new identity (a member replaced under a
	// reused key): the predecessor's rank must not survive onto it.
	err = meshstor.ApplyVolumeIntentPartition(ctx, "pvc-1", meshstorv1.MeshStorVolumePartition{
		NodeID: "node-a", NVMEoFNamespaceID: 1, State: k8s.StateCreated,
		PartitionUUID: "77777701-bbbb-0000-0000-000000000001",
	})
	if err != nil {
		t.Fatalf("replaced-identity apply: %v", err)
	}
	err = cli.Get(ctx, client.ObjectKey{Name: "pvc-1"}, &got)
	if err != nil {
		t.Fatalf("get 3: %v", err)
	}
	if got.Status.Partitions[0].Generation == nil || *got.Status.Partitions[0].Generation != 0 {
		t.Fatalf("replaced identity did not zero generation: %v", got.Status.Partitions[0].Generation)
	}
}
