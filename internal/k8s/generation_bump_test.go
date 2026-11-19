// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package k8s_test

import (
	"context"
	"errors"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/test/testenv"
)

func ptr64(v int64) *int64 { return &v }

func ptrInt(v int) *int { return &v }

func TestColMaxByColumn(t *testing.T) {
	t.Parallel()

	partitions := []meshstorv1.MeshStorVolumePartition{
		{NodeID: "n1", NVMEoFNamespaceID: 1, PartitionUUID: "77777701-aaaa-0000-0000-000000000001", Column: ptrInt(1), Generation: ptr64(3)},
		// Deleting still raises colMax (fail closed).
		{NodeID: "n2", NVMEoFNamespaceID: 1, PartitionUUID: "77777701-bbbb-0000-0000-000000000001", Column: ptrInt(1), Generation: ptr64(5), State: k8s.StateDeleting},
		// nil ⇒ 0.
		{NodeID: "n1", NVMEoFNamespaceID: 2, PartitionUUID: "77777702-cccc-0000-0000-000000000001", Column: ptrInt(2)},
		// No identity ⇒ excluded, whatever rank and column it carries.
		{NodeID: "n3", NVMEoFNamespaceID: 1, PartitionUUID: "", State: k8s.StateRequested, Column: ptrInt(1), Generation: ptr64(99)},
	}
	colMax := k8s.ColMaxByColumn(partitions)
	if colMax[1] != 5 {
		t.Fatalf("column 1 colMax = %d, want 5 (Deleting entry raises it)", colMax[1])
	}
	if colMax[2] != 0 {
		t.Fatalf("column 2 colMax = %d, want 0 (nil reads as 0)", colMax[2])
	}
	if len(colMax) != 2 {
		t.Fatalf("identity-less entry leaked into colMax: %v", colMax)
	}
}

// Ownership condition: a bump on a node that no longer owns the
// volume must return ErrNotVolumeOwner and write NOTHING. The refusal is
// asserted byte-level: neither the seeded Generation nor the CR's
// resourceVersion may change (a concurrent write would advance the latter).
//
//nolint:paralleltest // envtest apiserver is shared per-process
func TestEnvtest_BumpRefusesWhenNotOwner(t *testing.T) {
	ctx := context.Background()
	cli := testenv.Start(t)
	meshstor := k8s.NewClient(cli)
	testenv.SeedVolume(t, cli, "pvc-1")
	err := meshstor.UpdateVolumeNodeName(ctx, "pvc-1", "node-b") // someone else owns it
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	seven := int64(7)
	err = meshstor.ApplyVolumeObservedPartitions(ctx, "pvc-1", []meshstorv1.MeshStorVolumePartition{
		{NodeID: "node-a", NVMEoFNamespaceID: 1, State: k8s.StateSynced, Generation: &seven},
	})
	if err != nil {
		t.Fatalf("seed observed: %v", err)
	}
	var before meshstorv1.MeshStorVolume
	baselineErr := cli.Get(ctx, client.ObjectKey{Name: "pvc-1"}, &before)
	if baselineErr != nil {
		t.Fatalf("baseline get: %v", baselineErr)
	}

	err = meshstor.BumpObservedGenerations(ctx, "pvc-1", "node-a", "md0", false)
	if !errors.Is(err, k8s.ErrNotVolumeOwner) {
		t.Fatalf("bump on non-owner: err = %v, want ErrNotVolumeOwner", err)
	}
	var got meshstorv1.MeshStorVolume
	getErr := cli.Get(ctx, client.ObjectKey{Name: "pvc-1"}, &got)
	if getErr != nil {
		t.Fatalf("get: %v", getErr)
	}
	if *got.Status.Partitions[0].Generation != 7 {
		t.Fatalf("non-owner bump wrote: %v", got.Status.Partitions[0].Generation)
	}
	if got.ResourceVersion != before.ResourceVersion {
		t.Fatalf("non-owner bump advanced resourceVersion %s -> %s (CR was touched)", before.ResourceVersion, got.ResourceVersion)
	}
}

// liftConflictUUID is the decodable column-1 partition UUID shared by the CR
// entry and the live in_sync MD member in the single-member bump pins.
const liftConflictUUID = "77777701-aaaa-4000-8000-000000000001"

