// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package k8s_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/prometheus/procfs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/volumeid"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/test/testenv"
)

const (
	testVolumeName         = "pvc-1"
	testNodeA              = "node-a"
	linuxRAIDPartitionType = "a19d880f-05fc-4d3b-a006-743f0f84911e" // GPT type GUID of a zeroed, ready partition, as blkid prints it
)

func newTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, meshstorv1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))

	return scheme
}

func newFakeClientWithVolume(t *testing.T, vol *meshstorv1.MeshStorVolume) *k8s.Client {
	t.Helper()
	scheme := newTestScheme(t)
	builder := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&meshstorv1.MeshStorVolume{})
	if vol != nil {
		builder = builder.WithObjects(vol)
	}

	return k8s.NewClient(builder.Build())
}

func makeVolume(partitions ...meshstorv1.MeshStorVolumePartition) *meshstorv1.MeshStorVolume {
	vol := &meshstorv1.MeshStorVolume{
		ObjectMeta: metav1.ObjectMeta{Name: testVolumeName},
		Spec: meshstorv1.MeshStorVolumeSpec{
			Capacity:           *resource.NewQuantity(1<<30, resource.BinarySI),
			ReplicaCount:       2,
			StripeWidth:        1,
			NVMEoFNamespaceIDs: []uint32{1, 2},
		},
		Status: meshstorv1.MeshStorVolumeStatus{
			Partitions: append([]meshstorv1.MeshStorVolumePartition{}, partitions...),
		},
	}

	return vol
}

func getVolume(t *testing.T, cli *k8s.Client) *meshstorv1.MeshStorVolume {
	t.Helper()
	vol, err := cli.GetVolume(context.Background(), testVolumeName)
	require.NoError(t, err)

	return vol
}

func TestUpdateVolumePhase_SetsPhaseOnly(t *testing.T) {
	t.Parallel()
	vol := makeVolume()
	vol.Status.Phase = k8s.PhaseRequested
	vol.Status.NodeName = testNodeA

	cli := newFakeClientWithVolume(t, vol)

	err := cli.UpdateVolumePhase(context.Background(), testVolumeName, k8s.PhaseSynced)
	require.NoError(t, err)

	got := getVolume(t, cli)
	assert.Equal(t, k8s.PhaseSynced, got.Status.Phase)
	assert.Equal(t, testNodeA, got.Status.NodeName, "NodeName must not be touched")
}

func TestUpdateVolumeNodeName_SetsOnlyNodeName(t *testing.T) {
	t.Parallel()
	vol := makeVolume()
	vol.Status.Phase = k8s.PhaseSynced

	cli := newFakeClientWithVolume(t, vol)

	err := cli.UpdateVolumeNodeName(context.Background(), testVolumeName, testNodeA)
	require.NoError(t, err)

	got := getVolume(t, cli)
	assert.Equal(t, testNodeA, got.Status.NodeName)
	assert.Equal(t, k8s.PhaseSynced, got.Status.Phase)
}

func newFakeClientWithObjects(t *testing.T, funcs interceptor.Funcs, objects ...client.Object) *k8s.Client {
	t.Helper()

	return k8s.NewClient(fake.NewClientBuilder().WithScheme(newTestScheme(t)).
		WithStatusSubresource(&meshstorv1.MeshStorVolume{}).WithObjects(objects...).WithInterceptorFuncs(funcs).Build())
}

// makeNode's Ready condition changed seven minutes ago: longer than Kubernetes
// waits before it force-detaches an unhealthy node's volumes, so a NotReady
// node from here counts as given up.
func makeNode(name string, ready corev1.ConditionStatus) *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{{
			Type: corev1.NodeReady, Status: ready, LastTransitionTime: metav1.NewTime(time.Now().Add(-7 * time.Minute)),
		}}},
	}
}

// A Node that is absent, or NotReady for longer than Kubernetes waits before
// it force-detaches, never runs NodeUnstage, so the stage that found it so
// claims over it, as the owner-release wait already decided.
func TestUpdateVolumeNodeName_ClaimsOverAnAbsentOrNotReadyOwner(t *testing.T) {
	t.Parallel()
	cases := map[string][]client.Object{
		"absent":   nil,
		"NotReady": {makeNode("node-gone", corev1.ConditionFalse)},
	}
	for name, nodes := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			vol := makeVolume()
			vol.Status.NodeName = "node-gone"
			cli := newFakeClientWithObjects(t, interceptor.Funcs{}, append(nodes, vol)...)

			require.NoError(t, cli.UpdateVolumeNodeName(context.Background(), testVolumeName, testNodeA))
			assert.Equal(t, testNodeA, getVolume(t, cli).Status.NodeName)
		})
	}
}

// A kubelet that stopped reporting a minute ago may be rebooting or briefly
// partitioned and may yet run NodeUnstage. Kubernetes gives such a node six
// minutes before it force-detaches its volumes; the claim refuses it for the
// same six minutes, exactly as it refuses a Ready owner.
func TestUpdateVolumeNodeName_RefusesAnOwnerNotReadyForLessThanTheTimeout(t *testing.T) {
	t.Parallel()
	vol := makeVolume()
	vol.Status.NodeName = "node-rebooting"
	owner := makeNode("node-rebooting", corev1.ConditionFalse)
	owner.Status.Conditions[0].LastTransitionTime = metav1.NewTime(time.Now().Add(-time.Minute))
	cli := newFakeClientWithObjects(t, interceptor.Funcs{}, vol, owner)

	err := cli.UpdateVolumeNodeName(context.Background(), testVolumeName, testNodeA)
	require.ErrorIs(t, err, k8s.ErrNotVolumeOwner)
	assert.Equal(t, "node-rebooting", getVolume(t, cli).Status.NodeName)
}

// The claim gives the owner up after the volume's own ownerNotReadyTimeout,
// the value the owner-release wait used: an owner NotReady for two minutes is
// claimed over under a one-minute value and refused under the default.
func TestUpdateVolumeNodeName_WaitsOutTheVolumesOwnerNotReadyTimeout(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		ownerNotReadyTimeout int
		wantOwner            string
	}{
		"one minute": {ownerNotReadyTimeout: 60, wantOwner: testNodeA},
		"default":    {ownerNotReadyTimeout: 0, wantOwner: "node-down"},
	}
	for name, testCase := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			vol := makeVolume()
			vol.Spec.OwnerNotReadyTimeout = testCase.ownerNotReadyTimeout
			vol.Status.NodeName = "node-down"
			owner := makeNode("node-down", corev1.ConditionUnknown)
			owner.Status.Conditions[0].LastTransitionTime = metav1.NewTime(time.Now().Add(-2 * time.Minute))
			cli := newFakeClientWithObjects(t, interceptor.Funcs{}, vol, owner)

			err := cli.UpdateVolumeNodeName(context.Background(), testVolumeName, testNodeA)
			if testCase.wantOwner == testNodeA {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, k8s.ErrNotVolumeOwner)
			}
			assert.Equal(t, testCase.wantOwner, getVolume(t, cli).Status.NodeName)
		})
	}
}

func TestUpdateVolumeNodeName_IsANoOpForTheCurrentOwner(t *testing.T) {
	t.Parallel()
	vol := makeVolume()
	vol.Status.NodeName = testNodeA
	cli := newFakeClientWithObjects(t, interceptor.Funcs{}, vol, makeNode(testNodeA, corev1.ConditionTrue))

	require.NoError(t, cli.UpdateVolumeNodeName(context.Background(), testVolumeName, testNodeA))
	assert.Equal(t, testNodeA, getVolume(t, cli).Status.NodeName)
}

