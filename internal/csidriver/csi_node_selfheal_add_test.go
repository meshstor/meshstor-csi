// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package csidriver //nolint:testpackage // it tests internal functions

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/apimachinery/pkg/types"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/volume"
	"github.com/meshstor/meshstor-csi/internal/volumeid"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

const (
	healLiveUUID     = "88888801-aaaa-44a4-9b2a-07d927c803a7"
	healDeletingUUID = "88888801-bbbb-44a4-9b2a-07d927c803a7"
	healCreatingUUID = "88888801-cccc-44a4-9b2a-07d927c803a7"
	healMDDeviceName = "md101"
)

var (
	errHealAdd = errors.New("add refused")
	errHealGet = errors.New("get refused")
)

// selfHealFixture is what a self-heal test sets and reads back: the errors the
// stubs answer (getErr from the volume read after the assembly, stayErr from
// the look for other pods before it), the partitions the split-brain check
// holds, and the partition UUIDs each put-back step received, in call order.
type selfHealFixture struct {
	addErr  error
	getErr  error
	stayErr error
	held    map[string]bool
	steps   []string
	added   []string
	wiped   []string
}

// patchPublishSelfHeal stubs a publish whose staging is unmounted, so the
// self-heal runs, on the owner node with a live, a Deleting and a still-zeroing
// local partition of the volume.
//
//nolint:funlen // one fixture: every stub the self-heal path calls
func patchPublishSelfHeal(t *testing.T, replicaCount int) *selfHealFixture {
	t.Helper()
	fixture := &selfHealFixture{held: map[string]bool{}}
	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Spec.ReplicaCount = replicaCount
	volumeCR.Spec.StripeWidth = 1
	volumeCR.Spec.StableWrites = true
	volumeCR.Status.NodeName = stageNodeID
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: stageNodeID, State: k8s.StateSynced, PartitionUUID: healLiveUUID},
		{NodeID: stageNodeID, State: k8s.StateDeleting, PartitionUUID: healDeletingUUID},
		{NodeID: stageNodeID, State: k8s.StateCreating, PartitionUUID: healCreatingUUID},
	}
	partitionUUIDs := func(partitions []blkid.DeviceInfo) []string {
		names := make([]string, 0, len(partitions))
		for _, partition := range partitions {
			names = append(names, partition.PartitionUUID)
		}

		return names
	}

	patches := gomonkey.ApplyFunc(volume.IsBindMountedFromSource, func(string, string) (bool, error) { return false, nil })
	patches.ApplyFunc(volume.IsMountedTargetPath, func(string) (string, error) { return "", nil })
	patches.ApplyFunc(volume.FindMDDeviceByVolumeID, func(context.Context, string) (*blkid.DeviceInfo, error) { return nil, volume.ErrMDDeviceNotFound })
	patches.ApplyFunc(volume.CheckNoOtherPodStays, func(_ context.Context, _ *k8s.Client, nodeID string, volumeID string, targetPath string) error {
		if nodeID != stageNodeID || volumeID != stageVolumeID || filepath.Base(targetPath) != "mount" {
			t.Errorf("looked for pods beside %q on %q for %q, want the published path, %s, %s", targetPath, nodeID, volumeID, stageNodeID, stageVolumeID)
		}

		return fixture.stayErr
	})
	patches.ApplyFunc(volume.ReassembleMDDevice,
		func(context.Context, *k8s.Client, string, string, types.NamespacedName, time.Duration) (string, error) {
			fixture.steps = append(fixture.steps, "assemble")

			return healMDDeviceName, nil
		})
	patches.ApplyMethodFunc(&k8s.Client{}, "GetVolume",
		func(context.Context, string) (*meshstorv1.MeshStorVolume, error) {
			if !slices.Contains(fixture.steps, "assemble") {
				return volumeCR, nil
			}

			return volumeCR, fixture.getErr
		})
	patches.ApplyFunc(volumeid.FindPartitionsByVolumeID, func(context.Context, string) ([]blkid.DeviceInfo, error) {
		return []blkid.DeviceInfo{
			{Name: "nvme1n1p1", PartitionUUID: healLiveUUID},
			{Name: "nvme2n1p1", PartitionUUID: healDeletingUUID},
			{Name: "nvme3n1p1", PartitionUUID: healCreatingUUID, PartitionType: blkid.CreatingPartitionType},
		}, nil
	})
	patches.ApplyFunc(volume.HoldSplitBrainCopy, func(_ context.Context, _ volume.SplitBrainClient, _ string, _ string, partition *blkid.DeviceInfo) bool {
		return fixture.held[partition.PartitionUUID]
	})
	patches.ApplyFunc(volume.AddPartitionsToMDDevice,
		func(_ context.Context, _ string, _ string, mdDeviceName string, gotReplicaCount int, local []blkid.DeviceInfo, remote []blkid.DeviceInfo) error {
			if mdDeviceName != healMDDeviceName || gotReplicaCount != replicaCount || len(remote) != 0 {
				t.Errorf("add into %q at replicaCount %d with %d remote partitions, want %s, %d, none", mdDeviceName, gotReplicaCount, len(remote), healMDDeviceName, replicaCount)
			}
			fixture.steps = append(fixture.steps, "add")
			fixture.added = partitionUUIDs(local)

			return fixture.addErr
		})
	patches.ApplyFunc(volume.WipeCutCopies,
		func(_ context.Context, _ *k8s.Client, _ *meshstorv1.MeshStorVolume, _ string, mdDeviceName string, _ string, local []blkid.DeviceInfo) {
			if mdDeviceName != healMDDeviceName {
				t.Errorf("wipe of cut copies beside %q, want %s", mdDeviceName, healMDDeviceName)
			}
			fixture.steps = append(fixture.steps, "wipe")
			fixture.wiped = partitionUUIDs(local)
		})
	patches.ApplyFunc(volume.MountMDDevice, func(_ context.Context, _ string, _ string, _ string, _ bool, _ []string, stableWrites bool) error {
		if !stableWrites {
			t.Error("the self-heal mount dropped the volume's stableWrites")
		}
		fixture.steps = append(fixture.steps, "mount")

		return nil
	})
	patches.ApplyFunc(volume.BindMount, func(context.Context, string, string, bool) error { return nil })
	t.Cleanup(patches.Reset)

	return fixture
}

