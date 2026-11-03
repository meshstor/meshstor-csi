// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package k8s_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/k8s"
)

// testNodeC holds the requests under test; testNodeD holds an expired request
// that is not testNodeC's to remove.
const (
	testNodeC = "node-c"
	testNodeD = "node-d"
)

// makeNodeCRequestsVolume returns a volume testNodeA owns: its own member, two
// testNodeC requests stamped old, one testNodeC request stamped fresh and one
// testNodeD request stamped old.
func makeNodeCRequestsVolume(old, fresh *metav1.Time) *meshstorv1.MeshStorVolume {
	vol := makeVolume(
		meshstorv1.MeshStorVolumePartition{NodeID: testNodeA, NVMEoFNamespaceID: 1, PartitionUUID: "uuid-1", State: k8s.StateSynced},
		meshstorv1.MeshStorVolumePartition{NodeID: testNodeC, NVMEoFNamespaceID: 3, State: k8s.StateRequested, UpdatedAt: old},
		meshstorv1.MeshStorVolumePartition{NodeID: testNodeC, NVMEoFNamespaceID: 4, State: k8s.StateRequested, UpdatedAt: old},
		meshstorv1.MeshStorVolumePartition{NodeID: testNodeC, NVMEoFNamespaceID: 6, State: k8s.StateRequested, UpdatedAt: fresh},
		meshstorv1.MeshStorVolumePartition{NodeID: testNodeD, NVMEoFNamespaceID: 5, State: k8s.StateRequested, UpdatedAt: old},
	)
	vol.Status.NodeName = testNodeA

	return vol
}

// partitionKeys names each entry by its (node, NSID) key: a request has no
// UUID until its node fills one in.
func partitionKeys(partitions []meshstorv1.MeshStorVolumePartition) []string {
	keys := make([]string, 0, len(partitions))
	for _, partition := range partitions {
		keys = append(keys, fmt.Sprintf("%s/%d", partition.NodeID, partition.NVMEoFNamespaceID))
	}

	return keys
}

// findNodeCPartition returns testNodeC's entry with the given NSID.
func findNodeCPartition(partitions []meshstorv1.MeshStorVolumePartition, nvmeofNamespaceID uint32) (meshstorv1.MeshStorVolumePartition, bool) {
	for _, partition := range partitions {
		if partition.NodeID == testNodeC && partition.NVMEoFNamespaceID == nvmeofNamespaceID {
			return partition, true
		}
	}

	return meshstorv1.MeshStorVolumePartition{}, false
}

func TestIsExpiredRequest(t *testing.T) {
	t.Parallel()
	cutoff := time.Now().Add(-5 * time.Minute)
	old := &metav1.Time{Time: time.Now().Add(-10 * time.Minute)}
	fresh := &metav1.Time{Time: time.Now().Add(-1 * time.Minute)}
	nodeID := testNodeC
	cases := map[string]struct {
		partition meshstorv1.MeshStorVolumePartition
		want      bool
	}{
		"own_requested_old": {
			partition: meshstorv1.MeshStorVolumePartition{NodeID: nodeID, NVMEoFNamespaceID: 3, State: k8s.StateRequested, UpdatedAt: old},
			want:      true,
		},
		// The owner stops crediting a request once its age reaches the timeout.
		"stamped_exactly_at_cutoff": {
			partition: meshstorv1.MeshStorVolumePartition{NodeID: nodeID, NVMEoFNamespaceID: 3, State: k8s.StateRequested, UpdatedAt: &metav1.Time{Time: cutoff}},
			want:      true,
		},
		"fresh": {
			partition: meshstorv1.MeshStorVolumePartition{NodeID: nodeID, NVMEoFNamespaceID: 3, State: k8s.StateRequested, UpdatedAt: fresh},
			want:      false,
		},
		"nil_updated_at_has_no_age": {
			partition: meshstorv1.MeshStorVolumePartition{NodeID: nodeID, NVMEoFNamespaceID: 3, State: k8s.StateRequested},
			want:      false,
		},
		"other_node": {
			partition: meshstorv1.MeshStorVolumePartition{NodeID: testNodeD, NVMEoFNamespaceID: 3, State: k8s.StateRequested, UpdatedAt: old},
			want:      false,
		},
		"uuid_filled_in": {
			partition: meshstorv1.MeshStorVolumePartition{NodeID: nodeID, NVMEoFNamespaceID: 3, PartitionUUID: "u1", State: k8s.StateRequested, UpdatedAt: old},
			want:      false,
		},
		"created": {
			partition: meshstorv1.MeshStorVolumePartition{NodeID: nodeID, NVMEoFNamespaceID: 3, State: k8s.StateCreated, UpdatedAt: old},
			want:      false,
		},
	}
	for name, testCase := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, testCase.want, k8s.IsExpiredRequest(testCase.partition, nodeID, cutoff))
		})
	}
}

