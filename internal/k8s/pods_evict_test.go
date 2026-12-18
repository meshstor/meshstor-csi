// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package k8s_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/meshstor/meshstor-csi/internal/k8s"
)

const (
	testEvictPodName    = "writer"
	testEvictPodUID     = "5f0c9f6e-1d7a-4b8e-9c55-2f6f2a1b0c11"
	testEvictTargetPath = "/var/lib/kubelet/pods/" + testEvictPodUID + "/volumes/kubernetes.io~csi/" + testEventVolumeID + "/mount"
)

// newEvictTestClient holds the pods and the volume's bound PV, and selects pods
// by node as the API server does.
//
//nolint:ireturn // the fake client is reachable only through its interface
func newEvictTestClient(t *testing.T, funcs interceptor.Funcs, pods ...client.Object) (*k8s.Client, client.Client) {
	t.Helper()
	nodeNameOf := func(object client.Object) []string {
		indexedPod, ok := object.(*corev1.Pod)
		if !ok {
			return nil
		}

		return []string{indexedPod.Spec.NodeName}
	}
	inner := fake.NewClientBuilder().WithScheme(newTestScheme(t)).WithObjects(newBoundPersistentVolume()).WithObjects(pods...).
		WithIndex(&corev1.Pod{}, "spec.nodeName", nodeNameOf).WithInterceptorFuncs(funcs).Build()

	return k8s.NewClient(inner), inner
}

func newEvictTestPod(owners ...metav1.OwnerReference) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: testEvictPodName, Namespace: testEventClaimNamespace, UID: testEvictPodUID, OwnerReferences: owners},
		Spec:       corev1.PodSpec{NodeName: testNodeA},
	}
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
		podName, err := cli.EvictPodByTargetPath(t.Context(), testEvictTargetPath, testEventVolumeID, testNodeA)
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

// TestEvictPodByTargetPath_PostsNoWarning: no event tells a human to delete a
// pod that the driver evicts, one that is on its way out already, or one whose
// volume has no MeshStorVolume left: there the pod's mount may be all that
// keeps the volume's data from being erased.
func TestEvictPodByTargetPath_PostsNoWarning(t *testing.T) {
	t.Parallel()
	controller := true
	terminating := newEvictTestPod()
	now := metav1.Now()
	terminating.DeletionTimestamp = &now
	terminating.Finalizers = []string{"example.com/hold"}
	cases := map[string]struct {
		pod      *corev1.Pod
		volumeID string
	}{
		"a controller owns the pod": {
			pod:      newEvictTestPod(metav1.OwnerReference{APIVersion: "batch/v1", Kind: "Job", Name: "load", UID: "1", Controller: &controller}),
			volumeID: testEventVolumeID,
		},
		"the pod is being deleted":        {pod: terminating, volumeID: testEventVolumeID},
		"the MeshStorVolume is not there": {pod: newEvictTestPod()},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cli, inner := newEvictTestClient(t, interceptor.Funcs{}, tc.pod)

			_, err := cli.EvictPodByTargetPath(t.Context(), testEvictTargetPath, tc.volumeID, testNodeA)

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

	podName, err := cli.EvictPodByTargetPath(t.Context(), testEvictTargetPath, testEventVolumeID, testNodeA)

	require.NoError(t, err)
	assert.Equal(t, testEventClaimNamespace+"/"+testEvictPodName, podName)
	assert.Positive(t, attempts, "the warning was attempted")
}
