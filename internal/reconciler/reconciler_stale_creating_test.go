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
	"github.com/meshstor/meshstor-csi/internal/nodeinfo"
)

var errGiveUpFailed = errors.New("state update failed")

// creatingEntry is a copy of nodeID in column 1 that is still being zeroed,
// last stamped at (nil allowed).
func creatingEntry(nodeID string, fragment string, at *metav1.Time) meshstorv1.MeshStorVolumePartition {
	entry := memberEntry(nodeID, fragment, 1, k8s.StateCreating)
	entry.UpdatedAt = at

	return entry
}

// TestRequestMissingPartitions_CreatingCopyCountsWhileItIsStamped pins when
// the owner counts a copy that is still being zeroed on another node: while
// that node keeps stamping it, and never once the stamp is older than
// memberRequestedTimeout. A stale copy opens the deficit like an expired
// request, and its node is not asked again: that holds in the minute after
// the timeout too, while the copy's node still keeps its entry. The owner's
// own zeroing copy is its NodeStage's business and always counts.
//
//nolint:paralleltest // gomonkey patches package-level functions
func TestRequestMissingPartitions_CreatingCopyCountsWhileItIsStamped(t *testing.T) {
	old := &metav1.Time{Time: time.Now().Add(-10 * time.Minute)}
	fresh := &metav1.Time{Time: time.Now().Add(-1 * time.Minute)}
	justStale := &metav1.Time{Time: time.Now().Add(-(k8s.MemberRequestedTimeoutDefaultValue*time.Second + 30*time.Second))}
	tests := []struct {
		name         string
		entries      []meshstorv1.MeshStorVolumePartition
		wantRequests int // requests written to testNodeD
	}{
		{
			name:    "stamped_a_minute_ago",
			entries: append(fullCopy(testNodeA, "aaaa", 1), creatingEntry(testNodeC, "cccc", fresh)),
		},
		{
			name:    "never_stamped_has_no_age",
			entries: append(fullCopy(testNodeA, "aaaa", 1), creatingEntry(testNodeC, "cccc", nil)),
		},
		{
			name:         "not_stamped_for_longer_than_the_timeout",
			entries:      append(fullCopy(testNodeA, "aaaa", 1), creatingEntry(testNodeC, "cccc", old)),
			wantRequests: 1,
		},
		{
			name:         "stale_by_less_than_a_minute_past_the_timeout",
			entries:      append(fullCopy(testNodeA, "aaaa", 1), creatingEntry(testNodeC, "cccc", justStale)),
			wantRequests: 1,
		},
		{
			name:    "the_owners_own_stale_copy_still_counts",
			entries: append(fullCopy("node-b", "bbbb", 1), creatingEntry(testNodeA, "aaaa", old)),
		},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			volumeCR := pendingVolume(1, testCase.entries...)
			k8sClient := &k8s.Client{}
			rec := recordRequestWrites(t, k8sClient, testNodeC, testNodeD)
			nodes := map[string]nodeinfo.NodeInfo{
				testNodeA: {NodeID: testNodeA, Ready: true},
				"node-b":  {NodeID: "node-b", Ready: true},
				testNodeC: {NodeID: testNodeC, Ready: true},
				testNodeD: {NodeID: testNodeD, Ready: true},
			}

			err := requestMissingPartitionsForVolume(context.Background(), k8sClient, volumeCR, testNodeA, nodes)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if countRequestsOn(rec.applied, testNodeD) != testCase.wantRequests {
				t.Fatalf("requests on node-d = %d, want %d: %+v", countRequestsOn(rec.applied, testNodeD), testCase.wantRequests, rec.applied)
			}
			if countRequestsOn(rec.applied, testNodeC) != 0 {
				t.Fatalf("node-c holds an entry and must not be asked again: %+v", rec.applied)
			}
		})
	}
}

