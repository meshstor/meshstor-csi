// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package reconciler_test

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"testing/synctest"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/mdraid"
	"github.com/meshstor/meshstor-csi/internal/nodeinfo"
	"github.com/meshstor/meshstor-csi/internal/nvmeof"
	"github.com/meshstor/meshstor-csi/internal/reconciler"
	"github.com/meshstor/meshstor-csi/internal/volume"
	"github.com/meshstor/meshstor-csi/internal/volumeid"
	"github.com/meshstor/meshstor-csi/internal/volumelock"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

var errNoAnswer = errors.New("nvme connect failed: failed to write to nvme-fabrics device")

// newSilentNodeVolume returns a volume of node-a whose second partition is on
// remoteNodeID and out of the md array.
func newSilentNodeVolume(t *testing.T, index int, remoteNodeID string) *meshstorv1.MeshStorVolume {
	t.Helper()
	name := fmt.Sprintf("pvc-%08d-1111-4222-8333-%012d", index, index)
	label, err := k8s.GetNodeLabelFromName("node-a")
	require.NoError(t, err)
	now := metav1.Now()
	column := 1
	volumeCR := &meshstorv1.MeshStorVolume{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{label: "node-a"}}}
	volumeCR.Spec.ReplicaCount = 2
	volumeCR.Spec.StripeWidth = 1
	volumeCR.Spec.FormattedAt = &now
	volumeCR.Status.NodeName = "node-a"
	nsid := uint32(index + 1) //nolint:gosec // a small test index
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: "node-a", PartitionUUID: "77777701-aaaa-" + volumeid.GetVolumeIDSuffix(name, 18, 40), NVMEoFNamespaceID: nsid, State: k8s.StateSynced, Column: &column, UpdatedAt: &now},
		{NodeID: remoteNodeID, PartitionUUID: "77777701-bbbb-" + volumeid.GetVolumeIDSuffix(name, 18, 40), NVMEoFNamespaceID: nsid, State: k8s.StateMissing, Column: &column, UpdatedAt: &now},
	}

	return volumeCR
}

