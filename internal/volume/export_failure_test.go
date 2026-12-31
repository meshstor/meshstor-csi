// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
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
	// errHostAccess stands in for a configfs write of an export that fails.
	errHostAccess = errors.New("write attr_allow_any_host: permission denied")
	// errPortsUnreadable stands in for a failed port setup.
	errPortsUnreadable = errors.New("read ports: permission denied")
)

const (
	failureOldOwnerID = "node-old-owner"
	failureUUID       = "55555501-aaaa-44a4-9b2a-07d927c803a7"
	failureSecondUUID = "55555502-aaaa-44a4-9b2a-07d927c803a7"
	failureThirdUUID  = "55555503-aaaa-44a4-9b2a-07d927c803a7"
	failureStaleUUID  = "55555504-aaaa-44a4-9b2a-07d927c803a7"
)

// exportFailurePass is a fake nvmet tree with every namespace at the path the
// driver itself uses (nvmeof.PartitionNamespacePath), and stubs for the port
// setup, the re-key and ConfigurePartitionExport. The export stub fails for
// the partitions in failing and writes an enabled namespace for the others.
type exportFailurePass struct {
	exported []string
	failing  map[string]error
	portErr  error
}

func newExportFailurePass(t *testing.T) *exportFailurePass {
	t.Helper()
	root := t.TempDir()
	savedRoot := nvmeof.TargetRootPath
	nvmeof.TargetRootPath = root
	t.Cleanup(func() { nvmeof.TargetRootPath = savedRoot })

	pass := &exportFailurePass{failing: map[string]error{}}
	patches := gomonkey.ApplyFunc(volume.ConfigureExportPorts,
		func(_ context.Context, _ nodeinfo.NodeInfo) ([]string, []string, error) {
			return nil, nil, pass.portErr
		})
	patches.ApplyFunc(nvmeof.RekeyHostEntries,
		func(_ nvmeof.AuthenticationKeys) (int, error) { return 0, nil })
	patches.ApplyFunc(nvmeof.ConfigurePartitionExport,
		func(partition nvmeof.Partition, _ []string, localNodeID string, _ nvmeof.AuthenticationKeys) (string, bool, error) {
			failure := pass.failing[partition.PartitionUUID]
			if failure != nil {
				return "", false, failure
			}
			namespacePath := writeEnabledNamespace(t, nvmeof.PartitionNamespacePath(partition, localNodeID), partition.PartitionUUID)
			pass.exported = append(pass.exported, partition.PartitionUUID)

			return namespacePath, true, nil
		})
	t.Cleanup(patches.Reset)

	return pass
}

//nolint:gochecknoglobals // the exporting node every test of this file runs on
var failureNode = nodeinfo.NodeInfo{NodeID: exportNodeID}

func failureKeys() nvmeof.AuthenticationKeys {
	return nvmeof.AuthenticationKeys{HostKey: "DHHC-1:00:host:", ControllerKey: "DHHC-1:00:ctrl:"}
}

// writeEnabledNamespace writes an enabled namespace exporting partitionUUID.
func writeEnabledNamespace(t *testing.T, namespacePath string, partitionUUID string) string {
	t.Helper()
	err := os.MkdirAll(namespacePath, 0o750)
	if err != nil {
		t.Fatal(err)
	}
	for name, value := range map[string]string{"device_path": "/dev/disk/by-partuuid/" + partitionUUID, "enable": "1"} {
		err = os.WriteFile(filepath.Join(namespacePath, name), []byte(value+"\n"), 0o600)
		if err != nil {
			t.Fatal(err)
		}
	}

	return namespacePath
}

func failurePartition(partitionUUID string, owner string, nsid uint32) nvmeof.Partition {
	return nvmeof.Partition{RemoteNodeID: owner, PartitionUUID: partitionUUID, NVMEoFNamespaceID: nsid, NVMEoFTransport: network.TransportTCP}
}

func failureCR(partitionUUID string, nsid uint32) meshstorv1.MeshStorVolume {
	volumeCR := meshstorv1.MeshStorVolume{}
	volumeCR.Name = "pvc-" + partitionUUID[:8]
	volumeCR.Status.NodeName = exportOwnerID
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{{NodeID: exportNodeID, PartitionUUID: partitionUUID, NVMEoFNamespaceID: nsid}}

	return volumeCR
}

