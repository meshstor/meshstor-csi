// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package k8s_test

import (
	"context"
	"testing"

	"k8s.io/apimachinery/pkg/api/resource"
	"sigs.k8s.io/controller-runtime/pkg/client"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/volumeid"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/test/testenv"
)

// The no-revert pin: RequestVolumePartitions re-applies planned entries
// cloned from a PRE-BUMP snapshot; an already-ranked witness's Generation
// must survive that re-apply. This is the exact NodeStage sequence (bump
// inside AssembleMDDevice, then RequestVolumePartitions re-applies from its
// earlier CR read) that would un-write the bump if the intent apply ever
// honored a Generation value carried in from a stale snapshot.
//
//nolint:paralleltest // envtest apiserver is shared per-process
func TestEnvtest_RequestVolumePartitionsDoesNotRevertBump(t *testing.T) {
	ctx := context.Background()
	cli := testenv.Start(t)
	meshstor := k8s.NewClient(cli)
	testenv.SeedVolume(t, cli, "pvc-1")
	err := meshstor.UpdateVolumeNodeName(ctx, "pvc-1", "node-this")
	if err != nil {
		t.Fatalf("claim: %v", err)
	}

	// Pre-bump snapshot: the witness entry exists with an explicit zero (the
	// post-creation, pre-first-bump state — a new identity zeroes on apply).
	err = meshstor.ApplyVolumeIntentPartition(ctx, "pvc-1", meshstorv1.MeshStorVolumePartition{
		NodeID: "node-this", NVMEoFNamespaceID: 1, State: k8s.StateCreated,
		PartitionUUID: "77777701-aaaa-0000-0000-000000000001",
	})
	if err != nil {
		t.Fatalf("seed zeroed witness: %v", err)
	}
	preBump, err := meshstor.GetVolume(ctx, "pvc-1") // the snapshot RequestVolumePartitions will hold
	if err != nil {
		t.Fatalf("get snapshot: %v", err)
	}

	// The bump lands (simulating the assembly bump inside AssembleMDDevice).
	one := int64(1)
	err = meshstor.ApplyVolumeObservedPartitions(ctx, "pvc-1", []meshstorv1.MeshStorVolumePartition{
		{NodeID: "node-this", NVMEoFNamespaceID: 1, State: k8s.StateSynced, Generation: &one},
	})
	if err != nil {
		t.Fatalf("bump: %v", err)
	}

	// RequestVolumePartitions re-applies from the PRE-BUMP snapshot
	// (as NodeStageVolume does after assembly). replicaCount=1/stripeWidth=1 with the local
	// partition already planned means no new remote requests.
	local := blkid.DeviceInfo{PartitionUUID: "77777701-aaaa-0000-0000-000000000001", Size: 1024}
	_, err = meshstor.RequestVolumePartitions(ctx, preBump, "node-this", nil, []blkid.DeviceInfo{local}, 1, 1)
	if err != nil {
		t.Fatalf("re-apply: %v", err)
	}

	var got meshstorv1.MeshStorVolume
	err = cli.Get(ctx, client.ObjectKey{Name: "pvc-1"}, &got)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Status.Partitions[0].Generation == nil || *got.Status.Partitions[0].Generation != 1 {
		t.Fatalf("re-apply reverted the bump: generation = %v, want 1", got.Status.Partitions[0].Generation)
	}
}

