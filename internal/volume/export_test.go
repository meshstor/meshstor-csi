// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/agiledragon/gomonkey/v2"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/network"
	"github.com/meshstor/meshstor-csi/internal/nodeinfo"
	"github.com/meshstor/meshstor-csi/internal/nvmeof"
	"github.com/meshstor/meshstor-csi/internal/volume"
	"github.com/meshstor/meshstor-csi/internal/volumelock"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

var (
	// errRemoveNamespace stands in for a failed nvmet namespace removal.
	errRemoveNamespace = errors.New("configfs: permission denied")
	// errRekey stands in for a host entry the re-key pass could not write.
	errRekey = errors.New("configfs: host entry is not writable")
)

const (
	exportNodeID       = "node-this"
	exportOwnerID      = "node-owner"
	exportLockedVolume = "pvc-locked"
	exportLockedUUID   = "22222201-aaaa-44a4-9b2a-07d927c803a7"
	exportStaleVolume  = "pvc-stale"
	exportStaleUUID    = "22222202-aaaa-44a4-9b2a-07d927c803a7"
)

// exportFixture is a fake nvmet configfs tree with one namespace exporting
// exportLockedUUID and one exporting exportStaleUUID, the CRs that own those
// partitions, and a desired export set that names only exportLockedUUID. The
// stale namespace must always be pruned; what happens to the locked volume's
// namespace and export is what the tests assert. Port configuration and the
// namespace create are stubbed, so only the glob and the removal touch disk.
// The host entry re-key is stubbed too; calls records the order of the
// re-key and the namespace creates.
type exportFixture struct {
	lockedNamespace string
	staleNamespace  string
	exported        []string
	volumeCRs       []meshstorv1.MeshStorVolume
	desired         []nvmeof.Partition
	// keys is a valid key pair for the tick; the stubs never parse it.
	keys         nvmeof.AuthenticationKeys
	exportedWith []nvmeof.AuthenticationKeys
	rekeyedWith  []nvmeof.AuthenticationKeys
	rekeyError   error
	calls        []string
	// onExport runs inside the stubbed namespace create, i.e. while the pass
	// is between its configure and prune loops for everything not yet seen.
	onExport func()
}

