// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package k8s_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/watch"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/test/testenv"
)

// The partitions of the quarantine tests: u1 is the one moved out.
const (
	testNodeB      = "node-b"
	partitionUUID1 = "77777701-a1a1-4000-8000-000000000001"
	partitionUUID2 = "77777701-b2b2-4000-8000-000000000002"
	partitionUUID3 = "77777701-c3c3-4000-8000-000000000003"
	partitionUUID4 = "77777701-d4d4-4000-8000-000000000004"
)

var errWatchUnused = errors.New("the quarantine tests never watch")

// envtestWithWatch lets interceptor.NewClient wrap the shared envtest client,
// which has no Watch; no test here watches.
type envtestWithWatch struct{ client.Client }

//nolint:ireturn // client.WithWatch fixes the signature
func (envtestWithWatch) Watch(context.Context, client.ObjectList, ...client.ListOption) (watch.Interface, error) {
	return nil, errWatchUnused
}

// patchHook runs in place of each status patch; forward sends a patch on to
// the API server, decoding the reply into obj.
type patchHook func(obj client.Object, patch client.Patch, forward func(patch client.Patch) error) error

// newCountingClient wraps the shared envtest client: it counts every status
// patch and, with a hook, lets the test inspect it.
func newCountingClient(cli client.Client, hook patchHook) (*k8s.Client, *int) {
	count := 0
	funcs := interceptor.Funcs{
		SubResourcePatch: func(
			ctx context.Context, inner client.Client, subResourceName string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption,
		) error {
			count++
			forward := func(patch client.Patch) error {
				return inner.SubResource(subResourceName).Patch(ctx, obj, patch, opts...)
			}
			if hook == nil {
				return forward(patch)
			}

			return hook(obj, patch, forward)
		},
	}

	return k8s.NewClient(interceptor.NewClient(envtestWithWatch{cli}, funcs)), &count
}

// seedQuarantineBase seeds the volume the tests move u1 out of: u1 on node-a,
// Missing, with an observed slot, column and rank, and u2 on node-b, Synced.
func seedQuarantineBase(t *testing.T, cli client.Client) *k8s.Client {
	t.Helper()
	meshstor := k8s.NewClient(cli)
	testenv.SeedVolume(t, cli, testVolumeName)
	seedEntries(t, meshstor,
		meshstorv1.MeshStorVolumePartition{
			NodeID: testNodeA, NVMEoFNamespaceID: 1, PartitionUUID: partitionUUID1, State: k8s.StateMissing,
			Size: *resource.NewQuantity(oneGiB, resource.BinarySI),
		},
		meshstorv1.MeshStorVolumePartition{NodeID: testNodeB, NVMEoFNamespaceID: 1, PartitionUUID: partitionUUID2, State: k8s.StateSynced},
	)
	err := meshstor.ApplyVolumeObservedPartitions(context.Background(), testVolumeName, []meshstorv1.MeshStorVolumePartition{
		{NodeID: testNodeA, NVMEoFNamespaceID: 1, Slot: ptrInt(1), Column: ptrInt(1), Generation: ptr64(3)},
	})
	require.NoError(t, err)

	return meshstor
}

// seedEntries applies each entry through the intent path.
func seedEntries(t *testing.T, meshstor *k8s.Client, entries ...meshstorv1.MeshStorVolumePartition) {
	t.Helper()
	for _, entry := range entries {
		err := meshstor.ApplyVolumeIntentPartition(context.Background(), testVolumeName, entry)
		require.NoError(t, err, "seed %s/%d", entry.NodeID, entry.NVMEoFNamespaceID)
	}
}

// seedRecords writes records straight into the status, past the move's checks.
func seedRecords(t *testing.T, cli client.Client, records ...meshstorv1.MeshStorVolumePartition) {
	t.Helper()
	ctx := context.Background()
	var volumeCR meshstorv1.MeshStorVolume
	require.NoError(t, cli.Get(ctx, client.ObjectKey{Name: testVolumeName}, &volumeCR))
	for _, record := range records {
		record.State = k8s.StateSplitBrain
		volumeCR.Status.QuarantinedPartitions = append(volumeCR.Status.QuarantinedPartitions, record)
	}
	require.NoError(t, cli.Status().Update(ctx, &volumeCR))
}

// readVolume reads the CR straight from the API server.
func readVolume(t *testing.T, cli client.Client) *meshstorv1.MeshStorVolume {
	t.Helper()
	volumeCR := &meshstorv1.MeshStorVolume{}
	require.NoError(t, cli.Get(context.Background(), client.ObjectKey{Name: testVolumeName}, volumeCR))

	return volumeCR
}

// entryKeys names each entry or record by node and UUID.
func entryKeys(partitions []meshstorv1.MeshStorVolumePartition) []string {
	keys := make([]string, 0, len(partitions))
	for _, partition := range partitions {
		keys = append(keys, partition.NodeID+"/"+partition.PartitionUUID)
	}

	return keys
}