// A stage holds the CR it read at its start through assembly and local
// carving. Another node's entry in that read is that node's to write, and the
// intent manager is named after the entry, not the writer: re-applying the
// stale copy here lands under the very manager the other node used and puts
// back what it wrote in between. Seen live during a PVC resize: the provider
// grew its partition and recorded the new size, and the owner's stage reverted
// the entry to the old one.
//
//nolint:paralleltest // envtest apiserver is shared per-process
func TestEnvtest_RequestVolumePartitionsKeepsAnotherNodesNewerSize(t *testing.T) {
	const (
		remoteNodeID = "node-b"
		remoteUUID   = "77777701-bbbb-0000-0000-000000000001"
	)
	ctx := context.Background()
	cli := testenv.Start(t)
	meshstor := k8s.NewClient(cli)
	testenv.SeedVolume(t, cli, "pvc-stale")

	for _, partition := range []meshstorv1.MeshStorVolumePartition{
		{NodeID: "node-this", NVMEoFNamespaceID: 1, State: k8s.StateSynced, PartitionUUID: memberUUID, Size: *resource.NewQuantity(oneGiB, resource.BinarySI)},
		{NodeID: remoteNodeID, NVMEoFNamespaceID: 1, State: k8s.StateSynced, PartitionUUID: remoteUUID, Size: *resource.NewQuantity(oneGiB, resource.BinarySI)},
	} {
		err := meshstor.ApplyVolumeIntentPartition(ctx, "pvc-stale", partition)
		if err != nil {
			t.Fatalf("seed %s: %v", partition.NodeID, err)
		}
	}
	stale, err := meshstor.GetVolume(ctx, "pvc-stale") // the stage-start read
	if err != nil {
		t.Fatalf("get snapshot: %v", err)
	}

	// node-b grows its partition for the resize and records the new size.
	err = meshstor.UpdatePartitionSize(ctx, stale, remoteUUID, 2*oneGiB)
	if err != nil {
		t.Fatalf("grow: %v", err)
	}

	// node-this reaches RequestVolumePartitions with the stage-start read.
	local := blkid.DeviceInfo{PartitionUUID: memberUUID, Size: oneGiB}
	_, err = meshstor.RequestVolumePartitions(ctx, stale, "node-this", nil, []blkid.DeviceInfo{local}, 2, 1)
	if err != nil {
		t.Fatalf("re-apply: %v", err)
	}

	var got meshstorv1.MeshStorVolume
	err = cli.Get(ctx, client.ObjectKey{Name: "pvc-stale"}, &got)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	found := false
	for _, partition := range got.Status.Partitions {
		if partition.NodeID != remoteNodeID {
			continue
		}
		found = true
		if partition.Size.Value() != 2*oneGiB {
			t.Fatalf("the stage put %s's old size back: size = %s, want %s", remoteNodeID, partition.Size.String(), resource.NewQuantity(2*oneGiB, resource.BinarySI).String())
		}
	}
	if !found {
		t.Fatalf("the stage dropped %s's entry: %+v", remoteNodeID, got.Status.Partitions)
	}
}

