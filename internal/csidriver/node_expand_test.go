// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package csidriver //nolint:testpackage // it tests internal functions

import (
	"context"
	"errors"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/container-storage-interface/spec/lib/go/csi"
	"k8s.io/apimachinery/pkg/api/resource"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/nodeinfo"
	"github.com/meshstor/meshstor-csi/internal/volume"
)

var errStopAfterExpandLocal = errors.New("stop after ExpandLocalPartitions")

// TestNodeExpandVolume_LostExpandingPhase: kubelet calls NodeExpandVolume
// because a resize is owed, but another writer replaced PhaseExpanding (here
// Requested, as NodeStage's request writer did live). Whether the expansion
// is done is read from the live array: below target, the phase is
// re-asserted and the pipeline runs; at target, the idempotent finish runs
// and the phase is set Synced. Before, both returned the new capacity with
// md and XFS never grown.
func TestNodeExpandVolume_LostExpandingPhase(t *testing.T) { //nolint:funlen,paralleltest // the rows share one fixture; gomonkey patches package-level funcs
	tests := []struct {
		name          string
		stripeWidth   int
		ready         bool
		wantPhase     string // phase written, "" = none
		wantFinish    bool
		wantExpanding bool // reached the expansion pipeline
	}{
		{name: "members below target", stripeWidth: 1, ready: false, wantPhase: k8s.PhaseExpanding, wantExpanding: true},
		{name: "members at target", stripeWidth: 1, ready: true, wantPhase: k8s.PhaseSynced, wantFinish: true},
		{name: "striped, members below target", stripeWidth: 2, ready: false, wantPhase: k8s.PhaseExpanding, wantExpanding: true},
		{name: "striped, members at target", stripeWidth: 2, ready: true, wantPhase: k8s.PhaseSynced, wantFinish: true},
	}
	for _, tt := range tests { //nolint:paralleltest // gomonkey patches package-level funcs
		t.Run(tt.name, func(t *testing.T) {
			volumeCR := &meshstorv1.MeshStorVolume{}
			volumeCR.Name = "pvc-lost-phase"
			volumeCR.Spec.StripeWidth = tt.stripeWidth
			volumeCR.Spec.ReplicaCount = 2
			volumeCR.Spec.Capacity = *resource.NewQuantity(2<<30, resource.BinarySI)
			volumeCR.Status.Phase = k8s.PhaseRequested

			patches := gomonkey.NewPatches()
			t.Cleanup(patches.Reset)
			patches.ApplyMethodFunc(&k8s.Client{}, "GetVolume", func(_ context.Context, _ string) (*meshstorv1.MeshStorVolume, error) {
				return volumeCR.DeepCopy(), nil
			})
			patches.ApplyFunc(volume.AllMDMembersExpanded, func(_ context.Context, _ *meshstorv1.MeshStorVolume, _ uint64) (bool, error) {
				return tt.ready, nil
			})
			finished := false
			patches.ApplyFunc(volume.FinishExpansion, func(_ context.Context, _ *meshstorv1.MeshStorVolume, targetSize uint64, _ string) error {
				finished = true
				wantSize, err := k8s.GetPartitionCapacityBytes(volumeCR)
				if err != nil || targetSize != wantSize {
					t.Errorf("FinishExpansion checks for %d bytes, want the partition size %d (error %v)", targetSize, wantSize, err)
				}

				return nil
			})
			phase := ""
			patches.ApplyMethodFunc(&k8s.Client{}, "UpdateVolumePhase", func(_ context.Context, _ string, p string) error {
				phase = p

				return nil
			})
			patches.ApplyFunc(nodeinfo.GetLocalNode, func(_ context.Context, _ *k8s.Client, nodeID string) (nodeinfo.NodeInfo, error) {
				return nodeinfo.NodeInfo{NodeID: nodeID}, nil
			})
			expanding := false
			patches.ApplyFunc(volume.ExpandLocalPartitions, func(_ context.Context, _ *k8s.Client, _ *meshstorv1.MeshStorVolume, _ nodeinfo.NodeInfo, _ uint64) error {
				expanding = true

				return errStopAfterExpandLocal
			})

			server := &nodeServer{k8sClient: &k8s.Client{}, nodeID: "owner-node"}
			_, err := server.NodeExpandVolume(context.Background(), &csi.NodeExpandVolumeRequest{VolumeId: volumeCR.Name, VolumePath: "/mnt/x"})
			t.Logf("err=%v phase=%q finished=%v expanding=%v", err, phase, finished, expanding)
			if phase != tt.wantPhase || finished != tt.wantFinish || expanding != tt.wantExpanding {
				t.Fatalf("phase=%q finished=%v expanding=%v, want phase=%q finished=%v expanding=%v",
					phase, finished, expanding, tt.wantPhase, tt.wantFinish, tt.wantExpanding)
			}
		})
	}
}