func fakeNamespace(t *testing.T, root string, nsid string, partitionUUID string) string {
	t.Helper()
	namespacePath := filepath.Join(root, "subsystems", "nqn.test", "namespaces", nsid)
	err := os.MkdirAll(namespacePath, 0o750)
	if err != nil {
		t.Fatal(err)
	}
	err = os.WriteFile(filepath.Join(namespacePath, "device_path"), []byte("/dev/disk/by-partuuid/"+partitionUUID+"\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	return namespacePath
}

func newExportFixture(t *testing.T) *exportFixture {
	t.Helper()
	root := t.TempDir()
	savedRoot := nvmeof.TargetRootPath
	nvmeof.TargetRootPath = root
	t.Cleanup(func() { nvmeof.TargetRootPath = savedRoot })

	fixture := &exportFixture{
		staleNamespace: fakeNamespace(t, root, "2", exportStaleUUID),
	}
	lockedCR := meshstorv1.MeshStorVolume{}
	lockedCR.Name = exportLockedVolume
	lockedCR.Status.NodeName = exportOwnerID
	lockedCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{{NodeID: exportNodeID, PartitionUUID: exportLockedUUID, NVMEoFNamespaceID: 1}}
	staleCR := meshstorv1.MeshStorVolume{}
	staleCR.Name = exportStaleVolume
	staleCR.Status.NodeName = exportOwnerID
	staleCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{{NodeID: exportNodeID, PartitionUUID: exportStaleUUID, NVMEoFNamespaceID: 2}}
	fixture.volumeCRs = []meshstorv1.MeshStorVolume{lockedCR, staleCR}
	fixture.desired = []nvmeof.Partition{{RemoteNodeID: exportOwnerID, PartitionUUID: exportLockedUUID, NVMEoFNamespaceID: 1, NVMEoFTransport: network.TransportTCP}}
	fixture.lockedNamespace = writeEnabledNamespace(t, nvmeof.PartitionNamespacePath(fixture.desired[0], exportNodeID), exportLockedUUID)
	fixture.keys = nvmeof.AuthenticationKeys{HostKey: "DHHC-1:00:host-key-of-the-tick:", ControllerKey: "DHHC-1:00:controller-key-of-the-tick:"}

	patches := gomonkey.ApplyFunc(volume.ConfigureExportPorts,
		func(_ context.Context, _ nodeinfo.NodeInfo) ([]string, []string, error) { return nil, nil, nil })
	patches.ApplyFunc(nvmeof.RekeyHostEntries,
		func(keys nvmeof.AuthenticationKeys) (int, error) {
			fixture.calls = append(fixture.calls, "RekeyHostEntries")
			fixture.rekeyedWith = append(fixture.rekeyedWith, keys)

			return 0, fixture.rekeyError
		})
	patches.ApplyFunc(nvmeof.ConfigurePartitionExport,
		func(partition nvmeof.Partition, _ []string, _ string, keys nvmeof.AuthenticationKeys) (string, bool, error) {
			fixture.calls = append(fixture.calls, "ConfigurePartitionExport")
			fixture.exported = append(fixture.exported, partition.PartitionUUID)
			fixture.exportedWith = append(fixture.exportedWith, keys)
			if fixture.onExport != nil {
				fixture.onExport()
			}

			return fixture.lockedNamespace, false, nil
		})
	t.Cleanup(patches.Reset)

	return fixture
}

func pathExists(t *testing.T, path string) bool {
	t.Helper()
	_, err := os.Stat(path)
	if err == nil {
		return true
	}
	if errors.Is(err, os.ErrNotExist) {
		return false
	}
	t.Fatal(err)

	return false
}

// A held volume lock means a CSI call on this node owns that volume's state
// right now: a Stage that has removed its own exports, or an Unstage. A tick
// that read the CR before the claim still wants those partitions exported to
// the previous owner; it must neither recreate what the Stage removed nor
// remove what the Stage may still rely on. Frozen: create nothing, remove
// nothing, for that volume only.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestExportPartitions_FreezesALockedVolume(t *testing.T) {
	fixture := newExportFixture(t)
	locks := &volumelock.Map{}
	err := locks.Lock(exportLockedVolume)
	if err != nil {
		t.Fatal(err)
	}

	err = volume.ExportPartitions(context.Background(), fixture.desired, nodeinfo.NodeInfo{NodeID: exportNodeID}, fixture.volumeCRs, locks, fixture.keys)
	if err != nil {
		t.Fatalf("export failed: %v", err)
	}
	if len(fixture.exported) != 0 {
		t.Fatalf("exported %v for a locked volume, want nothing created", fixture.exported)
	}
	if !pathExists(t, fixture.lockedNamespace) {
		t.Fatal("the locked volume's existing namespace was removed")
	}
	if pathExists(t, fixture.staleNamespace) {
		t.Fatal("the unlocked stale namespace was not pruned")
	}
}

// A Stage can take a volume's lock while the pass is already running. Its
// namespaces are not in the desired set (the Stage is on the node that is
// taking the volume), so the prune loop would remove them; a lock seen at
// prune time freezes them just as one seen at configure time does.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestExportPartitions_FreezesAVolumeLockedDuringThePass(t *testing.T) {
	fixture := newExportFixture(t)
	locks := &volumelock.Map{}
	fixture.onExport = func() {
		err := locks.Lock(exportStaleVolume)
		if err != nil {
			t.Error(err)
		}
	}

	err := volume.ExportPartitions(context.Background(), fixture.desired, nodeinfo.NodeInfo{NodeID: exportNodeID}, fixture.volumeCRs, locks, fixture.keys)
	if err != nil {
		t.Fatalf("export failed: %v", err)
	}
	if !slices.Equal(fixture.exported, []string{exportLockedUUID}) {
		t.Fatalf("exported = %v, want the unlocked desired partition %s", fixture.exported, exportLockedUUID)
	}
	if !pathExists(t, fixture.staleNamespace) {
		t.Fatal("the namespace of a volume locked during the pass was pruned")
	}
}

// Without a lock the pass behaves as before: the desired set is exported and
// everything else is pruned.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestExportPartitions_ExportsAndPrunesUnlockedVolumes(t *testing.T) {
	fixture := newExportFixture(t)

	err := volume.ExportPartitions(context.Background(), fixture.desired, nodeinfo.NodeInfo{NodeID: exportNodeID}, fixture.volumeCRs, &volumelock.Map{}, fixture.keys)
	if err != nil {
		t.Fatalf("export failed: %v", err)
	}
	if !slices.Equal(fixture.exported, []string{exportLockedUUID}) {
		t.Fatalf("exported = %v, want %v", fixture.exported, []string{exportLockedUUID})
	}
	if !pathExists(t, fixture.lockedNamespace) {
		t.Fatal("the desired namespace was removed")
	}
	if pathExists(t, fixture.staleNamespace) {
		t.Fatal("the stale namespace was not pruned")
	}
}

