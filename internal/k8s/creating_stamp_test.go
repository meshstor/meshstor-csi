// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package k8s_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/test/testenv"
)

const (
	zeroingUUIDOnC = "77777701-cccc-0000-0000-000000000001"
	zeroingUUIDOnD = "77777701-dddd-0000-0000-000000000001"
)

func TestIsStaleCreating(t *testing.T) {
	t.Parallel()
	cutoff := time.Now().Add(-5 * time.Minute)
	old := &metav1.Time{Time: cutoff.Add(-time.Minute)}
	fresh := &metav1.Time{Time: cutoff.Add(time.Minute)}
	cases := map[string]struct {
		partition meshstorv1.MeshStorVolumePartition
		want      bool
	}{
		"creating_stamped_before_the_cutoff": {
			partition: meshstorv1.MeshStorVolumePartition{PartitionUUID: zeroingUUIDOnC, State: k8s.StateCreating, UpdatedAt: old},
			want:      true,
		},
		"creating_stamped_at_the_cutoff": {
			partition: meshstorv1.MeshStorVolumePartition{PartitionUUID: zeroingUUIDOnC, State: k8s.StateCreating, UpdatedAt: &metav1.Time{Time: cutoff}},
			want:      true,
		},
		"creating_stamped_after_the_cutoff": {
			partition: meshstorv1.MeshStorVolumePartition{PartitionUUID: zeroingUUIDOnC, State: k8s.StateCreating, UpdatedAt: fresh},
		},
		"creating_never_stamped_has_no_age": {
			partition: meshstorv1.MeshStorVolumePartition{PartitionUUID: zeroingUUIDOnC, State: k8s.StateCreating},
		},
		"created_is_past_zeroing": {
			partition: meshstorv1.MeshStorVolumePartition{PartitionUUID: zeroingUUIDOnC, State: k8s.StateCreated, UpdatedAt: old},
		},
		"a_request_expires_by_its_own_rule": {
			partition: meshstorv1.MeshStorVolumePartition{State: k8s.StateRequested, UpdatedAt: old},
		},
	}
	for name, tt := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, k8s.IsStaleCreating(tt.partition, cutoff))
		})
	}
}

// makeZeroingVolume returns a volume testNodeA owns with one copy being
// zeroed on testNodeC and one on testNodeD, both stamped at stampedAt.
func makeZeroingVolume(stampedAt *metav1.Time, stateOnC string) *meshstorv1.MeshStorVolume {
	vol := makeVolume(
		meshstorv1.MeshStorVolumePartition{NodeID: testNodeA, NVMEoFNamespaceID: 1, PartitionUUID: "uuid-1", State: k8s.StateSynced},
		meshstorv1.MeshStorVolumePartition{NodeID: testNodeC, NVMEoFNamespaceID: 1, PartitionUUID: zeroingUUIDOnC, State: stateOnC, UpdatedAt: stampedAt},
		meshstorv1.MeshStorVolumePartition{NodeID: testNodeD, NVMEoFNamespaceID: 1, PartitionUUID: zeroingUUIDOnD, State: k8s.StateCreating, UpdatedAt: stampedAt},
	)
	vol.Status.NodeName = testNodeA

	return vol
}

func findPartitionOfNode(t *testing.T, partitions []meshstorv1.MeshStorVolumePartition, nodeID string) meshstorv1.MeshStorVolumePartition {
	t.Helper()
	for _, partition := range partitions {
		if partition.NodeID == nodeID {
			return partition
		}
	}
	t.Fatalf("no entry of %s in %+v", nodeID, partitions)

	return meshstorv1.MeshStorVolumePartition{}
}

// On a real API server, which keeps the entries an apply does not name.
//
//nolint:paralleltest // envtest apiserver is shared per-process
func TestEnvtest_StampVolumeCreatingPartitionStampsOnlyTheNodesCreatingEntry(t *testing.T) {
	ctx := context.Background()
	cli := testenv.Start(t)
	old := &metav1.Time{Time: time.Now().Add(-10 * time.Minute).Truncate(time.Second)}
	seedNSIDVolume(t, cli, "pvc-stamp", makeZeroingVolume(old, k8s.StateCreating).Status.Partitions)

	stamped, err := k8s.NewClient(cli).StampVolumeCreatingPartition(ctx, "pvc-stamp", testNodeC, zeroingUUIDOnC)
	require.NoError(t, err)
	assert.True(t, stamped)

	var got meshstorv1.MeshStorVolume
	require.NoError(t, cli.Get(ctx, client.ObjectKey{Name: "pvc-stamp"}, &got))
	partitions := got.Status.Partitions
	require.Len(t, partitions, 3, "a stamp must not drop the other entries")
	onC := findPartitionOfNode(t, partitions, testNodeC)
	assert.Equal(t, k8s.StateCreating, onC.State)
	assert.Equal(t, zeroingUUIDOnC, onC.PartitionUUID)
	require.NotNil(t, onC.UpdatedAt)
	assert.WithinDuration(t, time.Now(), onC.UpdatedAt.Time, time.Minute, "the stamp must be the current time")
	onD := findPartitionOfNode(t, partitions, testNodeD)
	require.NotNil(t, onD.UpdatedAt)
	assert.True(t, onD.UpdatedAt.Time.Equal(old.Time), "another node's copy must keep its own stamp, got %s", onD.UpdatedAt)
}

