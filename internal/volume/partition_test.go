// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/nodeinfo"
	"github.com/meshstor/meshstor-csi/internal/nvmeof"
	"github.com/meshstor/meshstor-csi/internal/volume"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/pkg/goparted"
	"github.com/meshstor/meshstor-csi/test/testenv"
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

// nvmet holds an exported partition open without a holders entry, so the
// holder check inside RemovePartition cannot see the export: the erase waits
// until the export pass has removed it, and fails closed when the nvmet tree
// cannot be read.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestRemoveLocalPartition_WaitsForTheExportToGo(t *testing.T) {
	const (
		partitionUUID      = "33333301-aaaa-44a4-9b2a-07d927c803a7"
		otherPartitionUUID = "33333302-aaaa-44a4-9b2a-07d927c803a7"
	)
	testCases := []struct {
		name string
		// exportedUUID is the device_path of the one nvmet namespace; empty
		// means a subsystem whose namespaces directory cannot be read.
		exportedUUID string
		wantErr      error
		wantRemoved  bool
	}{
		{name: "exported", exportedUUID: partitionUUID, wantErr: volume.ErrPartitionStillExported},
		{name: "export_state_unknown", exportedUUID: "", wantErr: volume.ErrPartitionStillExported},
		{name: "another_partition_exported", exportedUUID: otherPartitionUUID, wantRemoved: true},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			root := t.TempDir()
			savedRoot := nvmeof.TargetRootPath
			nvmeof.TargetRootPath = root
			t.Cleanup(func() { nvmeof.TargetRootPath = savedRoot })
			subsystemPath := filepath.Join(root, "subsystems", "nqn.test")
			require.NoError(t, os.MkdirAll(subsystemPath, 0o750))
			if testCase.exportedUUID != "" {
				namespacePath := filepath.Join(subsystemPath, "namespaces", "1")
				require.NoError(t, os.MkdirAll(namespacePath, 0o750))
				require.NoError(t, os.WriteFile(filepath.Join(namespacePath, "device_path"), []byte("/dev/disk/by-partuuid/"+testCase.exportedUUID+"\n"), 0o600))
			}
			removed := false
			patches := gomonkey.ApplyFunc(goparted.RemovePartition, func(_ context.Context, _ *blkid.DeviceInfo) error {
				removed = true

				return nil
			})
			t.Cleanup(patches.Reset)
			partition := &blkid.DeviceInfo{Name: "nvme0n1p1", ParentName: "nvme0n1", DeviceType: blkid.TypePartition, PartitionUUID: partitionUUID}
			volumeCR := &meshstorv1.MeshStorVolume{}
			volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{{NodeID: "node-1", PartitionUUID: partitionUUID, State: k8s.StateDeleting}}

			err := volume.RemoveLocalPartition(context.Background(), partition, "node-1", volumeCR)

			if testCase.wantErr == nil {
				require.NoError(t, err)
			}
			if testCase.wantErr != nil {
				require.ErrorIs(t, err, testCase.wantErr)
			}
			assert.Equal(t, testCase.wantRemoved, removed, "RemovePartition called")
		})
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

// A record counts as remaining: reaping the last Deleting entry leaves the
// msvol, and that entry, in place until the record's node erases its
// partition. The real reap runs; a patched one would pass without the count.
//
//nolint:paralleltest // envtest apiserver is shared per-process
func TestCleanupLocalVolumeCR_WaitsForRecords(t *testing.T) {
	const (
		volName         = "pvc-0000dddd-dddd-4dd4-9dd2-07d927c803a7"
		quarantinedUUID = "77777701-a1a1-4dd4-9dd2-07d927c803a7"
		deletingUUID    = "77777701-c3c3-4dd4-9dd2-07d927c803a7"
	)
	ctx := context.Background()
	cli := testenv.Start(t)
	meshstor := k8s.NewClient(cli)
	testenv.SeedVolume(t, cli, volName)
	seeded := &meshstorv1.MeshStorVolume{}
	require.NoError(t, cli.Get(ctx, client.ObjectKey{Name: volName}, seeded))
	seeded.Status.Phase = k8s.PhaseDeleting
	seeded.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: "node-b", NVMEoFNamespaceID: 2, PartitionUUID: deletingUUID, State: k8s.StateDeleting},
	}
	seeded.Status.QuarantinedPartitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: "node-a", PartitionUUID: quarantinedUUID, State: k8s.StateSplitBrain},
	}
	require.NoError(t, cli.Status().Update(ctx, seeded))

	deleted, err := volume.CleanupLocalVolumeCR(ctx, meshstor, volName, "node-b", seeded, []blkid.DeviceInfo{{PartitionUUID: deletingUUID}})
	require.NoError(t, err)
	assert.False(t, deleted, "the msvol is not deleted while a record remains")

	got, err := meshstor.GetVolume(ctx, volName)
	require.NoError(t, err, "the msvol stays while a record remains")
	require.Len(t, got.Status.Partitions, 1, "the last entry stays: the reap never empties the list")
	assert.Equal(t, deletingUUID, got.Status.Partitions[0].PartitionUUID)
	require.Len(t, got.Status.QuarantinedPartitions, 1, "the record stays for its node to erase")
	assert.Equal(t, quarantinedUUID, got.Status.QuarantinedPartitions[0].PartitionUUID)
}
