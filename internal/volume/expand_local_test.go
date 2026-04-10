// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume //nolint:testpackage // tests unexported functions

import (
	"testing"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

func TestAllPartitionsExpanded(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		volumeCR   *meshstorv1.MeshStorVolume
		wantResult bool
	}{
		{
			name: "all_partitions_at_target_size",
			volumeCR: &meshstorv1.MeshStorVolume{
				Spec: meshstorv1.MeshStorVolumeSpec{
					CapacityBytes:  2 << 30,
					NumberOfCopies: 2,
					DrivesPerCopy:  1,
				},
				Status: meshstorv1.MeshStorVolumeStatus{
					Partitions: []meshstorv1.MeshStorVolumePartition{
						{State: k8s.StateSynced, SizeBytes: 2 << 30},
						{State: k8s.StateSynced, SizeBytes: 2 << 30},
					},
				},
			},
			wantResult: true,
		},
		{
			name: "one_partition_undersized",
			volumeCR: &meshstorv1.MeshStorVolume{
				Spec: meshstorv1.MeshStorVolumeSpec{
					CapacityBytes:  2 << 30,
					NumberOfCopies: 2,
					DrivesPerCopy:  1,
				},
				Status: meshstorv1.MeshStorVolumeStatus{
					Partitions: []meshstorv1.MeshStorVolumePartition{
						{State: k8s.StateSynced, SizeBytes: 2 << 30},
						{State: k8s.StateSynced, SizeBytes: 1 << 30},
					},
				},
			},
			wantResult: false,
		},
		{
			name: "replacing_partitions_excluded",
			volumeCR: &meshstorv1.MeshStorVolume{
				Spec: meshstorv1.MeshStorVolumeSpec{
					CapacityBytes:  2 << 30,
					NumberOfCopies: 2,
					DrivesPerCopy:  1,
				},
				Status: meshstorv1.MeshStorVolumeStatus{
					Partitions: []meshstorv1.MeshStorVolumePartition{
						{State: k8s.StateSynced, SizeBytes: 2 << 30},
						{State: k8s.StateReplacing, SizeBytes: 2 << 30},
						{State: k8s.StateSynced, SizeBytes: 2 << 30},
					},
				},
			},
			wantResult: true,
		},
		{
			name: "drives_per_copy_2",
			volumeCR: &meshstorv1.MeshStorVolume{
				Spec: meshstorv1.MeshStorVolumeSpec{
					CapacityBytes:  4 << 30,
					NumberOfCopies: 2,
					DrivesPerCopy:  2,
				},
				Status: meshstorv1.MeshStorVolumeStatus{
					Partitions: []meshstorv1.MeshStorVolumePartition{
						{State: k8s.StateSynced, SizeBytes: 2 << 30},
						{State: k8s.StateSynced, SizeBytes: 2 << 30},
						{State: k8s.StateSynced, SizeBytes: 2 << 30},
						{State: k8s.StateSynced, SizeBytes: 2 << 30},
					},
				},
			},
			wantResult: true,
		},
		{
			name: "deleting_partitions_excluded",
			volumeCR: &meshstorv1.MeshStorVolume{
				Spec: meshstorv1.MeshStorVolumeSpec{
					CapacityBytes:  2 << 30,
					NumberOfCopies: 2,
					DrivesPerCopy:  1,
				},
				Status: meshstorv1.MeshStorVolumeStatus{
					Partitions: []meshstorv1.MeshStorVolumePartition{
						{State: k8s.StateSynced, SizeBytes: 2 << 30},
						{State: k8s.StateDeleting, SizeBytes: 2 << 30},
					},
				},
			},
			wantResult: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := AllPartitionsExpanded(tt.volumeCR)
			if got != tt.wantResult {
				t.Fatalf("AllPartitionsExpanded() = %v, want %v", got, tt.wantResult)
			}
		})
	}
}

func TestCountResizedPartitions(t *testing.T) {
	t.Parallel()

	partitions := []blkid.DeviceInfo{
		{Name: "nvme0n1p1", Size: 2 << 30},
		{Name: "nvme0n1p2", Size: 1 << 30},
		{Name: "nvme1n1p1", Size: 2 << 30},
	}

	count := countResizedPartitions(partitions, 2<<30)
	if count != 2 {
		t.Fatalf("countResizedPartitions() = %d, want 2", count)
	}

	count = countResizedPartitions(partitions, 3<<30)
	if count != 0 {
		t.Fatalf("countResizedPartitions() = %d, want 0", count)
	}
}

func TestFilterMDMembers(t *testing.T) {
	t.Parallel()

	allPartitions := []blkid.DeviceInfo{
		{Name: "nvme0n1p1", PartitionUUID: "uuid-1"},
		{Name: "nvme1n1p1", PartitionUUID: "uuid-2"},
		{Name: "nvme2n1p1", PartitionUUID: "uuid-3"},
	}
	mdDevice := &blkid.DeviceInfo{
		MDMembers: map[string]string{
			"nvme0n1p1": "in_sync",
			"nvme1n1p1": "in_sync",
		},
	}

	members := filterMDMembers(allPartitions, mdDevice)
	if len(members) != 2 {
		t.Fatalf("filterMDMembers() returned %d, want 2", len(members))
	}
}

func TestIsMemberInReplacementOperation(t *testing.T) {
	t.Parallel()

	tests := []struct {
		state string
		want  bool
	}{
		{"in_sync", false},
		{"in_sync,want_replacement", true},
		{"spare,replacement", true},
		{"idle-spare", false},
		{"faulty", false},
	}

	for _, tt := range tests {
		t.Run(tt.state, func(t *testing.T) {
			t.Parallel()
			got := isMemberInReplacementOperation(tt.state)
			if got != tt.want {
				t.Fatalf("isMemberInReplacementOperation(%q) = %v, want %v", tt.state, got, tt.want)
			}
		})
	}
}

func TestFilterUndersizedNotReplacing(t *testing.T) {
	t.Parallel()

	members := []blkid.DeviceInfo{
		{Name: "nvme0n1p1", Size: 1 << 30, MDState: "in_sync"},
		{Name: "nvme1n1p1", Size: 2 << 30, MDState: "in_sync"},
		{Name: "nvme2n1p1", Size: 1 << 30, MDState: "in_sync,want_replacement"},
	}

	undersized := filterUndersizedNotReplacing(members, 2<<30)
	if len(undersized) != 1 {
		t.Fatalf("filterUndersizedNotReplacing() returned %d, want 1", len(undersized))
	}
	if undersized[0].Name != "nvme0n1p1" {
		t.Fatalf("expected nvme0n1p1, got %s", undersized[0].Name)
	}
}

func TestFilterNonMemberResized(t *testing.T) {
	t.Parallel()

	allPartitions := []blkid.DeviceInfo{
		{Name: "nvme0n1p1", Size: 2 << 30},
		{Name: "nvme1n1p1", Size: 1 << 30},
		{Name: "nvme2n1p1", Size: 2 << 30},
	}
	mdDevice := &blkid.DeviceInfo{
		MDMembers: map[string]string{
			"nvme0n1p1": "in_sync",
		},
	}

	nonMembers := filterNonMemberResized(allPartitions, mdDevice, 2<<30)
	if len(nonMembers) != 1 {
		t.Fatalf("filterNonMemberResized() returned %d, want 1", len(nonMembers))
	}
	if nonMembers[0].Name != "nvme2n1p1" {
		t.Fatalf("expected nvme2n1p1, got %s", nonMembers[0].Name)
	}
}
