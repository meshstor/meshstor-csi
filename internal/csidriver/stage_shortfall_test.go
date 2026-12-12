// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package csidriver //nolint:testpackage // it tests internal functions

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"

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

// patchStageShortfallPath stubs the rc=3 re-stage like patchStageRestagePath, with
// the format stamp set when formatted and the request and record returning
// requestErr and recordErr. Returns the order of the steps from the assemble on.
//
//nolint:funlen // one linear fixture: every stub of the re-stage pipeline, in call order
func patchStageShortfallPath(t *testing.T, formatted bool, requestErr error, recordErr error) *[]string { //nolint:revive // the fixture is parameterised on whether the volume was formatted
	t.Helper()
	now := metav1.Now()
	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Name = stageVolumeID
	volumeCR.Spec.ReplicaCount = 3
	volumeCR.Spec.StripeWidth = 1
	if formatted {
		volumeCR.Spec.FormattedAt = &now
	}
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
		func(_ context.Context, _ volume.K8sVolumeGetter, _ string, _ string, _ map[string]nodeinfo.NodeInfo, _ types.NamespacedName,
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
			return 0, requestErr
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

// A restage with no free node for a new group mounts the md array it assembled
// when the volume is formatted and every column has an in_sync member; a new
// volume, another failure and an md array that lost a column are still refused.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestNodeStage_ShortfallStagesOnlyAServedFormattedArray(t *testing.T) {
	shortfall := fmt.Errorf("%w: have 2 partitions, need 3", k8s.ErrNotEnoughNodesToRequestPartitions)
	tests := []struct {
		name       string
		formatted  bool
		requestErr error
		recordErr  error
		wantCode   codes.Code
		wantOrder  []string
	}{
		{"formatted, shortfall", true, shortfall, nil, codes.OK, []string{"assemble", "carve", "add", "record"}},
		{"not formatted, shortfall", false, shortfall, nil, codes.Unavailable, []string{"assemble", "carve"}},
		{"formatted, shortfall, md array lost a column", true, shortfall, errNoLiftableMembers, codes.Unavailable, []string{"assemble", "carve", "add", "record"}},
		{"formatted, other request error", true, errors.New("pool too small"), nil, codes.Unavailable, []string{"assemble", "carve"}}, //nolint:err113 // a one-off test error
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			order := patchStageShortfallPath(t, test.formatted, test.requestErr, test.recordErr)

			server := &nodeServer{k8sClient: &k8s.Client{}, nodeID: stageNodeID}
			request := stageRequest(t)
			request.VolumeContext[k8s.ReplicaCountContextKey] = "3"
			_, err := server.NodeStageVolume(context.Background(), request)
			if status.Code(err) != test.wantCode {
				t.Fatalf("code = %v (err %v), want %v", status.Code(err), err, test.wantCode)
			}
			if !slices.Equal(*order, test.wantOrder) {
				t.Fatalf("order = %v, want %v", *order, test.wantOrder)
			}
		})
	}
}