// The move is one patch from one read, conditional on that read's
// resourceVersion: the entry leaves and the record arrives together, so the
// partition is always in exactly one list.
//
//nolint:paralleltest // envtest apiserver is shared per-process
func TestQuarantineVolumePartition_OneWrite(t *testing.T) {
	ctx := context.Background()
	cli := testenv.Start(t)
	seedQuarantineBase(t, cli)
	hook := func(obj client.Object, patch client.Patch, forward func(patch client.Patch) error) error {
		body, err := patch.Data(obj)
		require.NoError(t, err)
		var parsed struct {
			Metadata metav1.ObjectMeta          `json:"metadata"`
			Status   map[string]json.RawMessage `json:"status"`
		}
		require.NoError(t, json.Unmarshal(body, &parsed))
		assert.NotEmpty(t, parsed.Metadata.ResourceVersion, "the patch carries the read's resourceVersion")
		assert.Contains(t, parsed.Status, "partitions", "the patch removes the entry")
		assert.Contains(t, parsed.Status, "quarantinedPartitions", "the patch adds the record")

		return forward(patch)
	}
	meshstor, patches := newCountingClient(cli, hook)

	added, err := meshstor.QuarantineVolumePartition(ctx, testVolumeName, testNodeA, partitionUUID1)
	require.NoError(t, err)
	assert.True(t, added)
	assert.Equal(t, 1, *patches)

	got := readVolume(t, cli)
	assert.Equal(t, []string{testNodeB + "/" + partitionUUID2}, entryKeys(got.Status.Partitions))
	require.Len(t, got.Status.QuarantinedPartitions, 1)
	record := got.Status.QuarantinedPartitions[0]
	assert.Equal(t, testNodeA, record.NodeID)
	assert.Equal(t, partitionUUID1, record.PartitionUUID)
	assert.Equal(t, k8s.StateSplitBrain, record.State)
	assert.Equal(t, uint32(1), record.NVMEoFNamespaceID, "the record keeps the entry's fields")
	require.NotNil(t, record.Column)
	assert.Equal(t, 1, *record.Column)
	require.NotNil(t, record.Slot)
	assert.Equal(t, 1, *record.Slot)
	assert.Equal(t, int64(oneGiB), record.Size.Value())
	require.NotNil(t, record.UpdatedAt, "the record carries the time of the move")
	assert.WithinDuration(t, time.Now(), record.UpdatedAt.Time, time.Minute)
	assert.Equal(t, int64(3), *record.Generation)
}

// A repeat over a finished move writes nothing and reports no new record.
//
//nolint:paralleltest // envtest apiserver is shared per-process
func TestQuarantineVolumePartition_SecondCallWritesNothing(t *testing.T) {
	ctx := context.Background()
	cli := testenv.Start(t)
	seedQuarantineBase(t, cli)
	added, err := k8s.NewClient(cli).QuarantineVolumePartition(ctx, testVolumeName, testNodeA, partitionUUID1)
	require.NoError(t, err)
	require.True(t, added)
	meshstor, patches := newCountingClient(cli, nil)

	added, err = meshstor.QuarantineVolumePartition(ctx, testVolumeName, testNodeA, partitionUUID1)
	require.NoError(t, err)
	assert.False(t, added)
	assert.Zero(t, *patches)
}

// GetVolume rejects a formatted msvol with no entries: the volume's last entry
// is never moved.
//
//nolint:paralleltest // envtest apiserver is shared per-process
func TestQuarantineVolumePartition_RefusesLastEntry(t *testing.T) {
	ctx := context.Background()
	cli := testenv.Start(t)
	testenv.SeedVolume(t, cli, testVolumeName)
	seedEntries(t, k8s.NewClient(cli), meshstorv1.MeshStorVolumePartition{
		NodeID: testNodeA, NVMEoFNamespaceID: 1, PartitionUUID: partitionUUID1, State: k8s.StateMissing,
	})
	before := readVolume(t, cli)

	added, err := k8s.NewClient(cli).QuarantineVolumePartition(ctx, testVolumeName, testNodeA, partitionUUID1)
	require.ErrorIs(t, err, k8s.ErrQuarantineLastEntry)
	assert.False(t, added)
	after := readVolume(t, cli)
	assert.Equal(t, before.ResourceVersion, after.ResourceVersion, "nothing is written")
	assert.Empty(t, after.Status.QuarantinedPartitions)
}

