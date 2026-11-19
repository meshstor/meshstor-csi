// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package k8s_test

import (
	"context"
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

// A generation-only entry (replaced state) keeps its Generation
// alive through the observed apply WITHOUT touching .state or .updatedAt —
// the updatedAt stamp exclusion is what keeps crOnlyDeleteSettleDelay running.
//
//nolint:paralleltest // envtest apiserver is shared per-process
func TestEnvtest_GenerationOnlyEmissionKeepsRankAndTimer(t *testing.T) {
	ctx := context.Background()
	cli := testenv.Start(t)
	meshstor := k8s.NewClient(cli)
	testenv.SeedVolume(t, cli, "pvc-1")

	// Intent creates a Deleting entry with a known UpdatedAt. Truncate to
	// whole seconds: NewVolumeStatusApplyObj serializes RFC3339 (second
	// precision), so a nanosecond-bearing fixture could never round-trip.
	past := metav1.Time{Time: time.Now().Add(-2 * time.Minute).Truncate(time.Second)}
	err := meshstor.ApplyVolumeIntentPartition(ctx, "pvc-1", meshstorv1.MeshStorVolumePartition{
		NodeID: "node-a", NVMEoFNamespaceID: 1, State: k8s.StateDeleting,
		PartitionUUID: "77777701-aaaa-0000-0000-000000000001", UpdatedAt: &past,
	})
	if err != nil {
		t.Fatalf("intent: %v", err)
	}
	// Observed previously ranked it (before it became Deleting).
	five := int64(5)
	err = meshstor.ApplyVolumeObservedPartitions(ctx, "pvc-1", []meshstorv1.MeshStorVolumePartition{
		{NodeID: "node-a", NVMEoFNamespaceID: 1, Generation: &five}, // generation-only: State == ""
	})
	if err != nil {
		t.Fatalf("observed generation-only: %v", err)
	}

	var got meshstorv1.MeshStorVolume
	err = cli.Get(ctx, client.ObjectKey{Name: "pvc-1"}, &got)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	entry := got.Status.Partitions[0]
	if entry.Generation == nil || *entry.Generation != 5 {
		t.Fatalf("generation-only emission lost rank: %v", entry.Generation)
	}
	if entry.State != k8s.StateDeleting {
		t.Fatalf("generation-only emission touched state: %q", entry.State)
	}
	if entry.UpdatedAt == nil || entry.UpdatedAt.Unix() != past.Unix() {
		t.Fatalf("generation-only emission refreshed updatedAt (timer reset): %v", entry.UpdatedAt)
	}
}

// The three members of the single-column (3-way mirror) stats-path fence pin.
const (
	statsAUUID = "77777701-aaaa-4000-8000-0000000000a1"
	statsBUUID = "77777701-bbbb-4000-8000-0000000000b1"
	statsCUUID = "77777701-cccc-4000-8000-0000000000c1"
)

// The observed-transition bump is the ONLY bump a mounted, healthy volume gets —
// nothing reassembles or unstages it for as long as it serves — so the moment a
// member falls out of the in-sync set is the moment the fence has to be raised.
//
// C drops to rebuilding (Synced -> Syncing: the transition that fires the bump).
// The two members still in sync rise to colMax+1 and C stays at 4, below its
// column's max, where the assembly gate will refuse it. B also proves the lift
// reads each member's own state rather than the array's map: the map still calls C
// in_sync from an earlier point in the scan.
//
//nolint:paralleltest,funlen // envtest apiserver is shared per-process; integration scenario
func TestEnvtest_ObservedTransitionBumpFencesTheDroppedMember(t *testing.T) {
	ctx := devicecache.NewContext(context.Background())
	cli := testenv.Start(t)
	meshstor := k8s.NewClient(cli)
	testenv.SeedVolume(t, cli, "pvc-stats-fence")
	err := meshstor.UpdateVolumeNodeName(ctx, "pvc-stats-fence", "node-a")
	if err != nil {
		t.Fatalf("claim owner: %v", err)
	}
	for _, seed := range []struct {
		nodeID string
		nsid   uint32
		uuid   string
	}{{"node-a", 1, statsAUUID}, {"node-b", 2, statsBUUID}, {"node-c", 3, statsCUUID}} {
		err = meshstor.ApplyVolumeIntentPartition(ctx, "pvc-stats-fence", meshstorv1.MeshStorVolumePartition{
			NodeID: seed.nodeID, NVMEoFNamespaceID: seed.nsid, PartitionUUID: seed.uuid, State: k8s.StateCreated,
		})
		if err != nil {
			t.Fatalf("seed intent %s: %v", seed.nodeID, err)
		}
	}
	err = meshstor.ApplyVolumeObservedPartitions(ctx, "pvc-stats-fence", []meshstorv1.MeshStorVolumePartition{
		{NodeID: "node-a", NVMEoFNamespaceID: 1, State: k8s.StateSynced, Column: ptrInt(1), Generation: ptr64(4)},
		{NodeID: "node-b", NVMEoFNamespaceID: 2, State: k8s.StateSynced, Column: ptrInt(1), Generation: ptr64(4)},
		{NodeID: "node-c", NVMEoFNamespaceID: 3, State: k8s.StateSynced, Column: ptrInt(1), Generation: ptr64(4)},
	})
	if err != nil {
		t.Fatalf("seed observed: %v", err)
	}

	// C is rebuilding now. The array's member map — read earlier in the scan —
	// still calls it in_sync; only C's own reading shows the spare state.
	devicecache.Preload(ctx, []blkid.DeviceInfo{
		{
			Name: "md0", MDRaidDisks: 3, MDCopies: 3,
			MDMembers:     map[string]string{"nvme0n1p1": "in_sync", "nvme1n1p1": "in_sync", "nvme2n1p1": "in_sync"},
			MDMemberSlots: map[string]int{"nvme0n1p1": 0, "nvme1n1p1": 1, "nvme2n1p1": 2},
		},
		{Name: "nvme0n1p1", PartitionUUID: statsAUUID, Holders: []string{"md0"}, MDState: "in_sync", Slot: 0, Column: 1},
		{Name: "nvme1n1p1", PartitionUUID: statsBUUID, Holders: []string{"md0"}, MDState: "in_sync", Slot: 1, Column: 1},
		{Name: "nvme2n1p1", PartitionUUID: statsCUUID, Holders: []string{"md0"}, MDState: "spare", Slot: 2, Column: 1},
	})

	latest, err := meshstor.GetVolume(ctx, "pvc-stats-fence")
	if err != nil {
		t.Fatalf("get volume: %v", err)
	}
	err = meshstor.UpdateVolumePartitionStatesByMDName(ctx, latest, "node-a", "md0")
	if err != nil {
		t.Fatalf("update states: %v", err)
	}

	var got meshstorv1.MeshStorVolume
	err = cli.Get(ctx, client.ObjectKey{Name: "pvc-stats-fence"}, &got)
	if err != nil {
		t.Fatalf("get after apply: %v", err)
	}
	ranks := map[string]int64{}
	states := map[string]string{}
	for _, partition := range got.Status.Partitions {
		ranks[partition.NodeID] = k8s.GenerationValue(partition)
		states[partition.NodeID] = partition.State
	}
	if states["node-c"] != k8s.StateSyncing {
		t.Fatalf("node-c state = %q, want %q", states["node-c"], k8s.StateSyncing)
	}
	if ranks["node-a"] != 5 || ranks["node-b"] != 5 {
		t.Fatalf("in-sync members = %d/%d, want both at colMax+1 = 5", ranks["node-a"], ranks["node-b"])
	}
	if ranks["node-c"] != 4 {
		t.Fatalf("dropped member = %d, want unchanged 4 — it must fall behind the members that stayed in sync", ranks["node-c"])
	}
}

// Observed re-emits Slot/Column (not only Generation) for a replaced-state
// entry, so the apiserver keeps them across the stats apply. A Deleting entry
// carrying {Slot: 0, Column: 1, Generation: 7} is observed with NO live device;
// all three fields must survive, and intent keeps the state. An entry stripped
// of its column could no longer block that column's ceiling.
//
//nolint:paralleltest // envtest apiserver is shared per-process
func TestEnvtest_ReplacedStateEntryRetainsPosition(t *testing.T) {
	ctx := devicecache.NewContext(context.Background())
	cli := testenv.Start(t)
	meshstor := k8s.NewClient(cli)
	testenv.SeedVolume(t, cli, "pvc-replaced-pos")
	err := meshstor.UpdateVolumeNodeName(ctx, "pvc-replaced-pos", "node-a")
	if err != nil {
		t.Fatalf("claim owner: %v", err)
	}
	// Intent owns the Deleting state; observed owns slot/column/generation.
	err = meshstor.ApplyVolumeIntentPartition(ctx, "pvc-replaced-pos", meshstorv1.MeshStorVolumePartition{
		NodeID: "node-a", NVMEoFNamespaceID: 1, PartitionUUID: statsAUUID, State: k8s.StateDeleting,
	})
	if err != nil {
		t.Fatalf("seed intent: %v", err)
	}
	err = meshstor.ApplyVolumeObservedPartitions(ctx, "pvc-replaced-pos", []meshstorv1.MeshStorVolumePartition{
		{NodeID: "node-a", NVMEoFNamespaceID: 1, Slot: ptrInt(0), Column: ptrInt(1), Generation: ptr64(7)},
	})
	if err != nil {
		t.Fatalf("seed observed position: %v", err)
	}

	devicecache.Preload(ctx, []blkid.DeviceInfo{operationalAnchor("ms0")})
	latest, err := meshstor.GetVolume(ctx, "pvc-replaced-pos")
	if err != nil {
		t.Fatalf("get volume: %v", err)
	}
	err = meshstor.UpdateVolumePartitionStatesByMDName(ctx, latest, "node-a", "ms0")
	if err != nil {
		t.Fatalf("update states: %v", err)
	}

	var got meshstorv1.MeshStorVolume
	err = cli.Get(ctx, client.ObjectKey{Name: "pvc-replaced-pos"}, &got)
	if err != nil {
		t.Fatalf("get after apply: %v", err)
	}
	member := got.Status.Partitions[0]
	if member.State != k8s.StateDeleting {
		t.Fatalf("state = %q, want Deleting (intent keeps authority)", member.State)
	}
	if member.Slot == nil || *member.Slot != 0 {
		t.Fatalf("slot = %v, want 0 retained across the apply", member.Slot)
	}
	if member.Column == nil || *member.Column != 1 {
		t.Fatalf("column = %v, want 1 retained across the apply", member.Column)
	}
	if k8s.GenerationValue(member) != 7 {
		t.Fatalf("generation = %d, want 7 retained across the apply", k8s.GenerationValue(member))
	}
}

// The moved member (recorded in column 1, re-seated by the kernel into column
// 2) and the column-2 peer that pins colMax[2] in the void+lift pin.
const (
	movedMemberUUID = "77777701-aaaa-4000-8000-00000000000a"
	movedPeerUUID   = "77777702-bbbb-4000-8000-00000000000b"
)

// The void and the lift land in ONE apply. A healthy in_sync member is
// re-seated from column 1 into column 2 with no state change; its entry still
// carries {Column: 1, Generation: 7} beside a column-2 peer at 3, so
// colMax[2] == 3. One stats tick must both void the 7 (it means nothing in
// column 2) and re-lift the member to colMax[2]+1 = 4. Without the void the
// guard sees 4 < 7 and keeps rank 7 in the wrong bucket.
//
//nolint:paralleltest,funlen // envtest apiserver is shared per-process; integration scenario
func TestEnvtest_VoidAndLiftLandInOneApply(t *testing.T) {
	ctx := devicecache.NewContext(context.Background())
	cli := testenv.Start(t)
	meshstor := k8s.NewClient(cli)
	testenv.SeedVolume(t, cli, "pvc-void-lift")
	err := meshstor.UpdateVolumeNodeName(ctx, "pvc-void-lift", "node-a")
	if err != nil {
		t.Fatalf("claim owner: %v", err)
	}
	for _, seed := range []struct {
		nodeID string
		nsid   uint32
		uuid   string
	}{{"node-a", 1, movedMemberUUID}, {"node-b", 2, movedPeerUUID}} {
		err = meshstor.ApplyVolumeIntentPartition(ctx, "pvc-void-lift", meshstorv1.MeshStorVolumePartition{
			NodeID: seed.nodeID, NVMEoFNamespaceID: seed.nsid, PartitionUUID: seed.uuid, State: k8s.StateCreated,
		})
		if err != nil {
			t.Fatalf("seed intent %s: %v", seed.nodeID, err)
		}
	}
	// The member ranks in column 1 (its recorded column); the peer pins colMax[2] = 3.
	err = meshstor.ApplyVolumeObservedPartitions(ctx, "pvc-void-lift", []meshstorv1.MeshStorVolumePartition{
		{NodeID: "node-a", NVMEoFNamespaceID: 1, State: k8s.StateSynced, Column: ptrInt(1), Generation: ptr64(7)},
		{NodeID: "node-b", NVMEoFNamespaceID: 2, State: k8s.StateSynced, Column: ptrInt(2), Generation: ptr64(3)},
	})
	if err != nil {
		t.Fatalf("seed observed: %v", err)
	}

	// The member now sits in column 2 (Slot 2, Column 2), still in_sync — no
	// state change raises transitioned; only the void does.
	devicecache.Preload(ctx, []blkid.DeviceInfo{
		{
			Name: "ms0", MDRaidDisks: 4, MDCopies: 2,
			MDMembers: map[string]string{"nvme0n1p1": "in_sync", "nvme9n1p1": "in_sync"}, MDMemberSlots: map[string]int{"nvme0n1p1": 2, "nvme9n1p1": 0},
		},
		{Name: "nvme0n1p1", PartitionUUID: movedMemberUUID, Holders: []string{"ms0"}, MDState: "in_sync", Slot: 2, Column: 2},
	})

	latest, err := meshstor.GetVolume(ctx, "pvc-void-lift")
	if err != nil {
		t.Fatalf("get volume: %v", err)
	}
	err = meshstor.UpdateVolumePartitionStatesByMDName(ctx, latest, "node-a", "ms0")
	if err != nil {
		t.Fatalf("update states: %v", err)
	}

	var got meshstorv1.MeshStorVolume
	err = cli.Get(ctx, client.ObjectKey{Name: "pvc-void-lift"}, &got)
	if err != nil {
		t.Fatalf("get after apply: %v", err)
	}
	var member meshstorv1.MeshStorVolumePartition
	for _, partition := range got.Status.Partitions {
		if partition.NodeID == "node-a" {
			member = partition
		}
	}
	if member.Column == nil || *member.Column != 2 {
		t.Fatalf("moved member column = %v, want 2 (the fresh physical column)", member.Column)
	}
	if k8s.GenerationValue(member) != 4 {
		t.Fatalf("moved member generation = %d, want colMax[2]+1 = 4 (without the void the guard keeps rank 7 in the wrong bucket)", k8s.GenerationValue(member))
	}
}
