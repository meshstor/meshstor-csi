// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package k8s_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/k8s"
)

const (
	testEvictPodName    = "writer"
	testEvictPodUID     = "5f0c9f6e-1d7a-4b8e-9c55-2f6f2a1b0c11"
	testEvictTargetPath = "/var/lib/kubelet/pods/" + testEvictPodUID + "/volumes/kubernetes.io~csi/" + testEventVolumeID + "/mount"
)

// newEvictTestClient holds the objects and the volume's bound PV, and selects
// pods by node as the API server does.
//
//nolint:ireturn // the fake client is reachable only through its interface
func newEvictTestClient(t *testing.T, funcs interceptor.Funcs, objects ...client.Object) (*k8s.Client, client.Client) {
	t.Helper()
	nodeNameOf := func(object client.Object) []string {
		indexedPod, ok := object.(*corev1.Pod)
		if !ok {
			return nil
		}

		return []string{indexedPod.Spec.NodeName}
	}
	inner := fake.NewClientBuilder().WithScheme(newTestScheme(t)).WithObjects(newBoundPersistentVolume()).WithObjects(objects...).
		WithIndex(&corev1.Pod{}, "spec.nodeName", nodeNameOf).WithInterceptorFuncs(funcs).Build()

	return k8s.NewClient(inner), inner
}

func newEvictTestPod(owners ...metav1.OwnerReference) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: testEvictPodName, Namespace: testEventClaimNamespace, UID: testEvictPodUID, OwnerReferences: owners},
		Spec:       corev1.PodSpec{NodeName: testNodeA},
	}
}

// newManagedEvictTestPod is the test pod with a controller that replaces it.
func newManagedEvictTestPod() *corev1.Pod {
	controller := true

	return newEvictTestPod(metav1.OwnerReference{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: "writer", UID: "1", Controller: &controller})
}

// refuseEvictionAndDelete answers every eviction with evictionErr, and every
// delete with deleteErr when it is set.
func refuseEvictionAndDelete(evictionErr error, deleteErr error) interceptor.Funcs {
	return interceptor.Funcs{
		SubResourceCreate: func(context.Context, client.Client, string, client.Object, client.Object, ...client.SubResourceCreateOption) error {
			return evictionErr
		},
		Delete: func(ctx context.Context, inner client.WithWatch, object client.Object, opts ...client.DeleteOption) error {
			if deleteErr != nil {
				return deleteErr
			}

			return inner.Delete(ctx, object, opts...)
		},
	}
}

func evictTestPodExists(t *testing.T, inner client.Client) bool {
	t.Helper()
	err := inner.Get(t.Context(), client.ObjectKey{Namespace: testEventClaimNamespace, Name: testEvictPodName}, &corev1.Pod{})
	require.NoError(t, client.IgnoreNotFound(err))

	return err == nil
}

func listEvents(t *testing.T, inner client.Client) []corev1.Event {
	t.Helper()
	events := &corev1.EventList{}
	require.NoError(t, inner.List(t.Context(), events))

	return events.Items
}

// TestEvictPodByTargetPath_WarnsAboutAPodWithoutAController: such a pod stays,
// and only a human can remove it, so the pod and its claim say so. The
// reconcile pass asks every ten seconds; the warnings do not pile up, and they
// come back once the API server has expired them.
func TestEvictPodByTargetPath_WarnsAboutAPodWithoutAController(t *testing.T) {
	t.Parallel()
	cli, inner := newEvictTestClient(t, interceptor.Funcs{}, newEvictTestPod())
	pass := func() {
		podName, err := cli.EvictPodByTargetPath(t.Context(), testEvictTargetPath, testEventVolumeID, testNodeA, true)
		require.NoError(t, err)
		require.Equal(t, testEventClaimNamespace+"/"+testEvictPodName, podName)
	}

	pass()
	pass()

	events := listEvents(t, inner)
	involved := make([]corev1.ObjectReference, 0, len(events))
	for _, event := range events {
		involved = append(involved, event.InvolvedObject)
		assert.Equal(t, corev1.EventTypeWarning, event.Type)
		assert.Equal(t, "PodNotEvicted", event.Reason)
		assert.Equal(t, testNodeA, event.Source.Host)
		assert.Equal(t, "the volume no longer works in pod apps/writer on node node-a; delete the pod by hand and create it again", event.Message)
	}
	// kubectl describe selects events by kind, namespace, name and UID.
	assert.ElementsMatch(t, []corev1.ObjectReference{
		{APIVersion: "v1", Kind: "Pod", Namespace: testEventClaimNamespace, Name: testEvictPodName, UID: testEvictPodUID},
		{APIVersion: "v1", Kind: "PersistentVolumeClaim", Namespace: testEventClaimNamespace, Name: testEventClaimName, UID: testEventClaimUID},
	}, involved)
	require.NoError(t, inner.Get(t.Context(), client.ObjectKey{Namespace: testEventClaimNamespace, Name: testEvictPodName}, &corev1.Pod{}),
		"the pod must stay")

	require.NoError(t, inner.DeleteAllOf(t.Context(), &corev1.Event{}, client.InNamespace(testEventClaimNamespace)))
	pass()
	assert.Len(t, listEvents(t, inner), 2, "both warnings are posted again after they expired")
}

