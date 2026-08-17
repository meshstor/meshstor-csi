// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package k8s

import (
	"context"
	"testing"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
)

// TestBuildObservedSnapshotIsComplete pins the full-snapshot rule at the
// property level: every non-replaced CR entry yields a full observed entry and
// every replaced-state entry yields a generation-only entry — omission would
// release SSA ownership and delete the omitted entry's fields.
func TestBuildObservedSnapshotIsComplete(t *testing.T) {
	t.Parallel()

	gen := int64(4)
	latest := &meshstorv1.MeshStorVolume{}
	latest.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: "n1", NVMEoFNamespaceID: 1, State: StateSynced, PartitionUUID: "77777701-aaaa-0000-0000-000000000001", Generation: &gen},
		{NodeID: "n1", NVMEoFNamespaceID: 2, State: StateReplacing, PartitionUUID: "77777702-bbbb-0000-0000-000000000001", Generation: &gen},
	}
	observed, _ := buildObservedSnapshot(context.Background(), latest, nil, "ms0")
	if len(observed) != 2 {
		t.Fatalf("snapshot dropped entries: %d, want 2", len(observed))
	}
	if observed[0].State == "" || observed[0].Generation == nil || *observed[0].Generation != 4 {
		t.Fatalf("full entry malformed: %+v", observed[0])
	}
	if observed[1].State != "" || observed[1].UpdatedAt != nil || observed[1].Generation == nil || *observed[1].Generation != 4 {
		t.Fatalf("generation-only entry malformed: %+v", observed[1])
	}
}
