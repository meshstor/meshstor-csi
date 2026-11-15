// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package k8s_test

import (
	"context"
	"errors"
	"testing"
	"time"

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
	testEventVolumeID       = "pvc-6a1f0c52-3d2e-4f0b-9c1e-0b7a4f6d2e11"
	testEventClaimName      = "data"
	testEventClaimNamespace = "apps"
	testEventClaimUID       = "6a1f0c52-3d2e-4f0b-9c1e-0b7a4f6d2e11"
)

var errEventTest = errors.New("fake API failure")

//nolint:ireturn // the fake client is reachable only through its interface
func newEventTestClient(t *testing.T, funcs interceptor.Funcs, objects ...client.Object) (*k8s.Client, client.Client) {
	t.Helper()
	inner := fake.NewClientBuilder().WithScheme(newTestScheme(t)).WithObjects(objects...).WithInterceptorFuncs(funcs).Build()

	return k8s.NewClient(inner), inner
}

// newBoundPersistentVolume is the PV of a dynamically provisioned volume:
// named after the volume and bound to its claim.
func newBoundPersistentVolume() *corev1.PersistentVolume {
	return &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: testEventVolumeID},
		Spec: corev1.PersistentVolumeSpec{ClaimRef: &corev1.ObjectReference{
			Kind: "PersistentVolumeClaim", Namespace: testEventClaimNamespace, Name: testEventClaimName, UID: testEventClaimUID,
		}},
	}
}

func TestRecordVolumeClaimEvent_PostsOnTheBoundClaim(t *testing.T) {
	t.Parallel()
	cli, inner := newEventTestClient(t, interceptor.Funcs{}, newBoundPersistentVolume())

	cli.RecordVolumeClaimEvent(t.Context(), testEventVolumeID, testNodeA, corev1.EventTypeWarning, "Zeroed", "Zeroed 5Gi on node-a nvme0n1 in 36s")

	events := &corev1.EventList{}
	require.NoError(t, inner.List(t.Context(), events, client.InNamespace(testEventClaimNamespace)))
	require.Len(t, events.Items, 1)
	event := events.Items[0]
	// kubectl describe pvc selects events by kind, namespace, name and UID.
	assert.Equal(t, corev1.ObjectReference{
		APIVersion: "v1", Kind: "PersistentVolumeClaim", Namespace: testEventClaimNamespace, Name: testEventClaimName, UID: testEventClaimUID,
	}, event.InvolvedObject)
	assert.Equal(t, "Zeroed", event.Reason)
	assert.Equal(t, "Zeroed 5Gi on node-a nvme0n1 in 36s", event.Message)
	assert.Equal(t, corev1.EventTypeWarning, event.Type)
	assert.Equal(t, testNodeA, event.Source.Host)
	assert.Equal(t, int32(1), event.Count)
}

// TestRecordVolumeClaimEvent_AFailedPostIsNotTheCallersProblem: an event is
// best effort. Whatever stops the post, the call comes back to its caller
// with nothing to handle and no event is left behind.
func TestRecordVolumeClaimEvent_AFailedPostIsNotTheCallersProblem(t *testing.T) {
	t.Parallel()
	refuseCreate := interceptor.Funcs{
		Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error {
			return errEventTest
		},
	}
	cases := map[string]struct {
		funcs   interceptor.Funcs
		objects []client.Object
	}{
		"no persistent volume named after the volume": {},
		"persistent volume not bound to a claim": {
			objects: []client.Object{&corev1.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: testEventVolumeID}}},
		},
		"the API server refuses the event": {
			funcs:   refuseCreate,
			objects: []client.Object{newBoundPersistentVolume()},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cli, inner := newEventTestClient(t, tc.funcs, tc.objects...)

			cli.RecordVolumeClaimEvent(t.Context(), testEventVolumeID, testNodeA, corev1.EventTypeNormal, "Zeroing", "message")

			events := &corev1.EventList{}
			require.NoError(t, inner.List(t.Context(), events))
			assert.Empty(t, events.Items)
		})
	}
}

// TestRecordVolumeClaimEvent_BoundsItsRequests: a caller that has no deadline
// of its own, such as a zeroing worker, is held by a slow API server for ten
// seconds at most. Both requests of a post run under that one limit.
func TestRecordVolumeClaimEvent_BoundsItsRequests(t *testing.T) {
	t.Parallel()
	var remaining []time.Duration
	record := func(ctx context.Context) {
		deadline, bounded := ctx.Deadline()
		if bounded {
			remaining = append(remaining, time.Until(deadline))
		}
	}
	funcs := interceptor.Funcs{
		Get: func(ctx context.Context, inner client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			record(ctx)

			return inner.Get(ctx, key, obj, opts...)
		},
		Create: func(ctx context.Context, inner client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			record(ctx)

			return inner.Create(ctx, obj, opts...)
		},
	}
	cli, _ := newEventTestClient(t, funcs, newBoundPersistentVolume())
	_, callerBounded := t.Context().Deadline()
	require.False(t, callerBounded, "the test needs a caller without a deadline")

	cli.RecordVolumeClaimEvent(t.Context(), testEventVolumeID, testNodeA, corev1.EventTypeNormal, "Zeroing", "message")

	require.Len(t, remaining, 2, "the read of the persistent volume and the create of the event each carry a deadline")
	for _, left := range remaining {
		assert.Positive(t, left)
		assert.LessOrEqual(t, left, 10*time.Second)
	}
}
