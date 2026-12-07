// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package k8s_test

import (
	"context"
	"errors"
	"testing"

	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/test/testenv"
)

const (
	oneGiB = 1 << 30
	// Same column (YY=01), different random XXXX — the shape an expansion
	// or replacement spare has next to the member it replaces. Sorting partition
	// UUIDs (what FindPartitionsByVolumeID hands the caller) breaks the tie on
	// that random segment, so the spare can sort ahead of the live member.
	memberUUID = "77777701-aaaa-0000-0000-000000000001"
	spareUUID  = "77777701-0bbb-0000-0000-000000000001"
)

// seedNSIDVolume creates a stripeWidth=1 / replicaCount=1 volume whose NSID pool
// is the usual 2*stripeWidth, and writes the given partitions into its status.
func seedNSIDVolume(t *testing.T, cli client.Client, name string, partitions []meshstorv1.MeshStorVolumePartition) {
	t.Helper()
	vol := &meshstorv1.MeshStorVolume{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: meshstorv1.MeshStorVolumeSpec{
			Capacity:           *resource.NewQuantity(oneGiB, resource.BinarySI),
			ReplicaCount:       1,
			StripeWidth:        1,
			NVMEoFNamespaceIDs: []uint32{1, 2},
		},
	}
	err := cli.Create(context.Background(), vol)
	if err != nil {
		t.Fatalf("create %s: %v", name, err)
	}
	vol.Status.Partitions = partitions
	err = cli.Status().Update(context.Background(), vol)
	if err != nil {
		t.Fatalf("seed status %s: %v", name, err)
	}
}

// A partition already recorded in the CR keeps its own NSID across a NodeStage.
// RequestVolumePartitions used to derive the NSID from the partition's position
// in the on-disk list, so a spare that legitimately holds an upper-half NSID
// (UpdateVolumeLocalPartition allocates the first FREE ID) was rewritten to
// NVMEoFNamespaceIDs[0] once the member it replaced was reaped and it became the
// only local partition — recording one physical partition under two NSID keys,
// downgrading its State and resetting its freshness rank.
//
//nolint:paralleltest // envtest apiserver is shared per-process
func TestEnvtest_RequestVolumePartitionsKeepsRecordedNSID(t *testing.T) {
	ctx := context.Background()
	cli := testenv.Start(t)
	meshstor := k8s.NewClient(cli)

	seven := int64(7)
	seedNSIDVolume(t, cli, "pvc-nsid", []meshstorv1.MeshStorVolumePartition{{
		NodeID: "node-this", NVMEoFNamespaceID: 2, PartitionUUID: spareUUID,
		State: k8s.StateSynced, Generation: &seven,
		Size: *resource.NewQuantity(oneGiB, resource.BinarySI),
	}})

	latest, err := meshstor.GetVolume(ctx, "pvc-nsid")
	if err != nil {
		t.Fatalf("get: %v", err)
	}

	local := []blkid.DeviceInfo{{PartitionUUID: spareUUID, Size: oneGiB}}
	_, err = meshstor.RequestVolumePartitions(ctx, latest, "node-this", nil, local, 1, 1)
	if err != nil {
		t.Fatalf("RequestVolumePartitions: %v", err)
	}

	var got meshstorv1.MeshStorVolume
	err = cli.Get(ctx, client.ObjectKey{Name: "pvc-nsid"}, &got)
	if err != nil {
		t.Fatalf("get after: %v", err)
	}
	if len(got.Status.Partitions) != 1 {
		t.Fatalf("one on-disk partition must stay one CR entry, got %d: %+v", len(got.Status.Partitions), got.Status.Partitions)
	}
	if got.Status.Partitions[0].NVMEoFNamespaceID != 2 {
		t.Errorf("recorded partition was rebound: nsid = %d, want 2", got.Status.Partitions[0].NVMEoFNamespaceID)
	}
	if got.Status.Partitions[0].PartitionUUID != spareUUID {
		t.Errorf("nsid 2 no longer holds its own UUID: %q", got.Status.Partitions[0].PartitionUUID)
	}
}