// A pass cut after it grew a partition never announced the new size, and no
// later pass grows that partition again. An export that is already in place
// is therefore announced by every pass, or the owner keeps the old size.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestExportPartitions_AnnouncesTheSizeOfAnExistingExportOnEveryPass(t *testing.T) {
	fixture := newExportFixture(t)
	announcement := filepath.Join(fixture.lockedNamespace, "revalidate_size")

	for pass := range 2 {
		err := volume.ExportPartitions(context.Background(), fixture.desired, nodeinfo.NodeInfo{NodeID: exportNodeID}, fixture.volumeCRs, &volumelock.Map{}, fixture.keys)
		if err != nil {
			t.Fatalf("export failed: %v", err)
		}
		if !pathExists(t, announcement) {
			t.Fatalf("pass %d did not announce the size of the exported partition", pass+1)
		}
		err = os.Remove(announcement)
		if err != nil {
			t.Fatal(err)
		}
	}
}

// Without keys no host entry can be keyed, so nothing new is exported; an
// export that already serves its importer stays in place, and everything
// outside the desired set is still pruned.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestExportPartitions_KeepsExportsWhenKeysUnavailable(t *testing.T) {
	fixture := newExportFixture(t)
	// The namespace the desired export really owns, where a previous tick created it.
	desiredNamespace := nvmeof.PartitionNamespacePath(fixture.desired[0], exportNodeID)
	err := os.MkdirAll(desiredNamespace, 0o750)
	if err != nil {
		t.Fatal(err)
	}
	err = os.WriteFile(filepath.Join(desiredNamespace, "device_path"), []byte("/dev/disk/by-partuuid/"+exportLockedUUID+"\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	err = volume.ExportPartitions(context.Background(), fixture.desired, nodeinfo.NodeInfo{NodeID: exportNodeID}, fixture.volumeCRs, &volumelock.Map{}, nvmeof.AuthenticationKeys{})
	if err != nil {
		t.Fatalf("export failed: %v", err)
	}
	if len(fixture.exported) != 0 {
		t.Fatalf("exported %v without keys, want nothing configured", fixture.exported)
	}
	if len(fixture.rekeyedWith) != 0 {
		t.Fatalf("re-keyed host entries %d times without keys, want never", len(fixture.rekeyedWith))
	}
	if !pathExists(t, desiredNamespace) {
		t.Fatal("the desired partition's existing export was removed")
	}
	if pathExists(t, fixture.staleNamespace) {
		t.Fatal("the stale namespace was not pruned")
	}
}

// Every host entry on the node gets the tick's keys before any export is
// configured, and each export is configured with those same keys.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestExportPartitions_RekeysEveryHostEntryWithTheTickKeys(t *testing.T) {
	fixture := newExportFixture(t)

	err := volume.ExportPartitions(context.Background(), fixture.desired, nodeinfo.NodeInfo{NodeID: exportNodeID}, fixture.volumeCRs, &volumelock.Map{}, fixture.keys)
	if err != nil {
		t.Fatalf("export failed: %v", err)
	}
	wantCalls := []string{"RekeyHostEntries", "ConfigurePartitionExport"}
	if !slices.Equal(fixture.calls, wantCalls) {
		t.Fatalf("calls = %v, want %v", fixture.calls, wantCalls)
	}
	if !slices.Equal(fixture.rekeyedWith, []nvmeof.AuthenticationKeys{fixture.keys}) {
		t.Fatal("the re-key pass did not receive the tick's keys")
	}
	if !slices.Equal(fixture.exportedWith, []nvmeof.AuthenticationKeys{fixture.keys}) {
		t.Fatal("the export was not configured with the tick's keys")
	}
}

// One unwritable host entry must not stop every export and unexport on the
// node: the pass logs the re-key failure and goes on.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestExportPartitions_ContinuesWhenRekeyFails(t *testing.T) {
	fixture := newExportFixture(t)
	fixture.rekeyError = errors.Join(errRekey)

	err := volume.ExportPartitions(context.Background(), fixture.desired, nodeinfo.NodeInfo{NodeID: exportNodeID}, fixture.volumeCRs, &volumelock.Map{}, fixture.keys)
	if err != nil {
		t.Fatalf("export failed: %v", err)
	}
	if !slices.Equal(fixture.exported, []string{exportLockedUUID}) {
		t.Fatalf("exported = %v, want %v", fixture.exported, []string{exportLockedUUID})
	}
	if pathExists(t, fixture.staleNamespace) {
		t.Fatal("the stale namespace was not pruned")
	}
}

