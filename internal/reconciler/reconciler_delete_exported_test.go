// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package reconciler_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/network"
	"github.com/meshstor/meshstor-csi/internal/nodeinfo"
	"github.com/meshstor/meshstor-csi/internal/nvmeof"
	"github.com/meshstor/meshstor-csi/internal/reconciler"
	"github.com/meshstor/meshstor-csi/internal/volume"
	"github.com/meshstor/meshstor-csi/internal/volumeid"
	"github.com/meshstor/meshstor-csi/internal/volumelock"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/pkg/goparted"
)

var (
	// errEnableMissingDevice stands in for nvmet refusing an export whose
	// /dev/disk/by-partuuid link udev has not made yet.
	errEnableMissingDevice = errors.New("write enable: no such file or directory")
	// errWipeStopped ends the stubbed wipe before any GPT edit.
	errWipeStopped = errors.New("test: wipe stopped before the GPT edit")
)

const (
	exportedNode    = "node-a"
	exportedOwner   = "node-owner"
	exportedVolumeX = "pvc-export-fails"
	exportedVolumeY = "pvc-deleting"
	exportedUUIDX   = "44444401-aaaa-44a4-9b2a-07d927c803a7"
	exportedUUIDY   = "44444402-aaaa-44a4-9b2a-07d927c803a7"
)

// exportedDeletingPass is one exporting node with volume X, whose export
// fails, and volume Y, whose partition on this node is Deleting while nvmet
// still exports it. The disk and CR writes are stubbed; the wipe records
// whether Y's namespace still existed, then stops before any GPT edit.
type exportedDeletingPass struct {
	yNamespace         string
	wipeCalls          int
	wipedWhileExported bool
	volumeCRs          []meshstorv1.MeshStorVolume
	desired            []nvmeof.Partition
	volumeLock         *volumelock.Map
}

//nolint:funlen // one fixture: the nvmet tree, two volume CRs and every stub of the pass
func newExportedDeletingPass(t *testing.T) *exportedDeletingPass {
	t.Helper()
	root := t.TempDir()
	savedRoot := nvmeof.TargetRootPath
	nvmeof.TargetRootPath = root
	t.Cleanup(func() { nvmeof.TargetRootPath = savedRoot })

	pass := &exportedDeletingPass{volumeLock: &volumelock.Map{}}
	exportY := nvmeof.Partition{RemoteNodeID: exportedOwner, PartitionUUID: exportedUUIDY, NVMEoFNamespaceID: 2, NVMEoFTransport: network.TransportTCP}
	pass.yNamespace = nvmeof.PartitionNamespacePath(exportY, exportedNode)
	err := os.MkdirAll(pass.yNamespace, 0o750)
	if err != nil {
		t.Fatal(err)
	}
	for name, value := range map[string]string{"device_path": "/dev/disk/by-partuuid/" + exportedUUIDY, "enable": "1"} {
		err = os.WriteFile(filepath.Join(pass.yNamespace, name), []byte(value+"\n"), 0o600)
		if err != nil {
			t.Fatal(err)
		}
	}

	deletingSince := metav1.NewTime(time.Now().Add(-time.Hour))
	volumeX := meshstorv1.MeshStorVolume{}
	volumeX.Name = exportedVolumeX
	volumeX.Status.NodeName = exportedOwner
	volumeX.Status.Partitions = []meshstorv1.MeshStorVolumePartition{{NodeID: exportedNode, NVMEoFNamespaceID: 1, PartitionUUID: exportedUUIDX, State: k8s.StateCreated}}
	volumeY := meshstorv1.MeshStorVolume{}
	volumeY.Name = exportedVolumeY
	volumeY.Status.NodeName = exportedOwner
	volumeY.Status.Partitions = []meshstorv1.MeshStorVolumePartition{{
		NodeID: exportedNode, NVMEoFNamespaceID: 2, PartitionUUID: exportedUUIDY, State: k8s.StateDeleting, UpdatedAt: &deletingSince,
	}}
	pass.volumeCRs = []meshstorv1.MeshStorVolume{volumeX, volumeY}
	pass.desired = []nvmeof.Partition{{RemoteNodeID: exportedOwner, PartitionUUID: exportedUUIDX, NVMEoFNamespaceID: 1, NVMEoFTransport: network.TransportTCP}}

	partitionY := blkid.DeviceInfo{Name: "nvme0n1p2", ParentName: "nvme0n1", DeviceType: blkid.TypePartition, DeviceTransport: blkid.TransportNVME, PartitionUUID: exportedUUIDY}
	patches := gomonkey.ApplyFunc(volume.ConfigureExportPorts,
		func(_ context.Context, _ nodeinfo.NodeInfo) ([]string, []string, error) { return nil, nil, nil })
	patches.ApplyFunc(nvmeof.RekeyHostEntries,
		func(_ nvmeof.AuthenticationKeys) (int, error) { return 0, nil })
	patches.ApplyFunc(nvmeof.ConfigurePartitionExport,
		func(_ nvmeof.Partition, _ []string, _ string, _ nvmeof.AuthenticationKeys) (string, bool, error) {
			return "", false, errEnableMissingDevice
		})
	patches.ApplyFunc(volumeid.FindPartitionsByVolumeID,
		func(_ context.Context, volumeID string) ([]blkid.DeviceInfo, error) {
			if volumeID == exportedVolumeY {
				return []blkid.DeviceInfo{partitionY}, nil
			}

			return nil, nil
		})
	patches.ApplyFunc(devicecache.GetDevices,
		func(_ context.Context) ([]blkid.DeviceInfo, error) { return []blkid.DeviceInfo{partitionY}, nil })
	patches.ApplyFunc(blkid.GetDeviceHolders,
		func(_ string, _ bool) []string { return nil }) // nvmet holds the partition open without a holders entry
	patches.ApplyFunc(goparted.ZeroSuperblock,
		func(_ context.Context, _ string, _ string) error {
			pass.wipeCalls++
			_, statErr := os.Stat(pass.yNamespace)
			pass.wipedWhileExported = pass.wipedWhileExported || statErr == nil

			return errWipeStopped
		})
	patches.ApplyFunc(volume.CleanupLocalVolumeCR,
		func(_ context.Context, _ *k8s.Client, _ string, _ string, _ *meshstorv1.MeshStorVolume, _ []blkid.DeviceInfo) (bool, error) {
			return false, nil
		})
	patchNoSplitBrain(patches)
	t.Cleanup(patches.Reset)

	return pass
}

