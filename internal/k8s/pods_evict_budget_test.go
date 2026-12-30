// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package k8s_test

import (
	"context"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/test/testenv"
)

// testGracePeriodSeconds is a grace period of a pod's own that needs no limit.
const testGracePeriodSeconds = int64(5)

// createBudgetTestPod creates a pod that runs on testNodeA, is Ready and has a
// controller, and removes it at the end of the test.
func createBudgetTestPod(t *testing.T, cli client.Client, gracePeriodSeconds int64) *corev1.Pod {
	t.Helper()
	controller := true
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: testEvictPodName, Namespace: metav1.NamespaceDefault, Labels: map[string]string{"app": testEvictPodName},
			OwnerReferences: []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "StatefulSet", Name: "writer", UID: "1", Controller: &controller}},
		},
		Spec: corev1.PodSpec{
			NodeName: testNodeA, TerminationGracePeriodSeconds: &gracePeriodSeconds, Containers: []corev1.Container{{Name: "writer", Image: "writer"}},
		},
	}
	require.NoError(t, cli.Create(t.Context(), pod))
	t.Cleanup(func() {
		err := cli.Delete(context.Background(), pod, client.GracePeriodSeconds(0))
		assert.NoError(t, client.IgnoreNotFound(err))
	})
	pod.Status.Phase = corev1.PodRunning
	pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
	require.NoError(t, cli.Status().Update(t.Context(), pod))

	return pod
}

// createBudget creates a budget that keeps the test pod: it asks for one
// available pod. It has no status until Kubernetes, here the test, processes it.
func createBudget(t *testing.T, cli client.Client, name string) *policyv1.PodDisruptionBudget {
	t.Helper()
	minAvailable := intstr.FromInt32(1)
	budget := &policyv1.PodDisruptionBudget{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: metav1.NamespaceDefault},
		Spec: policyv1.PodDisruptionBudgetSpec{
			MinAvailable: &minAvailable, Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": testEvictPodName}},
		},
	}
	require.NoError(t, cli.Create(t.Context(), budget))
	t.Cleanup(func() { assert.NoError(t, cli.Delete(context.Background(), budget)) })

	return budget
}

func targetPathOf(pod *corev1.Pod) string {
	return "/var/lib/kubelet/pods/" + string(pod.UID) + "/volumes/kubernetes.io~csi/" + testEventVolumeID + "/mount"
}

// TestEvictPodByTargetPath_BudgetOnABrokenMDArray: a real API server refuses an
// eviction in three forms. After each the pod is on its way out, and a budget
// that Kubernetes has not processed yet does not use up the pass's 30 seconds.
//
//nolint:paralleltest // envtest apiserver is shared per-process
func TestEvictPodByTargetPath_BudgetOnABrokenMDArray(t *testing.T) {
	cases := map[string]struct {
		budgets   []string
		processed bool
	}{
		"no room":           {budgets: []string{"first"}, processed: true},
		"two budgets":       {budgets: []string{"first", "second"}, processed: true},
		"not processed yet": {budgets: []string{"first"}},
	}
	for name, testCase := range cases {
		t.Run(name, func(t *testing.T) {
			cli := testenv.Start(t)
			pod := createBudgetTestPod(t, cli, testGracePeriodSeconds)
			for _, budgetName := range testCase.budgets {
				budget := createBudget(t, cli, budgetName)
				if testCase.processed {
					budget.Status = policyv1.PodDisruptionBudgetStatus{ObservedGeneration: budget.Generation, CurrentHealthy: 1, DesiredHealthy: 1, ExpectedPods: 1}
					require.NoError(t, cli.Status().Update(t.Context(), budget))
				}
			}

			start := time.Now()
			_, err := k8s.NewClient(cli).EvictPodByTargetPath(t.Context(), targetPathOf(pod), testEventVolumeID, testNodeA, true)

			require.NoError(t, err)
			assert.Less(t, time.Since(start), 8*time.Second)
			require.NoError(t, cli.Get(t.Context(), client.ObjectKeyFromObject(pod), pod))
			assert.NotNil(t, pod.DeletionTimestamp, "the pod is on its way out")
			require.NotNil(t, pod.DeletionGracePeriodSeconds)
			assert.Equal(t, *pod.Spec.TerminationGracePeriodSeconds, *pod.DeletionGracePeriodSeconds, "with the grace period of its own")
		})
	}
}