// UpdateVolumeLocalPartition must update an already-recorded partition at its
// OWN key, even when an empty-UUID Requested slot for the same node precedes it
// in the list. The matcher used to accept any empty-UUID entry before checking
// whether the UUID already lived at another key, so a state/size update for a
// recorded member would stamp it onto the placeholder — recording one partition
// under two NSIDs and consuming a slot meant for a partition that does not exist
// yet. transitionRequestedToCreated guards this by skipping recorded UUIDs, but
// the expand callers rely on the matcher alone.
//
//nolint:paralleltest // envtest apiserver is shared per-process
func TestEnvtest_UpdateVolumeLocalPartitionKeepsRecordedNSIDOverPlaceholder(t *testing.T) {
	ctx := context.Background()
	cli := testenv.Start(t)
	meshstor := k8s.NewClient(cli)

	// The placeholder is listed FIRST: it is what the old first-match loop hit.
	seedNSIDVolume(t, cli, "pvc-slot", []meshstorv1.MeshStorVolumePartition{
		{NodeID: "node-this", NVMEoFNamespaceID: 1, State: k8s.StateRequested},
		{
			NodeID: "node-this", NVMEoFNamespaceID: 2, PartitionUUID: memberUUID,
			State: k8s.StateCreated,
			Size:  *resource.NewQuantity(oneGiB, resource.BinarySI),
		},
	})

	latest, err := meshstor.GetVolume(ctx, "pvc-slot")
	if err != nil {
		t.Fatalf("get: %v", err)
	}

	_, err = meshstor.UpdateVolumeLocalPartition(ctx, latest, "node-this", memberUUID, k8s.StateSynced, oneGiB)
	if err != nil {
		t.Fatalf("UpdateVolumeLocalPartition: %v", err)
	}

	var got meshstorv1.MeshStorVolume
	err = cli.Get(ctx, client.ObjectKey{Name: "pvc-slot"}, &got)
	if err != nil {
		t.Fatalf("get after: %v", err)
	}
	if len(got.Status.Partitions) != 2 {
		t.Fatalf("entry count changed, got %d: %+v", len(got.Status.Partitions), got.Status.Partitions)
	}
	for _, partition := range got.Status.Partitions {
		if partition.NVMEoFNamespaceID == 1 && partition.PartitionUUID != "" {
			t.Errorf("the Requested placeholder was consumed by a recorded partition: %+v", partition)
		}
		if partition.NVMEoFNamespaceID == 2 {
			if partition.PartitionUUID != memberUUID {
				t.Errorf("nsid 2 lost its UUID: %q", partition.PartitionUUID)
			}
			if partition.State != k8s.StateSynced {
				t.Errorf("the update landed elsewhere: nsid 2 state = %q, want %q", partition.State, k8s.StateSynced)
			}
		}
	}
}

// The expansion window: the old member and its same-column spare are both on
// disk, and the spare sorts FIRST (the UUID tiebreak is a random segment). Each
// must keep the NSID the CR recorded for it — a positional bind would swap the
// two keys, handing each member the other's transport channel and rank.
//
//nolint:paralleltest // envtest apiserver is shared per-process
func TestEnvtest_RequestVolumePartitionsKeepsNSIDsDuringExpansionWindow(t *testing.T) {
	ctx := context.Background()
	cli := testenv.Start(t)
	meshstor := k8s.NewClient(cli)

	seven := int64(7)
	seedNSIDVolume(t, cli, "pvc-expand", []meshstorv1.MeshStorVolumePartition{
		{
			NodeID: "node-this", NVMEoFNamespaceID: 1, PartitionUUID: memberUUID,
			State: k8s.StateSynced, Generation: &seven,
			Size: *resource.NewQuantity(oneGiB, resource.BinarySI),
		},
		{
			NodeID: "node-this", NVMEoFNamespaceID: 2, PartitionUUID: spareUUID,
			State: k8s.StateCreated,
			Size:  *resource.NewQuantity(oneGiB, resource.BinarySI),
		},
	})

	latest, err := meshstor.GetVolume(ctx, "pvc-expand")
	if err != nil {
		t.Fatalf("get: %v", err)
	}

	// UUID-sorted, as FindPartitionsByVolumeID returns them: the spare leads.
	local := []blkid.DeviceInfo{
		{PartitionUUID: spareUUID, Size: oneGiB},
		{PartitionUUID: memberUUID, Size: oneGiB},
	}
	_, err = meshstor.RequestVolumePartitions(ctx, latest, "node-this", nil, local, 1, 1)
	if err != nil {
		t.Fatalf("RequestVolumePartitions: %v", err)
	}

	var got meshstorv1.MeshStorVolume
	err = cli.Get(ctx, client.ObjectKey{Name: "pvc-expand"}, &got)
	if err != nil {
		t.Fatalf("get after: %v", err)
	}
	if len(got.Status.Partitions) != 2 {
		t.Fatalf("two on-disk partitions must stay two CR entries, got %d: %+v", len(got.Status.Partitions), got.Status.Partitions)
	}
	byNSID := make(map[uint32]string, len(got.Status.Partitions))
	for _, partition := range got.Status.Partitions {
		byNSID[partition.NVMEoFNamespaceID] = partition.PartitionUUID
	}
	if byNSID[1] != memberUUID {
		t.Errorf("nsid 1 must still hold the live member: got %q, want %q", byNSID[1], memberUUID)
	}
	if byNSID[2] != spareUUID {
		t.Errorf("nsid 2 must still hold the spare: got %q, want %q", byNSID[2], spareUUID)
	}
}