// Two nodes staging one never-formatted volume both see it unowned. The one
// that claims second must not overwrite a live winner: both would go on to
// create partitions, and the over-populated column deadlocks the first stage.
func TestUpdateVolumeNodeName_RefusesAVolumeALiveNodeHolds(t *testing.T) {
	t.Parallel()
	vol := makeVolume()
	vol.Status.NodeName = "node-b"
	cli := newFakeClientWithObjects(t, interceptor.Funcs{}, vol, makeNode("node-b", corev1.ConditionTrue))

	err := cli.UpdateVolumeNodeName(context.Background(), testVolumeName, testNodeA)
	require.ErrorIs(t, err, k8s.ErrNotVolumeOwner)
	assert.Contains(t, err.Error(), "node-b", "the refusal must name the owner")
	assert.Equal(t, "node-b", getVolume(t, cli).Status.NodeName)
}

// The live rival's claim lands between this node's read and its patch: the
// optimistic lock must turn the patch into a conflict, and the re-read must
// refuse instead of overwriting the rival.
func TestUpdateVolumeNodeName_LosesARaceToALiveNodeBetweenReadAndPatch(t *testing.T) {
	t.Parallel()
	vol := makeVolume()
	raced := false
	funcs := interceptor.Funcs{
		SubResourcePatch: func(ctx context.Context, inner client.Client, subResourceName string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
			if !raced {
				raced = true
				rival := &meshstorv1.MeshStorVolume{}
				require.NoError(t, inner.Get(ctx, client.ObjectKey{Name: testVolumeName}, rival))
				rival.Status.NodeName = "node-b"
				require.NoError(t, inner.Status().Update(ctx, rival))
			}

			return inner.SubResource(subResourceName).Patch(ctx, obj, patch, opts...)
		},
	}
	cli := newFakeClientWithObjects(t, funcs, vol, makeNode("node-b", corev1.ConditionTrue))

	err := cli.UpdateVolumeNodeName(context.Background(), testVolumeName, testNodeA)
	require.ErrorIs(t, err, k8s.ErrNotVolumeOwner)
	assert.Equal(t, "node-b", getVolume(t, cli).Status.NodeName, "the rival's claim must survive")
}

func TestApplyVolumeIntentPartition_CreatesNewEntry(t *testing.T) {
	t.Parallel()
	vol := makeVolume()
	cli := newFakeClientWithVolume(t, vol)

	partition := meshstorv1.MeshStorVolumePartition{
		NodeID:            testNodeA,
		NVMEoFNamespaceID: 1,
		PartitionUUID:     "uuid-1",
		State:             k8s.StateCreated,
		Size:              *resource.NewQuantity(1024, resource.BinarySI),
	}
	err := cli.ApplyVolumeIntentPartition(context.Background(), testVolumeName, partition)
	require.NoError(t, err)

	got := getVolume(t, cli)
	require.Len(t, got.Status.Partitions, 1)
	assert.Equal(t, testNodeA, got.Status.Partitions[0].NodeID)
	assert.Equal(t, uint32(1), got.Status.Partitions[0].NVMEoFNamespaceID)
	assert.Equal(t, k8s.StateCreated, got.Status.Partitions[0].State)
	assert.Equal(t, "uuid-1", got.Status.Partitions[0].PartitionUUID)
	assert.Equal(t, int64(1024), got.Status.Partitions[0].Size.Value())
	assert.NotNil(t, got.Status.Partitions[0].UpdatedAt)
}

func TestApplyVolumeIntentPartition_UpdatesExistingEntryByKey(t *testing.T) {
	t.Parallel()
	existing := meshstorv1.MeshStorVolumePartition{
		NodeID:            testNodeA,
		NVMEoFNamespaceID: 1,
		State:             k8s.StateRequested,
	}
	vol := makeVolume(existing)
	cli := newFakeClientWithVolume(t, vol)

	partition := meshstorv1.MeshStorVolumePartition{
		NodeID:            testNodeA,
		NVMEoFNamespaceID: 1,
		PartitionUUID:     "uuid-1",
		State:             k8s.StateCreated,
		Size:              *resource.NewQuantity(2048, resource.BinarySI),
	}
	err := cli.ApplyVolumeIntentPartition(context.Background(), testVolumeName, partition)
	require.NoError(t, err)

	got := getVolume(t, cli)
	require.Len(t, got.Status.Partitions, 1, "Apply should merge by key, not append")
	assert.Equal(t, k8s.StateCreated, got.Status.Partitions[0].State)
	assert.Equal(t, "uuid-1", got.Status.Partitions[0].PartitionUUID)
	assert.Equal(t, int64(2048), got.Status.Partitions[0].Size.Value())
}

// NOTE: sibling preservation across separate Apply calls is a property of the
// apiserver's list-map merge, not of our client. The controller-runtime fake
// client uses a deduced type converter that doesn't know about our CRD's
// +listType=map markers, so it replaces the whole list on Apply. Coverage for
// sibling preservation lives in the envtest suite (internal/k8s/ssa_test.go).

func TestApplyVolumeObservedPartitions_WritesSentBody(t *testing.T) {
	t.Parallel()
	vol := makeVolume()
	cli := newFakeClientWithVolume(t, vol)

	observed := []meshstorv1.MeshStorVolumePartition{
		{NodeID: testNodeA, NVMEoFNamespaceID: 1, State: k8s.StateSyncing},
	}
	err := cli.ApplyVolumeObservedPartitions(context.Background(), testVolumeName, observed)
	require.NoError(t, err)

	got := getVolume(t, cli)
	require.Len(t, got.Status.Partitions, 1)
	assert.Equal(t, testNodeA, got.Status.Partitions[0].NodeID)
	assert.Equal(t, uint32(1), got.Status.Partitions[0].NVMEoFNamespaceID)
	assert.Equal(t, k8s.StateSyncing, got.Status.Partitions[0].State)
	assert.NotNil(t, got.Status.Partitions[0].UpdatedAt)
}

func TestUpdateVolumeMDStats_PatchesStatsAndPhase(t *testing.T) {
	t.Parallel()
	vol := makeVolume()
	vol.Status.Phase = k8s.PhaseSyncing
	cli := newFakeClientWithVolume(t, vol)

	mdStat := &procfs.MDStat{
		ActivityState:   "active",
		DisksTotal:      4,
		DisksActive:     3,
		DisksFailed:     1,
		DisksDown:       0,
		BlocksSyncedPct: 42.0,
	}
	err := cli.UpdateVolumeMDStats(context.Background(), testVolumeName, mdStat, k8s.PhaseSyncing)
	require.NoError(t, err)

	got := getVolume(t, cli)
	assert.Equal(t, "active", got.Status.MDState)
	assert.Equal(t, int64(4), got.Status.TotalDevices)
	assert.Equal(t, int64(3), got.Status.ActiveDevices)
	assert.Equal(t, "42%", got.Status.SyncPercentage)
	assert.Equal(t, k8s.PhaseSyncing, got.Status.Phase)
	assert.Equal(t, "3/4", got.Status.Ready)
	assert.Equal(t, int64(1), got.Status.Degraded)
}

func TestUpdateVolumeMDStats_ClearsCountersOnRecovery(t *testing.T) {
	t.Parallel()
	vol := makeVolume()
	vol.Status.FailedDevices = 1
	vol.Status.DownDevices = 1
	vol.Status.ActiveDevices = 1
	vol.Status.TotalDevices = 2
	vol.Status.MDState = "active"
	vol.Status.SyncPercentage = "50%"
	vol.Status.Ready = "1/2"
	vol.Status.Degraded = 2
	cli := newFakeClientWithVolume(t, vol)

	healthy := &procfs.MDStat{
		ActivityState:   "active",
		DisksTotal:      2,
		DisksActive:     2,
		DisksFailed:     0,
		DisksDown:       0,
		BlocksSyncedPct: 100.0,
	}
	err := cli.UpdateVolumeMDStats(context.Background(), testVolumeName, healthy, k8s.PhaseSynced)
	require.NoError(t, err)

	got := getVolume(t, cli)
	assert.Equal(t, int64(0), got.Status.FailedDevices)
	assert.Equal(t, int64(0), got.Status.DownDevices)
	assert.Equal(t, int64(2), got.Status.ActiveDevices)
	assert.Equal(t, int64(2), got.Status.TotalDevices)
	assert.Equal(t, "100%", got.Status.SyncPercentage)
	assert.Equal(t, k8s.PhaseSynced, got.Status.Phase)
	assert.Equal(t, "2/2", got.Status.Ready)
	assert.Equal(t, int64(0), got.Status.Degraded)
}

