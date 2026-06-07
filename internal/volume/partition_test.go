// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume_test

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/nodeinfo"
	"github.com/meshstor/meshstor-csi/internal/volume"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

func TestCleanupLocalVolumeCR_NilVolumeCR(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	deleted, err := volume.CleanupLocalVolumeCR(ctx, nil, "vol-1", "node-1", nil, nil) //nolint:staticcheck // nil is valid for removedPartitions
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !deleted {
		t.Fatal("expected deleted=true for nil volumeCR")
	}
}

func TestRemoveLocalPartition_NilPartition(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	err := volume.RemoveLocalPartition(ctx, nil, "node-1", nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestRemoveLocalPartition_PartitionUUIDMismatch(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	partition := &blkid.DeviceInfo{
		Name:          "nvme0n1p1",
		PartitionUUID: "local-uuid",
	}
	volumeCR := &meshstorv1.MeshStorVolume{
		Spec: meshstorv1.MeshStorVolumeSpec{
			NVMEoFNamespaceIDs: []uint32{1},
		},
		Status: meshstorv1.MeshStorVolumeStatus{
			Partitions: []meshstorv1.MeshStorVolumePartition{
				{
					NodeID:        "node-1",
					PartitionUUID: "different-uuid",
					State:         k8s.StateCreated,
				},
			},
		},
	}

	// Should not remove when UUIDs don't match
	err := volume.RemoveLocalPartition(ctx, partition, "node-1", volumeCR)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestCreateLocalPartitions_InvalidNode(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	volumeCR := &meshstorv1.MeshStorVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "vol-1"},
		Spec: meshstorv1.MeshStorVolumeSpec{
			Capacity: *resource.NewQuantity(1024*1024*1024, resource.BinarySI),
		},
	}

	// Empty node ID should fail
	_, err := volume.CreateLocalPartitions(ctx, volumeCR, nodeinfo.NodeInfo{}, nil)
	if err == nil {
		t.Fatal("expected error for empty node ID")
	}
	if !errors.Is(err, volume.ErrInvalidNode) {
		t.Fatalf("expected ErrInvalidNode, got: %v", err)
	}
}

func newFakeK8sClientWithVolume(t *testing.T, vol *meshstorv1.MeshStorVolume) *k8s.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, meshstorv1.AddToScheme(scheme))
	builder := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&meshstorv1.MeshStorVolume{})
	if vol != nil {
		builder = builder.WithObjects(vol)
	}

	return k8s.NewClient(builder.Build())
}

// TestCleanupLocalVolumeCR_AlreadyDeleted asserts the cleanup is idempotent
// across the per-node reconcilers: when another node already deleted the CR
// between this node's list snapshot and its cleanup, the re-fetch sees
// NotFound and reports success rather than an error.
func TestCleanupLocalVolumeCR_AlreadyDeleted(t *testing.T) {
	t.Parallel()

	const volName = "vol-gone"
	staleVol := &meshstorv1.MeshStorVolume{
		ObjectMeta: metav1.ObjectMeta{Name: volName},
		Status: meshstorv1.MeshStorVolumeStatus{
			Phase: k8s.PhaseDeleting,
		},
	}
	cli := newFakeK8sClientWithVolume(t, nil) // CR does not exist in the API

	deleted, err := volume.CleanupLocalVolumeCR(
		context.Background(), cli, volName, "node-a", staleVol, nil,
	)
	require.NoError(t, err, "an already-deleted CR is the desired end state, not an error")
	assert.True(t, deleted, "already-deleted CR reports deleted=true")
}

//nolint:funlen // table-driven test
func TestCleanupLocalVolumeCR_RemovesOnlyListedUUIDs(t *testing.T) {
	t.Parallel()

	const volName = "vol-cleanup"
	const nodeID = "node-a"

	makeVol := func(parts ...meshstorv1.MeshStorVolumePartition) *meshstorv1.MeshStorVolume {
		return &meshstorv1.MeshStorVolume{
			ObjectMeta: metav1.ObjectMeta{Name: volName},
			Spec: meshstorv1.MeshStorVolumeSpec{
				Capacity:     *resource.NewQuantity(1<<30, resource.BinarySI),
				ReplicaCount: 1,
				StripeWidth:  1,
			},
			Status: meshstorv1.MeshStorVolumeStatus{
				Partitions: append([]meshstorv1.MeshStorVolumePartition{}, parts...),
			},
		}
	}
	part := func(uuid, state string) meshstorv1.MeshStorVolumePartition {
		return meshstorv1.MeshStorVolumePartition{NodeID: nodeID, PartitionUUID: uuid, State: state}
	}

	tests := []struct {
		name           string
		startVol       *meshstorv1.MeshStorVolume
		removed        []blkid.DeviceInfo
		wantPartitions []string
		wantDeleted    bool
		wantCRGone     bool
	}{
		{
			name: "removes_only_listed_uuids",
			startVol: makeVol(
				part("A", k8s.StateSynced),
				part("B", k8s.StateDeleting),
				part("C", k8s.StateDeleting),
			),
			removed:        []blkid.DeviceInfo{{PartitionUUID: "B"}},
			wantPartitions: []string{"A", "C"},
			wantDeleted:    false,
			wantCRGone:     false,
		},
		{
			name: "empty_list_is_noop",
			startVol: makeVol(
				part("A", k8s.StateSynced),
				part("B", k8s.StateDeleting),
			),
			removed:        nil,
			wantPartitions: []string{"A", "B"},
			wantDeleted:    false,
			wantCRGone:     false,
		},
		{
			name: "empties_status_triggers_delete_volume",
			startVol: makeVol(
				part("A", k8s.StateDeleting),
			),
			removed:        []blkid.DeviceInfo{{PartitionUUID: "A"}},
			wantPartitions: nil,
			wantDeleted:    true,
			wantCRGone:     true,
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			cli := newFakeK8sClientWithVolume(t, testCase.startVol)

			deleted, err := volume.CleanupLocalVolumeCR(
				context.Background(), cli, volName, nodeID, testCase.startVol, testCase.removed,
			)
			require.NoError(t, err)
			assert.Equal(t, testCase.wantDeleted, deleted, "deleted return value")

			got, err := cli.GetVolume(context.Background(), volName)
			if testCase.wantCRGone {
				require.Error(t, err, "expected CR to be deleted")
				return
			}
			require.NoError(t, err)
			gotUUIDs := make([]string, 0, len(got.Status.Partitions))
			for _, p := range got.Status.Partitions {
				gotUUIDs = append(gotUUIDs, p.PartitionUUID)
			}
			assert.ElementsMatch(t, testCase.wantPartitions, gotUUIDs)
		})
	}
}