// TestExpireStaleCreatingPartitions pins which copies a node gives up: its
// own Creating entries of another node's live volume that a fresh read still
// shows unstamped for a minute past memberRequestedTimeout. They are marked
// Deleting, which is what removes the partition. Inside that minute the owner
// has already stopped counting the copy and asked another node, so the node
// keeps it. A failed mark on one volume does not stop the next.
//
//nolint:paralleltest,funlen // gomonkey patches package-level functions; table-driven test is inherently long
func TestExpireStaleCreatingPartitions(t *testing.T) {
	old := &metav1.Time{Time: time.Now().Add(-10 * time.Minute)}
	fresh := &metav1.Time{Time: time.Now().Add(-1 * time.Minute)}
	justStale := &metav1.Time{Time: time.Now().Add(-(k8s.MemberRequestedTimeoutDefaultValue*time.Second + 30*time.Second))}
	staleOnC := creatingEntry(testNodeC, "cccc", old)
	staleOnD := creatingEntry(testNodeD, "dddd", old)

	staleVolume := func() *meshstorv1.MeshStorVolume {
		return pendingVolume(1, append(fullCopy(testNodeA, "aaaa", 1), staleOnC, staleOnD)...)
	}
	ownVolume := staleVolume()
	ownVolume.Status.NodeName = testNodeC
	unownedVolume := staleVolume()
	unownedVolume.Status.NodeName = ""
	deletingVolume := staleVolume()
	deletingVolume.Status.Phase = k8s.PhaseDeleting
	secondVolume := staleVolume()
	secondVolume.Name = testSecondRequestVolumeName
	stampedMeanwhile := pendingVolume(1, append(fullCopy(testNodeA, "aaaa", 1), creatingEntry(testNodeC, "cccc", fresh))...)
	staleForTheOwnerOnly := pendingVolume(1, append(fullCopy(testNodeA, "aaaa", 1), creatingEntry(testNodeC, "cccc", justStale))...)

	tests := []struct {
		name        string
		volumeCRs   []meshstorv1.MeshStorVolume
		freshRead   *meshstorv1.MeshStorVolume // what GetVolume returns; nil returns the snapshot's own volume
		markReturns []error                    // error of the n-th state update; nil past the end
		wantMarked  []string                   // volume names whose testNodeC copy is marked Deleting, in order
	}{
		{
			name:       "stale_copy_given_up",
			volumeCRs:  []meshstorv1.MeshStorVolume{*staleVolume()},
			wantMarked: []string{testRequestVolumeName},
		},
		{
			name:      "stamped_copy_kept",
			volumeCRs: []meshstorv1.MeshStorVolume{*stampedMeanwhile},
		},
		{
			name:      "copy_the_owner_just_stopped_counting_kept_for_a_minute",
			volumeCRs: []meshstorv1.MeshStorVolume{*staleForTheOwnerOnly},
		},
		{
			name:      "stamp_that_landed_after_the_snapshot_keeps_the_copy",
			volumeCRs: []meshstorv1.MeshStorVolume{*staleVolume()},
			freshRead: stampedMeanwhile,
		},
		{
			name:      "own_volume_skipped",
			volumeCRs: []meshstorv1.MeshStorVolume{*ownVolume},
		},
		{
			name:      "volume_this_node_took_over_after_the_snapshot_is_skipped",
			volumeCRs: []meshstorv1.MeshStorVolume{*staleVolume()},
			freshRead: ownVolume,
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
			name:        "mark_error_does_not_stop_the_next_volume",
			volumeCRs:   []meshstorv1.MeshStorVolume{*staleVolume(), *secondVolume},
			markReturns: []error{errGiveUpFailed},
			wantMarked:  []string{testRequestVolumeName, testSecondRequestVolumeName},
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			patches := gomonkey.NewPatches()
			t.Cleanup(patches.Reset)

			k8sClient := &k8s.Client{}
			patches.ApplyMethodFunc(k8sClient, "GetVolume",
				func(_ context.Context, name string) (*meshstorv1.MeshStorVolume, error) {
					if testCase.freshRead != nil {
						return testCase.freshRead.DeepCopy(), nil
					}
					for index := range testCase.volumeCRs {
						if testCase.volumeCRs[index].Name == name {
							return testCase.volumeCRs[index].DeepCopy(), nil
						}
					}
					t.Fatalf("unexpected read of %s", name)

					return nil, nil //nolint:nilnil // unreachable after t.Fatalf
				})
			var marked []string
			patches.ApplyMethodFunc(k8sClient, "RequestVolumePartitionStateUpdate",
				func(_ context.Context, volumeCR *meshstorv1.MeshStorVolume, partitionUUID string, state string) error {
					assert.Equal(t, staleOnC.PartitionUUID, partitionUUID, "only this node's own copy is given up")
					assert.Equal(t, k8s.StateDeleting, state)
					var err error
					if len(marked) < len(testCase.markReturns) {
						err = testCase.markReturns[len(marked)]
					}
					marked = append(marked, volumeCR.Name)

					return err
				})

			ExpireStaleCreatingPartitions(context.Background(), k8sClient, testNodeC, testCase.volumeCRs)

			if testCase.wantMarked == nil {
				testCase.wantMarked = []string{}
			}
			if marked == nil {
				marked = []string{}
			}
			assert.Equal(t, testCase.wantMarked, marked)
		})
	}
}