// A size that cannot be announced is reported, but the export itself works:
// it stays, and the partitions after it are still exported and announced.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestExportPartitions_FailedAnnouncementIsReportedAndKeepsTheExport(t *testing.T) {
	newExportFailurePass(t)
	failing := failurePartition(failureUUID, exportOwnerID, 1)
	second := failurePartition(failureSecondUUID, exportOwnerID, 2)
	failingNamespace := nvmeof.PartitionNamespacePath(failing, exportNodeID)
	// A directory in place of the attribute makes the write fail.
	err := os.MkdirAll(filepath.Join(failingNamespace, "revalidate_size"), 0o750)
	if err != nil {
		t.Fatal(err)
	}
	volumeCRs := []meshstorv1.MeshStorVolume{failureCR(failureUUID, 1), failureCR(failureSecondUUID, 2)}

	err = volume.ExportPartitions(context.Background(), []nvmeof.Partition{failing, second}, failureNode, volumeCRs, &volumelock.Map{}, failureKeys())

	if !errors.Is(err, nvmeof.ErrWriteConfigValue) {
		t.Fatalf("error = %v, want the failed announcement", err)
	}
	if !pathExists(t, failingNamespace) {
		t.Fatal("the export whose size could not be announced was removed")
	}
	if !pathExists(t, filepath.Join(nvmeof.PartitionNamespacePath(second, exportNodeID), "revalidate_size")) {
		t.Fatal("the size of the partition after the failed one was not announced")
	}
}

// One failed export must not hold back the exports after it or the prune.
// The failed partition's own export still serves the owner and stays, and
// the failure is still reported.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestExportPartitions_FailedExportKeepsItsOwnExportAndPrunesTheRest(t *testing.T) {
	pass := newExportFailurePass(t)
	failing := failurePartition(failureUUID, exportOwnerID, 1)
	stale := failurePartition(failureStaleUUID, exportOwnerID, 4)
	failingNamespace := writeEnabledNamespace(t, nvmeof.PartitionNamespacePath(failing, exportNodeID), failureUUID)
	staleNamespace := writeEnabledNamespace(t, nvmeof.PartitionNamespacePath(stale, exportNodeID), failureStaleUUID)
	pass.failing[failureUUID] = errHostAccess
	desired := []nvmeof.Partition{
		failing,
		failurePartition(failureSecondUUID, exportOwnerID, 2),
		failurePartition(failureThirdUUID, exportOwnerID, 3),
	}
	volumeCRs := []meshstorv1.MeshStorVolume{
		failureCR(failureUUID, 1), failureCR(failureSecondUUID, 2),
		failureCR(failureThirdUUID, 3), failureCR(failureStaleUUID, 4),
	}

	err := volume.ExportPartitions(context.Background(), desired, failureNode, volumeCRs, &volumelock.Map{}, failureKeys())

	if !errors.Is(err, errHostAccess) {
		t.Errorf("err = %v, want the failed export reported", err)
	}
	want := []string{failureSecondUUID, failureThirdUUID}
	if !slices.Equal(pass.exported, want) {
		t.Errorf("exported = %v, want %v: one failed export must not starve the partitions after it", pass.exported, want)
	}
	if pathExists(t, staleNamespace) {
		t.Errorf("the namespace %s of a partition no longer desired was not pruned", staleNamespace)
	}
	if !pathExists(t, failingNamespace) {
		t.Errorf("the failed partition's own export %s, which still serves the owner, was pruned", failingNamespace)
	}
}

// Namespaces need no port: a failed port setup does not skip the prune or
// remove an export that serves the owner.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestExportPartitions_FailedPortSetupStillPrunes(t *testing.T) {
	pass := newExportFailurePass(t)
	pass.portErr = errPortsUnreadable
	served := failurePartition(failureSecondUUID, exportOwnerID, 2)
	stale := failurePartition(failureStaleUUID, exportOwnerID, 4)
	servedNamespace := writeEnabledNamespace(t, nvmeof.PartitionNamespacePath(served, exportNodeID), failureSecondUUID)
	staleNamespace := writeEnabledNamespace(t, nvmeof.PartitionNamespacePath(stale, exportNodeID), failureStaleUUID)
	volumeCRs := []meshstorv1.MeshStorVolume{failureCR(failureSecondUUID, 2), failureCR(failureStaleUUID, 4)}

	err := volume.ExportPartitions(context.Background(), []nvmeof.Partition{served}, failureNode, volumeCRs, &volumelock.Map{}, failureKeys())

	if !errors.Is(err, errPortsUnreadable) {
		t.Errorf("err = %v, want the failed port setup reported", err)
	}
	if pathExists(t, staleNamespace) {
		t.Errorf("a failed port setup skipped the prune: %s is still there", staleNamespace)
	}
	if !pathExists(t, servedNamespace) {
		t.Errorf("a failed port setup removed the export %s that serves the owner", servedNamespace)
	}
}

