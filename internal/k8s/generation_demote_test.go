// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package k8s_test

import (
	"context"
	"errors"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/test/testenv"
)

// seedDemotionVolume seeds a volume owned by ownerNode with two Synced
// column-1 entries (mirrorAUUID on node-a at firstGeneration, mirrorBUUID on
// node-b at secondGeneration) and returns a device-cache-bearing context.
func seedDemotionVolume(t *testing.T, cli client.Client, name string, ownerNode string, firstGeneration int64, secondGeneration int64) context.Context {
	t.Helper()
	ctx := devicecache.NewContext(context.Background())
	meshstor := k8s.NewClient(cli)
	testenv.SeedVolume(t, cli, name)
	err := meshstor.UpdateVolumeNodeName(ctx, name, ownerNode)
	if err != nil {
		t.Fatalf("claim owner: %v", err)
	}
	for _, seed := range []struct {
		nodeID string
		uuid   string
	}{{"node-a", mirrorAUUID}, {"node-b", mirrorBUUID}} {
		err = meshstor.ApplyVolumeIntentPartition(ctx, name, meshstorv1.MeshStorVolumePartition{
			NodeID: seed.nodeID, NVMEoFNamespaceID: 1, PartitionUUID: seed.uuid, State: k8s.StateCreated,
		})
		if err != nil {
			t.Fatalf("seed intent %s: %v", seed.nodeID, err)
		}
	}
	// An old stamp, so a state change shows even within the apiserver's one-second precision.
	stamp := &metav1.Time{Time: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}
	err = meshstor.ApplyVolumeObservedPartitions(ctx, name, []meshstorv1.MeshStorVolumePartition{
		{NodeID: "node-a", NVMEoFNamespaceID: 1, State: k8s.StateSynced, Column: ptrInt(1), Generation: ptr64(firstGeneration), UpdatedAt: stamp},
		{NodeID: "node-b", NVMEoFNamespaceID: 1, State: k8s.StateSynced, Column: ptrInt(1), Generation: ptr64(secondGeneration), UpdatedAt: stamp},
	})
	if err != nil {
		t.Fatalf("seed observed: %v", err)
	}
	devicecache.Preload(ctx, []blkid.DeviceInfo{
		{Name: "nvme0n1p1", PartitionUUID: mirrorAUUID, Holders: []string{"md0"}, MDState: "faulty", Slot: -1, Column: -1},
		{Name: "nvme1n1p1", PartitionUUID: mirrorBUUID, Holders: []string{"md0"}, MDState: "in_sync", Slot: 1, Column: 1},
	})

	return ctx
}

//nolint:paralleltest // envtest apiserver is shared per-process
func TestEnvtest_DemoteLowersTheFailedPartitionAndMarksItFaulty(t *testing.T) {
	cli := testenv.Start(t)
	ctx := seedDemotionVolume(t, cli, "pvc-demote", "node-a", 4, 4)
	before := getVolumeForTest(t, cli, "pvc-demote")

	err := k8s.NewClient(cli).DemoteNotInSyncPartitions(ctx, "pvc-demote", "node-a", "md0")
	if err != nil {
		t.Fatalf("demote: %v", err)
	}
	got := getVolumeForTest(t, cli, "pvc-demote")
	for index, partition := range got.Status.Partitions {
		want := int64(4)
		if partition.NodeID == testNodeA {
			want = 3
		}
		if k8s.GenerationValue(partition) != want {
			t.Fatalf("%s generation = %d, want %d", partition.NodeID, k8s.GenerationValue(partition), want)
		}
		wantState, stampKept := k8s.StateSynced, true
		if partition.NodeID == testNodeA {
			wantState, stampKept = k8s.StateFaulty, false
		}
		if partition.State != wantState || partition.UpdatedAt.Equal(before.Status.Partitions[index].UpdatedAt) != stampKept {
			t.Fatalf("%s state %s updatedAt %v, want %s with updatedAt kept=%v", partition.NodeID, partition.State, partition.UpdatedAt, wantState, stampKept)
		}
	}
}

//nolint:paralleltest // envtest apiserver is shared per-process
func TestEnvtest_DemoteRefusesWhenNotOwner(t *testing.T) {
	cli := testenv.Start(t)
	ctx := seedDemotionVolume(t, cli, "pvc-demote-notowner", "node-b", 4, 4)
	before := getVolumeForTest(t, cli, "pvc-demote-notowner")

	err := k8s.NewClient(cli).DemoteNotInSyncPartitions(ctx, "pvc-demote-notowner", "node-a", "md0")
	if !errors.Is(err, k8s.ErrNotVolumeOwner) {
		t.Fatalf("demote on a non-owner: err = %v, want ErrNotVolumeOwner", err)
	}
	if got := getVolumeForTest(t, cli, "pvc-demote-notowner"); got.ResourceVersion != before.ResourceVersion {
		t.Fatalf("refused demotion advanced resourceVersion %s -> %s", before.ResourceVersion, got.ResourceVersion)
	}
}

//nolint:paralleltest // envtest apiserver is shared per-process
func TestEnvtest_DemoteMarksAnAlreadyLowerPartitionOnceThenWritesNothing(t *testing.T) {
	cli := testenv.Start(t)
	ctx := seedDemotionVolume(t, cli, "pvc-demote-nothing", "node-a", 1, 4)
	meshstor := k8s.NewClient(cli)

	err := meshstor.DemoteNotInSyncPartitions(ctx, "pvc-demote-nothing", "node-a", "md0")
	if err != nil {
		t.Fatalf("first demote: %v", err)
	}
	before := getVolumeForTest(t, cli, "pvc-demote-nothing")
	for _, partition := range before.Status.Partitions {
		if partition.NodeID == testNodeA && (partition.State != k8s.StateFaulty || k8s.GenerationValue(partition) != 1) {
			t.Fatalf("faulty partition = state %s generation %d, want Faulty and 1", partition.State, k8s.GenerationValue(partition))
		}
	}

	err = meshstor.DemoteNotInSyncPartitions(ctx, "pvc-demote-nothing", "node-a", "md0")
	if err != nil {
		t.Fatalf("second demote: %v", err)
	}
	if got := getVolumeForTest(t, cli, "pvc-demote-nothing"); got.ResourceVersion != before.ResourceVersion {
		t.Fatalf("no-op demotion advanced resourceVersion %s -> %s", before.ResourceVersion, got.ResourceVersion)
	}
}

//nolint:paralleltest // envtest apiserver is shared per-process
func TestEnvtest_DemoteWithoutAVolumeCRWritesNothing(t *testing.T) {
	cli := testenv.Start(t)
	ctx := devicecache.NewContext(context.Background())

	err := k8s.NewClient(cli).DemoteNotInSyncPartitions(ctx, "pvc-demote-absent", "node-a", "md0")
	if err != nil {
		t.Fatalf("demote without a CR: err = %v, want nil", err)
	}
}