// TestEvictPodByTargetPath_TellsWhyThePodWent: an evicted pod is gone before
// anyone looks for the reason, so the volume's PVC names it. The reconcile pass
// finds the pod again while its containers stop, and tells it only once.
func TestEvictPodByTargetPath_TellsWhyThePodWent(t *testing.T) {
	t.Parallel()
	pod := newManagedEvictTestPod()
	pod.Finalizers = []string{"example.com/hold"}
	cli, inner := newEvictTestClient(t, interceptor.Funcs{}, pod)

	for range 2 {
		_, err := cli.EvictPodByTargetPath(t.Context(), testEvictTargetPath, testEventVolumeID, testNodeA, true)
		require.NoError(t, err)
	}

	events := listEvents(t, inner)
	require.Len(t, events, 1)
	assert.Equal(t, corev1.ObjectReference{
		APIVersion: "v1", Kind: "PersistentVolumeClaim", Namespace: testEventClaimNamespace, Name: testEventClaimName, UID: testEventClaimUID,
	}, events[0].InvolvedObject)
	assert.Equal(t, corev1.EventTypeWarning, events[0].Type)
	assert.Equal(t, "PodEvicted", events[0].Reason)
	assert.Equal(t, "the volume no longer works in pod apps/writer on node node-a, so the driver evicts the pod", events[0].Message)
}

// TestEvictPodByTargetPath_PostsNoWarning: no event is posted for a pod that is
// on its way out already, or for one whose volume has no MeshStorVolume left:
// there the pod's mount may be all that keeps the volume's data from being erased.
func TestEvictPodByTargetPath_PostsNoWarning(t *testing.T) {
	t.Parallel()
	terminating := newEvictTestPod()
	now := metav1.Now()
	terminating.DeletionTimestamp = &now
	terminating.Finalizers = []string{"example.com/hold"}
	cases := map[string]struct {
		pod      *corev1.Pod
		volumeID string
	}{
		"the pod is being deleted":                           {pod: terminating, volumeID: testEventVolumeID},
		"the MeshStorVolume is not there":                    {pod: newEvictTestPod()},
		"the MeshStorVolume is not there, with a controller": {pod: newManagedEvictTestPod()},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cli, inner := newEvictTestClient(t, interceptor.Funcs{}, tc.pod)

			_, err := cli.EvictPodByTargetPath(t.Context(), testEvictTargetPath, tc.volumeID, testNodeA, true)

			require.NoError(t, err)
			assert.Empty(t, listEvents(t, inner))
		})
	}
}

// TestEvictPodByTargetPath_AFailedWarningIsNotAnError: an event is best
// effort, so a refused one leaves the result of the call as it is.
func TestEvictPodByTargetPath_AFailedWarningIsNotAnError(t *testing.T) {
	t.Parallel()
	attempts := 0
	refuseCreate := interceptor.Funcs{
		Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error {
			attempts++

			return errEventTest
		},
	}
	cli, _ := newEvictTestClient(t, refuseCreate, newEvictTestPod())

	podName, err := cli.EvictPodByTargetPath(t.Context(), testEvictTargetPath, testEventVolumeID, testNodeA, true)

	require.NoError(t, err)
	assert.Equal(t, testEventClaimNamespace+"/"+testEvictPodName, podName)
	assert.Positive(t, attempts, "the warning was attempted")
}

