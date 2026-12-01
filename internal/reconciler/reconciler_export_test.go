// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package reconciler //nolint:testpackage // drives CollectPartitionsForExporting and ExportPartitions as ReconcileNode does

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/agiledragon/gomonkey/v2"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/network"
	"github.com/meshstor/meshstor-csi/internal/nodeinfo"
	"github.com/meshstor/meshstor-csi/internal/nvmeof"
	"github.com/meshstor/meshstor-csi/internal/volume"
	"github.com/meshstor/meshstor-csi/internal/volumeid"
	"github.com/meshstor/meshstor-csi/internal/volumelock"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

const (
	servedExporter    = "node-this"
	servedOwner       = "node-owner"
	servedFormerOwner = "node-former-owner"
	servedVolume      = "pvc-served"
	servedUUID        = "33333301-aaaa-44a4-9b2a-07d927c803a7"
	servedSiblingUUID = "33333302-aaaa-44a4-9b2a-07d927c803a7"
	servedNamespaceID = 1

	rescanCreatedVolume = "pvc-00b37c02-6223-45a4-9b2a-07d927c803a7"
	rescanServedVolume  = "pvc-00b37c01-6223-44a4-9b2a-07d927c803a7"
	rescanServedUUID    = "77777701-aaaa-44a4-9b2a-07d927c803a7"
)

// errServedCreate stands in for a hard CreateLocalPartitions failure.
var errServedCreate = errors.New("create partition: input/output error")

