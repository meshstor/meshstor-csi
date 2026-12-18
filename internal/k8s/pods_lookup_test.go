// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package k8s_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/meshstor/meshstor-csi/internal/k8s"
)

// newLookupTestPod is a pending pod on node-a, in the namespace of the
// volume's claim, with one volume.
func newLookupTestPod(name string, source corev1.VolumeSource) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testEventClaimNamespace},
		Spec:       corev1.PodSpec{NodeName: testNodeA, Volumes: []corev1.Volume{{Name: "cache", VolumeSource: source}}},
		Status:     corev1.PodStatus{Phase: corev1.PodPending},
	}
}

func claimNamed(name string) corev1.VolumeSource {
	return corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: name}}
}

func claimFromTemplate() corev1.VolumeSource {
	return corev1.VolumeSource{Ephemeral: &corev1.EphemeralVolumeSource{VolumeClaimTemplate: &corev1.PersistentVolumeClaimTemplate{}}}
}

func newBoundPersistentVolumeClaim(namespace string, volumeID string) *corev1.PersistentVolumeClaim {
	return &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: testEventClaimName, Namespace: namespace},
		Spec:       corev1.PersistentVolumeClaimSpec{VolumeName: volumeID},
	}
}

// servePersistentVolume answers every read of a PV with persistentVolume.
func servePersistentVolume(persistentVolume *corev1.PersistentVolume) interceptor.Funcs {
	return interceptor.Funcs{
		Get: func(ctx context.Context, inner client.WithWatch, key client.ObjectKey, object client.Object, options ...client.GetOption) error {
			read, ok := object.(*corev1.PersistentVolume)
			if !ok {
				return inner.Get(ctx, key, object, options...)
			}
			persistentVolume.DeepCopyInto(read)

			return nil
		},
	}
}

// TestGetPodByVolumeID_FindsThePodThatIsStarting: a finished or terminating
// pod keeps its node and its volumes in the API, and may sort first, but
// kubelet never stages a volume for it.
func TestGetPodByVolumeID_FindsThePodThatIsStarting(t *testing.T) {
	t.Parallel()
	succeeded := newLookupTestPod("a-loader", claimNamed(testEventClaimName))
	succeeded.Status.Phase = corev1.PodSucceeded
	failed := newLookupTestPod("a-loader", claimNamed(testEventClaimName))
	failed.Status.Phase = corev1.PodFailed
	terminating := newLookupTestPod("a-loader", claimNamed(testEventClaimName))
	now := metav1.Now()
	terminating.DeletionTimestamp = &now
	terminating.Finalizers = []string{"example.com/hold"}
	otherNamespace := newLookupTestPod("a-loader", claimNamed(testEventClaimName))
	otherNamespace.Namespace = "a-team"
	otherNode := newLookupTestPod("a-loader", claimNamed(testEventClaimName))
	otherNode.Spec.NodeName = testNodeB
	web := newLookupTestPod("web", claimNamed(testEventClaimName))

	cases := map[string]struct {
		pods []client.Object
		want string
	}{
		"the pod names the claim":                       {pods: []client.Object{web}, want: "web"},
		"a succeeded pod sorts first":                   {pods: []client.Object{succeeded, web}, want: "web"},
		"a failed pod sorts first":                      {pods: []client.Object{failed, web}, want: "web"},
		"a terminating pod sorts first":                 {pods: []client.Object{terminating, web}, want: "web"},
		"only a succeeded pod is left":                  {pods: []client.Object{succeeded}},
		"another namespace has a claim of that name":    {pods: []client.Object{otherNamespace, web}, want: "web"},
		"the pod on another node is not the one staged": {pods: []client.Object{otherNode}},
		"the claim another pod names does not exist": {
			pods: []client.Object{newLookupTestPod("a-loader", claimNamed("gone")), web}, want: "web",
		},
	}
	for name, testCase := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			objects := append([]client.Object{
				newBoundPersistentVolumeClaim(testEventClaimNamespace, testEventVolumeID), newBoundPersistentVolumeClaim("a-team", "pvc-of-a-team"),
			}, testCase.pods...)
			cli, _ := newEvictTestClient(t, interceptor.Funcs{}, objects...)

			pod, err := cli.GetPodByVolumeID(t.Context(), testEventVolumeID, testNodeA)

			if testCase.want == "" {
				require.ErrorIs(t, err, k8s.ErrPodNotFoundOnNode)

				return
			}
			require.NoError(t, err)
			assert.Equal(t, testEventClaimNamespace+"/"+testCase.want, pod.Namespace+"/"+pod.Name)
		})
	}
}

// TestGetPodByVolumeID_FindsAPodWithAGenericEphemeralVolume: such a pod names
// no claim. Kubernetes makes one for it, named after the pod and the volume.
func TestGetPodByVolumeID_FindsAPodWithAGenericEphemeralVolume(t *testing.T) {
	t.Parallel()
	persistentVolume := newBoundPersistentVolume()
	persistentVolume.Spec.ClaimRef.Name = "web-cache"
	cli, _ := newEvictTestClient(t, servePersistentVolume(persistentVolume),
		newLookupTestPod("other", claimFromTemplate()), newLookupTestPod("web", claimFromTemplate()))

	pod, err := cli.GetPodByVolumeID(t.Context(), testEventVolumeID, testNodeA)

	require.NoError(t, err)
	assert.Equal(t, "web", pod.Name)
}

// TestGetPodByVolumeID_AsksTheSameForAnyNumberOfPods: the driver's client may
// send five requests of a kind a second, so one request per claim would hold
// the stage for as long as the node has claims.
func TestGetPodByVolumeID_AsksTheSameForAnyNumberOfPods(t *testing.T) {
	t.Parallel()
	const otherPods = 20
	objects := make([]client.Object, 0, 2*otherPods+2)
	objects = append(objects,
		newBoundPersistentVolumeClaim(testEventClaimNamespace, testEventVolumeID), newLookupTestPod("web", claimNamed(testEventClaimName)))
	for index := range otherPods {
		claim := newBoundPersistentVolumeClaim(testEventClaimNamespace, fmt.Sprintf("pvc-%d", index))
		claim.Name = fmt.Sprintf("claim-%d", index)
		objects = append(objects, claim, newLookupTestPod(fmt.Sprintf("app-%d", index), claimNamed(claim.Name)))
	}
	requests := 0
	count := interceptor.Funcs{
		Get: func(ctx context.Context, inner client.WithWatch, key client.ObjectKey, object client.Object, options ...client.GetOption) error {
			requests++

			return inner.Get(ctx, key, object, options...)
		},
		List: func(ctx context.Context, inner client.WithWatch, list client.ObjectList, options ...client.ListOption) error {
			requests++

			return inner.List(ctx, list, options...)
		},
	}
	cli, _ := newEvictTestClient(t, count, objects...)

	pod, err := cli.GetPodByVolumeID(t.Context(), testEventVolumeID, testNodeA)

	require.NoError(t, err)
	assert.Equal(t, "web", pod.Name)
	assert.Equal(t, 2, requests, "the volume's PV and the node's pods")
}

func TestGetPodByVolumeID_FindsNoPodOfAnUnboundVolume(t *testing.T) {
	t.Parallel()
	unbound := newBoundPersistentVolume()
	unbound.Spec.ClaimRef = nil
	cli, _ := newEvictTestClient(t, servePersistentVolume(unbound))

	_, err := cli.GetPodByVolumeID(t.Context(), testEventVolumeID, testNodeA)

	require.ErrorIs(t, err, k8s.ErrPodNotFoundOnNode)
}