// Every one of this node's partitions of the volume leaves the export set
// before the array is built on it, so a previous owner that still has one open
// over NVMe-oF cannot write into a member of the new array.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestUnexportLocalPartitions_RemovesEveryNamespace(t *testing.T) {
	removed := []string{}
	patches := gomonkey.ApplyFunc(nvmeof.RemoveNamespaceByPartitionUUID, func(partitionUUID string) (bool, error) {
		removed = append(removed, partitionUUID)

		return true, nil
	})
	t.Cleanup(patches.Reset)
	localPartitions := []blkid.DeviceInfo{
		{Name: "nvme0n1p1", PartitionUUID: "11111101-aaaa-44a4-9b2a-07d927c803a7"},
		{Name: "nvme1n1p1", PartitionUUID: "11111102-aaaa-44a4-9b2a-07d927c803a7"},
	}

	err := volume.UnexportLocalPartitions(context.Background(), localPartitions, "node-this")
	if err != nil {
		t.Fatalf("unexport failed: %v", err)
	}
	want := []string{localPartitions[0].PartitionUUID, localPartitions[1].PartitionUUID}
	if !slices.Equal(removed, want) {
		t.Fatalf("removed = %v, want %v", removed, want)
	}
}

// A removal that fails leaves a namespace possibly open on the previous owner;
// the error wraps the cause and names the partition so the Stage fails closed.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestUnexportLocalPartitions_FailsClosedAndNamesThePartition(t *testing.T) {
	patches := gomonkey.ApplyFunc(nvmeof.RemoveNamespaceByPartitionUUID, func(_ string) (bool, error) { return false, errRemoveNamespace })
	t.Cleanup(patches.Reset)
	localPartitions := []blkid.DeviceInfo{{Name: "nvme0n1p1", PartitionUUID: "11111101-aaaa-44a4-9b2a-07d927c803a7"}}

	err := volume.UnexportLocalPartitions(context.Background(), localPartitions, "node-this")
	if !errors.Is(err, errRemoveNamespace) {
		t.Fatalf("err = %v, want it to wrap the removal error", err)
	}
	if !strings.Contains(err.Error(), "11111101-aaaa-44a4-9b2a-07d927c803a7@node-this") {
		t.Fatalf("err = %q, want it to name the partition", err)
	}
}

func TestConfigurePortsForTransport_EmptyAddresses(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	portIDs, nextPort := volume.ConfigurePortsForTransport(ctx, "", network.TransportTCP, map[string]string{}, 1)
	if len(portIDs) != 0 {
		t.Fatalf("expected 0 ports, got %d", len(portIDs))
	}
	if nextPort != 1 {
		t.Fatalf("nextPort=%d, want 1", nextPort)
	}
}

func TestConfigurePortsForTransport_ExistingPortReused(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	existing := map[string]string{
		"10.0.0.1:4420": "3",
		"10.0.0.2:4420": "4",
	}
	portIDs, nextPort := volume.ConfigurePortsForTransport(ctx, "10.0.0.1,10.0.0.2", network.TransportTCP, existing, 10)
	if len(portIDs) != 2 {
		t.Fatalf("expected 2 ports, got %d", len(portIDs))
	}
	if portIDs[0] != "3" || portIDs[1] != "4" {
		t.Fatalf("portIDs=%v, want [3, 4]", portIDs)
	}
	// No new ports were created, so nextPort should be unchanged
	if nextPort != 10 {
		t.Fatalf("nextPort=%d, want 10", nextPort)
	}
	// Existing ports should be consumed (deleted from map)
	if len(existing) != 0 {
		t.Fatalf("existing ports should be consumed, got %d remaining", len(existing))
	}
}

func TestConfigurePortsForTransport_RDMAExistingPortReused(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	existing := map[string]string{
		"192.168.1.1:4421": "7",
	}
	portIDs, nextPort := volume.ConfigurePortsForTransport(ctx, "192.168.1.1", network.TransportRDMA, existing, 10)
	if len(portIDs) != 1 {
		t.Fatalf("expected 1 port, got %d", len(portIDs))
	}
	if portIDs[0] != "7" {
		t.Fatalf("portID=%q, want %q", portIDs[0], "7")
	}
	if nextPort != 10 {
		t.Fatalf("nextPort=%d, want 10", nextPort)
	}
}

func TestConfigurePortsForTransport_CIDRStripped(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	existing := map[string]string{
		"10.0.0.1:4420": "5",
	}
	portIDs, _ := volume.ConfigurePortsForTransport(ctx, "10.0.0.1/24", network.TransportTCP, existing, 10)
	if len(portIDs) != 1 {
		t.Fatalf("expected 1 port, got %d", len(portIDs))
	}
	if portIDs[0] != "5" {
		t.Fatalf("portID=%q, want %q", portIDs[0], "5")
	}
}
