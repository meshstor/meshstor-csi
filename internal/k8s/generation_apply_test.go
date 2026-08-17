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

// A Generation value carried into an intent apply from a stale CR read must
// never be written: intent nils the observed-owned field, so a re-apply can
// neither seize the field nor replay an old rank over a newer one.
//
//nolint:paralleltest // envtest apiserver is shared per-process
func TestEnvtest_IntentNeverCarriesGeneration(t *testing.T) {
	ctx := context.Background()
	cli := testenv.Start(t)
	meshstor := k8s.NewClient(cli)
	testenv.SeedVolume(t, cli, "pvc-1")

	// Observed owns generation=7 on the entry.
	seven := int64(7)
	err := meshstor.ApplyVolumeObservedPartitions(ctx, "pvc-1", []meshstorv1.MeshStorVolumePartition{
		{NodeID: "node-a", NVMEoFNamespaceID: 1, State: k8s.StateSynced, Generation: &seven},
	})
	if err != nil {
		t.Fatalf("observed apply: %v", err)
	}

	// The carried value deliberately DIFFERS from the observed-owned one
	// (99 vs 7): if the unconditional nil were ever removed, ForceOwnership
	// would seize the field and persist 99, failing the stays-7 assertion
	// loudly. Carrying ptr(7) here would be non-discriminating — the readback
	// shows 7 whether or not the nil ran.
	ninetyNine := int64(99)
	err = meshstor.ApplyVolumeIntentPartition(ctx, "pvc-1", meshstorv1.MeshStorVolumePartition{
		NodeID: "node-a", NVMEoFNamespaceID: 1, State: k8s.StateSynced,
		PartitionUUID: "77777701-aaaa-0000-0000-000000000001", Generation: &ninetyNine,
	})
	if err != nil {
		t.Fatalf("intent apply: %v", err)
	}
	var got meshstorv1.MeshStorVolume
	err = cli.Get(ctx, client.ObjectKey{Name: "pvc-1"}, &got)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Status.Partitions[0].Generation == nil || *got.Status.Partitions[0].Generation != 7 {
		t.Fatalf("intent apply changed generation: %v", got.Status.Partitions[0].Generation)
	}
}
