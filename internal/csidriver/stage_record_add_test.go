// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package csidriver //nolint:testpackage // it tests internal functions

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/nodeinfo"
	"github.com/meshstor/meshstor-csi/internal/volume"
	"github.com/meshstor/meshstor-csi/internal/volumeid"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

const (
	restageRemoteNodeID = "node-other"
	restageOldUUID      = "77777701-aaaa-44a4-9b2a-07d927c803a7"
	restageRemoteUUID   = "77777701-bbbb-44a4-9b2a-07d927c803a7"
	restageNewUUID      = "77777701-cccc-44a4-9b2a-07d927c803a7"
)

// patchStageRestagePath stubs the re-stage of a formatted rc=2 volume whose
// local copy no longer reads: the scan finds no local partition, the array is
// assembled from the remote copy, a new local copy is carved and added. The
// record returns recordErr. Returns the order of the steps from the assemble on.
//
//nolint:funlen // one linear fixture: every stub of the re-stage pipeline, in call order
func patchStageRestagePath(t *testing.T, recordErr error) *[]string {
	t.Helper()
	now := metav1.Now()
	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Name = stageVolumeID
	volumeCR.Spec.ReplicaCount = 2
	volumeCR.Spec.StripeWidth = 1
	volumeCR.Spec.FormattedAt = &now
	volumeCR.Status.NodeName = stageNodeID
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: stageNodeID, NVMEoFNamespaceID: 1, State: k8s.StateMissing, PartitionUUID: restageOldUUID, Slot: stageColumn(0), Column: stageColumn(1)},
		{NodeID: restageRemoteNodeID, NVMEoFNamespaceID: 2, State: k8s.StateSynced, PartitionUUID: restageRemoteUUID, Slot: stageColumn(1), Column: stageColumn(1)},
	}
	remotePartition := blkid.DeviceInfo{Name: "nvme3n1", DeviceType: blkid.TypeDisk, DeviceTransport: blkid.TransportNVMEoF, PartitionUUID: restageRemoteUUID}
	newLocalPartition := blkid.DeviceInfo{Name: "nvme1n1p1", DeviceType: blkid.TypePartition, PartitionUUID: restageNewUUID}
	order := &[]string{}

	patches := gomonkey.ApplyMethodFunc(&k8s.Client{}, "GetVolume",
		func(_ context.Context, _ string) (*meshstorv1.MeshStorVolume, error) { return volumeCR, nil })
	patches.ApplyFunc(volume.FindMDDeviceByVolumeID,
		func(_ context.Context, _ string) (*blkid.DeviceInfo, error) { return nil, errNotAssembled })
	patches.ApplyFunc(volume.StopUnservedMDDevicesForVolume,
		func(_ context.Context, _ *k8s.Client, _ string, _ string) error { return nil })
	patches.ApplyFunc(nodeinfo.ListNodes,
		func(_ context.Context, _ *k8s.Client, _ string) (map[string]nodeinfo.NodeInfo, error) {
			return map[string]nodeinfo.NodeInfo{
				stageNodeID:         {NodeID: stageNodeID, Ready: true},
				restageRemoteNodeID: {NodeID: restageRemoteNodeID, Ready: true},
			}, nil
		})
	patches.ApplyFunc(volumeid.FindPartitionsByVolumeID,
		func(_ context.Context, _ string) ([]blkid.DeviceInfo, error) { return nil, nil })
	patches.ApplyFunc(volume.IsLocalPartitionsMDEventsCounterEmpty,
		func(_ context.Context, _ *meshstorv1.MeshStorVolume, _ []blkid.DeviceInfo) (bool, error) {
			return false, nil
		})
	patches.ApplyFunc(volume.WaitForPartitionsConnected,
		func(_ context.Context, _ volume.K8sVolumeGetter, _ string, _ string, _ map[string]nodeinfo.NodeInfo, _ types.NamespacedName, _ []blkid.DeviceInfo, _ time.Duration,
		) ([]blkid.DeviceInfo, []blkid.DeviceInfo, *meshstorv1.MeshStorVolume) {
			return nil, []blkid.DeviceInfo{remotePartition}, volumeCR
		})
	patches.ApplyFunc(volume.AssembleMDDevice,
		func(_ context.Context, _ *k8s.Client, _ string, _ string, _ string, _ string, _ []blkid.DeviceInfo, _ []blkid.DeviceInfo) (string, error) {
			*order = append(*order, "assemble")

			return stageMDDevice, nil
		})
	patches.ApplyFunc(volume.CreateLocalPartitions,
		func(_ context.Context, _ *meshstorv1.MeshStorVolume, _ nodeinfo.NodeInfo, _ []blkid.DeviceInfo) ([]blkid.DeviceInfo, error) {
			*order = append(*order, "carve")

			return []blkid.DeviceInfo{newLocalPartition}, nil
		})
	patches.ApplyMethodFunc(&k8s.Client{}, "IsPodManagedByVolumeID",
		func(_ context.Context, _ string, _ string) (bool, error) { return true, nil })
	patches.ApplyMethodFunc(&k8s.Client{}, "RequestVolumePartitions",
		func(_ context.Context, _ *meshstorv1.MeshStorVolume, _ string, _ []string, _ []blkid.DeviceInfo, _ int, _ int) (int, error) {
			return 0, nil
		})
	patches.ApplyFunc(volume.AddPartitionsToMDDevice,
		func(_ context.Context, _ string, _ string, _ string, _ int, _ []blkid.DeviceInfo, _ []blkid.DeviceInfo) error {
			*order = append(*order, "add")

			return nil
		})
	patches.ApplyMethodFunc(&k8s.Client{}, "BumpObservedGenerations",
		func(_ context.Context, _ string, _ string, mdDeviceName string, retryOnConflict bool) error {
			if mdDeviceName != stageMDDevice {
				t.Errorf("the record ran against %q, want the staged array (%q)", mdDeviceName, stageMDDevice)
			}
			if !retryOnConflict {
				t.Error("a stage-time record must retry a lost resourceVersion race")
			}
			*order = append(*order, "record")

			return recordErr
		})
	patches.ApplyFunc(volume.MountMDDevice,
		func(_ context.Context, _ string, _ string, _ string, _ bool, _ []string, _ bool) error { return nil })
	t.Cleanup(patches.Reset)

	return order
}

