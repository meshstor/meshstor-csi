// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package csidriver //nolint:testpackage // it tests internal functions

import (
	"context"
	"errors"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/volume"
	"github.com/meshstor/meshstor-csi/internal/volumelock"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

var errExpireBoom = errors.New("boom")

type expireCall struct {
	nodeID     string
	mdName     string
	hasLockMap bool
}

// The never-joined Created entries are retired only after the partition
// states were written, so a node that does not own the volume never gets
// there, and a failure of the retirement never fails the stats call.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestNodeGetVolumeStatsRetiresNeverJoinedPartitionsAfterTheStates(t *testing.T) {
	tests := []struct {
		name      string
		statesErr error
		expireErr error
		want      []expireCall
	}{
		{name: "states written", want: []expireCall{{"test-node", frozenTestMDDevice, true}}},
		{name: "not the owner", statesErr: k8s.ErrNotVolumeOwner},
		{name: "retirement fails", expireErr: errExpireBoom, want: []expireCall{{"test-node", frozenTestMDDevice, true}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			require.NoError(t, meshstorv1.AddToScheme(scheme))
			volumeCR := &meshstorv1.MeshStorVolume{
				ObjectMeta: metav1.ObjectMeta{Name: frozenTestVolumeID},
				Spec:       meshstorv1.MeshStorVolumeSpec{ReplicaCount: 2, StripeWidth: 1},
				Status:     meshstorv1.MeshStorVolumeStatus{Phase: k8s.PhaseSynced, NodeName: "test-node", MDState: "active"},
			}
			inner := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&meshstorv1.MeshStorVolume{}).WithObjects(volumeCR).Build()
			node := &nodeServer{k8sClient: k8s.NewClient(inner), nodeID: "test-node"}

			var calls []expireCall
			patches := gomonkey.ApplyFunc(volume.FindMDDeviceByVolumeID, func(context.Context, string) (*blkid.DeviceInfo, error) {
				return &blkid.DeviceInfo{
					Name: frozenTestMDDevice, MDAction: "idle", MDState: "active", MDRaidDisks: 2,
					MDMembers:     map[string]string{"a": "in_sync", "b": "in_sync"},
					MDMemberSlots: map[string]int{"a": 0, "b": 1},
				}, nil
			})
			patches.ApplyFunc(volume.IsMountedDeviceAndPath, func(string, string) (bool, error) { return true, nil })
			patches.ApplyFunc(blkid.GetMDDeviceSyncedPercent, func(string) float64 { return 0 })
			patches.ApplyFunc(volume.GetVolumeUsage, func(string) ([]*csi.VolumeUsage, error) { return nil, nil })
			patches.ApplyFunc(blkid.GetMDDeviceAction, func(string) string { return "idle" })
			patches.ApplyMethod(node.k8sClient, "UpdateVolumeNodeLabels", func(*k8s.Client, context.Context, *meshstorv1.MeshStorVolume) error { return nil })
			patches.ApplyMethod(node.k8sClient, "UpdateVolumePartitionStatesByMDName", func(*k8s.Client, context.Context, *meshstorv1.MeshStorVolume, string, string) error {
				return tt.statesErr
			})
			patches.ApplyFunc(volume.ExpireCreatedPartitions, func(
				_ context.Context, _ *k8s.Client, volumeLock *volumelock.Map, _ *meshstorv1.MeshStorVolume, localNodeID string, mdDevice blkid.DeviceInfo,
			) error {
				calls = append(calls, expireCall{localNodeID, mdDevice.Name, volumeLock != nil})

				return tt.expireErr
			})
			t.Cleanup(patches.Reset)

			_, err := node.NodeGetVolumeStats(context.Background(), &csi.NodeGetVolumeStatsRequest{VolumeId: frozenTestVolumeID, VolumePath: "/var/lib/kubelet/pods/p/volumes/v/mount"})
			require.NoError(t, err)
			assert.Equal(t, tt.want, calls)
		})
	}
}