// run runs the export step and then the delete step, in ReconcileNode's order.
func (pass *exportedDeletingPass) run(beforeDelete func()) {
	keys := nvmeof.AuthenticationKeys{HostKey: "DHHC-1:00:host:", ControllerKey: "DHHC-1:00:ctrl:"}
	_ = volume.ExportPartitions(context.Background(), pass.desired, nodeinfo.NodeInfo{NodeID: exportedNode}, pass.volumeCRs, pass.volumeLock, keys)
	beforeDelete()
	reconciler.ProcessDeletingPartitions(context.Background(), nil, exportedNode, pass.volumeLock, pass.volumeCRs)
}

// An export that fails on volume X must not get volume Y's Deleting
// partition wiped while nvmet still serves it to Y's owner.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestProcessDeletingPartitions_ExportErrorOnAnotherVolumeDoesNotWipeAnExportedPartition(t *testing.T) {
	pass := newExportedDeletingPass(t)

	pass.run(func() {})

	if pass.wipedWhileExported {
		t.Fatalf("volume Y's Deleting partition was wiped (%d wipe call(s)) while nvmet still exported it at %s", pass.wipeCalls, pass.yNamespace)
	}
}

// A CSI call holding volume Y's lock freezes the prune of Y's namespace; the
// lock is free again by the time the delete step takes it. The erase must
// still not run under the export.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestProcessDeletingPartitions_LockHeldDuringThePruneDoesNotWipeAnExportedPartition(t *testing.T) {
	pass := newExportedDeletingPass(t)
	pass.desired = nil
	err := pass.volumeLock.Lock(exportedVolumeY)
	if err != nil {
		t.Fatal(err)
	}

	pass.run(func() { pass.volumeLock.Unlock(exportedVolumeY) })

	if pass.wipedWhileExported {
		t.Fatalf("volume Y's Deleting partition was wiped (%d wipe call(s)) while nvmet still exported it at %s", pass.wipeCalls, pass.yNamespace)
	}
}
