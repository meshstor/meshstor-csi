// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package csidriver //nolint:testpackage // it tests internal functions

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/container-storage-interface/spec/lib/go/csi"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/nodeinfo"
	"github.com/meshstor/meshstor-csi/internal/volume"
	"github.com/meshstor/meshstor-csi/internal/volumeid"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/pkg/goparted"
)

const (
	stageVolumeID = "pvc-00b37c01-6223-44a4-9b2a-07d927c803a7"
	stageNodeID   = "node-this"
	stageMDDevice = "ms101"
	stagePartUUID = "77777701-aaaa-44a4-9b2a-07d927c803a7"
)

func stageColumn(v int) *int { return &v }

// errNotAssembled is the expected "no MD device for this volume yet" signal of
// the create path: NodeStageVolume treats a FindMDDeviceByVolumeID error as a
// cue to fall through to the pipeline, not as a hard failure.
var errNotAssembled = errors.New("md device not assembled")

// errNoLiftableMembers stands in for the bump's own refusal to rank an array
// with nothing in_sync in a readable position.
var errNoLiftableMembers = errors.New("no liftable members")

// stageRequest is a create-path Stage of a formatted-never volume.
func stageRequest(t *testing.T) *csi.NodeStageVolumeRequest {
	t.Helper()

	return &csi.NodeStageVolumeRequest{
		VolumeId:          stageVolumeID,
		StagingTargetPath: t.TempDir(),
		VolumeCapability: &csi.VolumeCapability{
			AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{FsType: "xfs"}},
			AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER},
		},
		VolumeContext: map[string]string{
			k8s.ReplicaCountContextKey: "1",
			k8s.StripeWidthContextKey:  "1",
		},
	}
}

// patchStageCreatePath stubs the brand-new-volume Stage pipeline down to the
// MD create: one local rc=1 sw=1 partition, no remotes to request, nothing
// assembled yet. bump is what BumpObservedGenerations does to the CR — the
// production writer is buildObservedSnapshot, whose column comes from the live
// member's sysfs slot. Returns the order of the steps that arm the freshness
// gate, so a test can assert the ranks are durable BEFORE spec.formattedAt
// makes the gate refuse an unattributed column.
//
//nolint:funlen // one linear fixture: every stub of the create pipeline, in call order
func patchStageCreatePath(t *testing.T, bump func(volumeCR *meshstorv1.MeshStorVolume) error) *[]string {
	t.Helper()
	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Name = stageVolumeID
	volumeCR.Spec.ReplicaCount = 1
	volumeCR.Spec.StripeWidth = 1
	volumeCR.Status.NodeName = stageNodeID
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: stageNodeID, NVMEoFNamespaceID: 1, State: k8s.StateCreated, PartitionUUID: stagePartUUID},
	}
	localPartition := blkid.DeviceInfo{Name: "nvme0n1p1", DeviceType: blkid.TypePartition, PartitionUUID: stagePartUUID}
	order := &[]string{}

	patches := gomonkey.ApplyMethodFunc(&k8s.Client{}, "GetVolume",
		func(_ context.Context, _ string) (*meshstorv1.MeshStorVolume, error) { return volumeCR, nil })
	patches.ApplyFunc(volume.FindMDDeviceByVolumeID,
		func(_ context.Context, _ string) (*blkid.DeviceInfo, error) { return nil, errNotAssembled })
	patches.ApplyFunc(volume.StopUnservedMDDevicesForVolume,
		func(_ context.Context, _ *k8s.Client, _ string, _ string) error { return nil })
	patches.ApplyFunc(nodeinfo.ListNodes,
		func(_ context.Context, _ *k8s.Client, _ string) (map[string]nodeinfo.NodeInfo, error) {
			return map[string]nodeinfo.NodeInfo{stageNodeID: {NodeID: stageNodeID}}, nil
		})
	patches.ApplyFunc(volumeid.FindPartitionsByVolumeID,
		func(_ context.Context, _ string) ([]blkid.DeviceInfo, error) {
			return []blkid.DeviceInfo{localPartition}, nil
		})
	patches.ApplyFunc(volume.IsLocalPartitionsMDEventsCounterEmpty,
		func(_ context.Context, _ *meshstorv1.MeshStorVolume, _ []blkid.DeviceInfo) (bool, error) {
			return true, nil
		})
	patches.ApplyMethodFunc(&k8s.Client{}, "IsPodManagedByVolumeID",
		func(_ context.Context, _ string, _ string) (bool, error) { return true, nil })
	patches.ApplyMethodFunc(&k8s.Client{}, "RequestVolumePartitions",
		func(_ context.Context, _ *meshstorv1.MeshStorVolume, _ string, _ []string, _ []blkid.DeviceInfo, _ int, _ int) (int, error) {
			return 0, nil
		})
	patches.ApplyFunc(volume.CreateMDDevice,
		func(_ context.Context, _ string, _ int, _ int, _ string, _ string, _ []blkid.DeviceInfo, _ []blkid.DeviceInfo) (string, error) {
			*order = append(*order, "create")

			return stageMDDevice, nil
		})
	patches.ApplyMethodFunc(&k8s.Client{}, "BumpObservedGenerations",
		func(_ context.Context, _ string, _ string, mdDeviceName string, retryOnConflict bool) error {
			if mdDeviceName != stageMDDevice {
				t.Errorf("the bump ran against %q, want the array just built (%q)", mdDeviceName, stageMDDevice)
			}
			if !retryOnConflict {
				t.Error("an assembly-time bump must retry a lost resourceVersion race")
			}
			*order = append(*order, "record")

			return bump(volumeCR)
		})
	patches.ApplyFunc(goparted.FormatXFS,
		func(_ context.Context, _ string, _ string, _ int) (bool, error) {
			*order = append(*order, "format")

			return true, nil
		})
	patches.ApplyMethodFunc(&k8s.Client{}, "UpdateVolumeFormattedAt",
		func(_ context.Context, _ *meshstorv1.MeshStorVolume) error {
			*order = append(*order, "arm")

			return nil
		})
	patches.ApplyFunc(volume.MountMDDevice,
		func(_ context.Context, _ string, _ string, _ string, _ bool, _ []string, _ bool) error { return nil })
	t.Cleanup(patches.Reset)

	return order
}