// writeExportedNamespace writes the nvmet namespace directory of a partition
// the way ConfigureNamespace leaves it.
func writeExportedNamespace(t *testing.T, namespacePath string, partitionUUID string, enable string) {
	t.Helper()
	err := os.MkdirAll(namespacePath, 0o750)
	if err != nil {
		t.Fatal(err)
	}
	err = os.WriteFile(filepath.Join(namespacePath, "device_path"), []byte("/dev/disk/by-partuuid/"+partitionUUID+"\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}
	err = os.WriteFile(filepath.Join(namespacePath, "enable"), []byte(enable+"\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}
}

// patchExportConfiguration replaces the two calls of ExportPartitions that
// need a real nvmet tree. The export stand-in writes the namespace as the real
// call does, so an export the pass must not make shows up on disk.
func patchExportConfiguration(t *testing.T) {
	t.Helper()
	patches := gomonkey.ApplyFunc(volume.ConfigureExportPorts,
		func(_ context.Context, _ nodeinfo.NodeInfo) ([]string, []string, error) { return nil, nil, nil })
	patches.ApplyFunc(nvmeof.ConfigurePartitionExport,
		func(configured nvmeof.Partition, _ []string, localNodeID string, _ nvmeof.AuthenticationKeys) (string, bool, error) {
			configuredPath := nvmeof.PartitionNamespacePath(configured, localNodeID)
			writeExportedNamespace(t, configuredPath, configured.PartitionUUID, "1")

			return configuredPath, false, nil
		})
	t.Cleanup(patches.Reset)
}

// TestCollectPartitionsForExporting_KeepsWhatAlreadyServesTheOwner runs the
// export step of one reconcile pass on a fake nvmet tree. A pass that cannot
// look a volume's partitions up, cannot create a missing one, finds the volume
// lock busy or finds no address that reaches the owner knows nothing against
// the export that serves the owner: removing it takes a copy away from the
// owner's running md array. It keeps that export and only that one: an export
// to a former owner, of a partition marked Deleting, of a namespace that is not
// enabled or holds another partition goes as before, nothing is exported anew,
// and a scan that works and shows no partition, or shows a local md array
// holding it, still removes the export.
//
//nolint:paralleltest,funlen // gomonkey patches package-level functions; table-driven test is inherently long
func TestCollectPartitionsForExporting_KeepsWhatAlreadyServesTheOwner(t *testing.T) {
	partition := blkid.DeviceInfo{Name: "nvme1n1p3", PartitionUUID: servedUUID}
	found := func() ([]blkid.DeviceInfo, error) { return []blkid.DeviceInfo{partition}, nil }
	failed := func() ([]blkid.DeviceInfo, error) {
		return nil, fmt.Errorf("device scan interrupted: %w", context.DeadlineExceeded)
	}
	held := func() ([]blkid.DeviceInfo, error) {
		heldPartition := partition
		heldPartition.Holders = []string{"ms0"}

		return []blkid.DeviceInfo{heldPartition}, nil
	}
	tests := []struct {
		name           string
		lookup         func() ([]blkid.DeviceInfo, error)
		createError    error
		stripeWidth    int
		lockBusy       bool
		partitionState string
		siblingState   string
		importer       string
		transport      string
		enable         string
		devicePathUUID string
		ownerAddresses string
		wantExported   bool
	}{
		{name: "the scan works", lookup: found, wantExported: true},
		{name: "the scan fails", lookup: failed, wantExported: true},
		{name: "the scan fails, export over RDMA", lookup: failed, transport: network.TransportRDMA, wantExported: true},
		{name: "creating a missing partition fails", lookup: found, stripeWidth: 2, createError: errServedCreate, wantExported: true},
		{name: "the volume lock is busy", lookup: found, stripeWidth: 2, lockBusy: true, wantExported: true},
		{name: "the owner has no address this node reaches", lookup: found, ownerAddresses: "192.168.9.2/24", wantExported: true},
		{name: "the scan fails, export to a former owner", lookup: failed, importer: servedFormerOwner},
		{name: "the scan fails, partition marked Deleting", lookup: failed, partitionState: k8s.StateDeleting},
		{name: "the scan fails, another partition marked Deleting", lookup: failed, siblingState: k8s.StateDeleting, wantExported: true},
		{name: "the scan fails, namespace not enabled", lookup: failed, enable: "0"},
		{name: "the scan fails, namespace holds another partition", lookup: failed, devicePathUUID: servedSiblingUUID},
		{name: "the scan fails, partition not exported yet", lookup: failed, enable: "absent"},
		{name: "the scan works and shows no partition", lookup: func() ([]blkid.DeviceInfo, error) { return nil, nil }},
		{name: "the scan shows a local md array holding the partition", lookup: held},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			savedRoot := nvmeof.TargetRootPath
			nvmeof.TargetRootPath = t.TempDir()
			t.Cleanup(func() { nvmeof.TargetRootPath = savedRoot })

			importer, transport := cmp.Or(tt.importer, servedOwner), cmp.Or(tt.transport, network.TransportTCP)
			namespacePath := nvmeof.PartitionNamespacePath(
				nvmeof.Partition{RemoteNodeID: importer, NVMEoFNamespaceID: servedNamespaceID, NVMEoFTransport: transport}, servedExporter)
			if tt.enable != "absent" {
				writeExportedNamespace(t, namespacePath, cmp.Or(tt.devicePathUUID, servedUUID), cmp.Or(tt.enable, "1"))
			}

			volumeCR := meshstorv1.MeshStorVolume{}
			volumeCR.Name = servedVolume
			volumeCR.Spec.ReplicaCount = 2
			volumeCR.Spec.StripeWidth = max(tt.stripeWidth, 1)
			volumeCR.Status.NodeName = servedOwner
			volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
				{NodeID: servedOwner, NVMEoFNamespaceID: 3, PartitionUUID: "33333303-aaaa-44a4-9b2a-07d927c803a7", State: k8s.StateSynced},
				{NodeID: servedExporter, NVMEoFNamespaceID: servedNamespaceID, PartitionUUID: servedUUID, State: cmp.Or(tt.partitionState, k8s.StateSynced)},
			}
			if tt.stripeWidth > 1 {
				volumeCR.Status.Partitions = append(volumeCR.Status.Partitions,
					meshstorv1.MeshStorVolumePartition{NodeID: servedExporter, NVMEoFNamespaceID: 2, State: k8s.StateRequested})
			}
			// The sibling is exported to the owner like the served partition.
			if tt.siblingState != "" {
				volumeCR.Status.Partitions = append(volumeCR.Status.Partitions,
					meshstorv1.MeshStorVolumePartition{NodeID: servedExporter, NVMEoFNamespaceID: 2, PartitionUUID: servedSiblingUUID, State: tt.siblingState})
				siblingPath := nvmeof.PartitionNamespacePath(
					nvmeof.Partition{RemoteNodeID: servedOwner, NVMEoFNamespaceID: 2, NVMEoFTransport: network.TransportTCP}, servedExporter)
				writeExportedNamespace(t, siblingPath, servedSiblingUUID, "1")
			}
			volumeCRs := []meshstorv1.MeshStorVolume{volumeCR}

			nodes := map[string]nodeinfo.NodeInfo{
				servedExporter: {NodeID: servedExporter, TCPAddresses: "10.0.0.1/24"},
				servedOwner:    {NodeID: servedOwner, TCPAddresses: cmp.Or(tt.ownerAddresses, "10.0.0.2/24")},
			}

			patches := gomonkey.ApplyFunc(volumeid.FindPartitionsByVolumeID,
				func(_ context.Context, _ string) ([]blkid.DeviceInfo, error) { return tt.lookup() })
			patches.ApplyFunc(volume.CreateLocalPartitions,
				func(_ context.Context, _ *meshstorv1.MeshStorVolume, _ nodeinfo.NodeInfo, _ []blkid.DeviceInfo) ([]blkid.DeviceInfo, error) {
					return nil, tt.createError
				})
			t.Cleanup(patches.Reset)
			patchExportConfiguration(t)

			ctx := context.Background()
			locks := &volumelock.Map{}
			if tt.lockBusy && locks.Lock(servedVolume) != nil {
				t.Fatal("the volume lock is already held")
			}
			keys := nvmeof.AuthenticationKeys{HostKey: "DHHC-1:00:host-key-of-the-tick:", ControllerKey: "DHHC-1:00:controller-key-of-the-tick:"}
			partitions := CollectPartitionsForExporting(ctx, nil, servedExporter, locks, volumeCRs, nodes)
			// The holder is done before the prune, which skips a volume still held.
			locks.Unlock(servedVolume)
			err := volume.ExportPartitions(ctx, partitions, nodes[servedExporter], volumeCRs, locks, keys)
			if err != nil {
				t.Fatalf("ExportPartitions() error = %v", err)
			}

			exported, err := filepath.Glob(filepath.Join(nvmeof.TargetRootPath, "subsystems", "*", "namespaces", "*"))
			if err != nil {
				t.Fatal(err)
			}
			var want []string
			if tt.wantExported {
				want = []string{namespacePath}
			}
			if !slices.Equal(exported, want) {
				t.Fatalf("exported namespaces = %v, want %v", exported, want)
			}
		})
	}
}

// TestCollectPartitionsForExporting_KeepsWhatServesTheOwnerWhenARescanFails
// runs the export step over two volumes. A partition created for the first
// drops the pass's scan, so the second volume's lookup scans again, and that
// scan is cut by the pass's deadline, as when a hung drive slows every scan.
// The export that serves the second volume's owner is kept.
//
//nolint:paralleltest,funlen // gomonkey patches package-level functions; two volumes make the setup long
func TestCollectPartitionsForExporting_KeepsWhatServesTheOwnerWhenARescanFails(t *testing.T) {
	savedRoot := nvmeof.TargetRootPath
	nvmeof.TargetRootPath = t.TempDir()
	t.Cleanup(func() { nvmeof.TargetRootPath = savedRoot })
	patchExportConfiguration(t)

	servedPath := nvmeof.PartitionNamespacePath(
		nvmeof.Partition{RemoteNodeID: servedOwner, NVMEoFNamespaceID: servedNamespaceID, NVMEoFTransport: network.TransportTCP}, servedExporter)
	writeExportedNamespace(t, servedPath, rescanServedUUID, "1")

	createdVolumeCR := meshstorv1.MeshStorVolume{}
	createdVolumeCR.Name = rescanCreatedVolume
	createdVolumeCR.Spec.ReplicaCount = 2
	createdVolumeCR.Spec.StripeWidth = 2
	createdVolumeCR.Status.NodeName = servedOwner
	createdVolumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: servedExporter, NVMEoFNamespaceID: 2, State: k8s.StateRequested},
		{NodeID: servedExporter, NVMEoFNamespaceID: 3, State: k8s.StateRequested},
	}
	servedVolumeCR := meshstorv1.MeshStorVolume{}
	servedVolumeCR.Name = rescanServedVolume
	servedVolumeCR.Spec.ReplicaCount = 2
	servedVolumeCR.Spec.StripeWidth = 1
	servedVolumeCR.Status.NodeName = servedOwner
	servedVolumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: servedExporter, NVMEoFNamespaceID: servedNamespaceID, PartitionUUID: rescanServedUUID, State: k8s.StateSynced},
	}
	volumeCRs := []meshstorv1.MeshStorVolume{createdVolumeCR, servedVolumeCR}
	nodes := map[string]nodeinfo.NodeInfo{
		servedExporter: {NodeID: servedExporter, TCPAddresses: "10.0.0.1/24"},
		servedOwner:    {NodeID: servedOwner, TCPAddresses: "10.0.0.2/24"},
	}

	scans := 0
	patches := gomonkey.ApplyFunc(blkid.ProcessAllDevices, func(context.Context) ([]blkid.DeviceInfo, error) {
		scans++
		if scans > 1 {
			return nil, fmt.Errorf("device scan interrupted: %w", context.DeadlineExceeded)
		}

		return []blkid.DeviceInfo{{Name: "nvme1n1p3", DeviceType: blkid.TypePartition, PartitionUUID: rescanServedUUID}}, nil
	})
	// The stand-in creates the first partition, which drops the pass's scan as
	// the real call does, and fails on the second.
	patches.ApplyFunc(volume.CreateLocalPartitions,
		func(ctx context.Context, _ *meshstorv1.MeshStorVolume, _ nodeinfo.NodeInfo, _ []blkid.DeviceInfo) ([]blkid.DeviceInfo, error) {
			devicecache.Invalidate(ctx)

			return nil, errServedCreate
		})
	t.Cleanup(patches.Reset)

	ctx := devicecache.NewContext(context.Background())
	locks := &volumelock.Map{}
	keys := nvmeof.AuthenticationKeys{HostKey: "DHHC-1:00:host-key-of-the-tick:", ControllerKey: "DHHC-1:00:controller-key-of-the-tick:"}
	partitions := CollectPartitionsForExporting(ctx, nil, servedExporter, locks, volumeCRs, nodes)
	err := volume.ExportPartitions(ctx, partitions, nodes[servedExporter], volumeCRs, locks, keys)
	if err != nil {
		t.Fatalf("ExportPartitions() error = %v", err)
	}

	exported, err := filepath.Glob(filepath.Join(nvmeof.TargetRootPath, "subsystems", "*", "namespaces", "*"))
	if err != nil {
		t.Fatal(err)
	}
	if scans != 2 || !slices.Equal(exported, []string{servedPath}) {
		t.Fatalf("%d scans, exported namespaces = %v; want 2 scans and only %s", scans, exported, servedPath)
	}
}

