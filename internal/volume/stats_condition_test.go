// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume_test

import (
	"context"
	"testing"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/volume"
)

//nolint:funlen // table-driven test
func TestGetVolumeConditionFromVolumeCR(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	testCases := []struct {
		name             string
		volumeCR         *meshstorv1.MeshStorVolume
		expectedAbnormal bool
	}{
		{
			name: "active_healthy",
			volumeCR: &meshstorv1.MeshStorVolume{
				Spec: meshstorv1.MeshStorVolumeSpec{
					ReplicaCount: 2,
					StripeWidth:  1,
				},
				Status: meshstorv1.MeshStorVolumeStatus{
					MDState:       "active",
					ActiveDevices: 2,
					TotalDevices:  2,
				},
			},
			expectedAbnormal: false,
		},
		{
			name: "clean_healthy",
			volumeCR: &meshstorv1.MeshStorVolume{
				Spec: meshstorv1.MeshStorVolumeSpec{
					ReplicaCount: 2,
					StripeWidth:  1,
				},
				Status: meshstorv1.MeshStorVolumeStatus{
					MDState:       "clean",
					ActiveDevices: 2,
					TotalDevices:  2,
				},
			},
			expectedAbnormal: false,
		},
		{
			// replicaCount=1: CR stores corrected values (TotalDevices=1, DownDevices=0)
			name: "single_replica_healthy_corrected",
			volumeCR: &meshstorv1.MeshStorVolume{
				Spec: meshstorv1.MeshStorVolumeSpec{
					ReplicaCount: 1,
					StripeWidth:  1,
				},
				Status: meshstorv1.MeshStorVolumeStatus{
					MDState:       "clean",
					ActiveDevices: 1,
					TotalDevices:  1,
				},
			},
			expectedAbnormal: false,
		},
		{
			name: "recovering_abnormal",
			volumeCR: &meshstorv1.MeshStorVolume{
				Spec: meshstorv1.MeshStorVolumeSpec{
					ReplicaCount: 2,
					StripeWidth:  1,
				},
				Status: meshstorv1.MeshStorVolumeStatus{
					MDState:       "recovering",
					ActiveDevices: 1,
					TotalDevices:  2,
				},
			},
			expectedAbnormal: true,
		},
		{
			name: "failed_devices",
			volumeCR: &meshstorv1.MeshStorVolume{
				Spec: meshstorv1.MeshStorVolumeSpec{
					ReplicaCount: 2,
					StripeWidth:  1,
				},
				Status: meshstorv1.MeshStorVolumeStatus{
					MDState:       "active",
					ActiveDevices: 1,
					TotalDevices:  2,
					FailedDevices: 1,
				},
			},
			expectedAbnormal: true,
		},
		{
			name: "unfulfilled_too_few_total",
			volumeCR: &meshstorv1.MeshStorVolume{
				Spec: meshstorv1.MeshStorVolumeSpec{
					ReplicaCount: 3,
					StripeWidth:  1,
				},
				Status: meshstorv1.MeshStorVolumeStatus{
					MDState:       "active",
					ActiveDevices: 1,
					TotalDevices:  1,
				},
			},
			expectedAbnormal: true,
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			condition := volume.GetVolumeConditionFromVolumeCR(ctx, testCase.volumeCR)
			if condition == nil {
				t.Fatal("condition is nil")
			}
			if condition.GetAbnormal() != testCase.expectedAbnormal {
				t.Fatalf("abnormal=%v, want %v, message=%q", condition.GetAbnormal(), testCase.expectedAbnormal, condition.GetMessage())
			}
		})
	}
}
