// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package csidriver //nolint:testpackage // it tests internal functions

import (
	"context"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/prometheus/procfs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/mdraid"
	"github.com/meshstor/meshstor-csi/internal/volume"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

const (
	frozenTestVolumeID  = "pvc-frozen"
	frozenTestMDDevice  = "ms101"
	frozenTestClaim     = "data"
	frozenTestNamespace = "default"
)

// statsResult is what one NodeGetVolumeStats call left behind: the msvol and
// the PVC's events after it, its VolumeCondition, and how many times it read
// sync_action again straight from sysfs.
type statsResult struct {
	volumeCR  *meshstorv1.MeshStorVolume
	events    []corev1.Event
	condition *csi.VolumeCondition
	rereads   int
}

// statsWithMDArray runs NodeGetVolumeStats on the owner of a whole, mounted
// rc=2 sw=1 md array whose msvol reads crMDState, while lockedVolumeIDs hold
// the volume lock. The device scan reads sync_action as scanAction and every
// later sysfs read of it returns rereadAction.
func statsWithMDArray(t *testing.T, crMDState string, scanAction string, rereadAction string, lockedVolumeIDs ...string) statsResult {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, meshstorv1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	volumeCR := &meshstorv1.MeshStorVolume{
		ObjectMeta: metav1.ObjectMeta{Name: frozenTestVolumeID},
		Spec:       meshstorv1.MeshStorVolumeSpec{ReplicaCount: 2, StripeWidth: 1},
		Status:     meshstorv1.MeshStorVolumeStatus{Phase: k8s.PhaseSynced, NodeName: "test-node", MDState: crMDState},
	}
	persistentVolume := &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: frozenTestVolumeID},
		Spec: corev1.PersistentVolumeSpec{ClaimRef: &corev1.ObjectReference{
			Kind: "PersistentVolumeClaim", Namespace: frozenTestNamespace, Name: frozenTestClaim, UID: "claim-uid",
		}},
	}
	inner := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&meshstorv1.MeshStorVolume{}).
		WithObjects(volumeCR, persistentVolume).
		Build()
	node := &nodeServer{k8sClient: k8s.NewClient(inner), nodeID: "test-node"}
	for _, volumeID := range lockedVolumeIDs {
		require.NoError(t, node.volumeLock.Lock(volumeID))
	}

	rereads := 0
	patches := gomonkey.ApplyFunc(volume.FindMDDeviceByVolumeID, func(context.Context, string) (*blkid.DeviceInfo, error) {
		return &blkid.DeviceInfo{Name: frozenTestMDDevice, MDAction: scanAction}, nil
	})
	patches.ApplyFunc(volume.IsMountedDeviceAndPath, func(string, string) (bool, error) { return true, nil })
	patches.ApplyFunc(mdraid.GetMDStat, func(string) (*procfs.MDStat, error) {
		return &procfs.MDStat{Name: frozenTestMDDevice, ActivityState: "active", DisksActive: 2, DisksTotal: 2, BlocksSyncedPct: 100}, nil
	})
	patches.ApplyFunc(volume.GetVolumeUsage, func(string) ([]*csi.VolumeUsage, error) { return nil, nil })
	patches.ApplyFunc(blkid.GetMDDeviceAction, func(string) string {
		rereads++

		return rereadAction
	})
	patches.ApplyMethod(node.k8sClient, "UpdateVolumeNodeLabels", func(*k8s.Client, context.Context, *meshstorv1.MeshStorVolume) error { return nil })
	patches.ApplyMethod(node.k8sClient, "UpdateVolumePartitionStatesByMDName", func(*k8s.Client, context.Context, *meshstorv1.MeshStorVolume, string, string) error { return nil })
	t.Cleanup(patches.Reset)

	response, err := node.NodeGetVolumeStats(context.Background(), &csi.NodeGetVolumeStatsRequest{VolumeId: frozenTestVolumeID, VolumePath: "/var/lib/kubelet/pods/p/volumes/v/mount"})
	require.NoError(t, err)

	after := &meshstorv1.MeshStorVolume{}
	require.NoError(t, inner.Get(context.Background(), client.ObjectKey{Name: frozenTestVolumeID}, after))
	events := &corev1.EventList{}
	require.NoError(t, inner.List(context.Background(), events, client.InNamespace(frozenTestNamespace)))

	return statsResult{volumeCR: after, events: events.Items, condition: response.GetVolumeCondition(), rereads: rereads}
}

