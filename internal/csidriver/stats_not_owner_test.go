// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package csidriver //nolint:testpackage // drives the unexported nodeServer

import (
	"context"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/mdraid"
	"github.com/meshstor/meshstor-csi/internal/volume"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

// After a takeover node-a still has its old md array mounted, which holds
// only node-a's partitions, and kubelet still polls it. The msvol describes
// the md array of the owner, so node-a answers kubelet and writes nothing.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestNodeGetVolumeStatsWritesNothingOnANodeThatIsNotTheOwner(t *testing.T) {
	tests := []struct {
		name     string
		owner    string
		ready    string
		mdAction string
		slots    map[string]int
	}{
		{name: "stripeWidth 1", owner: "node-b", ready: "2/2", mdAction: mdraid.MDActionIdle, slots: map[string]int{"a1": 0}},
		{name: "stripeWidth 2", owner: "node-b", ready: "4/4", mdAction: mdraid.MDActionIdle, slots: map[string]int{"a1": 0, "a2": 2}},
		{name: "old md array frozen", owner: "node-b", ready: "2/2", mdAction: mdraid.MDActionFrozen, slots: map[string]int{"a1": 0}},
		{name: "no owner", ready: "2/2", mdAction: mdraid.MDActionIdle, slots: map[string]int{"a1": 0}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stripeWidth := len(tt.slots)
			members := make(map[string]string, stripeWidth)
			for name := range tt.slots {
				members[name] = mdraid.MemberStateInSync
			}
			scheme := runtime.NewScheme()
			require.NoError(t, meshstorv1.AddToScheme(scheme))
			inner := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&meshstorv1.MeshStorVolume{}).WithObjects(&meshstorv1.MeshStorVolume{
				ObjectMeta: metav1.ObjectMeta{Name: "pvc-taken-over"},
				Spec:       meshstorv1.MeshStorVolumeSpec{ReplicaCount: 2, StripeWidth: stripeWidth},
				Status:     meshstorv1.MeshStorVolumeStatus{Phase: k8s.PhaseSynced, NodeName: tt.owner, MDState: "active", Ready: tt.ready},
			}).Build()
			node := &nodeServer{k8sClient: k8s.NewClient(inner), nodeID: "node-a"}
			usage := []*csi.VolumeUsage{{Unit: csi.VolumeUsage_BYTES, Total: 1 << 30}}
			patches := gomonkey.ApplyFunc(volume.FindMDDeviceByVolumeID, func(context.Context, string) (*blkid.DeviceInfo, error) {
				return &blkid.DeviceInfo{Name: "md101", MDAction: tt.mdAction, MDState: "clean", MDRaidDisks: 2 * stripeWidth, MDMembers: members, MDMemberSlots: tt.slots}, nil
			})
			t.Cleanup(patches.Reset)
			patches.ApplyFunc(volume.IsMountedDeviceAndPath, func(string, string) (bool, error) { return true, nil })
			patches.ApplyFunc(blkid.GetMDDeviceSyncedPercent, func(string) float64 { return 0 })
			patches.ApplyFunc(blkid.GetMDDeviceAction, func(string) string { return tt.mdAction })
			patches.ApplyFunc(volume.GetVolumeUsage, func(string) ([]*csi.VolumeUsage, error) { return usage, nil })
			getVolume := func() *meshstorv1.MeshStorVolume {
				volumeCR := &meshstorv1.MeshStorVolume{}
				require.NoError(t, inner.Get(context.Background(), client.ObjectKey{Name: "pvc-taken-over"}, volumeCR))

				return volumeCR
			}
			before := getVolume()

			response, err := node.NodeGetVolumeStats(context.Background(), &csi.NodeGetVolumeStatsRequest{VolumeId: "pvc-taken-over", VolumePath: "/mount"})
			require.NoError(t, err)
			assert.Equal(t, usage, response.GetUsage())
			assert.True(t, response.GetVolumeCondition().GetAbnormal(), "node-a's md array lacks the other node's partitions")
			assert.Equal(t, before, getVolume())
		})
	}
}