// seedRankedVolume builds a volume owned by node-a with one Synced column-1
// entry (liftConflictUUID) recorded at {Column: 1, Generation: 5}, so a lift
// of that entry lands at colMax[1]+1 = 6. Returns a device-cache-bearing
// context for the bump under test.
func seedRankedVolume(t *testing.T, cli client.Client, meshstor *k8s.Client, name string) context.Context {
	t.Helper()
	ctx := devicecache.NewContext(context.Background())
	testenv.SeedVolume(t, cli, name)
	err := meshstor.UpdateVolumeNodeName(ctx, name, "node-a")
	if err != nil {
		t.Fatalf("claim owner: %v", err)
	}
	err = meshstor.ApplyVolumeIntentPartition(ctx, name, meshstorv1.MeshStorVolumePartition{
		NodeID: "node-a", NVMEoFNamespaceID: 1, PartitionUUID: liftConflictUUID, State: k8s.StateCreated,
	})
	if err != nil {
		t.Fatalf("seed intent: %v", err)
	}
	err = meshstor.ApplyVolumeObservedPartitions(ctx, name, []meshstorv1.MeshStorVolumePartition{
		{NodeID: "node-a", NVMEoFNamespaceID: 1, State: k8s.StateSynced, Column: ptrInt(1), Generation: ptr64(5)},
	})
	if err != nil {
		t.Fatalf("seed observed: %v", err)
	}

	return ctx
}

// seedLiftConflictScenario seeds a ranked volume (seedRankedVolume), captures a
// STALE copy of the CR at its current resourceVersion, then interleaves a real
// write so that copy's version no longer matches the apiserver. A live
// single-member MD (in_sync, positioned, matching the entry by UUID) is
// preloaded so the bump's lift set is non-empty and the observed snapshot
// marks the entry Synced. Returns the stale copy for the GetVolume double.
func seedLiftConflictScenario(t *testing.T, cli client.Client, meshstor *k8s.Client, name string) (context.Context, *meshstorv1.MeshStorVolume) {
	t.Helper()
	ctx := seedRankedVolume(t, cli, meshstor, name)

	// Capture the stale copy at R1 BEFORE the interleaved write.
	stale, err := meshstor.GetVolume(ctx, name)
	if err != nil {
		t.Fatalf("capture stale: %v", err)
	}

	// Interleave a real write (a label bump) so the object's resourceVersion
	// advances to R2 — the captured copy is now genuinely stale.
	var live meshstorv1.MeshStorVolume
	err = cli.Get(ctx, client.ObjectKey{Name: name}, &live)
	if err != nil {
		t.Fatalf("get live: %v", err)
	}
	if live.Labels == nil {
		live.Labels = map[string]string{}
	}
	live.Labels["interleaved"] = "1"
	err = cli.Update(ctx, &live)
	if err != nil {
		t.Fatalf("interleave write: %v", err)
	}

	// A live single-member MD, in_sync, matching the entry by UUID. Slot 0 /
	// Column 1 are not decoration: a bump ranks a member only from a reading
	// that carries its whole tuple, and refuses one that does not.
	devicecache.Preload(ctx, []blkid.DeviceInfo{
		{Name: "ms0", MDRaidDisks: 2, MDCopies: 2, MDMembers: map[string]string{"nvme0n1p1": "in_sync"}, MDMemberSlots: map[string]int{"nvme0n1p1": 0}},
		{Name: "nvme0n1p1", PartitionUUID: liftConflictUUID, Holders: []string{"ms0"}, MDState: "in_sync", Slot: 0, Column: 1},
	})

	return ctx, stale
}

// patchStaleGetVolume doubles Client.GetVolume: the first staleCalls calls
// return the pre-captured stale copy (carrying R1, so the conditioned apply
// 409s), and every later call re-reads FRESH from the apiserver. Returns a
// pointer to the call counter so tests can assert how many attempts re-read.
func patchStaleGetVolume(t *testing.T, cli client.Client, stale *meshstorv1.MeshStorVolume, staleCalls int) *int {
	t.Helper()
	calls := 0
	patches := gomonkey.ApplyMethodFunc(&k8s.Client{}, "GetVolume",
		func(ctx context.Context, name string) (*meshstorv1.MeshStorVolume, error) {
			calls++
			if calls <= staleCalls {
				return stale.DeepCopy(), nil
			}
			fresh := &meshstorv1.MeshStorVolume{}
			err := cli.Get(ctx, client.ObjectKey{Name: name}, fresh)

			return fresh, err
		})
	t.Cleanup(patches.Reset)

	return &calls
}

