// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package nodeinfo_test

import (
	"context"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/nodeinfo"
)

// A remote node that selected drives via the "any" wildcard must expose ALL its
// drives in PreSelectedDevices (one MeshStorNodeDevice CR each), not one
// arbitrary drive collapsed by the usedAlias="any" map. localNodeID is set to a
// name absent from the node list so every seeded node is treated as remote and
// no host-network probing (getLocalNodeNetworkAddress) runs.
func TestListNodes_AnyExpandsToAllRemoteDrives(t *testing.T) {
	t.Parallel()

	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, meshstorv1.AddToScheme(scheme))

	remote := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
		Name:   "remote-a",
		Labels: map[string]string{k8s.SelectedBlockDevicesLabelKey: "any"},
	}}
	fresh := &metav1.Time{Time: time.Now()}
	dev := func(device string, size uint16) *meshstorv1.MeshStorNodeDevice {
		return &meshstorv1.MeshStorNodeDevice{
			ObjectMeta: metav1.ObjectMeta{Name: "remote-a-" + device},
			Spec: meshstorv1.MeshStorNodeDeviceSpec{
				Node: "remote-a", Device: device, UsedAlias: "any", SectorSize: size,
			},
			Status: meshstorv1.MeshStorNodeDeviceStatus{BiggestUsableFreeSpace: resource.MustParse("100Gi"), UpdatedAt: fresh},
		}
	}
	cli := k8s.NewClient(fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(remote, dev("nvme0n1", 512), dev("nvme2n1", 4096)).Build())

	result, err := nodeinfo.ListNodes(context.Background(), cli, "not-a-node")
	require.NoError(t, err)

	got := result["remote-a"].PreSelectedDevices
	require.Len(t, got, 2, "any-selected remote node must expose ALL its drives, not one collapsed alias")
	require.Equal(t, "nvme0n1", got[0].Spec.Device) // sorted by Spec.Device
	require.Equal(t, uint16(512), got[0].Spec.SectorSize)
	require.Equal(t, "nvme2n1", got[1].Spec.Device)
	require.Equal(t, uint16(4096), got[1].Spec.SectorSize)
}

// A remote node selected by explicit by-id names must still expose all its
// drives. The dropped nodeDevicesByAlias index used to resolve by-id label
// tokens (CR Device is the kernel name, UsedAlias the by-id token) back to a CR;
// the CR-set source makes that resolution unnecessary. Guards against a
// regression that re-introduces the alias index.
func TestListNodes_ByIDLabelRemoteUsesAllCRs(t *testing.T) {
	t.Parallel()

	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, meshstorv1.AddToScheme(scheme))

	remote := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
		Name:   "remote-b",
		Labels: map[string]string{k8s.SelectedBlockDevicesLabelKey: "nvme-BrandA_111..nvme-BrandB_222"},
	}}
	fresh := &metav1.Time{Time: time.Now()}
	dev := func(device, alias string, size uint16) *meshstorv1.MeshStorNodeDevice {
		return &meshstorv1.MeshStorNodeDevice{
			ObjectMeta: metav1.ObjectMeta{Name: "remote-b-" + device},
			Spec: meshstorv1.MeshStorNodeDeviceSpec{
				Node: "remote-b", Device: device, UsedAlias: alias, SectorSize: size,
			},
			Status: meshstorv1.MeshStorNodeDeviceStatus{BiggestUsableFreeSpace: resource.MustParse("100Gi"), UpdatedAt: fresh},
		}
	}
	cli := k8s.NewClient(fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(remote, dev("nvme0n1", "nvme-BrandA_111", 512), dev("nvme1n1", "nvme-BrandB_222", 4096)).Build())

	result, err := nodeinfo.ListNodes(context.Background(), cli, "not-a-node")
	require.NoError(t, err)

	got := result["remote-b"].PreSelectedDevices
	require.Len(t, got, 2, "by-id-labeled remote node must expose all its CRs (via the CR set, not alias resolution)")
	require.Equal(t, "nvme0n1", got[0].Spec.Device)
	require.Equal(t, uint16(512), got[0].Spec.SectorSize)
	require.Equal(t, "nvme1n1", got[1].Spec.Device)
	require.Equal(t, uint16(4096), got[1].Spec.SectorSize)
}