// A brand-new array is ranked once the format has proved it runs, and always
// BEFORE spec.formattedAt arms the freshness gate, so the gate is never armed
// over a CR it would refuse to assemble from.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestStageRecordsColumnsBeforeArmingTheFreshnessGate(t *testing.T) {
	order := patchStageCreatePath(t, func(volumeCR *meshstorv1.MeshStorVolume) error {
		volumeCR.Status.Partitions[0].Column = stageColumn(1)

		return nil
	})

	server := &nodeServer{k8sClient: &k8s.Client{}, nodeID: stageNodeID}
	_, err := server.NodeStageVolume(context.Background(), stageRequest(t))
	if err != nil {
		t.Fatalf("stage failed: %v", err)
	}
	if !slices.Equal(*order, []string{"create", "format", "record", "arm"}) {
		t.Fatalf("order = %v, want [create format record arm]", *order)
	}
}

// An array that already carries the volume's own filesystem (spec.formattedAt
// lost, e.g. by a restore) is not formatted, and the stage still ranks it and
// stamps formattedAt again, so the freshness gate is armed once more.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestStageRearmsTheFreshnessGateOverAKeptFilesystem(t *testing.T) {
	order := patchStageCreatePath(t, func(volumeCR *meshstorv1.MeshStorVolume) error {
		volumeCR.Status.Partitions[0].Column = stageColumn(1)

		return nil
	})
	patches := gomonkey.ApplyFunc(goparted.FormatXFS,
		func(_ context.Context, _ string, _ string, _ int) (bool, error) { return false, nil })
	t.Cleanup(patches.Reset)

	server := &nodeServer{k8sClient: &k8s.Client{}, nodeID: stageNodeID}
	_, err := server.NodeStageVolume(context.Background(), stageRequest(t))
	if err != nil {
		t.Fatalf("stage failed: %v", err)
	}
	if !slices.Equal(*order, []string{"create", "record", "arm"}) {
		t.Fatalf("order = %v, want [create record arm]", *order)
	}
}

// A bump that fails must not go on to arm: spec.formattedAt is what
// arms the freshness gate, and a gate armed over a CR whose columns never
// landed fences every later assemble forever — only the owner of a live array
// can write a column, and a fenced volume can never be assembled again. Failing
// closed costs nothing here: nothing is written to the array yet and kubelet
// retries into this same never-formatted branch, gate still bypassed.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestStageRefusesToArmTheFreshnessGateOnAFailedBump(t *testing.T) {
	order := patchStageCreatePath(t, func(_ *meshstorv1.MeshStorVolume) error { return errNoLiftableMembers })

	server := &nodeServer{k8sClient: &k8s.Client{}, nodeID: stageNodeID}
	_, err := server.NodeStageVolume(context.Background(), stageRequest(t))
	if err == nil {
		t.Fatal("stage must fail closed when the array could not be ranked")
	}
	if slices.Contains(*order, "arm") {
		t.Fatalf("spec.formattedAt was stamped after a failed bump; order = %v", *order)
	}
}
