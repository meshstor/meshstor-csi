// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package reconciler //nolint:testpackage // tests unexported functions

import (
	"context"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/nodeinfo"
	"github.com/meshstor/meshstor-csi/internal/volume"
	"github.com/meshstor/meshstor-csi/internal/volumelock"
)

//nolint:paralleltest // gomonkey patches global functions
func TestExpandRemotePartitions_OnlyOnANodeWithAStayingEntry(t *testing.T) {
	fresh := metav1.Time{Time: time.Now().Add(-1 * time.Minute)}
	expired := metav1.Time{Time: time.Now().Add(-20 * time.Minute)}

	tests := []struct {
		name      string
		local     []meshstorv1.MeshStorVolumePartition
		wantCalls int
	}{
		{
			name:      "fresh Requested only",
			local:     []meshstorv1.MeshStorVolumePartition{requestedEntry(testNodeC, 1, &fresh), requestedEntry(testNodeC, 2, &fresh)},
			wantCalls: 0,
		},
		{
			name:      "expired Requested only",
			local:     []meshstorv1.MeshStorVolumePartition{requestedEntry(testNodeC, 1, &expired), requestedEntry(testNodeC, 2, &expired)},
			wantCalls: 0,
		},
		{
			name:      "one Synced member",
			local:     []meshstorv1.MeshStorVolumePartition{memberEntry(testNodeC, "cccc", 1, k8s.StateSynced)},
			wantCalls: 1,
		},
		{
			name:      "only Deleting",
			local:     []meshstorv1.MeshStorVolumePartition{memberEntry(testNodeC, "cccc", 1, k8s.StateDeleting)},
			wantCalls: 0,
		},
	}

	for _, tt := range tests { //nolint:paralleltest // gomonkey patches global functions
		t.Run(tt.name, func(t *testing.T) {
			volumeCR := pendingVolume(2, append(fullCopy(testNodeA, "aaaa", 2), tt.local...)...)
			volumeCR.Status.Phase = k8s.PhaseExpanding

			calls := 0
			patches := gomonkey.ApplyFunc(volume.ExpandRemotePartitions,
				func(_ context.Context, _ *k8s.Client, _ *meshstorv1.MeshStorVolume, _ nodeinfo.NodeInfo, _ nodeinfo.NodeInfo) error {
					calls++

					return nil
				})
			defer patches.Reset()

			nodes := map[string]nodeinfo.NodeInfo{testNodeA: {NodeID: testNodeA}, testNodeC: {NodeID: testNodeC}}
			ExpandRemotePartitions(context.Background(), &k8s.Client{}, testNodeC, &volumelock.Map{}, []meshstorv1.MeshStorVolume{*volumeCR}, nodes)

			if calls != tt.wantCalls {
				t.Fatalf("volume.ExpandRemotePartitions calls = %d, want %d", calls, tt.wantCalls)
			}
		})
	}
}