// TestExport_QuarantinedIsNotExportedAndPruned: a quarantined partition with a
// record and no entry stays on disk but leaves the export set, and the prune
// removes the export that still serves the owner, before and after the owner
// asks this node for the new copy at the freed key.
//
//nolint:paralleltest,funlen,gocognit // gomonkey patches package-level functions; one table of the export pass
func TestExport_QuarantinedIsNotExportedAndPruned(t *testing.T) {
	const quarantinedUUID = "33333301-bbbb-44a4-9b2a-07d927c803a7"
	tests := []struct {
		name        string
		thisNodeNew []meshstorv1.MeshStorVolumePartition
		wantCarves  int
	}{
		{name: "no entry on this node"},
		{name: "the new copy is requested", wantCarves: 1, thisNodeNew: []meshstorv1.MeshStorVolumePartition{
			{NodeID: servedExporter, NVMEoFNamespaceID: servedNamespaceID, State: k8s.StateRequested},
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			savedRoot := nvmeof.TargetRootPath
			nvmeof.TargetRootPath = t.TempDir()
			t.Cleanup(func() { nvmeof.TargetRootPath = savedRoot })
			namespacePath := nvmeof.PartitionNamespacePath(
				nvmeof.Partition{RemoteNodeID: servedOwner, NVMEoFNamespaceID: servedNamespaceID, NVMEoFTransport: network.TransportTCP}, servedExporter)
			writeExportedNamespace(t, namespacePath, quarantinedUUID, "1")

			volumeCR := meshstorv1.MeshStorVolume{}
			volumeCR.Name = servedVolume
			volumeCR.Spec.ReplicaCount = 2
			volumeCR.Spec.StripeWidth = 1
			volumeCR.Status.NodeName = servedOwner
			volumeCR.Status.Partitions = append([]meshstorv1.MeshStorVolumePartition{
				{NodeID: servedOwner, NVMEoFNamespaceID: 3, PartitionUUID: "33333301-aaaa-44a4-9b2a-07d927c803a7", State: k8s.StateSynced},
			}, tt.thisNodeNew...)
			volumeCR.Status.QuarantinedPartitions = []meshstorv1.MeshStorVolumePartition{
				{NodeID: servedExporter, PartitionUUID: quarantinedUUID, State: k8s.StateSplitBrain},
			}
			volumeCRs := []meshstorv1.MeshStorVolume{volumeCR}
			nodes := map[string]nodeinfo.NodeInfo{
				servedExporter: {NodeID: servedExporter, TCPAddresses: "10.0.0.1/24"},
				servedOwner:    {NodeID: servedOwner, TCPAddresses: "10.0.0.2/24"},
			}

			exportable := collectExportableUUIDs(volumeCR.Status.Partitions, servedExporter)
			if exportable[quarantinedUUID] {
				t.Fatalf("exportable UUIDs %v, want the quarantined partition left out", exportable)
			}

			var carved [][]blkid.DeviceInfo
			var recorded []string
			patches := gomonkey.ApplyFunc(volumeid.FindPartitionsByVolumeID,
				func(_ context.Context, _ string) ([]blkid.DeviceInfo, error) {
					return []blkid.DeviceInfo{{Name: "nvme1n1p3", DeviceType: blkid.TypePartition, PartitionUUID: quarantinedUUID}}, nil
				})
			patches.ApplyFunc(volume.CreateLocalPartitions,
				func(_ context.Context, _ *meshstorv1.MeshStorVolume, _ nodeinfo.NodeInfo, partitions []blkid.DeviceInfo) ([]blkid.DeviceInfo, error) {
					carved = append(carved, slices.Clone(partitions))

					return nil, nil
				})
			patches.ApplyFunc((*k8s.Client).UpdateVolumeLocalPartition,
				func(_ *k8s.Client, _ context.Context, current *meshstorv1.MeshStorVolume, _ string, partitionUUID string, _ string, _ int64) (*meshstorv1.MeshStorVolume, error) {
					recorded = append(recorded, partitionUUID)

					return current, nil
				})
			t.Cleanup(patches.Reset)
			patchExportConfiguration(t)

			ctx := context.Background()
			locks := &volumelock.Map{}
			keys := nvmeof.AuthenticationKeys{HostKey: "DHHC-1:00:host-key-of-the-tick:", ControllerKey: "DHHC-1:00:controller-key-of-the-tick:"}
			partitions := CollectPartitionsForExporting(ctx, &k8s.Client{}, servedExporter, locks, volumeCRs, nodes)
			if len(recorded) != 0 {
				t.Fatalf("recorded %v, want the quarantined partition never adopted as the new copy", recorded)
			}
			for _, partition := range partitions {
				if partition.PartitionUUID == quarantinedUUID {
					t.Fatalf("export list %+v holds the quarantined partition", partitions)
				}
			}
			if len(carved) != tt.wantCarves {
				t.Fatalf("%d carves, want %d", len(carved), tt.wantCarves)
			}
			for _, handed := range carved {
				if slices.ContainsFunc(handed, func(partition blkid.DeviceInfo) bool { return partition.PartitionUUID == quarantinedUUID }) {
					t.Fatalf("the carve was handed %+v, want the quarantined partition left out", handed)
				}
			}
			err := volume.ExportPartitions(ctx, partitions, nodes[servedExporter], volumeCRs, locks, keys)
			if err != nil {
				t.Fatalf("ExportPartitions() error = %v", err)
			}

			exported, err := filepath.Glob(filepath.Join(nvmeof.TargetRootPath, "subsystems", "*", "namespaces", "*"))
			if err != nil {
				t.Fatal(err)
			}
			if len(exported) != 0 {
				t.Fatalf("exported namespaces = %v, want the quarantined partition's export pruned", exported)
			}
		})
	}
}