// TestEvictPodByTargetPath_LimitsTheGracePeriod: a pod that does not end holds
// its volume for its whole grace period, which some operators set to a week. It
// gets 30 seconds at most, evicted or deleted.
//
//nolint:paralleltest // envtest apiserver is shared per-process
func TestEvictPodByTargetPath_LimitsTheGracePeriod(t *testing.T) {
	const week = int64(7 * 24 * 60 * 60)
	cases := map[string]struct {
		gracePeriodSeconds int64
		budget             bool
		want               int64
	}{
		"evicted, a week":  {gracePeriodSeconds: week, want: 30},
		"evicted, shorter": {gracePeriodSeconds: testGracePeriodSeconds, want: testGracePeriodSeconds},
		"deleted, a week":  {gracePeriodSeconds: week, budget: true, want: 30},
		"deleted, shorter": {gracePeriodSeconds: testGracePeriodSeconds, budget: true, want: testGracePeriodSeconds},
	}
	for name, testCase := range cases {
		t.Run(name, func(t *testing.T) {
			cli := testenv.Start(t)
			pod := createBudgetTestPod(t, cli, testCase.gracePeriodSeconds)
			if testCase.budget {
				budget := createBudget(t, cli, "first")
				budget.Status = policyv1.PodDisruptionBudgetStatus{ObservedGeneration: budget.Generation, CurrentHealthy: 1, DesiredHealthy: 1, ExpectedPods: 1}
				require.NoError(t, cli.Status().Update(t.Context(), budget))
			}

			_, err := k8s.NewClient(cli).EvictPodByTargetPath(t.Context(), targetPathOf(pod), testEventVolumeID, testNodeA, true)

			require.NoError(t, err)
			require.NoError(t, cli.Get(t.Context(), client.ObjectKeyFromObject(pod), pod))
			require.NotNil(t, pod.DeletionGracePeriodSeconds, "the pod is on its way out")
			assert.Equal(t, testCase.want, *pod.DeletionGracePeriodSeconds)
		})
	}
}

// TestEvictPod_NeverEvictsANewPodOfTheSameName: a StatefulSet pod can end and
// come back under its name after the driver looked it up. The new pod is not the
// one that holds the broken md array.
//
//nolint:paralleltest // envtest apiserver is shared per-process
func TestEvictPod_NeverEvictsANewPodOfTheSameName(t *testing.T) {
	cli := testenv.Start(t)
	pod := createBudgetTestPod(t, cli, testGracePeriodSeconds)
	require.NoError(t, cli.Delete(t.Context(), pod.DeepCopy(), client.GracePeriodSeconds(0)))
	newPod := createBudgetTestPod(t, cli, testGracePeriodSeconds)
	require.NotEqual(t, pod.UID, newPod.UID)

	err := k8s.NewClient(cli).EvictPod(t.Context(), pod)

	require.ErrorContains(t, err, "UID in the precondition")
	require.NoError(t, cli.Get(t.Context(), client.ObjectKeyFromObject(newPod), newPod))
	assert.Nil(t, newPod.DeletionTimestamp, "the new pod stays")
}

// TestEvictPodByTargetPath_NeverDeletesANewPodOfTheSameName: the delete after a
// refused eviction spares a new pod of the same name too.
//
//nolint:paralleltest // envtest apiserver is shared per-process
func TestEvictPodByTargetPath_NeverDeletesANewPodOfTheSameName(t *testing.T) {
	cli := testenv.Start(t)
	pod := createBudgetTestPod(t, cli, testGracePeriodSeconds)
	var newPod *corev1.Pod
	patches := gomonkey.ApplyMethodFunc(&k8s.Client{}, "EvictPod", func(ctx context.Context, evicted *corev1.Pod) error {
		require.NoError(t, cli.Delete(ctx, evicted.DeepCopy(), client.GracePeriodSeconds(0)))
		newPod = createBudgetTestPod(t, cli, testGracePeriodSeconds) //nolint:contextcheck // its cleanup runs after the test's context ended

		return apierrors.NewTooManyRequests("Cannot evict pod as it would violate the pod's disruption budget.", 0)
	})
	t.Cleanup(patches.Reset)

	_, err := k8s.NewClient(cli).EvictPodByTargetPath(t.Context(), targetPathOf(pod), testEventVolumeID, testNodeA, true)

	require.ErrorContains(t, err, "UID in the precondition")
	require.NotEqual(t, pod.UID, newPod.UID)
	require.NoError(t, cli.Get(t.Context(), client.ObjectKeyFromObject(newPod), newPod))
	assert.Nil(t, newPod.DeletionTimestamp, "the new pod stays")
}