// A copy carved on re-stage has no recorded slot until the next stats poll,
// about a minute later. If its identity turns unreadable before that while
// the copy it replaces is still recorded at that slot, the expiry pairs the
// unreadable member with the old entry and marks it WantReplacement for good.
// The Stage records the array right after the add, so the new entry carries
// its slot before the copy can turn unreadable.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestStageRecordsTheArrayAfterAddingACopyToAFormattedVolume(t *testing.T) {
	order := patchStageRestagePath(t, nil)

	server := &nodeServer{k8sClient: &k8s.Client{}, nodeID: stageNodeID}
	request := stageRequest(t)
	request.VolumeContext[k8s.ReplicaCountContextKey] = "2"
	_, err := server.NodeStageVolume(context.Background(), request)
	if err != nil {
		t.Fatalf("stage failed: %v", err)
	}
	if !slices.Equal(*order, []string{"assemble", "carve", "add", "record"}) {
		t.Fatalf("order = %v, want [assemble carve add record]", *order)
	}
}

// A record that fails after the add fails the stage: kubelet retries it, and
// the retry finds the copy already a member and records the array again.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestStageFailsWhenTheRecordAfterTheAddFails(t *testing.T) {
	order := patchStageRestagePath(t, errNoLiftableMembers)

	server := &nodeServer{k8sClient: &k8s.Client{}, nodeID: stageNodeID}
	request := stageRequest(t)
	request.VolumeContext[k8s.ReplicaCountContextKey] = "2"
	_, err := server.NodeStageVolume(context.Background(), request)
	if status.Code(err) != codes.Unavailable {
		t.Fatalf("err = %v, want Unavailable (order %v)", err, *order)
	}
}