// Each node needs only its own rebuild settings: ListNodes carries them on the
// local node and leaves every remote node at zero, whatever its annotation says.
//
//nolint:paralleltest // mutates package-level state, must run sequentially
func TestListNodes_RebuildSettingsOnTheLocalNodeOnly(t *testing.T) {
	nodeinfo.SetDefaultRebuildSpeedLimit(400000000)
	nodeinfo.SetRebuildSyncDepth(4)
	t.Cleanup(func() {
		nodeinfo.SetDefaultRebuildSpeedLimit(0)
		nodeinfo.SetRebuildSyncDepth(0)
	})

	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, meshstorv1.AddToScheme(scheme))

	// Neither node has an address, so the probe of the local node's interfaces
	// has nothing to look up and cannot fail on the test host.
	annotations := map[string]string{k8s.RebuildSpeedLimitAnnotationKey: "1G"}
	local := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "local", Annotations: annotations}}
	remote := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "remote", Annotations: annotations}}
	cli := k8s.NewClient(fake.NewClientBuilder().WithScheme(scheme).WithObjects(local, remote).Build())

	result, err := nodeinfo.ListNodes(context.Background(), cli, "local")
	require.NoError(t, err)
	require.Contains(t, result, "local")
	require.Contains(t, result, "remote")
	require.Equal(t, uint64(1000000000), result["local"].RebuildSpeedLimit, "the annotation overrides the default on the local node")
	require.Equal(t, uint(4), result["local"].RebuildSyncDepth)
	require.Zero(t, result["remote"].RebuildSpeedLimit, "a remote node's annotation is not resolved")
	require.Zero(t, result["remote"].RebuildSyncDepth)

	localNode, err := nodeinfo.GetLocalNode(context.Background(), cli, "local")
	require.NoError(t, err)
	require.Equal(t, uint64(1000000000), localNode.RebuildSpeedLimit)
	require.Equal(t, uint(4), localNode.RebuildSyncDepth)
}

// A node without the annotation is the common case: as the local node it gets the
// cluster default, from the node listing and from the single-node lookup alike.
//
//nolint:paralleltest // mutates package-level state, must run sequentially
func TestListNodes_LocalNodeWithoutTheAnnotationGetsTheDefaultRebuildSettings(t *testing.T) {
	nodeinfo.SetDefaultRebuildSpeedLimit(400000000)
	nodeinfo.SetRebuildSyncDepth(4)
	t.Cleanup(func() {
		nodeinfo.SetDefaultRebuildSpeedLimit(0)
		nodeinfo.SetRebuildSyncDepth(0)
	})

	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, meshstorv1.AddToScheme(scheme))

	// The node has no address, so the probe of the local node's interfaces has
	// nothing to look up and cannot fail on the test host.
	local := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "local"}}
	cli := k8s.NewClient(fake.NewClientBuilder().WithScheme(scheme).WithObjects(local).Build())

	result, err := nodeinfo.ListNodes(context.Background(), cli, "local")
	require.NoError(t, err)
	require.Contains(t, result, "local")
	require.Equal(t, uint64(400000000), result["local"].RebuildSpeedLimit, "a node without the annotation gets the cluster default")
	require.Equal(t, uint(4), result["local"].RebuildSyncDepth)

	localNode, err := nodeinfo.GetLocalNode(context.Background(), cli, "local")
	require.NoError(t, err)
	require.Equal(t, uint64(400000000), localNode.RebuildSpeedLimit, "a node without the annotation gets the cluster default")
	require.Equal(t, uint(4), localNode.RebuildSyncDepth)
}

// The relocation reserve of a node is its annotation: the node listing carries
// it for the local node and for a remote one, and so does the single-node lookup.
//
//nolint:paralleltest // mutates package-level state, must run sequentially
func TestListNodes_RelocationReserveFromTheNodeAnnotation(t *testing.T) {
	nodeinfo.SetDefaultRelocationReservePercent(10)
	t.Cleanup(func() { nodeinfo.SetDefaultRelocationReservePercent(0) })

	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, meshstorv1.AddToScheme(scheme))

	// No node has an address, so the probe of the local node's interfaces has
	// nothing to look up and cannot fail on the test host.
	annotations := map[string]string{k8s.RelocationReservePercentAnnotationKey: "30"}
	local := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "local", Annotations: annotations}}
	remote := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "remote", Annotations: annotations}}
	plain := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "plain"}}
	cli := k8s.NewClient(fake.NewClientBuilder().WithScheme(scheme).WithObjects(local, remote, plain).Build())

	result, err := nodeinfo.ListNodes(context.Background(), cli, "local")
	require.NoError(t, err)
	require.Equal(t, uint8(30), result["local"].RelocationReservePercent)
	require.Equal(t, uint8(30), result["remote"].RelocationReservePercent)
	require.Equal(t, uint8(10), result["plain"].RelocationReservePercent, "a node without the annotation gets the cluster default")

	localNode, err := nodeinfo.GetLocalNode(context.Background(), cli, "local")
	require.NoError(t, err)
	require.Equal(t, uint8(30), localNode.RelocationReservePercent)
}

//nolint:paralleltest // patches a package function
func TestListNodes_NetworkLatencyOfRemoteNodes(t *testing.T) {
	patches := gomonkey.ApplyFunc(nodeinfo.GetNetworkLatency, func(nodeID string) time.Duration {
		return time.Duration(len(nodeID)) * time.Millisecond
	})
	defer patches.Reset()

	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, meshstorv1.AddToScheme(scheme))

	// Neither node has an address, so nothing is looked up on the test host.
	cli := k8s.NewClient(fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "local"}},
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "remote-a"}},
	).Build())

	result, err := nodeinfo.ListNodes(context.Background(), cli, "local")
	require.NoError(t, err)
	require.Equal(t, 8*time.Millisecond, result["remote-a"].NetworkLatency)
	require.Zero(t, result["local"].NetworkLatency)
}
