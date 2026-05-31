// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package nodeinfo_test

import (
	"context"
	"testing"
	"time"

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