func TestUpdateVolumeMDStats_NilStatIsNoop(t *testing.T) {
	t.Parallel()
	vol := makeVolume()
	cli := newFakeClientWithVolume(t, vol)

	err := cli.UpdateVolumeMDStats(context.Background(), testVolumeName, nil, "")
	require.NoError(t, err)
}

func TestUpdateVolumeMDStats_PatchesReadyAndDegraded(t *testing.T) {
	t.Parallel()
	vol := makeVolume()
	cli := newFakeClientWithVolume(t, vol)

	mdStat := &procfs.MDStat{
		ActivityState:   "active",
		DisksTotal:      2,
		DisksActive:     1,
		DisksFailed:     0,
		DisksDown:       1,
		BlocksSyncedPct: 0.0,
	}
	err := cli.UpdateVolumeMDStats(context.Background(), testVolumeName, mdStat, k8s.PhaseSyncing)
	require.NoError(t, err)

	got := getVolume(t, cli)
	assert.Equal(t, "1/2", got.Status.Ready)
	assert.Equal(t, int64(1), got.Status.Degraded)
}

func TestUpdateVolumeCapacity_PatchesSpecAndPhase(t *testing.T) {
	t.Parallel()
	vol := makeVolume()
	vol.Spec.Capacity = *resource.NewQuantity(1<<30, resource.BinarySI)
	cli := newFakeClientWithVolume(t, vol)

	err := cli.UpdateVolumeCapacity(context.Background(), vol, 2<<30)
	require.NoError(t, err)

	got := getVolume(t, cli)
	assert.Equal(t, int64(2<<30), got.Spec.Capacity.Value())
	assert.Equal(t, k8s.PhaseExpanding, got.Status.Phase)
}

func TestApplyVolumeObservedPartitions_EmptyIsNoop(t *testing.T) {
	t.Parallel()
	vol := makeVolume(meshstorv1.MeshStorVolumePartition{
		NodeID: testNodeA, NVMEoFNamespaceID: 1, State: k8s.StateCreated,
	})
	cli := newFakeClientWithVolume(t, vol)

	err := cli.ApplyVolumeObservedPartitions(context.Background(), testVolumeName, nil)
	require.NoError(t, err)

	got := getVolume(t, cli)
	assert.Equal(t, k8s.StateCreated, got.Status.Partitions[0].State)
}

func TestUpdateVolumeLocalPartition_UpsertsByUUID(t *testing.T) {
	t.Parallel()
	vol := makeVolume(meshstorv1.MeshStorVolumePartition{
		NodeID: testNodeA, NVMEoFNamespaceID: 1, PartitionUUID: "", State: k8s.StateRequested,
	})
	cli := newFakeClientWithVolume(t, vol)

	updated, err := cli.UpdateVolumeLocalPartition(context.Background(), vol, testNodeA, "u-new", k8s.StateCreated, 2048)
	require.NoError(t, err)
	require.NotNil(t, updated)

	got := getVolume(t, cli)
	require.Len(t, got.Status.Partitions, 1)
	assert.Equal(t, "u-new", got.Status.Partitions[0].PartitionUUID)
	assert.Equal(t, k8s.StateCreated, got.Status.Partitions[0].State)
	assert.Equal(t, int64(2048), got.Status.Partitions[0].Size.Value())
	assert.Equal(t, uint32(1), got.Status.Partitions[0].NVMEoFNamespaceID)
}

func TestUpdateVolumeLocalPartition_AllocatesNewNSIDForBrandNewNode(t *testing.T) {
	t.Parallel()
	vol := makeVolume()
	vol.Spec.NVMEoFNamespaceIDs = []uint32{1, 2}
	cli := newFakeClientWithVolume(t, vol)

	_, err := cli.UpdateVolumeLocalPartition(context.Background(), vol, testNodeA, "u-1", k8s.StateCreated, 1024)
	require.NoError(t, err)

	got := getVolume(t, cli)
	require.Len(t, got.Status.Partitions, 1)
	assert.Equal(t, "u-1", got.Status.Partitions[0].PartitionUUID)
	assert.Contains(t, []uint32{1, 2}, got.Status.Partitions[0].NVMEoFNamespaceID)
}

func TestUpdateVolumeLocalPartition_StampsOnlyAStateChange(t *testing.T) {
	t.Parallel()
	creatingSince := metav1.NewTime(time.Now().Add(-5 * time.Minute).Truncate(time.Second))
	vol := makeVolume(meshstorv1.MeshStorVolumePartition{
		NodeID: testNodeA, NVMEoFNamespaceID: 1, PartitionUUID: "u-1", State: k8s.StateCreating, UpdatedAt: &creatingSince,
	})
	cli := newFakeClientWithVolume(t, vol)

	_, err := cli.UpdateVolumeLocalPartition(context.Background(), vol, testNodeA, "u-1", k8s.StateCreating, 2048)
	require.NoError(t, err)

	got := getVolume(t, cli)
	require.Len(t, got.Status.Partitions, 1)
	assert.Equal(t, int64(2048), got.Status.Partitions[0].Size.Value())
	assert.True(t, got.Status.Partitions[0].UpdatedAt.Equal(&creatingSince), "a re-registration in the same state must keep the stamp")

	_, err = cli.UpdateVolumeLocalPartition(context.Background(), vol, testNodeA, "u-1", k8s.StateCreated, 2048)
	require.NoError(t, err)

	got = getVolume(t, cli)
	require.Len(t, got.Status.Partitions, 1)
	assert.Equal(t, k8s.StateCreated, got.Status.Partitions[0].State)
	assert.True(t, got.Status.Partitions[0].UpdatedAt.After(creatingSince.Time), "a state change must stamp now")
}

func TestUpdatePartitionSize_PatchesOnlyTarget(t *testing.T) {
	t.Parallel()
	existing := []meshstorv1.MeshStorVolumePartition{
		{NodeID: testNodeA, NVMEoFNamespaceID: 1, PartitionUUID: "u-1", State: k8s.StateSynced, Size: *resource.NewQuantity(1024, resource.BinarySI)},
		{NodeID: "node-b", NVMEoFNamespaceID: 2, PartitionUUID: "u-2", State: k8s.StateSynced, Size: *resource.NewQuantity(1024, resource.BinarySI)},
	}
	vol := makeVolume(existing...)
	cli := newFakeClientWithVolume(t, vol)

	err := cli.UpdatePartitionSize(context.Background(), vol, "u-1", 4096)
	require.NoError(t, err)

	got := getVolume(t, cli)
	sizeByUUID := map[string]int64{}
	stateByUUID := map[string]string{}
	for _, p := range got.Status.Partitions {
		sizeByUUID[p.PartitionUUID] = p.Size.Value()
		stateByUUID[p.PartitionUUID] = p.State
	}
	assert.Equal(t, int64(4096), sizeByUUID["u-1"])
	assert.Equal(t, k8s.StateSynced, stateByUUID["u-1"], "state unchanged")
	// NOTE: sibling preservation via separate Apply calls depends on
	// apiserver list-map merge semantics; verified in envtest (ssa_test.go).
}