// A stamp is a sign of life of a copy that is being zeroed. It must never
// write an entry back to Creating that has moved on or is on its way out.
func TestStampVolumeCreatingPartition_LeavesWhatIsNotBeingZeroed(t *testing.T) {
	t.Parallel()
	old := &metav1.Time{Time: time.Now().Add(-10 * time.Minute).Truncate(time.Second)}
	cases := map[string]struct {
		stateOnC      string
		phase         string
		partitionUUID string
	}{
		"the_entry_is_being_deleted": {stateOnC: k8s.StateDeleting, partitionUUID: zeroingUUIDOnC},
		"the_entry_was_promoted":     {stateOnC: k8s.StateCreated, partitionUUID: zeroingUUIDOnC},
		"the_volume_is_being_deleted": {
			stateOnC: k8s.StateCreating, phase: k8s.PhaseDeleting, partitionUUID: zeroingUUIDOnC,
		},
		"the_node_has_no_entry_of_that_partition": {stateOnC: k8s.StateCreating, partitionUUID: zeroingUUIDOnD},
	}
	for name, tt := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			vol := makeZeroingVolume(old, tt.stateOnC)
			vol.Status.Phase = tt.phase
			cli := newFakeClientWithVolume(t, vol)

			stamped, err := cli.StampVolumeCreatingPartition(context.Background(), testVolumeName, testNodeC, tt.partitionUUID)
			require.NoError(t, err)
			assert.False(t, stamped)

			onC := findPartitionOfNode(t, getVolume(t, cli).Status.Partitions, testNodeC)
			assert.Equal(t, tt.stateOnC, onC.State)
			require.NotNil(t, onC.UpdatedAt)
			assert.True(t, onC.UpdatedAt.Time.Equal(old.Time), "the entry must keep its stamp, got %s", onC.UpdatedAt)
		})
	}
}

// deleteAfterFirstGet marks the volume's first entry Deleting right after the
// first read through it returns, the way a delete lands between a caller's
// read and its write.
type deleteAfterFirstGet struct {
	client.Client

	t     *testing.T
	raced bool
}

func (c *deleteAfterFirstGet) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	err := c.Client.Get(ctx, key, obj, opts...)
	if err != nil || c.raced {
		return err
	}
	c.raced = true
	deleting := &meshstorv1.MeshStorVolume{}
	require.NoError(c.t, c.Client.Get(ctx, key, deleting))
	deleting.Status.Partitions[0].State = k8s.StateDeleting
	require.NoError(c.t, c.Client.Status().Update(ctx, deleting))

	return nil
}

// The entry is marked Deleting between the stamp's read and its write. On a
// real API server the stamp, which carries the read's resourceVersion, is
// refused, so the entry stays Deleting instead of going back to Creating.
//
//nolint:paralleltest // envtest apiserver is shared per-process
func TestEnvtest_StampVolumeCreatingPartitionLosesToADeleteInBetween(t *testing.T) {
	ctx := context.Background()
	cli := testenv.Start(t)
	old := metav1.Time{Time: time.Now().Add(-10 * time.Minute).Truncate(time.Second)}
	seedNSIDVolume(t, cli, "pvc-stamp-race", []meshstorv1.MeshStorVolumePartition{
		{NodeID: testNodeC, NVMEoFNamespaceID: 1, PartitionUUID: zeroingUUIDOnC, State: k8s.StateCreating, UpdatedAt: &old},
	})

	meshstor := k8s.NewClient(&deleteAfterFirstGet{Client: cli, t: t})

	stamped, err := meshstor.StampVolumeCreatingPartition(ctx, "pvc-stamp-race", testNodeC, zeroingUUIDOnC)
	require.NoError(t, err)
	assert.False(t, stamped, "a stamp that lost the race must report that it wrote nothing")

	var got meshstorv1.MeshStorVolume
	require.NoError(t, cli.Get(ctx, client.ObjectKey{Name: "pvc-stamp-race"}, &got))
	require.Len(t, got.Status.Partitions, 1)
	assert.Equal(t, k8s.StateDeleting, got.Status.Partitions[0].State, "the stamp wrote a deleted entry back to Creating")
}