// An md array whose sync_action reads frozen while nothing holds the volume
// lock (a freeze no mdadm will lift: a killed mdadm left it) is shown in the
// msvol's mdState and posted once on the PVC as a Warning. The phase is left
// alone: the Phase writers key on Expanding and Replacing.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestNodeGetVolumeStatsShowsAFrozenMDArray(t *testing.T) {
	result := statsWithMDArray(t, "active", "frozen", "frozen")

	assert.Equal(t, "frozen", result.volumeCR.Status.MDState)
	assert.Equal(t, k8s.PhaseSynced, result.volumeCR.Status.Phase)
	assert.Equal(t, 1, result.rereads, "a first frozen read is confirmed by a read straight from sysfs")
	assert.True(t, result.condition.GetAbnormal())
	assert.Contains(t, result.condition.GetMessage(), "State: frozen")
	require.Len(t, result.events, 1)
	assert.Equal(t, corev1.EventTypeWarning, result.events[0].Type)
	assert.Equal(t, frozenTestClaim, result.events[0].InvolvedObject.Name)
	assert.Contains(t, result.events[0].Message, frozenTestMDDevice)
}

// A freeze that is gone when sysfs is read again ended after the device scan:
// nothing is shown.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestNodeGetVolumeStatsIgnoresAPassingFreeze(t *testing.T) {
	result := statsWithMDArray(t, "active", "frozen", "idle")

	assert.Equal(t, "active", result.volumeCR.Status.MDState)
	assert.Equal(t, 1, result.rereads)
	assert.False(t, result.condition.GetAbnormal())
	assert.Empty(t, result.events)
}

// A freeze while the volume lock is held is the normal freeze of the lock
// holder's add, --replace or --grow, however long a slow member stretches it:
// nothing is shown.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestNodeGetVolumeStatsIgnoresAFreezeUnderTheVolumeLock(t *testing.T) {
	result := statsWithMDArray(t, "active", "frozen", "frozen", frozenTestVolumeID)

	assert.Equal(t, "active", result.volumeCR.Status.MDState)
	assert.Equal(t, 1, result.rereads)
	assert.False(t, result.condition.GetAbnormal())
	assert.Empty(t, result.events)
}

// An msvol that already shows frozen stays frozen on one frozen read, even
// under the volume lock the reconcile pass takes briefly on every tick, with
// no second read and no second event.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestNodeGetVolumeStatsKeepsAFrozenMDArrayOnOneRead(t *testing.T) {
	result := statsWithMDArray(t, "frozen", "frozen", "frozen", frozenTestVolumeID)

	assert.Equal(t, "frozen", result.volumeCR.Status.MDState)
	assert.Equal(t, 0, result.rereads)
	assert.True(t, result.condition.GetAbnormal())
	assert.Empty(t, result.events)
}

// One read that is not frozen clears a frozen msvol: a freeze no mdadm lifts
// never flickers, so the md array was unfrozen.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestNodeGetVolumeStatsClearsAnUnfrozenMDArray(t *testing.T) {
	result := statsWithMDArray(t, "frozen", "idle", "idle")

	assert.Equal(t, "active", result.volumeCR.Status.MDState)
	assert.Equal(t, 0, result.rereads)
	assert.False(t, result.condition.GetAbnormal())
	assert.Empty(t, result.events)
}
