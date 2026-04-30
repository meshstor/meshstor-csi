// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package reconciler //nolint:testpackage // tests unexported ensureLocalPartitions

import (
	"context"
	"testing"

	"github.com/agiledragon/gomonkey/v2"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/nodeinfo"
	"github.com/meshstor/meshstor-csi/internal/volume"
	"github.com/meshstor/meshstor-csi/internal/volumeid"
	"github.com/meshstor/meshstor-csi/internal/volumelock"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

// TestEnsureLocalPartitions_ReturnsSurvivorBelowStripeWidth regresses the relocation-cleanup
// stuck-replacement bug. Before: ensureLocalPartitions returned nil whenever
// !HasAllLocalPartitions, even when CreateLocalPartitions ran cleanly — that nil made
// CollectPartitionsForExporting drop the volume, ExportPartitions then unexported the surviving
// member, and the new owner's mdadm --fail hit ENOENT. Now: any non-nil partition slice from
// CreateLocalPartitions flows through to the caller so the survivor stays exported.
//
//nolint:paralleltest // gomonkey patches package-level functions
func TestEnsureLocalPartitions_ReturnsSurvivorBelowStripeWidth(t *testing.T) {
	ctx := context.Background()

	const exporterNode = "mf-01-03"
	const ownerNode = "mf-01-02"

	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Name = "vol-relocating"
	volumeCR.Spec.StripeWidth = 2
	volumeCR.Spec.ReplicaCount = 1
	volumeCR.Status.NodeName = ownerNode
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: ownerNode, PartitionUUID: "uuid-owner-1", State: k8s.StateSynced},
		{NodeID: ownerNode, PartitionUUID: "uuid-owner-2", State: k8s.StateSynced},
		// One sibling on the exporter has already been deleted; this is the survivor mid-replacement.
		{NodeID: exporterNode, PartitionUUID: "uuid-exp-survivor", State: k8s.StateReplacing},
	}
	survivor := blkid.DeviceInfo{Name: "nvme1n1p4", PartitionUUID: "uuid-exp-survivor"}

	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)

	patches.ApplyFunc(volumeid.FindPartitionsByVolumeID,
		func(_ context.Context, _ string) ([]blkid.DeviceInfo, error) {
			return []blkid.DeviceInfo{survivor}, nil
		})
	// Stand in for the real CreateLocalPartitions, which returns the input unchanged when its
	// internal gate (consumer + no StateRequested-with-empty-UUID slots) fires.
	patches.ApplyFunc(volume.CreateLocalPartitions,
		func(_ context.Context, _ *meshstorv1.MeshStorVolume, _ nodeinfo.NodeInfo, parts []blkid.DeviceInfo) ([]blkid.DeviceInfo, error) {
			return parts, nil
		})

	got := ensureLocalPartitions(ctx, volumeCR, exporterNode, &volumelock.Map{}, map[string]nodeinfo.NodeInfo{exporterNode: {NodeID: exporterNode}})

	if len(got) != 1 || got[0].PartitionUUID != "uuid-exp-survivor" {
		t.Fatalf("expected the surviving partition returned for export, got %+v", got)
	}
}