func TestRequestVolumePartitionStateUpdate_PatchesOnlyTargetPartition(t *testing.T) {
	t.Parallel()
	existing := []meshstorv1.MeshStorVolumePartition{
		{NodeID: testNodeA, NVMEoFNamespaceID: 1, PartitionUUID: "u-1", State: k8s.StateSynced, Size: *resource.NewQuantity(1024, resource.BinarySI)},
		{NodeID: "node-b", NVMEoFNamespaceID: 2, PartitionUUID: "u-2", State: k8s.StateSynced, Size: *resource.NewQuantity(1024, resource.BinarySI)},
	}
	vol := makeVolume(existing...)
	cli := newFakeClientWithVolume(t, vol)

	err := cli.RequestVolumePartitionStateUpdate(context.Background(), vol, "u-1", k8s.StateDeleting)
	require.NoError(t, err)

	got := getVolume(t, cli)
	stateByUUID := map[string]string{}
	sizeByUUID := map[string]int64{}
	for _, p := range got.Status.Partitions {
		stateByUUID[p.PartitionUUID] = p.State
		sizeByUUID[p.PartitionUUID] = p.Size.Value()
	}
	assert.Equal(t, k8s.StateDeleting, stateByUUID["u-1"])
	assert.Equal(t, int64(1024), sizeByUUID["u-1"], "SizeBytes must be preserved")
	// NOTE: sibling preservation across separate Apply calls depends on
	// apiserver list-map merge semantics. The fake client uses a deduced
	// type converter that doesn't honor our +listType=map markers and
	// replaces the whole list on Apply. Sibling coverage lives in the
	// envtest suite (internal/k8s/ssa_test.go).
}

func TestRequestVolumePartitionStateUpdate_UnknownUUIDIsNoop(t *testing.T) {
	t.Parallel()
	vol := makeVolume(meshstorv1.MeshStorVolumePartition{
		NodeID: testNodeA, NVMEoFNamespaceID: 1, PartitionUUID: "u-1", State: k8s.StateSynced,
	})
	cli := newFakeClientWithVolume(t, vol)

	err := cli.RequestVolumePartitionStateUpdate(context.Background(), vol, "u-absent", k8s.StateDeleting)
	require.NoError(t, err)

	got := getVolume(t, cli)
	assert.Equal(t, k8s.StateSynced, got.Status.Partitions[0].State)
}

func TestRequestVolumePartitions_AppliesLocalAndRequested(t *testing.T) {
	t.Parallel()
	vol := makeVolume()
	vol.Spec.ReplicaCount = 2
	vol.Spec.StripeWidth = 1
	vol.Spec.NVMEoFNamespaceIDs = []uint32{1, 2}
	cli := newFakeClientWithVolume(t, vol)

	locals := []blkid.DeviceInfo{
		{PartitionUUID: "u-local", Size: 4096},
	}
	count, err := cli.RequestVolumePartitions(
		context.Background(),
		vol,
		testNodeA,
		[]string{testNodeA, "node-b"},
		locals,
		2, 1,
	)
	require.NoError(t, err)
	assert.Equal(t, 1, count, "one partition requested on node-b")

	got := getVolume(t, cli)
	assert.Equal(t, k8s.PhaseRequested, got.Status.Phase)
}

// TestRequestVolumePartitions_KeepsExpandingPhase: a pod that lands on a node
// without local partitions mid-resize stages through RequestVolumePartitions.
// Writing Requested over PhaseExpanding made NodeExpandVolume report the new
// capacity with md and XFS never grown (seen live: PVC 2Gi, filesystem 1Gi).
func TestRequestVolumePartitions_KeepsExpandingPhase(t *testing.T) {
	t.Parallel()
	vol := makeVolume()
	vol.Status.Phase = k8s.PhaseExpanding
	cli := newFakeClientWithVolume(t, vol)

	_, err := cli.RequestVolumePartitions(context.Background(), vol, testNodeA, []string{testNodeA, "node-b"}, nil, 2, 1)
	require.NoError(t, err)

	got := getVolume(t, cli)
	assert.Equal(t, k8s.PhaseExpanding, got.Status.Phase, "a stage during a resize must not erase PhaseExpanding")
}

// TestRequestVolumePartitions_PreservesExistingLocalPartitionState pins the
// re-stage clobber found in a live reproduction. Every
// NodeStageVolume rebuilds the staging node's CR entries from the on-disk
// partitions; stamping StateCreated on an entry that already exists force-owns
// .state and destroys what it held. Losing StateReplacing is the worst case: it
// makes findReplacingPartition blind, so completeReplaceMember never writes
// StateDeleting, and it drops the member out of ReplacedPartitionStates, so
// ProcessMDDevice's generic faulty-member removal no longer skips it and evicts
// it from the array with no CR write at all. The entry is then an array-absent
// StateCreated orphan, which no reaper can see.
//
//nolint:paralleltest // gomonkey is process-global
func TestRequestVolumePartitions_PreservesExistingLocalPartitionState(t *testing.T) {
	//nolint:paralleltest // gomonkey is process-global
	for _, priorState := range []string{k8s.StateReplacing, k8s.StateSynced, k8s.StateMissing} {
		t.Run(priorState, func(t *testing.T) {
			vol := makeVolume(
				meshstorv1.MeshStorVolumePartition{
					NodeID: "node-b", NVMEoFNamespaceID: 2, PartitionUUID: "u-remote", State: k8s.StateSynced,
				},
				meshstorv1.MeshStorVolumePartition{
					NodeID: testNodeA, NVMEoFNamespaceID: 1, PartitionUUID: "u-local", State: priorState,
				},
			)
			cli := newFakeClientWithVolume(t, vol)

			appliedState := make(map[string]string)
			patches := gomonkey.ApplyMethodFunc(cli, "ApplyVolumeIntentPartition",
				func(_ context.Context, _ string, partition meshstorv1.MeshStorVolumePartition) error {
					appliedState[partition.PartitionUUID] = partition.State

					return nil
				})
			t.Cleanup(patches.Reset)

			_, err := cli.RequestVolumePartitions(
				context.Background(),
				vol,
				testNodeA,
				[]string{testNodeA, "node-b"},
				[]blkid.DeviceInfo{{PartitionUUID: "u-local", Size: 4096}},
				2, 1,
			)
			require.NoError(t, err)

			assert.Equal(t, priorState, appliedState["u-local"],
				"a re-stage must carry an existing local partition's state forward, not restate it as Created")
		})
	}
}

// TestRequestVolumePartitions_NewLocalPartitionIsCreated is the companion that
// must keep passing: a local partition with no CR entry yet is genuinely new and
// still enters as StateCreated.
//
//nolint:paralleltest // gomonkey is process-global
func TestRequestVolumePartitions_NewLocalPartitionIsCreated(t *testing.T) {
	vol := makeVolume(meshstorv1.MeshStorVolumePartition{
		NodeID: "node-b", NVMEoFNamespaceID: 2, PartitionUUID: "u-remote", State: k8s.StateSynced,
	})
	cli := newFakeClientWithVolume(t, vol)

	appliedState := make(map[string]string)
	patches := gomonkey.ApplyMethodFunc(cli, "ApplyVolumeIntentPartition",
		func(_ context.Context, _ string, partition meshstorv1.MeshStorVolumePartition) error {
			appliedState[partition.PartitionUUID] = partition.State

			return nil
		})
	t.Cleanup(patches.Reset)

	_, err := cli.RequestVolumePartitions(
		context.Background(),
		vol,
		testNodeA,
		[]string{testNodeA, "node-b"},
		[]blkid.DeviceInfo{{PartitionUUID: "u-fresh", Size: 4096}},
		2, 1,
	)
	require.NoError(t, err)

	assert.Equal(t, k8s.StateCreated, appliedState["u-fresh"])
}

// requestLocalPartitionState runs RequestVolumePartitions for testNodeA with one
// local partition and returns the state it applied to that partition's entry.
func requestLocalPartitionState(t *testing.T, vol *meshstorv1.MeshStorVolume, localPartition blkid.DeviceInfo) string {
	t.Helper()
	cli := newFakeClientWithVolume(t, vol)

	appliedState := make(map[string]string)
	patches := gomonkey.ApplyMethodFunc(cli, "ApplyVolumeIntentPartition",
		func(_ context.Context, _ string, partition meshstorv1.MeshStorVolumePartition) error {
			appliedState[partition.PartitionUUID] = partition.State

			return nil
		})
	t.Cleanup(patches.Reset)

	_, err := cli.RequestVolumePartitions(
		context.Background(),
		vol,
		testNodeA,
		[]string{testNodeA, "node-b"},
		[]blkid.DeviceInfo{localPartition},
		2, 1,
	)
	require.NoError(t, err)

	return appliedState[localPartition.PartitionUUID]
}

