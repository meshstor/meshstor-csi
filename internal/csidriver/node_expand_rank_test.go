// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package csidriver //nolint:testpackage // drives the unexported nodeServer

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/apimachinery/pkg/api/resource"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/mdraid"
	"github.com/meshstor/meshstor-csi/internal/nodeinfo"
	"github.com/meshstor/meshstor-csi/internal/volumeid"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/test/testenv"
)

const (
	expandRankVolumeID      = "pvc-aaaaaaaa-bbbb-44a4-9b2a-07d927c803a7"
	expandRankPartitionSize = 2 << 30
)

func writeTestFile(t *testing.T, path string, content string, mode os.FileMode) {
	t.Helper()
	err := os.MkdirAll(filepath.Dir(path), 0o700)
	if err != nil {
		t.Fatal(err)
	}
	err = os.WriteFile(path, []byte(content), mode)
	if err != nil {
		t.Fatal(err)
	}
}

// stageResizeWithADrop returns the driver on node-A with a volume whose
// partitions all have the new size and rank 1. The md array is a copy of its
// sysfs directory; mdadm and xfs_growfs are scripts, and node-B's partitions
// drop while xfs_growfs runs.
func stageResizeWithADrop(t *testing.T, phase string, stripeWidth int, owner string) *nodeServer { //nolint:funlen // one flat fixture
	t.Helper()
	apiClient := testenv.Start(t)
	mdDirectory, binDirectory := t.TempDir(), t.TempDir()
	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Name = expandRankVolumeID
	volumeCR.Spec.ReplicaCount, volumeCR.Spec.StripeWidth = 2, stripeWidth
	volumeCR.Spec.Capacity = *resource.NewQuantity(int64(expandRankPartitionSize*stripeWidth), resource.BinarySI)
	volumeStatus := meshstorv1.MeshStorVolumeStatus{Phase: phase, NodeName: owner}
	partitions := make([]blkid.DeviceInfo, 0, 2*stripeWidth)
	for slot := range 2 * stripeWidth {
		column, generation, nodeID, namespaceID := slot/2+1, int64(1), []string{"node-A", "node-B"}[slot%2], uint32(slot+1) //nolint:gosec // 1 to 4
		partition := blkid.DeviceInfo{
			Name: fmt.Sprintf("%s-%d", nodeID, column), PartitionUUID: fmt.Sprintf("777777%02d-000%d-44a4-9b2a-07d927c803a7", column, slot),
			Size: expandRankPartitionSize, Holders: []string{"md5"}, Slot: slot, Column: column,
		}
		partitions = append(partitions, partition)
		volumeCR.Spec.NVMEoFNamespaceIDs = append(volumeCR.Spec.NVMEoFNamespaceIDs, namespaceID)
		volumeStatus.Partitions = append(volumeStatus.Partitions, meshstorv1.MeshStorVolumePartition{
			NodeID: nodeID, NVMEoFNamespaceID: namespaceID, PartitionUUID: partition.PartitionUUID,
			State: k8s.StateSynced, Column: &column, Slot: &slot, Generation: &generation,
		})
		for attribute, value := range map[string]string{"state": "in_sync", "slot": strconv.Itoa(slot), "offset": "2048", "block": ""} {
			writeTestFile(t, filepath.Join(mdDirectory, "dev-"+partition.Name, attribute), value, 0o600)
		}
	}
	writeTestFile(t, filepath.Join(mdDirectory, "component_size"), strconv.Itoa(expandRankPartitionSize>>10), 0o600)
	writeTestFile(t, filepath.Join(binDirectory, "mdadm"), "#!/bin/sh\n", 0o700)
	writeTestFile(t, filepath.Join(binDirectory, "xfs_growfs"), "#!/bin/sh\nfor member in "+mdDirectory+"/dev-node-B-*; do echo faulty >$member/state; done\n", 0o700)

	err := apiClient.Create(context.Background(), volumeCR)
	if err != nil {
		t.Fatal(err)
	}
	volumeCR.Status = volumeStatus
	err = apiClient.Status().Update(context.Background(), volumeCR)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDirectory)

	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	patches.ApplyFunc(mdraid.MDAttributePath, func(_ string, attribute string) string { return filepath.Join(mdDirectory, attribute) })
	patches.ApplyFunc(blkid.GetDeviceSize, func(_ string) uint64 { return expandRankPartitionSize })
	patches.ApplyFunc(blkid.ProcessAllDevices, func(_ context.Context) ([]blkid.DeviceInfo, error) {
		members, slots := blkid.MDDeviceMembersFromDir(mdDirectory)
		devices := make([]blkid.DeviceInfo, 0, 1+len(partitions))
		devices = append(devices, blkid.DeviceInfo{
			Name: "md5", DeviceType: blkid.TypeMD, MDUUID: volumeid.GetMDDeviceUUID(expandRankVolumeID), MDState: "clean", MDAction: "idle",
			MDRaidDisks: 2 * stripeWidth, MDCopies: 2, MDMembers: members, MDMemberSlots: slots,
		})
		for _, partition := range partitions {
			partition.MDState = members[partition.Name]
			devices = append(devices, partition)
		}

		return devices, nil
	})
	patches.ApplyFunc(nodeinfo.GetLocalNode, func(_ context.Context, _ *k8s.Client, nodeID string) (nodeinfo.NodeInfo, error) {
		return nodeinfo.NodeInfo{NodeID: nodeID}, nil
	})

	return &nodeServer{k8sClient: k8s.NewClient(apiClient), nodeID: "node-A"}
}