func publishSelfHeal(t *testing.T) error {
	t.Helper()
	req := publishRequest(t, false)
	req.StagingTargetPath = t.TempDir()
	req.VolumeId = stageVolumeID
	req.VolumeCapability.GetMount().FsType = "xfs"
	_, err := (&nodeServer{nodeID: stageNodeID}).NodePublishVolume(context.Background(), req)

	return err
}

// NodePublishVolume's self-heal assembles the md array without a local
// partition md was still rebuilding, and from replicaCount 2 no reconcile step
// returns a local partition whose superblock names a slot. As in
// NodeStageVolume, the add and the wipe of cut copies follow the assembly,
// before the mount, at every replicaCount. A Deleting partition and one still
// being zeroed are not offered.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestPublishSelfHeal_ReturnsLocalPartitionsAfterTheAssembly(t *testing.T) {
	for _, replicaCount := range []int{1, 2, 3} {
		fixture := patchPublishSelfHeal(t, replicaCount)
		err := publishSelfHeal(t)
		if err != nil {
			t.Fatalf("replicaCount %d: publish failed: %v", replicaCount, err)
		}
		if !slices.Equal(fixture.steps, []string{"assemble", "add", "wipe", "mount"}) {
			t.Fatalf("replicaCount %d: steps = %v, want assemble, add, wipe, mount", replicaCount, fixture.steps)
		}
		if !slices.Equal(fixture.added, []string{healLiveUUID}) || !slices.Equal(fixture.wiped, []string{healLiveUUID}) {
			t.Fatalf("replicaCount %d: added %v, wiped %v, want only the live partition in both", replicaCount, fixture.added, fixture.wiped)
		}
	}
}

// A local partition that may hold writes the md array lacks is neither added
// nor wiped, and the publish goes on: the md array serves without it.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestPublishSelfHeal_SplitBrainPartitionIsNeitherAddedNorWiped(t *testing.T) {
	fixture := patchPublishSelfHeal(t, 2)
	fixture.held[healLiveUUID] = true
	err := publishSelfHeal(t)
	if err != nil {
		t.Fatalf("publish failed: %v", err)
	}
	if len(fixture.added) != 0 || len(fixture.wiped) != 0 {
		t.Fatalf("added %v, wiped %v, want the held partition in neither", fixture.added, fixture.wiped)
	}
	if !slices.Contains(fixture.steps, "mount") {
		t.Fatalf("steps = %v, want the mount to follow", fixture.steps)
	}
}

// A failed add does not fail the publish: a retry would stop and assemble the
// md array again and meet the same refusal. Cut copies are still wiped for the
// join step, and the md array is mounted without what the add did not take.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestPublishSelfHeal_AddErrorStillWipesAndMounts(t *testing.T) {
	fixture := patchPublishSelfHeal(t, 2)
	fixture.addErr = errHealAdd
	err := publishSelfHeal(t)
	if err != nil {
		t.Fatalf("publish failed: %v", err)
	}
	if !slices.Equal(fixture.steps, []string{"assemble", "add", "wipe", "mount"}) {
		t.Fatalf("steps = %v, want assemble, add, wipe, mount", fixture.steps)
	}
}

//nolint:paralleltest // gomonkey patches process-global state
func TestPublishSelfHeal_GetVolumeErrorIsUnavailable(t *testing.T) {
	fixture := patchPublishSelfHeal(t, 2)
	fixture.getErr = errHealGet
	err := publishSelfHeal(t)
	if status.Code(err) != codes.Unavailable {
		t.Fatalf("err = %v, want Unavailable", err)
	}
	if !slices.Equal(fixture.steps, []string{"assemble"}) {
		t.Fatalf("steps = %v, want nothing after the assembly", fixture.steps)
	}
}

// The repair takes every pod's mount away with the md array, and kubelet does
// not publish those again. While another pod stays, nothing is touched, and the
// answer names that pod.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestPublishSelfHeal_WaitsWhileAnotherPodStays(t *testing.T) {
	fixture := patchPublishSelfHeal(t, 2)
	fixture.stayErr = fmt.Errorf("%w: apps/writer", volume.ErrMDDeviceServesPod)
	err := publishSelfHeal(t)
	if status.Code(err) != codes.Unavailable || !strings.Contains(err.Error(), "apps/writer") {
		t.Fatalf("err = %v, want Unavailable naming apps/writer", err)
	}
	if len(fixture.steps) != 0 {
		t.Fatalf("steps = %v, want none", fixture.steps)
	}
}
