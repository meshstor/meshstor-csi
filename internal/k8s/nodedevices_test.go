// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package k8s_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/k8s"
)

const testDeviceName = "node-a-nvme0n1"

func newFakeClientWithDevice(t *testing.T, dev *meshstorv1.MeshStorNodeDevice) *k8s.Client {
	t.Helper()
	scheme := newTestScheme(t)
	builder := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&meshstorv1.MeshStorNodeDevice{})
	if dev != nil {
		builder = builder.WithObjects(dev)
	}

	return k8s.NewClient(builder.Build())
}

func makeDevice(localPartitions uint16) *meshstorv1.MeshStorNodeDevice {
	nodeLabel, err := k8s.GetNodeLabelFromName(testNodeA)
	if err != nil {
		panic(err)
	}

	return &meshstorv1.MeshStorNodeDevice{
		ObjectMeta: metav1.ObjectMeta{
			Name:   testDeviceName,
			Labels: map[string]string{nodeLabel: testNodeA},
		},
		Spec: meshstorv1.MeshStorNodeDeviceSpec{
			Node:   testNodeA,
			Device: "nvme0n1",
		},
		Status: meshstorv1.MeshStorNodeDeviceStatus{
			LocalPartitions: localPartitions,
			UpdatedAt:       &metav1.Time{Time: metav1.Now().Time},
		},
	}
}

func getDevice(t *testing.T, cli *k8s.Client) *meshstorv1.MeshStorNodeDevice {
	t.Helper()
	devices, err := cli.ListNodeDevices(context.Background())
	require.NoError(t, err)
	dev, ok := devices[testNodeA+"-nvme0n1"]
	require.True(t, ok, "device %s should exist", testDeviceName)

	return &dev
}

func TestUpdateDeviceStats_ClearsPartitionCountsOnZero(t *testing.T) {
	t.Parallel()

	seeded := makeDevice(2)
	cli := newFakeClientWithDevice(t, seeded)

	// Simulate a reconcile tick after the last volume on this device was
	// deleted: computed status has all three partition counters at 0.
	// Prior to the RawPatch fix, encoding/json would drop the zero values
	// via omitempty and the fields on the CR would stay at their seeded
	// values.
	fresh := &meshstorv1.MeshStorNodeDevice{
		ObjectMeta: metav1.ObjectMeta{
			Name:   testDeviceName,
			Labels: seeded.Labels,
		},
		Spec: seeded.Spec,
		Status: meshstorv1.MeshStorNodeDeviceStatus{
			LocalPartitions:        0,
			RemotePartitions:       0,
			UnknownPartitions:      0,
			BiggestUsableFreeSpace: resource.MustParse("100Gi"),
			UpdatedAt:              &metav1.Time{Time: metav1.Now().Time},
		},
	}
	err := cli.UpdateDeviceStats(context.Background(), testNodeA, []meshstorv1.MeshStorNodeDevice{*fresh})
	require.NoError(t, err)

	got := getDevice(t, cli)
	assert.Equal(t, uint16(0), got.Status.LocalPartitions,
		"localPartitions must be reset to 0 after all volumes deleted")
	assert.Equal(t, uint16(0), got.Status.RemotePartitions,
		"remotePartitions must be reset to 0 after all volumes deleted")
	assert.Equal(t, uint16(0), got.Status.UnknownPartitions,
		"unknownPartitions must be reset to 0 after all volumes deleted")
	assert.Equal(t, int64(100)*1024*1024*1024, got.Status.BiggestUsableFreeSpace.Value())
}

func TestUpdateDeviceStats_PersistsAndClearsModule(t *testing.T) {
	t.Parallel()

	seeded := makeDevice(0)
	seeded.Status.Module = "stale-version"
	cli := newFakeClientWithDevice(t, seeded)

	withModule := &meshstorv1.MeshStorNodeDevice{
		ObjectMeta: metav1.ObjectMeta{Name: testDeviceName, Labels: seeded.Labels},
		Spec:       seeded.Spec,
		Status: meshstorv1.MeshStorNodeDeviceStatus{
			Module:    "0.1.0-llbitmap-fixes (FF7BC187002FCC164D7301D)",
			UpdatedAt: &metav1.Time{Time: metav1.Now().Time},
		},
	}
	err := cli.UpdateDeviceStats(context.Background(), testNodeA, []meshstorv1.MeshStorNodeDevice{*withModule})
	require.NoError(t, err)
	assert.Equal(t, "0.1.0-llbitmap-fixes (FF7BC187002FCC164D7301D)",
		getDevice(t, cli).Status.Module, "module must be written from computed status")

	// Module unloaded on a later tick: an empty value must clear the stored
	// string. RawPatch writes the key verbatim, so "" overwrites the old value.
	cleared := withModule.DeepCopy()
	cleared.Status.Module = ""
	err = cli.UpdateDeviceStats(context.Background(), testNodeA, []meshstorv1.MeshStorNodeDevice{*cleared})
	require.NoError(t, err)
	assert.Empty(t, getDevice(t, cli).Status.Module,
		"empty module must clear the previously stored value")
}

func TestCheckCapacity_FiltersBySectorSize(t *testing.T) {
	t.Parallel()

	dev := func(node, name string, size uint16) *meshstorv1.MeshStorNodeDevice {
		return &meshstorv1.MeshStorNodeDevice{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec:       meshstorv1.MeshStorNodeDeviceSpec{Node: node, Device: "nvme0n1", SectorSize: size},
			Status:     meshstorv1.MeshStorNodeDeviceStatus{BiggestUsableFreeSpace: resource.MustParse("100Gi")},
		}
	}
	build := func(devs ...*meshstorv1.MeshStorNodeDevice) *k8s.Client {
		b := fake.NewClientBuilder().WithScheme(newTestScheme(t))
		for _, d := range devs {
			b = b.WithObjects(d)
		}

		return k8s.NewClient(b.Build())
	}

	// Two nodes with matching 4096 devices satisfy a 4096, 2-replica volume.
	cli := build(dev("node-a", "a", 4096), dev("node-b", "b", 4096))
	require.NoError(t, cli.CheckCapacity(context.Background(), "", 2, 1, 1<<30, 4096),
		"matching 4096 devices on 2 nodes must satisfy a 4096 volume")

	// 512 devices are a known mismatch for a 4096 volume — fail loudly at admission
	// rather than binding the PVC and stranding at NodeStage.
	cli = build(dev("node-a", "a", 512), dev("node-b", "b", 512))
	require.Error(t, cli.CheckCapacity(context.Background(), "", 2, 1, 1<<30, 4096),
		"512 devices must not satisfy a 4096 volume")

	// Unknown (0) sector size is excluded for a constrained volume — fail loudly
	// at admission rather than binding a PVC that cannot be placed.
	cli = build(dev("node-a", "a", 0), dev("node-b", "b", 0))
	require.Error(t, cli.CheckCapacity(context.Background(), "", 2, 1, 1<<30, 4096),
		"unknown-LBS (0) devices must not satisfy a 4096 volume")
}