// The entry is matched by node and UUID: u1 has no entry on node-b.
//
//nolint:paralleltest // envtest apiserver is shared per-process
func TestQuarantineVolumePartition_EntryNotFound(t *testing.T) {
	ctx := context.Background()
	cli := testenv.Start(t)
	meshstor := seedQuarantineBase(t, cli)

	added, err := meshstor.QuarantineVolumePartition(ctx, testVolumeName, testNodeB, partitionUUID1)
	require.ErrorIs(t, err, k8s.ErrQuarantineEntryNotFound)
	assert.False(t, added)
	assert.Empty(t, readVolume(t, cli).Status.QuarantinedPartitions)
}

// A blank UUID names no partition: it would match the node's pending
// requests, which carry none. The move refuses it.
//
//nolint:paralleltest // envtest apiserver is shared per-process
func TestQuarantineVolumePartition_RefusesBlankUUID(t *testing.T) {
	ctx := context.Background()
	cli := testenv.Start(t)
	seedEntries(t, seedQuarantineBase(t, cli), meshstorv1.MeshStorVolumePartition{
		NodeID: testNodeA, NVMEoFNamespaceID: 2, State: k8s.StateRequested,
	})
	meshstor, patches := newCountingClient(cli, nil)

	added, err := meshstor.QuarantineVolumePartition(ctx, testVolumeName, testNodeA, "")
	require.ErrorIs(t, err, k8s.ErrQuarantineEntryNotFound)
	assert.False(t, added)
	assert.Zero(t, *patches)
	got := readVolume(t, cli)
	assert.Contains(t, entryKeys(got.Status.Partitions), testNodeA+"/", "the pending request stays")
	assert.Empty(t, got.Status.QuarantinedPartitions)
}

// The same UUID on another node is another partition: it keeps its entry.
//
//nolint:paralleltest // envtest apiserver is shared per-process
func TestQuarantineVolumePartition_NodeScoped(t *testing.T) {
	ctx := context.Background()
	cli := testenv.Start(t)
	meshstor := seedQuarantineBase(t, cli)
	seedEntries(t, meshstor, meshstorv1.MeshStorVolumePartition{
		NodeID: testNodeB, NVMEoFNamespaceID: 2, PartitionUUID: partitionUUID1, State: k8s.StateSynced,
	})

	added, err := meshstor.QuarantineVolumePartition(ctx, testVolumeName, testNodeA, partitionUUID1)
	require.NoError(t, err)
	assert.True(t, added)
	got := readVolume(t, cli)
	assert.ElementsMatch(t, []string{testNodeB + "/" + partitionUUID2, testNodeB + "/" + partitionUUID1}, entryKeys(got.Status.Partitions))
	assert.Equal(t, []string{testNodeA + "/" + partitionUUID1}, entryKeys(got.Status.QuarantinedPartitions))
}

// An intent write computed from a read before the move must not bring the
// entry back, while the freed (node, NSID) key still takes a new request.
//
//nolint:paralleltest // envtest apiserver is shared per-process
func TestApplyVolumeIntentPartition_RefusesQuarantinedEntry(t *testing.T) {
	ctx := context.Background()
	cli := testenv.Start(t)
	meshstor := seedQuarantineBase(t, cli)
	added, err := meshstor.QuarantineVolumePartition(ctx, testVolumeName, testNodeA, partitionUUID1)
	require.NoError(t, err)
	require.True(t, added)

	err = meshstor.ApplyVolumeIntentPartition(ctx, testVolumeName, meshstorv1.MeshStorVolumePartition{
		NodeID: testNodeA, NVMEoFNamespaceID: 1, PartitionUUID: partitionUUID1, State: k8s.StateDeleting,
	})
	require.ErrorIs(t, err, k8s.ErrPartitionQuarantined)
	for _, partition := range readVolume(t, cli).Status.Partitions {
		assert.NotEqual(t, testNodeA, partition.NodeID, "no entry appears for the quarantined partition: %+v", partition)
	}

	err = meshstor.ApplyVolumeIntentPartition(ctx, testVolumeName, meshstorv1.MeshStorVolumePartition{
		NodeID: testNodeA, NVMEoFNamespaceID: 1, State: k8s.StateRequested,
	})
	require.NoError(t, err)
	var request *meshstorv1.MeshStorVolumePartition
	for _, partition := range readVolume(t, cli).Status.Partitions {
		if partition.NodeID == testNodeA && partition.NVMEoFNamespaceID == 1 {
			request = &partition
		}
	}
	require.NotNil(t, request, "the freed key takes a new request")
	assert.Equal(t, k8s.StateRequested, request.State)
	assert.Empty(t, request.PartitionUUID)
	assert.Nil(t, request.Generation, "the request inherits no rank")
	assert.Nil(t, request.Slot, "the request inherits no slot")
	assert.Nil(t, request.Column, "the request inherits no column")
}

// raceAfterFirstGet runs race once, right after the first read through it
// returns, the way another write lands between a caller's read and its write.
type raceAfterFirstGet struct {
	client.Client

	race  func()
	reads int
}

