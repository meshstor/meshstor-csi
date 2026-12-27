// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package reconciler //nolint:testpackage // drives ProcessMDDevice, CollectPartitionsForExporting and ExportPartitions as ReconcileNode does

import (
	"context"
	"path/filepath"
	"slices"
	"testing"

	"github.com/agiledragon/gomonkey/v2"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/mdraid"
	"github.com/meshstor/meshstor-csi/internal/network"
	"github.com/meshstor/meshstor-csi/internal/nodeinfo"
	"github.com/meshstor/meshstor-csi/internal/nvmeof"
	"github.com/meshstor/meshstor-csi/internal/volume"
	"github.com/meshstor/meshstor-csi/internal/volumeid"
	"github.com/meshstor/meshstor-csi/internal/volumelock"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

// TestCollectPartitionsForExporting_SkipsAPartitionALocalMDArrayHolds runs
// one reconcile pass on a former owner whose volume a new owner claimed while
// the former owner's kubelet was gone and its md array kept running. When the
// pod still has the md array bind-mounted, ProcessMDDevice evicts the pod and
// returns with the md array assembled on the local partition; the export step
// must not export that partition, or the new owner adds a copy the old pod
// still writes to. With no pod mount left the pass stops the md array first,
// and the partition is exported in that same pass.
//
//nolint:paralleltest,funlen // gomonkey patches package-level functions; one pass end to end
func TestCollectPartitionsForExporting_SkipsAPartitionALocalMDArrayHolds(t *testing.T) {
	const formerOwner = "ms-01-01"
	const newOwner = "ms-01-02"
	const volumeID = "pvc-458809c8-9d47-495f-ba1e-14a844a4b810"
	const mdDeviceName = "ms101"
	const partitionUUID = "77777701-aaaa-495f-ba1e-14a844a4b810"
	const namespaceID = 1
	podPath := "/var/lib/kubelet/pods/5f0c9f6e-1d7a-4b8e-9c55-2f6f2a1b0c11/volumes/kubernetes.io~csi/" + volumeID + "/mount"
	mdUUID := volumeid.GetMDDeviceUUID(volumeID)

	tests := []struct {
		name         string
		podPaths     []string
		wantStopped  bool
		wantExported bool
	}{
		{name: "a pod mount remains", podPaths: []string{podPath}},
		{name: "no pod mount remains", wantStopped: true, wantExported: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			savedRoot := nvmeof.TargetRootPath
			nvmeof.TargetRootPath = t.TempDir()
			t.Cleanup(func() { nvmeof.TargetRootPath = savedRoot })
			patchExportConfiguration(t)

			// The CR after the new owner's claim: the former owner's entry is Missing.
			volumeCR := meshstorv1.MeshStorVolume{}
			volumeCR.Name = volumeID
			volumeCR.Spec.StripeWidth = 1
			volumeCR.Spec.ReplicaCount = 2
			volumeCR.Status.NodeName = newOwner
			volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
				{NodeID: formerOwner, PartitionUUID: partitionUUID, NVMEoFNamespaceID: namespaceID, State: k8s.StateMissing},
				{NodeID: newOwner, PartitionUUID: "77777701-bbbb-495f-ba1e-14a844a4b810", NVMEoFNamespaceID: namespaceID, State: k8s.StateSynced},
			}
			volumeCRs := []meshstorv1.MeshStorVolume{volumeCR}
			nodes := map[string]nodeinfo.NodeInfo{
				formerOwner: {NodeID: formerOwner, TCPAddresses: "10.0.0.1/24"},
				newOwner:    {NodeID: newOwner, TCPAddresses: "10.0.0.2/24"},
			}

			// The former owner's md array, assembled on its local partition
			// alone, until the stand-in stop below runs.
			mdDevice := blkid.DeviceInfo{
				Name: mdDeviceName, DeviceType: blkid.TypeMD10, MDUUID: mdUUID, MDState: "clean", MDAction: "idle",
				MDMembers: map[string]string{"nvme0n1p1": mdraid.MemberStateInSync},
			}
			partition := blkid.DeviceInfo{Name: "nvme0n1p1", DeviceType: blkid.TypePartition, PartitionUUID: partitionUUID, MDUUID: mdUUID}
			stopped := false
			patches := gomonkey.ApplyFunc(blkid.ProcessAllDevices, func(context.Context) ([]blkid.DeviceInfo, error) {
				if stopped {
					return []blkid.DeviceInfo{partition}, nil
				}
				held := partition
				held.Holders = []string{mdDeviceName}

				return []blkid.DeviceInfo{mdDevice, held}, nil
			})
			t.Cleanup(patches.Reset)
			patches.ApplyFunc(volume.IsMountedDevice, func(_ string) (string, error) { return "/staging/globalmount", nil })
			patches.ApplyFunc(volume.PodMountPaths, func(_ string) ([]string, error) { return tt.podPaths, nil })
			patches.ApplyMethodFunc(&k8s.Client{}, "EvictPodByTargetPath", func(_ context.Context, _ string, _ string, _ string, _ bool) (string, error) {
				return "default/writer", nil
			})
			patches.ApplyFunc(volume.UnmountMDDevice, func(_ context.Context, _ string) error { return nil })
			// Like the real stop, the stand-in drops the pass's scan.
			patches.ApplyFunc(mdraid.Stop, func(ctx context.Context, _ string) error {
				stopped = true
				devicecache.Invalidate(ctx)

				return nil
			})

			ctx := devicecache.NewContext(context.Background())
			locks := &volumelock.Map{}
			volume.ProcessMDDevice(ctx, &k8s.Client{}, locks, formerOwner, mdDevice,
				map[string]meshstorv1.MeshStorVolume{mdUUID: volumeCR}, map[string]blkid.DeviceInfo{mdDeviceName: mdDevice, partition.Name: partition})
			if stopped != tt.wantStopped {
				t.Fatalf("precondition: ProcessMDDevice stopped the md array = %v, want %v", stopped, tt.wantStopped)
			}

			keys := nvmeof.AuthenticationKeys{HostKey: "DHHC-1:00:host-key-of-the-tick:", ControllerKey: "DHHC-1:00:controller-key-of-the-tick:"}
			partitions := CollectPartitionsForExporting(ctx, nil, formerOwner, locks, volumeCRs, nodes)
			err := volume.ExportPartitions(ctx, partitions, nodes[formerOwner], volumeCRs, locks, keys)
			if err != nil {
				t.Fatalf("ExportPartitions() error = %v", err)
			}

			exported, err := filepath.Glob(filepath.Join(nvmeof.TargetRootPath, "subsystems", "*", "namespaces", "*"))
			if err != nil {
				t.Fatal(err)
			}
			var want []string
			if tt.wantExported {
				want = []string{nvmeof.PartitionNamespacePath(
					nvmeof.Partition{RemoteNodeID: newOwner, NVMEoFNamespaceID: namespaceID, NVMEoFTransport: network.TransportTCP}, formerOwner)}
			}
			if !slices.Equal(exported, want) {
				t.Fatalf("exported namespaces = %v, want %v", exported, want)
			}
		})
	}
}