// TestRequestVolumePartitions_RecordsCreatingLocalPartition pins the delete
// leak the Creating state closes: the owner must record a partition that is
// still being zeroed WITH its UUID before NodeStage can return, or a PVC deleted
// meanwhile finds no slot to mark Deleting and the partition is orphaned.
//
//nolint:paralleltest // gomonkey is process-global
func TestRequestVolumePartitions_RecordsCreatingLocalPartition(t *testing.T) {
	vol := makeVolume(meshstorv1.MeshStorVolumePartition{
		NodeID: "node-b", NVMEoFNamespaceID: 2, PartitionUUID: "u-remote", State: k8s.StateSynced,
	})

	state := requestLocalPartitionState(t, vol, blkid.DeviceInfo{PartitionUUID: "u-local", Size: 4096, PartitionType: blkid.CreatingPartitionType})

	assert.Equal(t, k8s.StateCreating, state, "a partition the media marks CREATING must be recorded as Creating, not Created")
}

// TestRequestVolumePartitions_PromotesPriorCreatingWhenReady: Creating is the
// one prior state a re-stage does not carry forward, because the media is the
// truth for "zeroed"; once it reads Linux RAID the slot becomes Created.
//
//nolint:paralleltest // gomonkey is process-global
func TestRequestVolumePartitions_PromotesPriorCreatingWhenReady(t *testing.T) {
	vol := makeVolume(
		meshstorv1.MeshStorVolumePartition{
			NodeID: "node-b", NVMEoFNamespaceID: 2, PartitionUUID: "u-remote", State: k8s.StateSynced,
		},
		meshstorv1.MeshStorVolumePartition{
			NodeID: testNodeA, NVMEoFNamespaceID: 1, PartitionUUID: "u-local", State: k8s.StateCreating,
		},
	)

	state := requestLocalPartitionState(t, vol, blkid.DeviceInfo{PartitionUUID: "u-local", Size: 4096, PartitionType: linuxRAIDPartitionType})

	assert.Equal(t, k8s.StateCreated, state, "a zeroed partition must leave Creating")
}

// TestRequestVolumePartitions_KeepsPriorCreatingUntilMediaReadsReady: a
// Creating slot leaves Creating only on a positive ready read. An unknown
// type (blkid failed) must not promote it, because Created is exportable and
// the partition may still be half zeroed.
//
//nolint:paralleltest // gomonkey is process-global
func TestRequestVolumePartitions_KeepsPriorCreatingUntilMediaReadsReady(t *testing.T) {
	//nolint:paralleltest // gomonkey is process-global
	for name, partitionType := range map[string]string{"unknown_type": "", "creating": blkid.CreatingPartitionType} {
		t.Run(name, func(t *testing.T) {
			vol := makeVolume(
				meshstorv1.MeshStorVolumePartition{
					NodeID: "node-b", NVMEoFNamespaceID: 2, PartitionUUID: "u-remote", State: k8s.StateSynced,
				},
				meshstorv1.MeshStorVolumePartition{
					NodeID: testNodeA, NVMEoFNamespaceID: 1, PartitionUUID: "u-local", State: k8s.StateCreating,
				},
			)

			state := requestLocalPartitionState(t, vol, blkid.DeviceInfo{PartitionUUID: "u-local", Size: 4096, PartitionType: partitionType})

			assert.Equal(t, k8s.StateCreating, state, "a Creating slot must stay Creating until the media positively reads ready")
		})
	}
}

// TestRequestVolumePartitions_KeepsPriorMountedStateOverCreatingMedia: a slot
// already in a mounted state may hold live data (a partition an older driver
// adopted), so its media type never demotes it to Creating; that would drop it
// out of the exportable states and cut redundancy.
//
//nolint:paralleltest // gomonkey is process-global
func TestRequestVolumePartitions_KeepsPriorMountedStateOverCreatingMedia(t *testing.T) {
	vol := makeVolume(
		meshstorv1.MeshStorVolumePartition{
			NodeID: "node-b", NVMEoFNamespaceID: 2, PartitionUUID: "u-remote", State: k8s.StateSynced,
		},
		meshstorv1.MeshStorVolumePartition{
			NodeID: testNodeA, NVMEoFNamespaceID: 1, PartitionUUID: "u-local", State: k8s.StateSynced,
		},
	)

	state := requestLocalPartitionState(t, vol, blkid.DeviceInfo{PartitionUUID: "u-local", Size: 4096, PartitionType: blkid.CreatingPartitionType})

	assert.Equal(t, k8s.StateSynced, state, "a mounted slot must keep its state whatever the media type reads")
}

func TestRequestVolumePartitions_NotEnoughNodesReturnsError(t *testing.T) {
	t.Parallel()
	vol := makeVolume()
	vol.Spec.ReplicaCount = 3
	vol.Spec.StripeWidth = 1
	vol.Spec.NVMEoFNamespaceIDs = []uint32{1, 2, 3}
	cli := newFakeClientWithVolume(t, vol)

	_, err := cli.RequestVolumePartitions(
		context.Background(),
		vol,
		testNodeA,
		[]string{testNodeA},
		nil,
		3, 1,
	)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not enough nodes")
}

// TestRequestVolumePartitions_ShortfallRecordsOnlyTheLocalEntries pins that a
// shortfall with no local partition applies nothing and writes no request.
func TestRequestVolumePartitions_ShortfallRecordsOnlyTheLocalEntries(t *testing.T) {
	t.Parallel()
	const nodeBUUID = "77777701-bbbb-44a4-9b2a-07d927c803a7"
	nodeBEntry := meshstorv1.MeshStorVolumePartition{
		NodeID: "node-b", NVMEoFNamespaceID: 1, PartitionUUID: nodeBUUID, State: k8s.StateSynced,
		Size: *resource.NewQuantity(1<<30, resource.BinarySI),
	}
	vol := makeVolume(nodeBEntry)
	vol.Spec.ReplicaCount = 3
	vol.Spec.StripeWidth = 1
	vol.Spec.NVMEoFNamespaceIDs = []uint32{1, 2}
	cli := newFakeClientWithVolume(t, vol)

	count, err := cli.RequestVolumePartitions(context.Background(), vol, testNodeA, nil, nil, 3, 1)
	require.ErrorIs(t, err, k8s.ErrNotEnoughNodesToRequestPartitions)
	assert.Zero(t, count)

	stored := getVolume(t, cli).Status.Partitions
	require.Len(t, stored, 1)
	assert.Equal(t, "node-b", stored[0].NodeID)
	assert.Equal(t, nodeBUUID, stored[0].PartitionUUID)
	assert.Equal(t, k8s.StateSynced, stored[0].State)
}

// TestRequestVolumePartitions_MisalignedPlanRequestsWholeCopies pins that the
// last picked node gets a whole copy (stripeWidth entries) even when the plan
// has fewer slots left, so no node ends up holding a partial copy.
//
//nolint:paralleltest // gomonkey is process-global
func TestRequestVolumePartitions_MisalignedPlanRequestsWholeCopies(t *testing.T) {
	vol := makeVolume()
	vol.Spec.ReplicaCount = 2
	vol.Spec.StripeWidth = 2
	vol.Spec.NVMEoFNamespaceIDs = []uint32{1, 2, 3, 4}
	cli := newFakeClientWithVolume(t, vol)

	requested := make(map[string]int)
	patches := gomonkey.ApplyMethodFunc(cli, "ApplyVolumeIntentPartition",
		func(_ context.Context, _ string, partition meshstorv1.MeshStorVolumePartition) error {
			if partition.State == k8s.StateRequested {
				requested[partition.NodeID]++
			}

			return nil
		})
	t.Cleanup(patches.Reset)

	count, err := cli.RequestVolumePartitions(
		context.Background(),
		vol,
		testNodeA,
		[]string{"node-b", "node-c"},
		[]blkid.DeviceInfo{{PartitionUUID: "u-local-1", Size: 4096}},
		2, 2,
	)
	require.NoError(t, err)

	assert.Equal(t, map[string]int{"node-b": 2, "node-c": 2}, requested)
	assert.Equal(t, 4, count)
}

