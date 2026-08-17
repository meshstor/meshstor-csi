// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package k8s //nolint:testpackage // exercises the unexported zeroing predicate

import (
	"testing"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
)

const (
	uuidRanked   = "77777701-aaaa-0000-0000-000000000001"
	uuidUnranked = "77777702-bbbb-0000-0000-000000000001"
	uuidFresh    = "77777703-cccc-0000-0000-000000000001"
)

func TestNeedsGenerationZero(t *testing.T) {
	t.Parallel()

	seven := int64(7)
	entries := []meshstorv1.MeshStorVolumePartition{
		// A live, ranked member.
		{NodeID: "n1", NVMEoFNamespaceID: 1, PartitionUUID: uuidRanked, State: StateSynced, Generation: &seven},
		// A member that exists on disk but has never been bumped.
		{NodeID: "n1", NVMEoFNamespaceID: 2, PartitionUUID: uuidUnranked, State: StateCreated},
		// A generation-only leftover: a reaped member's rank re-inserted at a
		// bare key by an in-flight observed apply (no UUID, no state).
		{NodeID: "n3", NVMEoFNamespaceID: 1, Generation: &seven},
	}

	tests := map[string]struct {
		newPartition meshstorv1.MeshStorVolumePartition
		want         bool
	}{
		"absent key, created partition": {
			newPartition: meshstorv1.MeshStorVolumePartition{NodeID: "n1", NVMEoFNamespaceID: 3, PartitionUUID: uuidFresh, State: StateCreated},
			want:         true,
		},
		"absent key, requested placeholder": {
			newPartition: meshstorv1.MeshStorVolumePartition{NodeID: "n2", NVMEoFNamespaceID: 1, State: StateRequested},
			want:         false,
		},
		"absent key, uuid without a state": {
			newPartition: meshstorv1.MeshStorVolumePartition{NodeID: "n1", NVMEoFNamespaceID: 3, PartitionUUID: uuidFresh},
			want:         false,
		},
		"ranked key, same identity re-applied": {
			newPartition: meshstorv1.MeshStorVolumePartition{NodeID: "n1", NVMEoFNamespaceID: 1, PartitionUUID: uuidRanked, State: StateSynced},
			want:         false,
		},
		"ranked key, identity replaced": {
			newPartition: meshstorv1.MeshStorVolumePartition{NodeID: "n1", NVMEoFNamespaceID: 1, PartitionUUID: uuidFresh, State: StateCreated},
			want:         true,
		},
		"unranked key, partition reaches a real state": {
			newPartition: meshstorv1.MeshStorVolumePartition{NodeID: "n1", NVMEoFNamespaceID: 2, PartitionUUID: uuidUnranked, State: StateSynced},
			want:         true,
		},
		"unranked key, still requested": {
			newPartition: meshstorv1.MeshStorVolumePartition{NodeID: "n1", NVMEoFNamespaceID: 2, PartitionUUID: uuidUnranked, State: StateRequested},
			want:         false,
		},
		"leftover rank, fresh identity lands on the key": {
			newPartition: meshstorv1.MeshStorVolumePartition{NodeID: "n3", NVMEoFNamespaceID: 1, PartitionUUID: uuidFresh, State: StateCreated},
			want:         true,
		},
		"leftover rank, requested placeholder does not disturb it": {
			newPartition: meshstorv1.MeshStorVolumePartition{NodeID: "n3", NVMEoFNamespaceID: 1, State: StateRequested},
			want:         false,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got := needsGenerationZero(entries, test.newPartition)
			if got != test.want {
				t.Fatalf("needsGenerationZero(%+v) = %v, want %v", test.newPartition, got, test.want)
			}
		})
	}
}