// One namespace that cannot be removed does not end the prune.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestExportPartitions_FailedNamespaceRemovalDoesNotEndThePrune(t *testing.T) {
	newExportFailurePass(t)
	// NSID 1 sorts before NSID 4 in the prune's glob.
	stuck := failurePartition(failureThirdUUID, exportOwnerID, 1)
	stale := failurePartition(failureStaleUUID, exportOwnerID, 4)
	stuckNamespace := writeEnabledNamespace(t, nvmeof.PartitionNamespacePath(stuck, exportNodeID), failureThirdUUID)
	staleNamespace := writeEnabledNamespace(t, nvmeof.PartitionNamespacePath(stale, exportNodeID), failureStaleUUID)
	patches := gomonkey.ApplyFunc(os.RemoveAll, func(path string) error {
		if path == stuckNamespace {
			return errRemoveNamespace
		}
		entries, err := os.ReadDir(path)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			err = os.Remove(filepath.Join(path, entry.Name()))
			if err != nil {
				return err
			}
		}

		return os.Remove(path)
	})
	t.Cleanup(patches.Reset)

	volumeCRs := []meshstorv1.MeshStorVolume{failureCR(failureThirdUUID, 1), failureCR(failureStaleUUID, 4)}

	err := volume.ExportPartitions(context.Background(), nil, failureNode, volumeCRs, &volumelock.Map{}, failureKeys())

	if !errors.Is(err, errRemoveNamespace) {
		t.Errorf("err = %v, want the failed removal of %s reported", err, stuckNamespace)
	}
	if pathExists(t, staleNamespace) {
		t.Errorf("one failed namespace removal ended the prune: %s is still there", staleNamespace)
	}
}

// The export to a former owner goes even when the export to the current
// owner fails: the prune is that former owner's only fence.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestExportPartitions_FailedExportStillUnexportsAFormerOwner(t *testing.T) {
	pass := newExportFailurePass(t)
	toOwner := failurePartition(failureUUID, exportOwnerID, 1)
	toFormerOwner := failurePartition(failureUUID, failureOldOwnerID, 1)
	formerOwnerNamespace := writeEnabledNamespace(t, nvmeof.PartitionNamespacePath(toFormerOwner, exportNodeID), failureUUID)
	pass.failing[failureUUID] = errHostAccess

	_ = volume.ExportPartitions(context.Background(), []nvmeof.Partition{toOwner}, failureNode, []meshstorv1.MeshStorVolume{failureCR(failureUUID, 1)}, &volumelock.Map{}, failureKeys())

	if pathExists(t, formerOwnerNamespace) {
		t.Errorf("the export %s to the former owner stayed because the export to the current owner failed", formerOwnerNamespace)
	}
}

// A partition is never exported to two nodes: the pass that finds it exported
// to a former owner only removes that export, and the next pass exports it to
// the owner. Another partition of the same pass does not wait.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestExportPartitions_ExportsAMovedPartitionOnlyAfterItsFormerExportIsGone(t *testing.T) {
	pass := newExportFailurePass(t)
	formerNamespace := writeEnabledNamespace(t, nvmeof.PartitionNamespacePath(failurePartition(failureUUID, failureOldOwnerID, 1), exportNodeID), failureUUID)
	desired := []nvmeof.Partition{failurePartition(failureUUID, exportOwnerID, 1), failurePartition(failureSecondUUID, exportOwnerID, 2)}
	volumeCRs := []meshstorv1.MeshStorVolume{failureCR(failureUUID, 1), failureCR(failureSecondUUID, 2)}

	err := volume.ExportPartitions(context.Background(), desired, failureNode, volumeCRs, &volumelock.Map{}, failureKeys())
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(pass.exported, []string{failureSecondUUID}) {
		t.Errorf("exported = %v, want only %s: the former owner had %s when the pass started", pass.exported, failureSecondUUID, failureUUID)
	}
	if pathExists(t, formerNamespace) {
		t.Errorf("the export %s to the former owner was not removed", formerNamespace)
	}

	pass.exported = nil
	err = volume.ExportPartitions(context.Background(), desired, failureNode, volumeCRs, &volumelock.Map{}, failureKeys())
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(pass.exported, failureUUID) {
		t.Errorf("exported = %v, want %s in the pass after its former export was removed", pass.exported, failureUUID)
	}
}