// The two mirrors of column 1 in the departed-member fence pin below.
const (
	mirrorAUUID = "77777701-aaaa-4000-8000-00000000000a"
	mirrorBUUID = "77777701-bbbb-4000-8000-00000000000b"
)

// The fence in one bump: the member still in the array rises, the member that
// left it stays behind.
//
// Both mirrors of column 1 are tied at Generation 4 and the array's member map
// still calls both in_sync — that map was read earlier in the device scan. Mirror
// B's own reading already shows it holding nothing: it left the array. Reading
// membership from the member itself is what keeps B out of the lift, so A goes to
// colMax+1 and B stays at 4, below its column's max, where the assembly gate will
// refuse it — which is exactly the standalone assembly of a stale copy this rank
// exists to prevent.
//
//nolint:paralleltest,funlen // envtest apiserver is shared per-process; integration scenario
func TestEnvtest_BumpLeavesADepartedMemberBehind(t *testing.T) {
	ctx := devicecache.NewContext(context.Background())
	cli := testenv.Start(t)
	meshstor := k8s.NewClient(cli)
	testenv.SeedVolume(t, cli, "pvc-departed")
	err := meshstor.UpdateVolumeNodeName(ctx, "pvc-departed", "node-a")
	if err != nil {
		t.Fatalf("claim owner: %v", err)
	}
	for _, seed := range []struct {
		nodeID string
		uuid   string
	}{{"node-a", mirrorAUUID}, {"node-b", mirrorBUUID}} {
		err = meshstor.ApplyVolumeIntentPartition(ctx, "pvc-departed", meshstorv1.MeshStorVolumePartition{
			NodeID: seed.nodeID, NVMEoFNamespaceID: 1, PartitionUUID: seed.uuid, State: k8s.StateCreated,
		})
		if err != nil {
			t.Fatalf("seed intent %s: %v", seed.nodeID, err)
		}
	}
	err = meshstor.ApplyVolumeObservedPartitions(ctx, "pvc-departed", []meshstorv1.MeshStorVolumePartition{
		{NodeID: "node-a", NVMEoFNamespaceID: 1, State: k8s.StateSynced, Column: ptrInt(1), Generation: ptr64(4)},
		{NodeID: "node-b", NVMEoFNamespaceID: 1, State: k8s.StateSynced, Column: ptrInt(1), Generation: ptr64(4)},
	})
	if err != nil {
		t.Fatalf("seed observed: %v", err)
	}

	// The array's map (an earlier read) still calls both members in_sync; B's own
	// reading shows it holds nothing — it left the array mid-scan.
	devicecache.Preload(ctx, []blkid.DeviceInfo{
		{
			Name: "ms0", MDRaidDisks: 2, MDCopies: 2,
			MDMembers: map[string]string{"nvme0n1p1": "in_sync", "nvme1n1p1": "in_sync"}, MDMemberSlots: map[string]int{"nvme0n1p1": 0, "nvme1n1p1": 1},
		},
		{Name: "nvme0n1p1", PartitionUUID: mirrorAUUID, Holders: []string{"ms0"}, MDState: "in_sync", Slot: 0, Column: 1},
		{Name: "nvme1n1p1", PartitionUUID: mirrorBUUID, Holders: nil, MDState: "", Slot: -1, Column: -1},
	})

	err = meshstor.BumpObservedGenerations(ctx, "pvc-departed", "node-a", "ms0", true)
	if err != nil {
		t.Fatalf("bump: %v", err)
	}

	var got meshstorv1.MeshStorVolume
	err = cli.Get(ctx, client.ObjectKey{Name: "pvc-departed"}, &got)
	if err != nil {
		t.Fatalf("get after bump: %v", err)
	}
	ranks := map[string]int64{}
	for _, partition := range got.Status.Partitions {
		ranks[partition.NodeID] = k8s.GenerationValue(partition)
	}
	if ranks["node-a"] != 5 {
		t.Fatalf("surviving member = %d, want colMax+1 = 5", ranks["node-a"])
	}
	if ranks["node-b"] != 4 {
		t.Fatalf("departed member = %d, want unchanged 4 — lifting it off the array's stale in_sync flag ties it with the survivor", ranks["node-b"])
	}
}