// TestRequestVolumePartitions_DeadNodeLeftoverRequestsWholeCopy pins that a
// replacement node picked for a dead node's leftover slot still gets a whole
// copy rather than the single missing slot.
//
//nolint:paralleltest // gomonkey is process-global
func TestRequestVolumePartitions_DeadNodeLeftoverRequestsWholeCopy(t *testing.T) {
	vol := makeVolume(
		meshstorv1.MeshStorVolumePartition{NodeID: testNodeA, NVMEoFNamespaceID: 1, PartitionUUID: "u-a1", State: k8s.StateSynced},
		meshstorv1.MeshStorVolumePartition{NodeID: testNodeA, NVMEoFNamespaceID: 2, PartitionUUID: "u-a2", State: k8s.StateSynced},
		meshstorv1.MeshStorVolumePartition{NodeID: "node-b", NVMEoFNamespaceID: 1, PartitionUUID: "u-b1", State: k8s.StateDeleting},
	)
	vol.Spec.ReplicaCount = 2
	vol.Spec.StripeWidth = 2
	vol.Spec.NVMEoFNamespaceIDs = []uint32{1, 2, 3, 4}
	cli := newFakeClientWithVolume(t, vol)

	requested := make(map[string]int)
	patches := gomonkey.ApplyMethodFunc(cli, "ApplyVolumeIntentPartition",
		func(_ context.Context, _ string, partition meshstorv1.MeshStorVolumePartition) error {
			if partition.State == k8s.StateRequested {
				requested[partition.NodeID]++
			}

			return nil
		})
	t.Cleanup(patches.Reset)

	count, err := cli.RequestVolumePartitions(
		context.Background(),
		vol,
		testNodeA,
		[]string{"node-c"},
		[]blkid.DeviceInfo{{PartitionUUID: "u-a1", Size: 4096}, {PartitionUUID: "u-a2", Size: 4096}},
		2, 2,
	)
	require.NoError(t, err)

	assert.Equal(t, map[string]int{"node-c": 2}, requested)
	assert.Equal(t, 2, count)
}

// TestUpdateVolumeNodeLabels_StripeWidth2 reproduces the striped-volume staging
// failure seen in the 2c2d-expand e2e run and pins the label-value format. At
// stripeWidth=2 a remote node holds two Requested partitions whose PartitionUUID
// is still empty. UpdateVolumeNodeLabels built the per-node label value by
// joining full UUIDs with ".." -> "" + ".." + "" = "..", which the apiserver
// rejects (a label value must start and end with an alphanumeric character). The
// whole CR update is then rejected, RequestVolumePartitions fails, and
// NodeStageVolume retries forever until the workload times out.
//
// The value now records the 4-char random XXXX fragment of each partition UUID
// (777777YY-XXXX-...), so the local node carries a compact "00e5..bf54" while the
// remote node -- whose partitions have no UUID yet -- carries a valid empty value
// with its label KEY still present (reconciler discovery keys off the key).
func TestUpdateVolumeNodeLabels_StripeWidth2(t *testing.T) {
	t.Parallel()
	vol := makeVolume(
		meshstorv1.MeshStorVolumePartition{NodeID: testNodeA, PartitionUUID: "77777701-00e5-4ae6-b0b2-3b7e1ddd7c36", NVMEoFNamespaceID: 1, State: k8s.StateCreated},
		meshstorv1.MeshStorVolumePartition{NodeID: testNodeA, PartitionUUID: "77777702-bf54-4ae6-b0b2-3b7e1ddd7c36", NVMEoFNamespaceID: 2, State: k8s.StateCreated},
		meshstorv1.MeshStorVolumePartition{NodeID: "node-b", PartitionUUID: "", NVMEoFNamespaceID: 1, State: k8s.StateRequested},
		meshstorv1.MeshStorVolumePartition{NodeID: "node-b", PartitionUUID: "", NVMEoFNamespaceID: 2, State: k8s.StateRequested},
	)
	vol.Spec.StripeWidth = 2
	vol.Status.NodeName = testNodeA
	cli := newFakeClientWithVolume(t, vol)

	err := cli.UpdateVolumeNodeLabels(context.Background(), vol)
	require.NoError(t, err)

	got := getVolume(t, cli)
	for key, value := range got.Labels {
		if !strings.HasPrefix(key, k8s.NodeLabelPrefix) {
			continue
		}
		errs := validation.IsValidLabelValue(value)
		assert.Empty(t, errs, "node label %q has invalid value %q: %v", key, value, errs)
	}

	localKey, err := k8s.GetNodeLabelFromName(testNodeA)
	require.NoError(t, err)
	assert.Equal(t, "00e5..bf54", got.Labels[localKey], "local node value records the 4-char XXXX fragments")

	remoteKey, err := k8s.GetNodeLabelFromName("node-b")
	require.NoError(t, err)
	value, ok := got.Labels[remoteKey]
	assert.True(t, ok, "remote node label key must be present for reconciler discovery")
	assert.Empty(t, value, "remote node has no partition UUID yet, so its value is empty")
}

// A status write lands between the label update's read and its update: the
// remote node carves its requested partition. The update must not fail the
// caller with a conflict, and the labels must come from the CR as it is after
// that write.
func TestUpdateVolumeNodeLabels_RetriesAWriteBetweenReadAndUpdate(t *testing.T) {
	t.Parallel()
	vol := makeVolume(
		meshstorv1.MeshStorVolumePartition{NodeID: testNodeA, PartitionUUID: "77777701-00e5-4ae6-b0b2-3b7e1ddd7c36", NVMEoFNamespaceID: 1, State: k8s.StateCreated},
		meshstorv1.MeshStorVolumePartition{NodeID: "node-b", NVMEoFNamespaceID: 2, State: k8s.StateRequested},
	)
	vol.Status.NodeName = testNodeA
	raced := false
	funcs := interceptor.Funcs{
		Update: func(ctx context.Context, inner client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			if !raced {
				raced = true
				carved := &meshstorv1.MeshStorVolume{}
				require.NoError(t, inner.Get(ctx, client.ObjectKey{Name: testVolumeName}, carved))
				carved.Status.Partitions[1].PartitionUUID = "77777701-c4f2-4ae6-b0b2-3b7e1ddd7c36"
				carved.Status.Partitions[1].State = k8s.StateCreated
				require.NoError(t, inner.Status().Update(ctx, carved))
			}

			return inner.Update(ctx, obj, opts...)
		},
	}
	cli := newFakeClientWithObjects(t, funcs, vol)

	err := cli.UpdateVolumeNodeLabels(context.Background(), vol)
	require.NoError(t, err)

	remoteKey, err := k8s.GetNodeLabelFromName("node-b")
	require.NoError(t, err)
	assert.Equal(t, "c4f2", getVolume(t, cli).Labels[remoteKey], "the labels are computed from the CR read after the write")
}

