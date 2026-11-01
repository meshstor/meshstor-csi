// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package csidriver //nolint:testpackage // it tests internal functions

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/nodeinfo"
	"github.com/meshstor/meshstor-csi/internal/volume"
)

const (
	expandVolumeID   = "pvc-0e3a7c51-6223-44a4-9b2a-07d927c803a7"
	expandNodeID     = "node-this"
	expandVolumePath = "/var/lib/kubelet/pods/0e3a7c51/volumes/kubernetes.io~csi/pvc/mount"
)

var errExpandInjected = errors.New("mdadm --replace failed")

// An expansion spare that is still zeroing is a normal wait, not a failure:
// the expand answers Unavailable, so the CO retries it, and every other
// expand failure stays Internal.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestNodeExpandVolumeWaitsForAZeroingSpare(t *testing.T) {
	cases := []struct {
		name      string
		expandErr error
		wantCode  codes.Code
		wantText  string
	}{
		{name: "spare still zeroing", expandErr: fmt.Errorf("%w: nvme0n1p3", volume.ErrExpansionSpareCreating), wantCode: codes.Unavailable, wantText: "finish zeroing"},
		{name: "any other failure", expandErr: errExpandInjected, wantCode: codes.Internal, wantText: "Failed to expand local partitions"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			volumeCR := &meshstorv1.MeshStorVolume{}
			volumeCR.Name = expandVolumeID
			volumeCR.Spec.StripeWidth = 1
			volumeCR.Status.Phase = k8s.PhaseExpanding
			patches := gomonkey.ApplyMethodFunc(&k8s.Client{}, "GetVolume",
				func(_ context.Context, _ string) (*meshstorv1.MeshStorVolume, error) { return volumeCR.DeepCopy(), nil })
			patches.ApplyFunc(nodeinfo.GetLocalNode,
				func(_ context.Context, _ *k8s.Client, localNodeID string) (nodeinfo.NodeInfo, error) {
					return nodeinfo.NodeInfo{NodeID: localNodeID, Ready: true}, nil
				})
			patches.ApplyFunc(volume.ExpandLocalPartitions,
				func(_ context.Context, _ *k8s.Client, _ *meshstorv1.MeshStorVolume, _ nodeinfo.NodeInfo, _ uint64) error {
					return testCase.expandErr
				})
			patches.ApplyFunc(volume.WaitForReplacements,
				func(_ context.Context, _ *k8s.Client, _ string, _ uint64) error {
					t.Error("the expand waited for replacements after ExpandLocalPartitions failed")

					return nil
				})
			t.Cleanup(patches.Reset)

			server := &nodeServer{k8sClient: &k8s.Client{}, nodeID: expandNodeID}
			_, err := server.NodeExpandVolume(context.Background(), &csi.NodeExpandVolumeRequest{VolumeId: expandVolumeID, VolumePath: expandVolumePath})
			if status.Code(err) != testCase.wantCode || !strings.Contains(err.Error(), testCase.wantText) {
				t.Fatalf("NodeExpandVolume() error = %v, want %s containing %q", err, testCase.wantCode, testCase.wantText)
			}
		})
	}
}