// A bump ranks a member only from a reading that carries its whole tuple. The
// array's only in_sync member reads its slot but not its column (Column -1: the
// array's raid_disks/layout could not be read — a reshape in flight, an
// unreadable attribute), so there is nothing the bump can safely rank: it must
// fail rather than mint a rank against a guessed column, and write NOTHING —
// neither the seeded Generation nor the resourceVersion may change.
//
//nolint:paralleltest // envtest apiserver is shared per-process
func TestEnvtest_BumpRefusesToRankUnreadableGeometry(t *testing.T) {
	cli := testenv.Start(t)
	meshstor := k8s.NewClient(cli)
	ctx := seedRankedVolume(t, cli, meshstor, "pvc-nogeometry")
	devicecache.Preload(ctx, []blkid.DeviceInfo{
		{Name: "ms0", MDMembers: map[string]string{"nvme0n1p1": "in_sync"}},
		{Name: "nvme0n1p1", PartitionUUID: liftConflictUUID, Holders: []string{"ms0"}, MDState: "in_sync", Slot: 0, Column: -1},
	})
	var before meshstorv1.MeshStorVolume
	err := cli.Get(ctx, client.ObjectKey{Name: "pvc-nogeometry"}, &before)
	if err != nil {
		t.Fatalf("baseline get: %v", err)
	}

	err = meshstor.BumpObservedGenerations(ctx, "pvc-nogeometry", "node-a", "ms0", true)
	if !errors.Is(err, k8s.ErrMDArrayNotOperational) {
		t.Fatalf("bump over an in_sync member with unreadable geometry: err = %v, want ErrMDArrayNotOperational", err)
	}

	var got meshstorv1.MeshStorVolume
	err = cli.Get(ctx, client.ObjectKey{Name: "pvc-nogeometry"}, &got)
	if err != nil {
		t.Fatalf("get after bump: %v", err)
	}
	if k8s.GenerationValue(got.Status.Partitions[0]) != 5 {
		t.Fatalf("refused bump wrote a rank: generation = %v, want unchanged 5", got.Status.Partitions[0].Generation)
	}
	if got.ResourceVersion != before.ResourceVersion {
		t.Fatalf("refused bump advanced resourceVersion %s -> %s (CR was touched)", before.ResourceVersion, got.ResourceVersion)
	}
}

// resourceVersion conflict, retryOnConflict=false (decommission
// bumps): the conditioned apply carries a stale resourceVersion, the
// apiserver returns a genuine 409, and BumpObservedGenerations surfaces it
// WITHOUT re-reading — the stale apply writes nothing (Generation stays 5).
//
//nolint:paralleltest // envtest apiserver is shared per-process; gomonkey is process-global
func TestEnvtest_BumpNoRetrySurfacesConflictAndWritesNothing(t *testing.T) {
	cli := testenv.Start(t)
	meshstor := k8s.NewClient(cli)
	ctx, stale := seedLiftConflictScenario(t, cli, meshstor, "pvc-conflict")

	calls := patchStaleGetVolume(t, cli, stale, 1)
	err := meshstor.BumpObservedGenerations(ctx, "pvc-conflict", "node-a", "ms0", false)
	if !apierrors.IsConflict(err) {
		t.Fatalf("retryOnConflict=false must surface the genuine 409: err = %v", err)
	}
	if *calls != 1 {
		t.Fatalf("retryOnConflict=false must not re-read: GetVolume called %d times, want 1", *calls)
	}

	var got meshstorv1.MeshStorVolume
	err = cli.Get(ctx, client.ObjectKey{Name: "pvc-conflict"}, &got)
	if err != nil {
		t.Fatalf("get after bump: %v", err)
	}
	if k8s.GenerationValue(got.Status.Partitions[0]) != 5 {
		t.Fatalf("stale apply wrote through the 409: generation = %v, want unchanged 5", got.Status.Partitions[0].Generation)
	}
}