// The holding node of a record lists the volume even with no entry left:
// without its label it would never handle the record.
//
//nolint:paralleltest // envtest apiserver is shared per-process
func TestUpdateVolumeNodeLabels_NamesTheRecordNode(t *testing.T) {
	ctx := context.Background()
	cli := testenv.Start(t)
	meshstor := k8s.NewClient(cli)
	testenv.SeedVolume(t, cli, testVolumeName)
	seedEntries(t, meshstor, meshstorv1.MeshStorVolumePartition{
		NodeID: testNodeB, NVMEoFNamespaceID: 1, PartitionUUID: partitionUUID2, State: k8s.StateSynced,
	})
	seedRecords(t, cli, meshstorv1.MeshStorVolumePartition{NodeID: testNodeA, PartitionUUID: partitionUUID1})

	err := meshstor.UpdateVolumeNodeLabels(ctx, readVolume(t, cli))
	require.NoError(t, err)

	labels := readVolume(t, cli).Labels
	recordKey, err := k8s.GetNodeLabelFromName(testNodeA)
	require.NoError(t, err)
	value, found := labels[recordKey]
	require.True(t, found, "the record's node gets a label key")
	assert.Contains(t, value, volumeid.PartitionUUIDFragment(partitionUUID1))
	entryKey, err := k8s.GetNodeLabelFromName(testNodeB)
	require.NoError(t, err)
	assert.Equal(t, volumeid.PartitionUUIDFragment(partitionUUID2), labels[entryKey])
}

func TestFilterObservedPartitions_DropsReplacingAndDeleting(t *testing.T) {
	t.Parallel()
	observed := []meshstorv1.MeshStorVolumePartition{
		{NodeID: testNodeA, NVMEoFNamespaceID: 1, State: k8s.StateReplacing},
		{NodeID: "node-b", NVMEoFNamespaceID: 2, State: k8s.StateSynced},
		{NodeID: "node-c", NVMEoFNamespaceID: 3, State: k8s.StateDeleting},
		{NodeID: "node-d", NVMEoFNamespaceID: 4, State: k8s.StateSyncing},
		{NodeID: "node-e", NVMEoFNamespaceID: 5, State: k8s.StateWantReplacement},
	}
	filtered := k8s.FilterObservedPartitions(observed)
	require.Len(t, filtered, 2)
	nodes := []string{filtered[0].NodeID, filtered[1].NodeID}
	assert.Contains(t, nodes, "node-b")
	assert.Contains(t, nodes, "node-d")
	for _, p := range filtered {
		assert.NotEqual(t, k8s.StateWantReplacement, p.State, "WantReplacement must be filtered out")
	}
}

func TestRequestVolumeAllPartitionsDeletion_MarksAllPartitionsDeleting(t *testing.T) {
	t.Parallel()
	existing := []meshstorv1.MeshStorVolumePartition{
		{NodeID: testNodeA, NVMEoFNamespaceID: 1, PartitionUUID: "u-1", State: k8s.StateSynced},
		{NodeID: "node-b", NVMEoFNamespaceID: 2, PartitionUUID: "u-2", State: k8s.StateSyncing},
	}
	vol := makeVolume(existing...)
	cli := newFakeClientWithVolume(t, vol)

	err := cli.RequestVolumeAllPartitionsDeletion(context.Background(), vol)
	require.NoError(t, err)

	got := getVolume(t, cli)
	assert.Equal(t, k8s.PhaseDeleting, got.Status.Phase)
	for _, p := range got.Status.Partitions {
		assert.Equal(t, k8s.StateDeleting, p.State)
	}
}

func TestRequestVolumeAllPartitionsDeletion_StampsOnlyTheTransition(t *testing.T) {
	t.Parallel()
	fiveMinutesAgo := metav1.NewTime(time.Now().Add(-5 * time.Minute).Truncate(time.Second))
	existing := []meshstorv1.MeshStorVolumePartition{
		{NodeID: testNodeA, NVMEoFNamespaceID: 1, PartitionUUID: "u-1", State: k8s.StateDeleting, UpdatedAt: &fiveMinutesAgo},
		{NodeID: testNodeA, NVMEoFNamespaceID: 2, PartitionUUID: "u-2", State: k8s.StateDeleting},
		{NodeID: "node-b", NVMEoFNamespaceID: 1, PartitionUUID: "u-3", State: k8s.StateSynced, UpdatedAt: &fiveMinutesAgo},
	}
	vol := makeVolume(existing...)
	vol.Status.Phase = k8s.PhaseDeleting
	cli := newFakeClientWithVolume(t, vol)

	err := cli.RequestVolumeAllPartitionsDeletion(context.Background(), vol)
	require.NoError(t, err)

	got := getVolume(t, cli)
	stampByUUID := map[string]*metav1.Time{}
	for _, p := range got.Status.Partitions {
		assert.Equal(t, k8s.StateDeleting, p.State)
		stampByUUID[p.PartitionUUID] = p.UpdatedAt
	}
	require.Len(t, stampByUUID, 3)
	assert.True(t, stampByUUID["u-1"].Equal(&fiveMinutesAgo), "a DeleteVolume retry must keep the Deleting stamp")
	assert.NotNil(t, stampByUUID["u-2"], "a Deleting entry with no stamp must be stamped")
	assert.True(t, stampByUUID["u-3"].After(fiveMinutesAgo.Time), "an entry turning Deleting must be stamped now")
}

func TestClearVolumeNodeName_EmptiesNodeName(t *testing.T) {
	t.Parallel()
	vol := makeVolume()
	vol.Status.NodeName = testNodeA
	vol.Status.Phase = k8s.PhaseSynced

	cli := newFakeClientWithVolume(t, vol)

	err := cli.ClearVolumeNodeName(context.Background(), testVolumeName, testNodeA)
	require.NoError(t, err)

	got := getVolume(t, cli)
	assert.Empty(t, got.Status.NodeName)
	assert.Equal(t, k8s.PhaseSynced, got.Status.Phase)
}

// TestClearVolumeNodeName_DoesNotClobberConcurrentClaim is the regression test
// for the relocation wedge. When a workload migrates node-a -> node-b faster
// than node-a's NodeUnstageVolume completes, node-b's NodeStageVolume eagerly
// claims NodeName=node-b (csi_node.go:127) while node-a is still tearing down.
// node-a must only RELEASE ownership it still holds: clearing here would clobber
// node-b's claim and strand NodeName="", orphaning the volume so no node exports
// its partitions (reconciler.go:118) or drives the heal (reconciler.go:480/518),
// wedging a degraded array forever.
func TestClearVolumeNodeName_DoesNotClobberConcurrentClaim(t *testing.T) {
	t.Parallel()
	// Volume owned by node-a (the snapshot node-a read at NodeUnstage start).
	vol := makeVolume()
	vol.Status.NodeName = testNodeA
	vol.Status.Phase = k8s.PhaseSynced

	cli := newFakeClientWithVolume(t, vol)

	// node-b's NodeStageVolume eagerly claims ownership.
	require.NoError(t, cli.UpdateVolumeNodeName(context.Background(), testVolumeName, "node-b"))

	// node-a's NodeUnstageVolume tries to clear — but it no longer owns the volume.
	err := cli.ClearVolumeNodeName(context.Background(), testVolumeName, testNodeA)
	require.NoError(t, err)

	got := getVolume(t, cli)
	assert.Equal(t, "node-b", got.Status.NodeName,
		"node-a must not release ownership already reclaimed by node-b")
}

func TestCreateVolumeStoresSectorSize(t *testing.T) {
	t.Parallel()
	cli := newFakeClientWithVolume(t, nil)

	err := cli.CreateVolume(context.Background(), "pvc-ss", 1<<30, 2, 1, 900, 300, 360, "auto", "internal", 4096, true)
	require.NoError(t, err)

	vol, err := cli.GetVolume(context.Background(), "pvc-ss")
	require.NoError(t, err)
	assert.Equal(t, uint16(4096), vol.Spec.SectorSize)
}

func TestCreateVolumeStoresMemberRequestedTimeout(t *testing.T) {
	t.Parallel()
	cli := newFakeClientWithVolume(t, nil)

	err := cli.CreateVolume(context.Background(), "pvc-rt", 1<<30, 2, 1, 900, 450, 360, "auto", "internal", 4096, true)
	require.NoError(t, err)

	vol, err := cli.GetVolume(context.Background(), "pvc-rt")
	require.NoError(t, err)
	assert.Equal(t, 450, vol.Spec.MemberRequestedTimeout)
}