// A reaped member's rank can be re-inserted at a bare (nodeID, nsid) key by
// an in-flight observed apply — a generation-only entry with no UUID and no
// state. The fresh member taking that key must never inherit the dead member's
// rank. The Requested placeholder that precedes it does NOT erase the rank: it
// carries no UUID, so ColMaxByColumn cannot decode a column for it and the
// parked rank can neither witness nor block. The erase lands on the apply that
// stamps the created partition's UUID onto the key — the first moment the rank
// would otherwise become consumable. This pins that whole sequence.
//
//nolint:paralleltest // envtest apiserver is shared per-process
func TestEnvtest_FreshIdentityErasesReinsertedRank(t *testing.T) {
	ctx := context.Background()
	cli := testenv.Start(t)
	meshstor := k8s.NewClient(cli)
	testenv.SeedVolume(t, cli, "pvc-zombie")

	// The re-inserted leftover: observed owns generation=5 on an entry that
	// has no UUID and no state.
	five := int64(5)
	err := meshstor.ApplyVolumeObservedPartitions(ctx, "pvc-zombie", []meshstorv1.MeshStorVolumePartition{
		{NodeID: "node-b", NVMEoFNamespaceID: 1, Generation: &five},
	})
	if err != nil {
		t.Fatalf("seed leftover: %v", err)
	}
	var got meshstorv1.MeshStorVolume
	err = cli.Get(ctx, client.ObjectKey{Name: "pvc-zombie"}, &got)
	if err != nil {
		t.Fatalf("get leftover: %v", err)
	}
	if len(got.Status.Partitions) != 1 || got.Status.Partitions[0].State != "" || got.Status.Partitions[0].PartitionUUID != "" {
		t.Fatalf("leftover seed is not generation-only: %+v", got.Status.Partitions)
	}

	// The reconciler opens a placeholder at the key. It has no UUID, so it
	// takes no rank of its own and leaves the leftover's rank in place —
	// inert, because a UUID-less entry contributes no column to colMax.
	err = meshstor.ApplyVolumeIntentPartition(ctx, "pvc-zombie", meshstorv1.MeshStorVolumePartition{
		NodeID: "node-b", NVMEoFNamespaceID: 1, State: k8s.StateRequested,
	})
	if err != nil {
		t.Fatalf("placeholder apply: %v", err)
	}
	err = cli.Get(ctx, client.ObjectKey{Name: "pvc-zombie"}, &got)
	if err != nil {
		t.Fatalf("get placeholder: %v", err)
	}
	if got.Status.Partitions[0].Generation == nil || *got.Status.Partitions[0].Generation != 5 {
		t.Fatalf("placeholder disturbed the parked rank: generation = %v, want 5", got.Status.Partitions[0].Generation)
	}
	if _, decodable := volumeid.PartitionUUIDSeq(got.Status.Partitions[0].PartitionUUID); decodable {
		t.Fatalf("the parked rank is not inert: the placeholder decodes to a column and can witness: %+v", got.Status.Partitions[0])
	}

	// The selected node creates the partition and stamps its UUID onto the
	// key: the identity at the key changed, so the leftover's rank is seized
	// back to 0 rather than blessing the brand-new member.
	err = meshstor.ApplyVolumeIntentPartition(ctx, "pvc-zombie", meshstorv1.MeshStorVolumePartition{
		NodeID: "node-b", NVMEoFNamespaceID: 1, State: k8s.StateCreated,
		PartitionUUID: "77777701-cccc-0000-0000-000000000001",
	})
	if err != nil {
		t.Fatalf("created apply: %v", err)
	}
	err = cli.Get(ctx, client.ObjectKey{Name: "pvc-zombie"}, &got)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Status.Partitions[0].Generation == nil || *got.Status.Partitions[0].Generation != 0 {
		t.Fatalf("fresh identity inherited the leftover's rank: generation = %v, want 0", got.Status.Partitions[0].Generation)
	}
}

// A UUID-less entry carrying a rank AND a column is the widest shape a reap
// race can resurrect. ColMaxByColumn's identity rule keeps that ghost from
// fencing its column, and an observe tick over it stamps nothing that would
// let it: after the apply there is no column-1 ceiling of 99.
//
//nolint:paralleltest // envtest apiserver is shared per-process
func TestEnvtest_ZombieWithRecordedColumnCannotBlockItsColumn(t *testing.T) {
	ctx := devicecache.NewContext(context.Background())
	cli := testenv.Start(t)
	meshstor := k8s.NewClient(cli)
	testenv.SeedVolume(t, cli, "pvc-zombie-column")
	err := meshstor.UpdateVolumeNodeName(ctx, "pvc-zombie-column", "node-a")
	if err != nil {
		t.Fatalf("claim owner: %v", err)
	}
	// The resurrected shape: a rank and a column but NO identity.
	err = meshstor.ApplyVolumeObservedPartitions(ctx, "pvc-zombie-column", []meshstorv1.MeshStorVolumePartition{
		{NodeID: "node-a", NVMEoFNamespaceID: 1, Column: ptrInt(1), Generation: ptr64(99)},
	})
	if err != nil {
		t.Fatalf("seed zombie: %v", err)
	}

	devicecache.Preload(ctx, []blkid.DeviceInfo{operationalAnchor("ms0")})
	latest, err := meshstor.GetVolume(ctx, "pvc-zombie-column")
	if err != nil {
		t.Fatalf("get volume: %v", err)
	}
	err = meshstor.UpdateVolumePartitionStatesByMDName(ctx, latest, "node-a", "ms0")
	if err != nil {
		t.Fatalf("update states: %v", err)
	}

	var got meshstorv1.MeshStorVolume
	err = cli.Get(ctx, client.ObjectKey{Name: "pvc-zombie-column"}, &got)
	if err != nil {
		t.Fatalf("get after apply: %v", err)
	}
	if colMax := k8s.ColMaxByColumn(got.Status.Partitions); colMax[1] == 99 {
		t.Fatalf("the reap-race zombie fenced column 1 at 99: %v — a UUID-less entry must neither witness nor block", colMax)
	}
}
