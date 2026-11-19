// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package k8s_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/test/testenv"
)

// A remote copy's zeroing stamp that lands between NodeStageVolume's read and
// its write of formattedAt must not fail the stage: the write reads again and
// records formattedAt.
//
//nolint:paralleltest // envtest apiserver is shared per-process
func TestEnvtest_UpdateVolumeFormattedAtRetriesAfterAStatusWrite(t *testing.T) {
	ctx := context.Background()
	cli := testenv.Start(t)
	old := &metav1.Time{Time: time.Now().Add(-10 * time.Minute).Truncate(time.Second)}
	seedNSIDVolume(t, cli, "pvc-formatted-retry", makeZeroingVolume(old, k8s.StateCreating).Status.Partitions)
	racing := &stampOtherCopyAfterGet{Client: cli, t: t, remaining: 1}
	volumeCR := &meshstorv1.MeshStorVolume{ObjectMeta: metav1.ObjectMeta{Name: "pvc-formatted-retry"}}

	err := k8s.NewClient(racing).UpdateVolumeFormattedAt(ctx, volumeCR)
	require.NoError(t, err)
	assert.Equal(t, 2, racing.gets)
	require.NotNil(t, volumeCR.Spec.FormattedAt, "the caller's copy must carry the recorded formattedAt")

	var got meshstorv1.MeshStorVolume
	require.NoError(t, cli.Get(ctx, client.ObjectKey{Name: "pvc-formatted-retry"}, &got))
	require.NotNil(t, got.Spec.FormattedAt)
	assert.WithinDuration(t, time.Now(), got.Spec.FormattedAt.Time, time.Minute)
}

// The formattedAt write tries five times in all and then reports the
// conflict, so NodeStageVolume fails and kubelet retries it; it writes
// nothing.
//
//nolint:paralleltest // envtest apiserver is shared per-process
func TestEnvtest_UpdateVolumeFormattedAtGivesUpAfterFiveConflicts(t *testing.T) {
	ctx := context.Background()
	cli := testenv.Start(t)
	old := &metav1.Time{Time: time.Now().Add(-10 * time.Minute).Truncate(time.Second)}
	seedNSIDVolume(t, cli, "pvc-formatted-give-up", makeZeroingVolume(old, k8s.StateCreating).Status.Partitions)
	racing := &stampOtherCopyAfterGet{Client: cli, t: t, remaining: 10}
	volumeCR := &meshstorv1.MeshStorVolume{ObjectMeta: metav1.ObjectMeta{Name: "pvc-formatted-give-up"}}

	err := k8s.NewClient(racing).UpdateVolumeFormattedAt(ctx, volumeCR)
	require.Error(t, err)
	assert.True(t, apierrors.IsConflict(err), "the last conflict must reach the caller, got %v", err)
	assert.Equal(t, 5, racing.gets)

	var got meshstorv1.MeshStorVolume
	require.NoError(t, cli.Get(ctx, client.ObjectKey{Name: "pvc-formatted-give-up"}, &got))
	assert.Nil(t, got.Spec.FormattedAt)
}

// seedOwnedZeroingVolume seeds makeZeroingVolume's partitions under name,
// makes testNodeA the owner and returns a context whose device cache shows
// testNodeA's member as a spare of md0, so the observed write turns its
// Synced entry into Syncing.
func seedOwnedZeroingVolume(t *testing.T, cli client.Client, name string) context.Context {
	t.Helper()
	ctx := devicecache.NewContext(context.Background())
	old := &metav1.Time{Time: time.Now().Add(-10 * time.Minute).Truncate(time.Second)}
	seedNSIDVolume(t, cli, name, makeZeroingVolume(old, k8s.StateCreating).Status.Partitions)
	require.NoError(t, k8s.NewClient(cli).UpdateVolumeNodeName(ctx, name, testNodeA))
	devicecache.Preload(ctx, []blkid.DeviceInfo{{
		Name:          "nvme0n1p1",
		PartitionUUID: "uuid-1",
		Holders:       []string{"md0"},
		MDState:       "spare",
	}, operationalAnchor("md0")})

	return ctx
}

// A remote copy's zeroing stamp that lands between the stats path's read and
// its observed write must not cost the owner's partition states a whole stats
// poll: the write reads again and applies.
//
//nolint:paralleltest // envtest apiserver is shared per-process
func TestEnvtest_UpdateVolumePartitionStatesByMDNameRetriesAfterAStatusWrite(t *testing.T) {
	cli := testenv.Start(t)
	ctx := seedOwnedZeroingVolume(t, cli, "pvc-states-retry")
	racing := &stampOtherCopyAfterGet{Client: cli, t: t, remaining: 1}
	volumeCR := &meshstorv1.MeshStorVolume{ObjectMeta: metav1.ObjectMeta{Name: "pvc-states-retry"}}

	err := k8s.NewClient(racing).UpdateVolumePartitionStatesByMDName(ctx, volumeCR, testNodeA, "md0")
	require.NoError(t, err)
	assert.Equal(t, 2, racing.gets)

	var got meshstorv1.MeshStorVolume
	require.NoError(t, cli.Get(ctx, client.ObjectKey{Name: "pvc-states-retry"}, &got))
	assert.Equal(t, k8s.StateSyncing, findPartitionOfNode(t, got.Status.Partitions, testNodeA).State)
}

// The observed write of the stats path tries three times in all and then
// reports the conflict, which NodeGetVolumeStats logs; it writes nothing.
//
//nolint:paralleltest // envtest apiserver is shared per-process
func TestEnvtest_UpdateVolumePartitionStatesByMDNameGivesUpAfterThreeConflicts(t *testing.T) {
	cli := testenv.Start(t)
	ctx := seedOwnedZeroingVolume(t, cli, "pvc-states-give-up")
	racing := &stampOtherCopyAfterGet{Client: cli, t: t, remaining: 10}
	volumeCR := &meshstorv1.MeshStorVolume{ObjectMeta: metav1.ObjectMeta{Name: "pvc-states-give-up"}}

	err := k8s.NewClient(racing).UpdateVolumePartitionStatesByMDName(ctx, volumeCR, testNodeA, "md0")
	require.Error(t, err)
	assert.True(t, apierrors.IsConflict(err), "the last conflict must reach the caller, got %v", err)
	assert.Equal(t, 3, racing.gets)

	var got meshstorv1.MeshStorVolume
	require.NoError(t, cli.Get(ctx, client.ObjectKey{Name: "pvc-states-give-up"}, &got))
	assert.Equal(t, k8s.StateSynced, findPartitionOfNode(t, got.Status.Partitions, testNodeA).State)
}