// node-b does not answer and holds 35 partitions; node-c is healthy and has
// just come back. The pass must still connect node-c, add its partition back
// to the md array and write the heartbeat, all within its 30 s.
//
//nolint:paralleltest,funlen // gomonkey patches process-global state; one long list of stubs around the pass
func TestReconcileNode_SilentNodeDoesNotBlockAHealthyNode(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const silentPartitions = 35
		scheme := runtime.NewScheme()
		require.NoError(t, meshstorv1.AddToScheme(scheme))
		builder := fake.NewClientBuilder().WithScheme(scheme)
		for index := range silentPartitions {
			builder = builder.WithObjects(newSilentNodeVolume(t, index, "node-b"))
		}
		healthyVolume := newSilentNodeVolume(t, silentPartitions, "node-c")
		k8sClient := k8s.NewClient(builder.WithObjects(healthyVolume).Build())
		localPartition, remotePartition := healthyVolume.Status.Partitions[0], healthyVolume.Status.Partitions[1]
		mdDeviceUUID := volumeid.GetMDDeviceUUID(healthyVolume.Name)

		healthyNodeConnected := false
		patches := gomonkey.ApplyFunc(nvmeof.Connect, func(ctx context.Context, _, _, _, remoteAddress, _ string, _ nvmeof.AuthenticationKeys) error {
			if remoteAddress == "10.0.0.3" {
				healthyNodeConnected = ctx.Err() == nil

				return ctx.Err()
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(3070 * time.Millisecond):
				return errNoAnswer
			}
		})
		t.Cleanup(patches.Reset)
		patches.ApplyFunc(blkid.ProcessAllDevices, func(ctx context.Context) ([]blkid.DeviceInfo, error) {
			devices := []blkid.DeviceInfo{
				{Name: "nvme0n1p1", DeviceType: blkid.TypePartition, PartitionUUID: localPartition.PartitionUUID, MDUUID: mdDeviceUUID, Holders: []string{"md0"}},
				{
					Name: "md0", DeviceType: "raid1", MDUUID: mdDeviceUUID, MDState: "clean", MDRaidDisks: 2, MDCopies: 2, MDAction: "idle",
					MDMembers: map[string]string{"nvme0n1p1": mdraid.MemberStateInSync}, MDMemberSlots: map[string]int{"nvme0n1p1": 0},
				},
			}
			if healthyNodeConnected {
				devices = append(devices, blkid.DeviceInfo{
					Name: "nvme7n1", DeviceType: blkid.TypeDisk, DeviceTransport: blkid.TransportNVMEoF, PartitionUUID: remotePartition.PartitionUUID,
					NVMEoFNamespaceID: remotePartition.NVMEoFNamespaceID, NVMEoFQualifiedName: nvmeof.SubsystemQualifiedName("tcp", "node-c", "node-a"),
				})
			}

			return devices, ctx.Err()
		})
		patches.ApplyFunc(nvmeof.ListConnectedSubsystems, func() (map[string]string, error) { return map[string]string{}, nil })
		patches.ApplyFunc(nvmeof.MeasureControllerLatency, func(ctx context.Context, _ string) (time.Duration, error) { return time.Millisecond, ctx.Err() })
		patches.ApplyMethod(reflect.TypeFor[*blkid.DeviceInfo](), "ExamineMDSuperblock", func(_ *blkid.DeviceInfo, ctx context.Context) (blkid.MDSuperblock, error) {
			return blkid.MDSuperblock{Events: 100, Role: "Active device 1"}, ctx.Err()
		})
		patches.ApplyFunc(nodeinfo.ListNodes, func(context.Context, *k8s.Client, string) (map[string]nodeinfo.NodeInfo, error) {
			return map[string]nodeinfo.NodeInfo{
				"node-a": {NodeID: "node-a", IsLocal: true, Ready: true, IsTCPReachable: true, TCPAddresses: "10.0.0.1"},
				"node-b": {NodeID: "node-b", Ready: true, IsTCPReachable: true, TCPAddresses: "10.0.0.2"},
				"node-c": {NodeID: "node-c", Ready: true, IsTCPReachable: true, TCPAddresses: "10.0.0.3"},
			}, nil
		})
		patches.ApplyMethod(reflect.TypeFor[*k8s.Client](), "GetNVMeoFAuthenticationKeys",
			func(*k8s.Client, context.Context, types.NamespacedName) (nvmeof.AuthenticationKeys, error) {
				return nvmeof.AuthenticationKeys{HostKey: "host", ControllerKey: "controller"}, nil
			})
		// The steps before the connects work on the devices of the test host.
		patches.ApplyFunc(volume.StopMDDevices, func(context.Context, string, *k8s.Client, *volumelock.Map) error { return nil })
		patches.ApplyFunc(nodeinfo.MeasureNetworkLatency, func(context.Context, map[string]nodeinfo.NodeInfo) {})
		patches.ApplyFunc(reconciler.ApplyRebuildThrottle, func(context.Context, nodeinfo.NodeInfo) {})
		patches.ApplyFunc(volume.ExportPartitions, func(context.Context, []nvmeof.Partition, nodeinfo.NodeInfo, []meshstorv1.MeshStorVolume, *volumelock.Map, nvmeof.AuthenticationKeys) error {
			return nil
		})
		patches.ApplyFunc(volume.ProcessPartitionReplacement, func(context.Context, *k8s.Client, *meshstorv1.MeshStorVolume, blkid.DeviceInfo, string, map[string]nodeinfo.NodeInfo) error {
			return nil
		})
		patches.ApplyFunc(volume.HoldSplitBrainCopy, func(context.Context, volume.SplitBrainClient, string, string, *blkid.DeviceInfo) bool { return false })
		var readded []string
		patches.ApplyFunc(volume.ReAddPartitionsToMDDevice, func(ctx context.Context, _, _, _ string, partitions []blkid.DeviceInfo) error {
			for _, partition := range partitions {
				readded = append(readded, partition.PartitionUUID)
			}

			return ctx.Err()
		})
		patches.ApplyMethod(reflect.TypeFor[nodeinfo.NodeInfo](), "GetSelectedBlockDevicesWithStatus",
			func(_ nodeinfo.NodeInfo, ctx context.Context, _ []meshstorv1.MeshStorVolume, _ uint64, _ map[string]struct{}) ([]meshstorv1.MeshStorNodeDevice, error) {
				return nil, ctx.Err()
			})
		heartbeatWritten := false
		patches.ApplyMethod(reflect.TypeFor[*k8s.Client](), "UpdateDeviceStats", func(_ *k8s.Client, ctx context.Context, _ string, _ []meshstorv1.MeshStorNodeDevice) error {
			heartbeatWritten = ctx.Err() == nil

			return ctx.Err()
		})

		ctx, cancel := context.WithTimeout(devicecache.NewContext(t.Context()), 30*time.Second)
		defer cancel()
		startTime := time.Now()
		reconciler.ReconcileNode(ctx, k8sClient, "node-a", &volumelock.Map{}, types.NamespacedName{})

		require.True(t, healthyNodeConnected, "node-c was not connected")
		require.Equal(t, []string{remotePartition.PartitionUUID}, readded)
		require.True(t, heartbeatWritten, "no heartbeat")
		require.Less(t, time.Since(startTime), 5*time.Second)
	})
}
