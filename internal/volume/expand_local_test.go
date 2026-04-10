// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume //nolint:testpackage // tests unexported functions

import (
	"testing"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/k8s"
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