// A shortfall records the stage's own partition against the real API server and
// leaves the other node's entry alone: the apply writes node-a's list-map key
// only, and no Requested entry is written for a node that was only planned.
//
//nolint:paralleltest // envtest apiserver is shared per-process
func TestEnvtest_RequestVolumePartitionsShortfallKeepsOtherNodesEntry(t *testing.T) {
	const (
		nodeBUUID = "77777701-bbbb-44a4-9b2a-07d927c803a7"
		nodeAUUID = "77777701-aaaa-44a4-9b2a-07d927c803a7"
	)
	tests := []struct {
		name           string
		volumeName     string
		availableNodes []string
		replicaCount   int
	}{
		{name: "no free node", volumeName: "pvc-short-none", replicaCount: 3},
		{name: "one free node, still short", volumeName: "pvc-short-one", availableNodes: []string{"node-c"}, replicaCount: 4},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			cli := testenv.Start(t)
			meshstor := k8s.NewClient(cli)
			seedNSIDVolume(t, cli, tt.volumeName, []meshstorv1.MeshStorVolumePartition{{
				NodeID: "node-b", NVMEoFNamespaceID: 1, PartitionUUID: nodeBUUID,
				State: k8s.StateSynced, Size: *resource.NewQuantity(oneGiB, resource.BinarySI),
			}})
			latest, err := meshstor.GetVolume(ctx, tt.volumeName)
			if err != nil {
				t.Fatalf("get: %v", err)
			}

			local := []blkid.DeviceInfo{{PartitionUUID: nodeAUUID, Size: oneGiB}}
			count, err := meshstor.RequestVolumePartitions(ctx, latest, "node-a", tt.availableNodes, local, tt.replicaCount, 1)
			if !errors.Is(err, k8s.ErrNotEnoughNodesToRequestPartitions) {
				t.Fatalf("err = %v, want ErrNotEnoughNodesToRequestPartitions", err)
			}
			if count != 0 {
				t.Errorf("count = %d, want 0", count)
			}

			var got meshstorv1.MeshStorVolume
			err = cli.Get(ctx, client.ObjectKey{Name: tt.volumeName}, &got)
			if err != nil {
				t.Fatalf("get after: %v", err)
			}
			byNode := make(map[string]meshstorv1.MeshStorVolumePartition, len(got.Status.Partitions))
			for _, entry := range got.Status.Partitions {
				if entry.State == k8s.StateRequested {
					t.Errorf("a Requested entry was written: %+v", entry)
				}
				byNode[entry.NodeID] = entry
			}
			if len(got.Status.Partitions) != 2 {
				t.Fatalf("want node-a and node-b entries, got %+v", got.Status.Partitions)
			}
			nodeB := byNode["node-b"]
			if nodeB.NVMEoFNamespaceID != 1 || nodeB.PartitionUUID != nodeBUUID || nodeB.State != k8s.StateSynced {
				t.Errorf("node-b's entry changed: %+v", nodeB)
			}
			if byNode["node-a"].PartitionUUID != nodeAUUID {
				t.Errorf("node-a's own entry not recorded: %+v", byNode["node-a"])
			}
		})
	}
}
