// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package reconciler //nolint:testpackage // reuses the unexported request-test fixtures

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/stretchr/testify/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/k8s"
)

const testSecondRequestVolumeName = "pvc-0000bbbb-bbbb-4bb4-9bb2-07d927c803a7"

var errRemoveExpiredFailed = errors.New("remove expired requests failed")

// removeExpiredCall is one RemoveVolumeExpiredRequests call seen by the stub.
type removeExpiredCall struct {
	name   string
	nodeID string
	cutoff time.Time
}

// TestRemoveExpiredRequests pins which volumes the holder node removes its
// expired requests from: only another node's live volume whose snapshot shows
// an expired request of this node. A failed removal on one volume does not
// stop the next.
//
//nolint:paralleltest,funlen // gomonkey patches package-level functions; table-driven test is inherently long
func TestRemoveExpiredRequests(t *testing.T) {
	old := &metav1.Time{Time: time.Now().Add(-10 * time.Minute)}
	fresh := &metav1.Time{Time: time.Now().Add(-1 * time.Minute)}

	expiredVolume := func() *meshstorv1.MeshStorVolume {
		return pendingVolume(2, requestedEntry(testNodeC, 1, old), requestedEntry(testNodeC, 2, old))
	}
	ownVolume := expiredVolume()
	ownVolume.Status.NodeName = testNodeC
	unownedVolume := expiredVolume()
	unownedVolume.Status.NodeName = ""
	deletingVolume := expiredVolume()
	deletingVolume.Status.Phase = k8s.PhaseDeleting
	secondVolume := expiredVolume()
	secondVolume.Name = testSecondRequestVolumeName

	tests := []struct {
		name            string
		volumeCRs       []meshstorv1.MeshStorVolume
		removeReturns   []error  // error of the n-th RemoveVolumeExpiredRequests call; nil past the end
		wantRemoveCalls []string // volume names passed to RemoveVolumeExpiredRequests, in order
	}{
		{
			name:            "expired_requests_removed",
			volumeCRs:       []meshstorv1.MeshStorVolume{*expiredVolume()},
			wantRemoveCalls: []string{testRequestVolumeName},
		},
		{
			name: "fresh_requests_kept",
			volumeCRs: []meshstorv1.MeshStorVolume{
				*pendingVolume(2, requestedEntry(testNodeC, 1, fresh), requestedEntry(testNodeC, 2, fresh)),
			},
		},
		{
			name:      "own_volume_skipped",
			volumeCRs: []meshstorv1.MeshStorVolume{*ownVolume},
		},
		{
			name:      "unowned_volume_skipped",
			volumeCRs: []meshstorv1.MeshStorVolume{*unownedVolume},
		},
		{
			name:      "deleting_volume_skipped",
			volumeCRs: []meshstorv1.MeshStorVolume{*deletingVolume},
		},
		{
			name:            "remove_error_does_not_stop_the_next_volume",
			volumeCRs:       []meshstorv1.MeshStorVolume{*expiredVolume(), *secondVolume},
			removeReturns:   []error{errRemoveExpiredFailed},
			wantRemoveCalls: []string{testRequestVolumeName, testSecondRequestVolumeName},
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			patches := gomonkey.NewPatches()
			t.Cleanup(patches.Reset)

			k8sClient := &k8s.Client{}
			var calls []removeExpiredCall
			patches.ApplyMethodFunc(k8sClient, "RemoveVolumeExpiredRequests",
				func(_ context.Context, name string, nodeID string, cutoff time.Time) (int, error) {
					var err error
					if len(calls) < len(testCase.removeReturns) {
						err = testCase.removeReturns[len(calls)]
					}
					calls = append(calls, removeExpiredCall{name: name, nodeID: nodeID, cutoff: cutoff})
					if err != nil {
						return 0, err
					}

					return 1, nil
				})

			RemoveExpiredRequestedPartitions(context.Background(), k8sClient, testNodeC, testCase.volumeCRs)

			calledNames := make([]string, 0, len(calls))
			for _, call := range calls {
				calledNames = append(calledNames, call.name)
				assert.Equal(t, testNodeC, call.nodeID, "only the holder node's own requests are removed")
				wantCutoff := time.Now().Add(-time.Duration(k8s.MemberRequestedTimeoutDefaultValue) * time.Second)
				assert.WithinDuration(t, wantCutoff, call.cutoff, 5*time.Second, "cutoff is now minus memberRequestedTimeout")
			}
			wantNames := testCase.wantRemoveCalls
			if wantNames == nil {
				wantNames = []string{} // calledNames is built empty, never nil
			}
			assert.Equal(t, wantNames, calledNames, "volumes whose expired requests are removed, in order")
		})
	}
}