func TestIsAnotherNodesLiveVolume(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		nodeName string
		phase    string
		want     bool
	}{
		"another_nodes_live_volume": {nodeName: testNodeA, want: true},
		"own_volume":                {nodeName: testNodeC, want: false},
		"unowned":                   {nodeName: "", want: false},
		"deleting":                  {nodeName: testNodeA, phase: k8s.PhaseDeleting, want: false},
	}
	for name, testCase := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			vol := makeVolume()
			vol.Status.NodeName = testCase.nodeName
			vol.Status.Phase = testCase.phase
			assert.Equal(t, testCase.want, k8s.IsAnotherNodesLiveVolume(vol, testNodeC))
		})
	}
}

// Only testNodeC's own expired requests go: its fresh request, the owner's
// member and testNodeD's expired request all stay.
func TestRemoveVolumeExpiredRequests_RemovesOnlyTheNodesExpiredRequests(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cutoff := time.Now().Add(-5 * time.Minute)
	old := &metav1.Time{Time: time.Now().Add(-10 * time.Minute)}
	fresh := &metav1.Time{Time: time.Now().Add(-1 * time.Minute)}
	cli := newFakeClientWithVolume(t, makeNodeCRequestsVolume(old, fresh))

	removed, err := cli.RemoveVolumeExpiredRequests(ctx, testVolumeName, testNodeC, cutoff)
	require.NoError(t, err)
	assert.Equal(t, 2, removed)
	assert.ElementsMatch(t, []string{"node-a/1", "node-c/6", "node-d/5"}, partitionKeys(getVolume(t, cli).Status.Partitions))
}

// testNodeC carves a request between the removal's read and its patch and
// fills in the UUID: the optimistic lock turns the stale patch into a
// conflict, and the re-read keeps the entry, whose partition now exists.
func TestRemoveVolumeExpiredRequests_KeepsAnEntryWhoseUUIDArrivesBetweenReadAndPatch(t *testing.T) {
	t.Parallel()
	cutoff := time.Now().Add(-5 * time.Minute)
	old := &metav1.Time{Time: time.Now().Add(-10 * time.Minute)}
	fresh := &metav1.Time{Time: time.Now().Add(-1 * time.Minute)}
	raced := false
	funcs := interceptor.Funcs{
		SubResourcePatch: func(ctx context.Context, inner client.Client, subResourceName string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
			if !raced {
				raced = true
				carved := &meshstorv1.MeshStorVolume{}
				require.NoError(t, inner.Get(ctx, client.ObjectKey{Name: testVolumeName}, carved))
				for index := range carved.Status.Partitions {
					entry := &carved.Status.Partitions[index]
					if entry.NodeID == testNodeC && entry.NVMEoFNamespaceID == 3 {
						entry.PartitionUUID = "uuid-new"
						entry.State = k8s.StateCreated
					}
				}
				require.NoError(t, inner.Status().Update(ctx, carved))
			}

			return inner.SubResource(subResourceName).Patch(ctx, obj, patch, opts...)
		},
	}
	cli := newFakeClientWithObjects(t, funcs, makeNodeCRequestsVolume(old, fresh))

	removed, err := cli.RemoveVolumeExpiredRequests(context.Background(), testVolumeName, testNodeC, cutoff)
	require.NoError(t, err)
	assert.Equal(t, 1, removed)
	partitions := getVolume(t, cli).Status.Partitions
	carvedEntry, found := findNodeCPartition(partitions, 3)
	require.True(t, found, "the entry carved between read and patch must survive")
	assert.Equal(t, "uuid-new", carvedEntry.PartitionUUID)
	_, found = findNodeCPartition(partitions, 4)
	assert.False(t, found, "the request still expired on the re-read must go")
}

// The node's own volume is NodeStage's to fill, an unowned volume has no owner
// to ask again, and a Deleting volume is torn down as a whole.
func TestRemoveVolumeExpiredRequests_RefusesWhenNotAnotherNodesLiveVolume(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		nodeName string
		phase    string
	}{
		"own_volume": {nodeName: testNodeC},
		"unowned":    {nodeName: ""},
		"deleting":   {nodeName: testNodeA, phase: k8s.PhaseDeleting},
	}
	for name, testCase := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			cutoff := time.Now().Add(-5 * time.Minute)
			old := &metav1.Time{Time: time.Now().Add(-10 * time.Minute)}
			fresh := &metav1.Time{Time: time.Now().Add(-1 * time.Minute)}
			vol := makeNodeCRequestsVolume(old, fresh)
			vol.Status.NodeName = testCase.nodeName
			vol.Status.Phase = testCase.phase
			cli := newFakeClientWithVolume(t, vol)
			before := getVolume(t, cli).Status.Partitions

			removed, err := cli.RemoveVolumeExpiredRequests(ctx, testVolumeName, testNodeC, cutoff)
			require.NoError(t, err)
			assert.Equal(t, 0, removed)
			assert.Equal(t, before, getVolume(t, cli).Status.Partitions)
		})
	}
}