func (c *raceAfterFirstGet) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	err := c.Client.Get(ctx, key, obj, opts...)
	c.reads++
	if err != nil || c.reads > 1 {
		return err
	}
	c.race()

	return nil
}

// The move lands between the apply's read and its write. The apply carries
// the read's resourceVersion, so it conflicts, re-reads and is refused: the
// moved entry is never written back beside its record.
//
//nolint:paralleltest // envtest apiserver is shared per-process
func TestApplyVolumeIntentPartition_ConflictReReadsAndRefuses(t *testing.T) {
	ctx := context.Background()
	cli := testenv.Start(t)
	seedQuarantineBase(t, cli)
	racing := &raceAfterFirstGet{Client: cli, race: func() {
		added, err := k8s.NewClient(cli).QuarantineVolumePartition(ctx, testVolumeName, testNodeA, partitionUUID1)
		require.NoError(t, err)
		require.True(t, added)
	}}

	err := k8s.NewClient(racing).ApplyVolumeIntentPartition(ctx, testVolumeName, meshstorv1.MeshStorVolumePartition{
		NodeID: testNodeA, NVMEoFNamespaceID: 1, PartitionUUID: partitionUUID1, State: k8s.StateDeleting,
	})
	require.ErrorIs(t, err, k8s.ErrPartitionQuarantined)
	assert.Equal(t, 2, racing.reads, "the conflict re-reads")
	got := readVolume(t, cli)
	assert.Equal(t, []string{testNodeB + "/" + partitionUUID2}, entryKeys(got.Status.Partitions))
	assert.Equal(t, []string{testNodeA + "/" + partitionUUID1}, entryKeys(got.Status.QuarantinedPartitions))
}

// An unrelated status write between the apply's read and its write costs
// only a re-read: the apply then lands, and the other write stays.
//
//nolint:paralleltest // envtest apiserver is shared per-process
func TestApplyVolumeIntentPartition_ConflictRetrySucceeds(t *testing.T) {
	ctx := context.Background()
	cli := testenv.Start(t)
	seedQuarantineBase(t, cli)
	racing := &raceAfterFirstGet{Client: cli, race: func() {
		var volumeCR meshstorv1.MeshStorVolume
		require.NoError(t, cli.Get(ctx, client.ObjectKey{Name: testVolumeName}, &volumeCR))
		volumeCR.Status.NodeName = testNodeB
		require.NoError(t, cli.Status().Update(ctx, &volumeCR))
	}}

	err := k8s.NewClient(racing).ApplyVolumeIntentPartition(ctx, testVolumeName, meshstorv1.MeshStorVolumePartition{
		NodeID: testNodeA, NVMEoFNamespaceID: 1, PartitionUUID: partitionUUID1, State: k8s.StateSynced,
	})
	require.NoError(t, err)
	assert.Equal(t, 2, racing.reads, "the conflict re-reads")
	got := readVolume(t, cli)
	assert.Equal(t, testNodeB, got.Status.NodeName)
	var entry *meshstorv1.MeshStorVolumePartition
	for _, partition := range got.Status.Partitions {
		if partition.NodeID == testNodeA && partition.PartitionUUID == partitionUUID1 {
			entry = &partition
		}
	}
	require.NotNil(t, entry)
	assert.Equal(t, k8s.StateSynced, entry.State)
}

// Only the named node's named records go.
//
//nolint:paralleltest // envtest apiserver is shared per-process
func TestRemoveVolumeQuarantinedPartition_OnlyMatches(t *testing.T) {
	ctx := context.Background()
	cli := testenv.Start(t)
	meshstor := seedQuarantineBase(t, cli)
	seedRecords(t, cli,
		meshstorv1.MeshStorVolumePartition{NodeID: testNodeA, PartitionUUID: partitionUUID1},
		meshstorv1.MeshStorVolumePartition{NodeID: testNodeA, PartitionUUID: partitionUUID3},
		meshstorv1.MeshStorVolumePartition{NodeID: testNodeB, PartitionUUID: partitionUUID1},
	)

	err := meshstor.RemoveVolumeQuarantinedPartition(ctx, testVolumeName, testNodeA, partitionUUID1)
	require.NoError(t, err)
	assert.ElementsMatch(t,
		[]string{testNodeA + "/" + partitionUUID3, testNodeB + "/" + partitionUUID1},
		entryKeys(readVolume(t, cli).Status.QuarantinedPartitions))

	// Removing the rest empties the list.
	err = meshstor.RemoveVolumeQuarantinedPartition(ctx, testVolumeName, testNodeA, partitionUUID3)
	require.NoError(t, err)
	err = meshstor.RemoveVolumeQuarantinedPartition(ctx, testVolumeName, testNodeB, partitionUUID1)
	require.NoError(t, err)
	assert.Empty(t, readVolume(t, cli).Status.QuarantinedPartitions)
}
