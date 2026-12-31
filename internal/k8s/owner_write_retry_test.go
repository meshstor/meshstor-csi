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
	volumeCR, err := k8s.NewClient(cli).GetVolume(ctx, "pvc-states-retry")
	require.NoError(t, err)

	err = k8s.NewClient(racing).UpdateVolumePartitionStatesByMDName(ctx, volumeCR, testNodeA, "md0")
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
	volumeCR, err := k8s.NewClient(cli).GetVolume(ctx, "pvc-states-give-up")
	require.NoError(t, err)

	err = k8s.NewClient(racing).UpdateVolumePartitionStatesByMDName(ctx, volumeCR, testNodeA, "md0")
	require.Error(t, err)
	assert.True(t, apierrors.IsConflict(err), "the last conflict must reach the caller, got %v", err)
	assert.Equal(t, 3, racing.gets)

	var got meshstorv1.MeshStorVolume
	require.NoError(t, cli.Get(ctx, client.ObjectKey{Name: "pvc-states-give-up"}, &got))
	assert.Equal(t, k8s.StateSynced, findPartitionOfNode(t, got.Status.Partitions, testNodeA).State)
}

// changePartitionsAfterGet runs change on the volume's partitions right after
// its Get number changeAfter, the way a rank write lands while a stats call
// is on its way, and keeps the resourceVersion that write got.
type changePartitionsAfterGet struct {
	client.Client

	t               *testing.T
	change          func(partitions []meshstorv1.MeshStorVolumePartition) []meshstorv1.MeshStorVolumePartition
	changeAfter     int
	gets            int
	resourceVersion string
}

func (c *changePartitionsAfterGet) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	err := c.Client.Get(ctx, key, obj, opts...)
	if err != nil {
		return err
	}
	c.gets++
	if c.gets != c.changeAfter {
		return nil
	}
	changed := &meshstorv1.MeshStorVolume{}
	require.NoError(c.t, c.Client.Get(ctx, key, changed))
	changed.Status.Partitions = c.change(changed.Status.Partitions)
	require.NoError(c.t, c.Client.Status().Update(ctx, changed))
	c.resourceVersion = changed.ResourceVersion

	return nil
}

// A rank, a state or an entry that changed after the caller read the msvol is
// newer than the caller's device scan, so the observed write is refused,
// whether the change lands before the write's own read or after it.
//
//nolint:paralleltest // envtest apiserver is shared per-process
func TestEnvtest_UpdateVolumePartitionStatesByMDNameRefusesPartitionsThatChanged(t *testing.T) {
	changes := map[string]func(partitions []meshstorv1.MeshStorVolumePartition) []meshstorv1.MeshStorVolumePartition{
		"rank": func(partitions []meshstorv1.MeshStorVolumePartition) []meshstorv1.MeshStorVolumePartition {
			generation := int64(5)
			partitions[0].Generation = &generation

			return partitions
		},
		"state": func(partitions []meshstorv1.MeshStorVolumePartition) []meshstorv1.MeshStorVolumePartition {
			partitions[0].State = k8s.StateFaulty

			return partitions
		},
		"uuid": func(partitions []meshstorv1.MeshStorVolumePartition) []meshstorv1.MeshStorVolumePartition {
			partitions[0].PartitionUUID = "uuid-2"

			return partitions
		},
		"added": func(partitions []meshstorv1.MeshStorVolumePartition) []meshstorv1.MeshStorVolumePartition {
			return append(partitions, meshstorv1.MeshStorVolumePartition{NodeID: testNodeB, NVMEoFNamespaceID: 2, State: k8s.StateRequested})
		},
		"removed": func(partitions []meshstorv1.MeshStorVolumePartition) []meshstorv1.MeshStorVolumePartition {
			return partitions[:len(partitions)-1]
		},
	}
	for name, change := range changes {
		for changeAfter, moment := range map[int]string{1: "before-the-read", 2: "after-the-read"} {
			t.Run(name+"-"+moment, func(t *testing.T) {
				cli := testenv.Start(t)
				volumeName := "pvc-states-" + name + "-" + moment
				ctx := seedOwnedZeroingVolume(t, cli, volumeName)
				racing := &changePartitionsAfterGet{Client: cli, t: t, change: change, changeAfter: changeAfter}
				volumeCR, err := k8s.NewClient(racing).GetVolume(ctx, volumeName)
				require.NoError(t, err)

				err = k8s.NewClient(racing).UpdateVolumePartitionStatesByMDName(ctx, volumeCR, testNodeA, "md0")
				require.ErrorContains(t, err, "changed since the device scan")
				assert.Equal(t, 1+changeAfter, racing.gets)

				var got meshstorv1.MeshStorVolume
				require.NoError(t, cli.Get(ctx, client.ObjectKey{Name: volumeName}, &got))
				assert.Equal(t, racing.resourceVersion, got.ResourceVersion, "the refused call wrote to the msvol")
			})
		}
	}
}