// TestEvictPodByTargetPath_FailedEviction: a broken md array works again only
// after its pods are gone, so there a pod is deleted when its eviction fails,
// whatever the reason. Every other pod stays.
func TestEvictPodByTargetPath_FailedEviction(t *testing.T) {
	t.Parallel()
	noRoom := apierrors.NewTooManyRequests("Cannot evict pod as it would violate the pod's disruption budget.", 0)
	podGone := apierrors.NewNotFound(corev1.Resource("pods"), testEvictPodName)
	cases := map[string]struct {
		pod         *corev1.Pod
		volumeID    string
		mdBroken    bool
		evictionErr error
		deleteErr   error
		wantErr     error
		wantPod     bool
		wantEvents  int
	}{
		"a budget has no room": {
			pod: newManagedEvictTestPod(), volumeID: testEventVolumeID, mdBroken: true, evictionErr: noRoom, wantEvents: 1,
		},
		"two budgets select the pod": {
			pod: newManagedEvictTestPod(), volumeID: testEventVolumeID, mdBroken: true, evictionErr: apierrors.NewInternalError(errEventTest), wantEvents: 1,
		},
		"no answer in time": {
			pod: newManagedEvictTestPod(), volumeID: testEventVolumeID, mdBroken: true, evictionErr: context.DeadlineExceeded, wantEvents: 1,
		},
		"the pod is gone already": {
			pod: newManagedEvictTestPod(), volumeID: testEventVolumeID, mdBroken: true, evictionErr: podGone, deleteErr: podGone, wantPod: true, wantEvents: 1,
		},
		"the md array works, the owner cannot be read": {
			pod: newManagedEvictTestPod(), volumeID: testEventVolumeID, evictionErr: noRoom, wantErr: noRoom, wantPod: true, wantEvents: 1,
		},
		"the MeshStorVolume is not there": {
			pod: newManagedEvictTestPod(), mdBroken: true, evictionErr: noRoom, wantErr: noRoom, wantPod: true,
		},
		"the pod has no controller": {
			pod: newEvictTestPod(), volumeID: testEventVolumeID, mdBroken: true, evictionErr: noRoom, wantPod: true, wantEvents: 2,
		},
	}
	for name, testCase := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cli, inner := newEvictTestClient(t, refuseEvictionAndDelete(testCase.evictionErr, testCase.deleteErr), testCase.pod)

			podName, err := cli.EvictPodByTargetPath(t.Context(), testEvictTargetPath, testCase.volumeID, testNodeA, testCase.mdBroken)

			require.ErrorIs(t, err, testCase.wantErr)
			assert.Equal(t, testEventClaimNamespace+"/"+testEvictPodName, podName)
			assert.Equal(t, testCase.wantPod, evictTestPodExists(t, inner), "the pod is there")
			assert.Len(t, listEvents(t, inner), testCase.wantEvents)
		})
	}
}

// TestEvictPodByTargetPath_FailedEvictionAfterATakeover: once another node took
// the volume over, what the pod writes is lost although its md array works. So
// there the pod is deleted too, also after that node released the volume.
func TestEvictPodByTargetPath_FailedEvictionAfterATakeover(t *testing.T) {
	t.Parallel()
	noRoom := apierrors.NewTooManyRequests("Cannot evict pod as it would violate the pod's disruption budget.", 0)
	formattedAt := metav1.Now()
	cases := map[string]struct {
		pod         *corev1.Pod
		owner       string
		formattedAt *metav1.Time
		wantErr     error
		wantPod     bool
	}{
		"another node owns the volume":     {pod: newManagedEvictTestPod(), owner: testNodeB},
		"another node released the volume": {pod: newManagedEvictTestPod()},
		"this node owns the volume":        {pod: newManagedEvictTestPod(), owner: testNodeA, wantErr: noRoom, wantPod: true},
		"the volume lost its status":       {pod: newManagedEvictTestPod(), formattedAt: &formattedAt, wantErr: noRoom, wantPod: true},
		"the pod has no controller":        {pod: newEvictTestPod(), owner: testNodeB, wantPod: true},
	}
	for name, testCase := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			volumeCR := &meshstorv1.MeshStorVolume{
				ObjectMeta: metav1.ObjectMeta{Name: testEventVolumeID},
				Spec:       meshstorv1.MeshStorVolumeSpec{FormattedAt: testCase.formattedAt},
				Status:     meshstorv1.MeshStorVolumeStatus{NodeName: testCase.owner},
			}
			cli, inner := newEvictTestClient(t, refuseEvictionAndDelete(noRoom, nil), testCase.pod, volumeCR)

			_, err := cli.EvictPodByTargetPath(t.Context(), testEvictTargetPath, testEventVolumeID, testNodeA, false)

			require.ErrorIs(t, err, testCase.wantErr)
			assert.Equal(t, testCase.wantPod, evictTestPodExists(t, inner))
		})
	}
}

// TestEvictPodByTargetPath_ForbiddenDeleteNamesBothFailures: a node role
// without the right to delete pods leaves the pod, and the error says what
// refused the eviction and what refused the delete.
func TestEvictPodByTargetPath_ForbiddenDeleteNamesBothFailures(t *testing.T) {
	t.Parallel()
	noRoom := apierrors.NewTooManyRequests("Cannot evict pod as it would violate the pod's disruption budget.", 0)
	forbidden := apierrors.NewForbidden(corev1.Resource("pods"), testEvictPodName, errEventTest)
	cli, inner := newEvictTestClient(t, refuseEvictionAndDelete(noRoom, forbidden), newManagedEvictTestPod())

	_, err := cli.EvictPodByTargetPath(t.Context(), testEvictTargetPath, testEventVolumeID, testNodeA, true)

	require.ErrorIs(t, err, noRoom)
	require.ErrorIs(t, err, forbidden)
	assert.True(t, evictTestPodExists(t, inner), "the pod stays")
}
