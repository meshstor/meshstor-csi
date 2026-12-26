// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package csidriver //nolint:testpackage // drives the unexported nodeServer

import (
	"context"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/nodeinfo"
	"github.com/meshstor/meshstor-csi/internal/volume"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

const expandLockVolumeID = "pvc-expand-lock"

// expandWithStubs runs NodeExpandVolume with its steps replaced: expandErr and
// finishErr are the results of the steps before and after the wait, onWait runs
// inside the wait, while the call does not hold the volume lock.
func expandWithStubs(t *testing.T, server *nodeServer, expandErr error, onWait func() error, finishErr error) (bool, error) {
	t.Helper()
	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	patches.ApplyMethodFunc(&k8s.Client{}, "GetVolume", func(_ context.Context, _ string) (*meshstorv1.MeshStorVolume, error) {
		volumeCR := &meshstorv1.MeshStorVolume{}
		volumeCR.Name = expandLockVolumeID
		volumeCR.Spec.StripeWidth = 1
		volumeCR.Spec.ReplicaCount = 2
		volumeCR.Status.Phase = k8s.PhaseExpanding

		return volumeCR, nil
	})
	patches.ApplyMethodFunc(&k8s.Client{}, "UpdateVolumePhase", func(_ context.Context, _ string, _ string) error { return nil })
	patches.ApplyFunc(nodeinfo.GetLocalNode, func(_ context.Context, _ *k8s.Client, nodeID string) (nodeinfo.NodeInfo, error) {
		return nodeinfo.NodeInfo{NodeID: nodeID}, nil
	})
	patches.ApplyFunc(volume.ExpandLocalPartitions, func(_ context.Context, _ *k8s.Client, _ *meshstorv1.MeshStorVolume, _ nodeinfo.NodeInfo, _ uint64) error {
		return expandErr
	})
	patches.ApplyFunc(volume.WaitForReplacements, func(_ context.Context, _ *k8s.Client, _ string, _ uint64) error { return onWait() })
	patches.ApplyFunc(volume.FindMDDeviceByVolumeID, func(_ context.Context, _ string) (*blkid.DeviceInfo, error) {
		return &blkid.DeviceInfo{Name: "md5"}, nil
	})
	patches.ApplyMethodFunc(&k8s.Client{}, "BumpObservedGenerations", func(_ context.Context, _ string, _ string, _ string, _ bool) error { return nil })
	finished := false
	patches.ApplyFunc(volume.FinishExpansion, func(_ context.Context, _ *meshstorv1.MeshStorVolume, _ uint64, _ string) error {
		finished = true

		return finishErr
	})

	_, err := server.NodeExpandVolume(context.Background(), &csi.NodeExpandVolumeRequest{VolumeId: expandLockVolumeID, VolumePath: "/mnt/expand"})

	return finished, err
}

// NodeExpandVolume gives the volume lock back for its wait, so that the
// reconciler can work. Whoever takes the lock then owns it: only this lock
// keeps two calls off the same md array, partitions and exports. Neither an
// error of the wait nor a failed second lock may release it.
//
//nolint:paralleltest // gomonkey patches package-level funcs
func TestNodeExpandVolume_KeepsALockTakenDuringTheWait(t *testing.T) {
	tests := []struct {
		name     string
		waitErr  error
		wantCode codes.Code
	}{
		{name: "the wait fails", waitErr: status.Error(codes.DeadlineExceeded, "partition replacement still syncing"), wantCode: codes.DeadlineExceeded},
		{name: "the second lock fails", wantCode: codes.Unavailable},
	}
	for _, tt := range tests { //nolint:paralleltest // gomonkey patches package-level funcs
		t.Run(tt.name, func(t *testing.T) {
			server := &nodeServer{k8sClient: &k8s.Client{}, nodeID: "node-a"}
			finished, err := expandWithStubs(t, server, nil, func() error {
				lockErr := server.volumeLock.Lock(expandLockVolumeID)
				if lockErr != nil {
					t.Fatalf("the lock was not free during the wait: %v", lockErr)
				}

				return tt.waitErr
			}, nil)
			if status.Code(err) != tt.wantCode {
				t.Fatalf("error %v, want %s", err, tt.wantCode)
			}
			if finished {
				t.Fatal("the md array was grown without the volume lock")
			}
			if !server.volumeLock.IsLocked(expandLockVolumeID) {
				t.Fatal("NodeExpandVolume released the lock that another holder took during the wait")
			}
		})
	}
}

// A lock that NodeExpandVolume holds when it returns would block the volume
// until the driver restarts.
//
//nolint:paralleltest // gomonkey patches package-level funcs
func TestNodeExpandVolume_ReleasesItsOwnLock(t *testing.T) {
	errStep := status.Error(codes.Internal, "step failed")
	tests := []struct {
		name                          string
		expandErr, waitErr, finishErr error
	}{
		{name: "success"},
		{name: "a step before the wait fails", expandErr: errStep},
		{name: "the wait fails", waitErr: errStep},
		{name: "the grow fails", finishErr: errStep},
	}
	for _, tt := range tests { //nolint:paralleltest // gomonkey patches package-level funcs
		t.Run(tt.name, func(t *testing.T) {
			server := &nodeServer{k8sClient: &k8s.Client{}, nodeID: "node-a"}
			wantErr := tt.expandErr != nil || tt.waitErr != nil || tt.finishErr != nil
			_, err := expandWithStubs(t, server, tt.expandErr, func() error { return tt.waitErr }, tt.finishErr)
			if (err != nil) != wantErr {
				t.Fatalf("error %v, want an error: %v", err, wantErr)
			}
			if server.volumeLock.IsLocked(expandLockVolumeID) {
				t.Fatal("NodeExpandVolume returned with the volume still locked")
			}
		})
	}
}