// A former owner's export that cannot be removed keeps the partition from the
// owner in every pass.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestExportPartitions_FailedUnexportKeepsThePartitionFromTheOwner(t *testing.T) {
	pass := newExportFailurePass(t)
	writeEnabledNamespace(t, nvmeof.PartitionNamespacePath(failurePartition(failureUUID, failureOldOwnerID, 1), exportNodeID), failureUUID)
	patches := gomonkey.ApplyFunc(os.RemoveAll, func(_ string) error { return errRemoveNamespace })
	t.Cleanup(patches.Reset)

	for range 2 {
		err := volume.ExportPartitions(context.Background(), []nvmeof.Partition{failurePartition(failureUUID, exportOwnerID, 1)}, failureNode,
			[]meshstorv1.MeshStorVolume{failureCR(failureUUID, 1)}, &volumelock.Map{}, failureKeys())
		if !errors.Is(err, errRemoveNamespace) {
			t.Errorf("err = %v, want the failed removal reported", err)
		}
	}
	if len(pass.exported) != 0 {
		t.Errorf("exported = %v, want none: the former owner still has the partition", pass.exported)
	}
}

// An export to the owner itself over the other transport does not hold the
// new one back: the partition stays with one node.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestExportPartitions_TransportChangeOfTheSameOwnerNeedsNoSecondPass(t *testing.T) {
	pass := newExportFailurePass(t)
	tcpNamespace := writeEnabledNamespace(t, nvmeof.PartitionNamespacePath(failurePartition(failureUUID, exportOwnerID, 1), exportNodeID), failureUUID)
	overRDMA := failurePartition(failureUUID, exportOwnerID, 1)
	overRDMA.NVMEoFTransport = network.TransportRDMA

	err := volume.ExportPartitions(context.Background(), []nvmeof.Partition{overRDMA}, failureNode,
		[]meshstorv1.MeshStorVolume{failureCR(failureUUID, 1)}, &volumelock.Map{}, failureKeys())
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(pass.exported, []string{failureUUID}) {
		t.Errorf("exported = %v, want %s over RDMA in the same pass", pass.exported, failureUUID)
	}
	if pathExists(t, tcpNamespace) {
		t.Errorf("the owner's old export %s over TCP was not removed", tcpNamespace)
	}
}

// A node that took the volume over since the pass's scan has the partition in
// its own md array by the time the pass exports. The pass must neither export
// the partition to the former owner again nor keep an export that is still
// there. A partition nothing holds is exported as before.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestExportPartitions_NeverExportsAPartitionHeldSinceTheScan(t *testing.T) {
	tests := []struct {
		name            string
		holders         []string
		alreadyExported bool
		wantExported    bool
	}{
		{name: "held, not exported", holders: []string{"md127"}},
		{name: "held, still exported", holders: []string{"md127"}, alreadyExported: true},
		{name: "not held, not exported", wantExported: true},
		{name: "not held, already exported", alreadyExported: true, wantExported: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			newExportFailurePass(t)
			patches := gomonkey.ApplyFunc(filepath.EvalSymlinks, func(path string) (string, error) {
				if path != "/dev/disk/by-partuuid/"+failureUUID {
					return "", os.ErrNotExist
				}

				return "/dev/nvme0n1p5", nil
			})
			t.Cleanup(patches.Reset)
			patches.ApplyFunc(blkid.GetDeviceHolders, func(deviceName string, includeHidden bool) []string {
				if filepath.Base(deviceName) != "nvme0n1p5" || !includeHidden {
					return nil
				}

				return tt.holders
			})
			toFormerOwner := failurePartition(failureUUID, failureOldOwnerID, 1)
			namespace := nvmeof.PartitionNamespacePath(toFormerOwner, exportNodeID)
			if tt.alreadyExported {
				writeEnabledNamespace(t, namespace, failureUUID)
			}

			err := volume.ExportPartitions(context.Background(), []nvmeof.Partition{toFormerOwner}, failureNode,
				[]meshstorv1.MeshStorVolume{failureCR(failureUUID, 1)}, &volumelock.Map{}, failureKeys())
			if err != nil {
				t.Fatalf("ExportPartitions() error = %v", err)
			}

			if pathExists(t, namespace) != tt.wantExported {
				t.Errorf("exported to the former owner = %v, want %v", !tt.wantExported, tt.wantExported)
			}
		})
	}
}