// node-B's partitions drop while xfs_growfs runs and keep the old filesystem
// size. If node-A dies before the next reconcile pass, node-B must not start the
// volume from them: the resize would be lost. So the call reports the resize as
// done only when the msvol ranks node-A's partitions above them, and fails when
// that cannot be written.
func TestNodeExpandVolume_RanksThePartitionsBeforeTheResizeIsDone(t *testing.T) { //nolint:paralleltest // gomonkey patches package-level funcs
	tests := []struct {
		name        string
		phase       string // before the call: Expanding, or what another writer left
		stripeWidth int
		owner       string // the msvol takes ranks from no other node
		wantCode    codes.Code
		wantPhase   string
		wantRankA   int64
	}{
		{name: "raid1", phase: k8s.PhaseExpanding, stripeWidth: 1, owner: "node-A", wantCode: codes.OK, wantPhase: k8s.PhaseSynced, wantRankA: 2},
		{name: "raid10", phase: k8s.PhaseExpanding, stripeWidth: 2, owner: "node-A", wantCode: codes.OK, wantPhase: k8s.PhaseSynced, wantRankA: 2},
		{name: "raid1, the phase was lost", phase: k8s.PhaseRequested, stripeWidth: 1, owner: "node-A", wantCode: codes.OK, wantPhase: k8s.PhaseSynced, wantRankA: 2},
		{name: "raid10, the phase was lost", phase: k8s.PhaseRequested, stripeWidth: 2, owner: "node-A", wantCode: codes.OK, wantPhase: k8s.PhaseSynced, wantRankA: 2},
		{name: "the rank is refused", phase: k8s.PhaseExpanding, stripeWidth: 1, owner: "node-C", wantCode: codes.Unavailable, wantPhase: k8s.PhaseExpanding, wantRankA: 1},
		{name: "the rank is refused, the phase was lost", phase: k8s.PhaseRequested, stripeWidth: 1, owner: "node-C", wantCode: codes.Unavailable, wantPhase: k8s.PhaseRequested, wantRankA: 1},
	}
	for _, tt := range tests { //nolint:paralleltest // gomonkey patches package-level funcs
		t.Run(tt.name, func(t *testing.T) {
			server := stageResizeWithADrop(t, tt.phase, tt.stripeWidth, tt.owner)
			ctx := devicecache.NewContext(context.Background())
			_, err := server.NodeExpandVolume(ctx, &csi.NodeExpandVolumeRequest{VolumeId: expandRankVolumeID, VolumePath: "/mnt/x"})
			if status.Code(err) != tt.wantCode {
				t.Errorf("error %v, want %s", err, tt.wantCode)
			}
			if server.volumeLock.IsLocked(expandRankVolumeID) {
				t.Error("NodeExpandVolume returned with the volume still locked")
			}
			latest, err := server.k8sClient.GetVolume(ctx, expandRankVolumeID)
			if err != nil {
				t.Fatal(err)
			}
			if latest.Status.Phase != tt.wantPhase {
				t.Errorf("phase %s, want %s", latest.Status.Phase, tt.wantPhase)
			}
			for _, partition := range latest.Status.Partitions {
				wantRank := map[string]int64{"node-A": tt.wantRankA, "node-B": 1}[partition.NodeID]
				if k8s.GenerationValue(partition) != wantRank {
					t.Errorf("the partition of column %d on %s has rank %d, want %d", *partition.Column, partition.NodeID, k8s.GenerationValue(partition), wantRank)
				}
			}
		})
	}
}