// GetVolume rejects a formatted CR with no partitions, so a removal that would
// leave none removes nothing.
func TestRemoveVolumeExpiredRequests_NeverEmptiesTheList(t *testing.T) {
	t.Parallel()
	cutoff := time.Now().Add(-5 * time.Minute)
	old := &metav1.Time{Time: time.Now().Add(-10 * time.Minute)}
	vol := makeVolume(
		meshstorv1.MeshStorVolumePartition{NodeID: testNodeC, NVMEoFNamespaceID: 3, State: k8s.StateRequested, UpdatedAt: old},
		meshstorv1.MeshStorVolumePartition{NodeID: testNodeC, NVMEoFNamespaceID: 4, State: k8s.StateRequested, UpdatedAt: old},
	)
	vol.Status.NodeName = testNodeA
	cli := newFakeClientWithVolume(t, vol)

	removed, err := cli.RemoveVolumeExpiredRequests(context.Background(), testVolumeName, testNodeC, cutoff)
	require.NoError(t, err)
	assert.Equal(t, 0, removed)
	assert.Len(t, getVolume(t, cli).Status.Partitions, 2)
}

func TestRemoveVolumeExpiredRequests_NothingExpiredWritesNothing(t *testing.T) {
	t.Parallel()
	cutoff := time.Now().Add(-5 * time.Minute)
	fresh := &metav1.Time{Time: time.Now().Add(-1 * time.Minute)}
	vol := makeVolume(
		meshstorv1.MeshStorVolumePartition{NodeID: testNodeC, NVMEoFNamespaceID: 3, State: k8s.StateRequested, UpdatedAt: fresh},
		meshstorv1.MeshStorVolumePartition{NodeID: testNodeC, NVMEoFNamespaceID: 4, State: k8s.StateRequested, UpdatedAt: fresh},
	)
	vol.Status.NodeName = testNodeA
	patchCalls := 0
	funcs := interceptor.Funcs{
		SubResourcePatch: func(ctx context.Context, inner client.Client, subResourceName string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
			patchCalls++

			return inner.SubResource(subResourceName).Patch(ctx, obj, patch, opts...)
		},
	}
	cli := newFakeClientWithObjects(t, funcs, vol)

	removed, err := cli.RemoveVolumeExpiredRequests(context.Background(), testVolumeName, testNodeC, cutoff)
	require.NoError(t, err)
	assert.Equal(t, 0, removed)
	assert.Equal(t, 0, patchCalls)
}

// A CR deleted mid-tick surfaces as NotFound for the caller to log, carried
// as the gRPC code GetVolume reports for a missing CR.
func TestRemoveVolumeExpiredRequests_MissingVolumeReturnsNotFound(t *testing.T) {
	t.Parallel()
	cli := newFakeClientWithVolume(t, nil)

	_, err := cli.RemoveVolumeExpiredRequests(context.Background(), testVolumeName, testNodeC, time.Now().Add(-5*time.Minute))
	require.Error(t, err)
	assert.Equal(t, codes.NotFound, status.Code(err), "err = %v, want NotFound", err)
}

// NodeStage's request writer re-applies every entry of its snapshot with the
// entry's own UpdatedAt, so a removed request can come back. It comes back
// with its old stamp, still expired, for the next tick to remove again.
func TestRemoveVolumeExpiredRequests_AResurrectedRequestStaysExpired(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cutoff := time.Now().Add(-5 * time.Minute)
	old := &metav1.Time{Time: time.Now().Add(-10 * time.Minute)}
	vol := makeVolume(
		meshstorv1.MeshStorVolumePartition{NodeID: testNodeA, NVMEoFNamespaceID: 1, PartitionUUID: "uuid-1", State: k8s.StateSynced},
		meshstorv1.MeshStorVolumePartition{NodeID: testNodeC, NVMEoFNamespaceID: 3, State: k8s.StateRequested, UpdatedAt: old},
	)
	vol.Status.NodeName = testNodeA
	cli := newFakeClientWithVolume(t, vol)
	request, found := findNodeCPartition(getVolume(t, cli).Status.Partitions, 3)
	require.True(t, found)

	removed, err := cli.RemoveVolumeExpiredRequests(ctx, testVolumeName, testNodeC, cutoff)
	require.NoError(t, err)
	require.Equal(t, 1, removed)
	_, found = findNodeCPartition(getVolume(t, cli).Status.Partitions, 3)
	require.False(t, found)

	require.NoError(t, cli.ApplyVolumeIntentPartition(ctx, testVolumeName, request))

	resurrected, found := findNodeCPartition(getVolume(t, cli).Status.Partitions, 3)
	require.True(t, found, "the re-applied request must be back")
	require.NotNil(t, resurrected.UpdatedAt)
	assert.Equal(t, old.Unix(), resurrected.UpdatedAt.Unix(), "the request must keep its old stamp")
	assert.True(t, k8s.IsExpiredRequest(resurrected, testNodeC, cutoff))
}