// resourceVersion conflict, retryOnConflict=true (assembly bump): the first
// attempt 409s on the stale resourceVersion, the bounded retry re-reads FRESH,
// and the conditioned apply then succeeds — the entry lifts to colMax+1.
//
//nolint:paralleltest // envtest apiserver is shared per-process; gomonkey is process-global
func TestEnvtest_BumpRetryReReadsFreshAndLifts(t *testing.T) {
	cli := testenv.Start(t)
	meshstor := k8s.NewClient(cli)
	ctx, stale := seedLiftConflictScenario(t, cli, meshstor, "pvc-retry")

	calls := patchStaleGetVolume(t, cli, stale, 1)
	err := meshstor.BumpObservedGenerations(ctx, "pvc-retry", "node-a", "ms0", true)
	if err != nil {
		t.Fatalf("retryOnConflict=true must succeed after the fresh re-read: %v", err)
	}
	if *calls != 2 {
		t.Fatalf("retry must re-read once: GetVolume called %d times, want 2 (stale then fresh)", *calls)
	}

	var got meshstorv1.MeshStorVolume
	err = cli.Get(ctx, client.ObjectKey{Name: "pvc-retry"}, &got)
	if err != nil {
		t.Fatalf("get after bump: %v", err)
	}
	if k8s.GenerationValue(got.Status.Partitions[0]) != 6 {
		t.Fatalf("fresh-read retry failed to lift: generation = %v, want colMax+1 = 6", got.Status.Partitions[0].Generation)
	}
}

// The writer an unstage bump races in practice: the controller's DeleteVolume
// lands between the bump's read and its conditioned apply, because kubelet
// releases the PVC after the unpublish, not after the unstage. The retry lifts
// the live member and leaves the deletion as DeleteVolume wrote it.
//
//nolint:paralleltest // envtest apiserver is shared per-process; gomonkey is process-global
func TestEnvtest_BumpRetryKeepsTheDeleteVolumeCascade(t *testing.T) {
	cli := testenv.Start(t)
	meshstor := k8s.NewClient(cli)
	ctx, stale := seedLiftConflictScenario(t, cli, meshstor, "pvc-retry-deleting")
	err := meshstor.RequestVolumeAllPartitionsDeletion(ctx, stale)
	if err != nil {
		t.Fatalf("DeleteVolume cascade: %v", err)
	}

	patchStaleGetVolume(t, cli, stale, 1)
	err = meshstor.BumpObservedGenerations(ctx, "pvc-retry-deleting", "node-a", "ms0", true)
	if err != nil {
		t.Fatalf("retryOnConflict=true must succeed after the fresh re-read: %v", err)
	}

	var got meshstorv1.MeshStorVolume
	err = cli.Get(ctx, client.ObjectKey{Name: "pvc-retry-deleting"}, &got)
	if err != nil {
		t.Fatalf("get after bump: %v", err)
	}
	if got.Status.Phase != k8s.PhaseDeleting || got.Status.Partitions[0].State != k8s.StateDeleting {
		t.Fatalf("retried bump reverted the deletion: phase %q, state %q", got.Status.Phase, got.Status.Partitions[0].State)
	}
	if k8s.GenerationValue(got.Status.Partitions[0]) != 6 {
		t.Fatalf("retried bump failed to lift: generation = %v, want colMax+1 = 6", got.Status.Partitions[0].Generation)
	}
}

// The retry is BOUNDED at BumpRetry conditioned attempts: a writer that wins
// every race (every read comes back stale, so every conditioned apply 409s)
// must not spin the bump forever. After BumpRetry attempts the 409 surfaces to
// the caller — which, for assembly, stops the freshly-assembled array — and no
// stale body was ever written (Generation stays 5).
//
//nolint:paralleltest // envtest apiserver is shared per-process; gomonkey is process-global
func TestEnvtest_BumpRetryExhaustsAndSurfacesConflict(t *testing.T) {
	cli := testenv.Start(t)
	meshstor := k8s.NewClient(cli)
	ctx, stale := seedLiftConflictScenario(t, cli, meshstor, "pvc-exhaust")

	calls := patchStaleGetVolume(t, cli, stale, k8s.BumpRetry+1) // never goes fresh
	err := meshstor.BumpObservedGenerations(ctx, "pvc-exhaust", "node-a", "ms0", true)
	if !apierrors.IsConflict(err) {
		t.Fatalf("exhausted retries must surface the 409: err = %v", err)
	}
	if *calls != k8s.BumpRetry {
		t.Fatalf("bump attempted %d times, want BumpRetry = %d", *calls, k8s.BumpRetry)
	}

	var got meshstorv1.MeshStorVolume
	err = cli.Get(ctx, client.ObjectKey{Name: "pvc-exhaust"}, &got)
	if err != nil {
		t.Fatalf("get after bump: %v", err)
	}
	if k8s.GenerationValue(got.Status.Partitions[0]) != 5 {
		t.Fatalf("stale apply wrote through the 409: generation = %v, want unchanged 5", got.Status.Partitions[0].Generation)
	}
}