func TestCreateVolumeStoresOwnerNotReadyTimeout(t *testing.T) {
	t.Parallel()
	cli := newFakeClientWithVolume(t, nil)

	err := cli.CreateVolume(context.Background(), "pvc-nr", 1<<30, 2, 1, 900, 300, 90, "auto", "internal", 4096, true)
	require.NoError(t, err)

	vol, err := cli.GetVolume(context.Background(), "pvc-nr")
	require.NoError(t, err)
	assert.Equal(t, 90, vol.Spec.OwnerNotReadyTimeout)
}

// csi-provisioner sends up to 100 CreateVolume calls at once. Two msvols with
// one NSID collide on one nvmet namespace path when they share the exporting
// and the owner node, so a create inside another's List -> Create window must
// still see it.
func TestCreateVolume_ConcurrentCreatesGetDisjointNSIDs(t *testing.T) {
	t.Parallel()
	firstID, secondID := "pvc-00079", "pvc-00151"
	alone := make(map[string][]uint32)
	for _, volumeID := range []string{firstID, secondID} {
		cli := newFakeClientWithVolume(t, nil)
		require.NoError(t, cli.CreateVolume(context.Background(), volumeID, 1<<30, 1, 1, 900, 0, 0, "auto", "auto", 512, true))
		vol, err := cli.GetVolume(context.Background(), volumeID)
		require.NoError(t, err)
		alone[volumeID] = vol.Spec.NVMEoFNamespaceIDs
	}
	require.ElementsMatch(t, alone[firstID], alone[secondID], "created alone, the two names must hash to the same NSIDs")

	var cli *k8s.Client
	firstListed := false
	secondListed := make(chan struct{})
	secondErr := make(chan error, 1)
	funcs := interceptor.Funcs{
		List: func(ctx context.Context, inner client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			err := inner.List(ctx, list, opts...)
			if firstListed {
				close(secondListed)

				return err
			}
			firstListed = true
			go func() {
				secondErr <- cli.CreateVolume(ctx, secondID, 1<<30, 1, 1, 900, 0, 0, "auto", "auto", 512, true)
			}()
			// Unserialized, the second create lists here, before the first one creates.
			select {
			case <-secondListed:
			case <-time.After(500 * time.Millisecond):
			}

			return err
		},
	}
	cli = newFakeClientWithObjects(t, funcs)

	require.NoError(t, cli.CreateVolume(context.Background(), firstID, 1<<30, 1, 1, 900, 0, 0, "auto", "auto", 512, true))
	require.NoError(t, <-secondErr)
	first, err := cli.GetVolume(context.Background(), firstID)
	require.NoError(t, err)
	second, err := cli.GetVolume(context.Background(), secondID)
	require.NoError(t, err)
	for _, nsid := range first.Spec.NVMEoFNamespaceIDs {
		assert.NotContains(t, second.Spec.NVMEoFNamespaceIDs, nsid, "%s got %v and %s got %v",
			firstID, first.Spec.NVMEoFNamespaceIDs, secondID, second.Spec.NVMEoFNamespaceIDs)
	}
}

// A repeated create of an existing name fails and leaves the msvol's NSIDs as
// they were, so a provisioner retry never gets a second NSID set.
func TestCreateVolume_SameNameKeepsTheFirstNSIDs(t *testing.T) {
	t.Parallel()
	cli := newFakeClientWithVolume(t, nil)
	require.NoError(t, cli.CreateVolume(context.Background(), "pvc-again", 1<<30, 2, 2, 900, 0, 0, "auto", "auto", 512, true))
	first, err := cli.GetVolume(context.Background(), "pvc-again")
	require.NoError(t, err)

	err = cli.CreateVolume(context.Background(), "pvc-again", 1<<30, 2, 2, 900, 0, 0, "auto", "auto", 512, true)
	assert.True(t, apierrors.IsAlreadyExists(err), "got %v, want AlreadyExists", err)

	again, err := cli.GetVolume(context.Background(), "pvc-again")
	require.NoError(t, err)
	assert.Equal(t, first.Spec.NVMEoFNamespaceIDs, again.Spec.NVMEoFNamespaceIDs)
}

// TestNewVolumeStatusApplyObjSizeIsString pins the contract that the partition
// Size is emitted as a string in the unstructured apply payload. A resource.Quantity
// struct cannot live in an unstructured object: SetNestedSlice deep-copies via
// runtime.DeepCopyJSONValue, which panics on non-JSON-primitive types and never
// calls MarshalJSON. This test would panic (not just fail) on a regression.
func TestNewVolumeStatusApplyObjSizeIsString(t *testing.T) {
	t.Parallel()

	parts := []meshstorv1.MeshStorVolumePartition{
		{NodeID: testNodeA, NVMEoFNamespaceID: 1, Size: *resource.NewQuantity(6*1024*1024*1024, resource.BinarySI)},
	}
	obj := k8s.NewVolumeStatusApplyObj("vol-1", parts)

	items, found, err := unstructured.NestedSlice(obj.Object, "status", "partitions")
	require.NoError(t, err)
	require.True(t, found)
	require.Len(t, items, 1)

	entry, ok := items[0].(map[string]any)
	require.True(t, ok, "partition entry is %T, want map[string]any", items[0])

	size, ok := entry["size"].(string)
	require.True(t, ok, "size entry is %T, want string (unstructured rejects Quantity structs)", entry["size"])
	assert.Equal(t, "6Gi", size)
}

// TestNewVolumeStatusApplyObjSlot pins that Slot is emitted into the apply
// payload as an int64 only when the pointer is set, and omitted when nil. The
// guard is what keeps a nil-Slot (intent) partition from claiming .slot.
func TestNewVolumeStatusApplyObjSlot(t *testing.T) {
	t.Parallel()

	slotZero := 0
	parts := []meshstorv1.MeshStorVolumePartition{
		{NodeID: testNodeA, NVMEoFNamespaceID: 1, Slot: &slotZero},
		{NodeID: "node-b", NVMEoFNamespaceID: 2}, // Slot nil
	}
	obj := k8s.NewVolumeStatusApplyObj("vol-1", parts)

	items, found, err := unstructured.NestedSlice(obj.Object, "status", "partitions")
	require.NoError(t, err)
	require.True(t, found)
	require.Len(t, items, 2)

	withSlot, withSlotOK := items[0].(map[string]any)
	require.True(t, withSlotOK, "entry is %T, want map[string]any", items[0])
	slot, slotOK := withSlot["slot"].(int64)
	require.True(t, slotOK, "slot entry is %T, want int64 (slot 0 must not be omitted)", withSlot["slot"])
	assert.Equal(t, int64(0), slot)

	withoutSlot, withoutSlotOK := items[1].(map[string]any)
	require.True(t, withoutSlotOK, "entry is %T, want map[string]any", items[1])
	_, present := withoutSlot["slot"]
	assert.False(t, present, "nil Slot must not be serialized")
}

// The API server drops a field its CRD does not know, so this runs against a
// real one: a dropped true would mount the volume without the setting.
//
//nolint:paralleltest // the tests of this package share one apiserver
func TestCreateVolumeStoresStableWrites(t *testing.T) {
	cli := k8s.NewClient(testenv.Start(t))

	for volumeID, want := range map[string]bool{"pvc-sw-on": true, "pvc-sw-off": false} {
		require.NoError(t, cli.CreateVolume(context.Background(), volumeID, 1<<30, 2, 1, 900, 300, 360, "auto", "internal", 4096, want))
		volumeCR, err := cli.GetVolume(context.Background(), volumeID)
		require.NoError(t, err)
		assert.Equal(t, want, volumeCR.Spec.StableWrites, volumeID)
	}
}
