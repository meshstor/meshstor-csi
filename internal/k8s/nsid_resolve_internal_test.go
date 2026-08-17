// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package k8s //nolint:testpackage // exercises the unexported NSID resolver

import (
	"errors"
	"slices"
	"testing"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

const (
	uuidMember = "77777701-aaaa-0000-0000-000000000001"
	uuidSpare  = "77777701-0bbb-0000-0000-000000000001"
	uuidSecond = "77777702-cccc-0000-0000-000000000001"
)

//nolint:funlen // a table of cases, not complexity
func TestResolveLocalPartitionNSIDs(t *testing.T) {
	t.Parallel()

	volume := func(pool []uint32, partitions ...meshstorv1.MeshStorVolumePartition) *meshstorv1.MeshStorVolume {
		return &meshstorv1.MeshStorVolume{
			Spec:   meshstorv1.MeshStorVolumeSpec{NVMEoFNamespaceIDs: pool},
			Status: meshstorv1.MeshStorVolumeStatus{Partitions: partitions},
		}
	}
	onDisk := func(uuids ...string) []blkid.DeviceInfo {
		devices := make([]blkid.DeviceInfo, 0, len(uuids))
		for _, uuid := range uuids {
			devices = append(devices, blkid.DeviceInfo{PartitionUUID: uuid})
		}

		return devices
	}

	tests := map[string]struct {
		volumeCR *meshstorv1.MeshStorVolume
		local    []blkid.DeviceInfo
		want     []uint32
		wantErr  error
	}{
		"recorded partition keeps its nsid regardless of list position": {
			volumeCR: volume([]uint32{1, 2},
				meshstorv1.MeshStorVolumePartition{NodeID: "n1", NVMEoFNamespaceID: 2, PartitionUUID: uuidSpare, State: StateSynced},
			),
			local: onDisk(uuidSpare),
			want:  []uint32{2},
		},
		"expansion window: both recorded, spare sorts first, neither moves": {
			volumeCR: volume([]uint32{1, 2},
				meshstorv1.MeshStorVolumePartition{NodeID: "n1", NVMEoFNamespaceID: 1, PartitionUUID: uuidMember, State: StateSynced},
				meshstorv1.MeshStorVolumePartition{NodeID: "n1", NVMEoFNamespaceID: 2, PartitionUUID: uuidSpare, State: StateCreated},
			),
			local: onDisk(uuidSpare, uuidMember),
			want:  []uint32{2, 1},
		},
		// Pass 1 (recorded partitions) does not mark its NSIDs as taken; pass 2
		// must still avoid them, which holds only because a recorded partition's
		// NSID is by construction an entry of this node.
		"a new partition never lands on a recorded partition's nsid": {
			volumeCR: volume([]uint32{1, 2},
				meshstorv1.MeshStorVolumePartition{NodeID: "n1", NVMEoFNamespaceID: 2, PartitionUUID: uuidSpare, State: StateSynced},
			),
			local: onDisk(uuidSpare, uuidMember),
			want:  []uint32{2, 1},
		},
		"two new partitions take distinct nsids": {
			volumeCR: volume([]uint32{1, 2}),
			local:    onDisk(uuidMember, uuidSpare),
			want:     []uint32{1, 2},
		},
		"new partition fills the node's Requested placeholder": {
			volumeCR: volume([]uint32{1, 2},
				meshstorv1.MeshStorVolumePartition{NodeID: "n1", NVMEoFNamespaceID: 2, State: StateRequested},
			),
			local: onDisk(uuidMember),
			want:  []uint32{2},
		},
		"new partition skips an nsid still held by a Deleting record": {
			volumeCR: volume([]uint32{1, 2},
				meshstorv1.MeshStorVolumePartition{NodeID: "n1", NVMEoFNamespaceID: 1, PartitionUUID: uuidMember, State: StateDeleting},
			),
			local: onDisk(uuidSpare),
			want:  []uint32{2},
		},
		"another node's entries do not reserve nsids": {
			volumeCR: volume([]uint32{1, 2},
				meshstorv1.MeshStorVolumePartition{NodeID: "n2", NVMEoFNamespaceID: 1, PartitionUUID: uuidMember, State: StateSynced},
			),
			local: onDisk(uuidSpare),
			want:  []uint32{1},
		},
		"a fresh node takes the pool in order": {
			volumeCR: volume([]uint32{1, 2}),
			local:    onDisk(uuidMember, uuidSecond),
			want:     []uint32{1, 2},
		},
		"pool exhausted fails closed": {
			volumeCR: volume([]uint32{1, 2},
				meshstorv1.MeshStorVolumePartition{NodeID: "n1", NVMEoFNamespaceID: 1, PartitionUUID: uuidMember, State: StateDeleting},
				meshstorv1.MeshStorVolumePartition{NodeID: "n1", NVMEoFNamespaceID: 2, PartitionUUID: uuidSecond, State: StateDeleting},
			),
			local:   onDisk(uuidSpare),
			wantErr: errNoFreeNVMEoFNamespaceID,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got, err := resolveLocalPartitionNSIDs(test.volumeCR, "n1", test.local)
			if test.wantErr != nil {
				if !errors.Is(err, test.wantErr) {
					t.Fatalf("error = %v, want %v", err, test.wantErr)
				}

				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !slices.Equal(got, test.want) {
				t.Fatalf("resolveLocalPartitionNSIDs = %v, want %v", got, test.want)
			}
		})
	}
}
