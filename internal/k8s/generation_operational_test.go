// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package k8s_test

import (
	"context"
	"errors"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/test/testenv"
)

// operationalAnchor is the named md array as a scan lists it: one mirror
// column with an in-sync member, so it reads alive whatever states the
// fixture gives its own partitions.
func operationalAnchor(mdDeviceName string) blkid.DeviceInfo {
	return blkid.DeviceInfo{
		Name: mdDeviceName, DeviceType: blkid.TypeMD1, MDState: "clean", MDRaidDisks: 2, MDCopies: 2,
		MDMembers: map[string]string{"nvme9n1p1": "in_sync"}, MDMemberSlots: map[string]int{"nvme9n1p1": 0},
	}
}

func getVolumeForTest(t *testing.T, cli client.Client, name string) meshstorv1.MeshStorVolume {
	t.Helper()
	var volume meshstorv1.MeshStorVolume
	err := cli.Get(context.Background(), client.ObjectKey{Name: name}, &volume)
	if err != nil {
		t.Fatalf("get %s: %v", name, err)
	}

	return volume
}

// liveRankedArray is a one-column md array whose only member is the ranked
// volume's partition, in the given state.
func liveRankedArray(memberState string) []blkid.DeviceInfo {
	slot, column := 0, 1
	slots := map[string]int{"nvme0n1p1": 0}
	if memberState != "in_sync" {
		slot, column, slots = -1, -1, map[string]int{}
	}

	return []blkid.DeviceInfo{
		{Name: "ms0", MDState: "active", MDRaidDisks: 2, MDCopies: 2, MDMembers: map[string]string{"nvme0n1p1": memberState}, MDMemberSlots: slots},
		{Name: "nvme0n1p1", PartitionUUID: liftConflictUUID, Holders: []string{"ms0"}, MDState: memberState, Slot: slot, Column: column},
	}
}

// assertBumpWroteNothing fails when the volume's rank or resourceVersion moved.
func assertBumpWroteNothing(t *testing.T, cli client.Client, before meshstorv1.MeshStorVolume) {
	t.Helper()
	got := getVolumeForTest(t, cli, before.Name)
	if k8s.GenerationValue(got.Status.Partitions[0]) != k8s.GenerationValue(before.Status.Partitions[0]) {
		t.Fatalf("refused bump wrote a rank: %v", got.Status.Partitions[0].Generation)
	}
	if got.ResourceVersion != before.ResourceVersion {
		t.Fatalf("refused bump advanced resourceVersion %s -> %s", before.ResourceVersion, got.ResourceVersion)
	}
}

// A broken md array is never ranked, whatever its member readings say.
//
//nolint:paralleltest // envtest apiserver is shared per-process; gomonkey is process-global
func TestEnvtest_BumpRefusesAnMDArrayMDCallsBroken(t *testing.T) {
	cli := testenv.Start(t)
	meshstor := k8s.NewClient(cli)
	ctx := seedRankedVolume(t, cli, meshstor, "pvc-broken")
	devices := liveRankedArray("in_sync")
	devices[0].MDState = "broken"
	devicecache.Preload(ctx, devices)
	before := getVolumeForTest(t, cli, "pvc-broken")

	err := meshstor.BumpObservedGenerations(ctx, "pvc-broken", "node-a", "ms0", true)
	if !errors.Is(err, k8s.ErrMDArrayNotOperational) {
		t.Fatalf("bump on a broken md array: err = %v, want ErrMDArrayNotOperational", err)
	}
	assertBumpWroteNothing(t, cli, before)
}

// A column with no in-sync, positioned member makes the array non-operational.
//
//nolint:paralleltest // envtest apiserver is shared per-process; gomonkey is process-global
func TestEnvtest_BumpRefusesAColumnWithoutAnInSyncMember(t *testing.T) {
	cli := testenv.Start(t)
	meshstor := k8s.NewClient(cli)
	ctx := seedRankedVolume(t, cli, meshstor, "pvc-nocolumn")
	devicecache.Preload(ctx, liveRankedArray("faulty"))
	before := getVolumeForTest(t, cli, "pvc-nocolumn")

	err := meshstor.BumpObservedGenerations(ctx, "pvc-nocolumn", "node-a", "ms0", true)
	if !errors.Is(err, k8s.ErrMDArrayNotOperational) {
		t.Fatalf("bump on a column without an in-sync member: err = %v, want ErrMDArrayNotOperational", err)
	}
	assertBumpWroteNothing(t, cli, before)
}

// The rank write judges the scan its context holds and makes none of its own:
// the verdict and the ranks then come from one reading of the md array. A
// caller whose scan may be old drops it before the call.
//
//nolint:paralleltest // envtest apiserver is shared per-process; gomonkey is process-global
func TestEnvtest_BumpJudgesTheScanItsContextHolds(t *testing.T) {
	cli := testenv.Start(t)
	meshstor := k8s.NewClient(cli)
	ctx := seedRankedVolume(t, cli, meshstor, "pvc-heldscan")
	devicecache.Preload(ctx, liveRankedArray("faulty"))
	patches := gomonkey.ApplyFunc(blkid.ProcessAllDevices, func(_ context.Context) ([]blkid.DeviceInfo, error) {
		return liveRankedArray("in_sync"), nil
	})
	t.Cleanup(patches.Reset)
	before := getVolumeForTest(t, cli, "pvc-heldscan")

	err := meshstor.BumpObservedGenerations(ctx, "pvc-heldscan", "node-a", "ms0", true)
	if !errors.Is(err, k8s.ErrMDArrayNotOperational) {
		t.Fatalf("bump over a held scan with a failed member: err = %v, want ErrMDArrayNotOperational", err)
	}
	assertBumpWroteNothing(t, cli, before)
}

// A scan that failed leaves the md array's state unknown: no rank is
// written.
//
//nolint:paralleltest // envtest apiserver is shared per-process; gomonkey is process-global
func TestEnvtest_BumpWritesNothingWhenTheScanFails(t *testing.T) {
	cli := testenv.Start(t)
	meshstor := k8s.NewClient(cli)
	ctx := seedRankedVolume(t, cli, meshstor, "pvc-failedscan")
	errScanFailed := errors.New("scan failed") //nolint:err113 // test-only error
	patches := gomonkey.ApplyFunc(blkid.ProcessAllDevices, func(_ context.Context) ([]blkid.DeviceInfo, error) {
		return nil, errScanFailed
	})
	t.Cleanup(patches.Reset)
	before := getVolumeForTest(t, cli, "pvc-failedscan")

	err := meshstor.BumpObservedGenerations(ctx, "pvc-failedscan", "node-a", "ms0", true)
	if !errors.Is(err, errScanFailed) {
		t.Fatalf("bump over a failed scan: err = %v, want errScanFailed", err)
	}
	assertBumpWroteNothing(t, cli, before)
}

// The stats write publishes no state and no rank from an md array that its
// caller's scan reads as broken or as missing a column.
//
//nolint:paralleltest,funlen // envtest apiserver is shared per-process
func TestEnvtest_StatsWriteWritesNothingFromAnMDArrayThatIsNotAlive(t *testing.T) {
	const (
		uuidA = "77777701-aaaa-4000-8000-0000000000a1"
		uuidB = "77777701-bbbb-4000-8000-0000000000b1"
	)
	members := []blkid.DeviceInfo{
		{Name: "nvme0n1p1", PartitionUUID: uuidA, Holders: []string{"md0"}, MDState: "faulty", Slot: -1, Column: -1},
		{Name: "nvme1n1p1", PartitionUUID: uuidB, Holders: []string{"md0"}, MDState: "in_sync", Slot: 1, Column: 1},
	}
	tests := []struct {
		name    string
		volume  string
		mdArray []blkid.DeviceInfo
	}{
		{
			name: "broken", volume: "pvc-statsbroken",
			mdArray: []blkid.DeviceInfo{{
				Name: "md0", MDState: "broken", MDRaidDisks: 2, MDCopies: 2,
				MDMembers: map[string]string{"nvme0n1p1": "faulty", "nvme1n1p1": "in_sync"}, MDMemberSlots: map[string]int{"nvme1n1p1": 1},
			}},
		},
		{
			name: "a column without an in-sync member", volume: "pvc-statsnocolumn",
			mdArray: []blkid.DeviceInfo{{
				Name: "md0", MDState: "active", MDRaidDisks: 4, MDCopies: 2,
				MDMembers: map[string]string{"nvme0n1p1": "faulty", "nvme1n1p1": "in_sync"}, MDMemberSlots: map[string]int{"nvme1n1p1": 1},
			}},
		},
		{name: "not in the scan", volume: "pvc-statsgone"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := devicecache.NewContext(context.Background())
			cli := testenv.Start(t)
			meshstor := k8s.NewClient(cli)
			testenv.SeedVolume(t, cli, tt.volume)
			err := meshstor.UpdateVolumeNodeName(ctx, tt.volume, "node-a")
			if err != nil {
				t.Fatalf("claim owner: %v", err)
			}
			for _, seed := range []struct {
				nodeID string
				uuid   string
			}{{"node-a", uuidA}, {"node-b", uuidB}} {
				err = meshstor.ApplyVolumeIntentPartition(ctx, tt.volume, meshstorv1.MeshStorVolumePartition{
					NodeID: seed.nodeID, NVMEoFNamespaceID: 1, PartitionUUID: seed.uuid, State: k8s.StateCreated,
				})
				if err != nil {
					t.Fatalf("seed intent %s: %v", seed.nodeID, err)
				}
			}
			err = meshstor.ApplyVolumeObservedPartitions(ctx, tt.volume, []meshstorv1.MeshStorVolumePartition{
				{NodeID: "node-a", NVMEoFNamespaceID: 1, State: k8s.StateSynced, Slot: ptrInt(1), Column: ptrInt(1), Generation: ptr64(3)},
				{NodeID: "node-b", NVMEoFNamespaceID: 1, State: k8s.StateFaulty, Column: ptrInt(1), Generation: ptr64(3)},
			})
			if err != nil {
				t.Fatalf("seed observed: %v", err)
			}
			devicecache.Preload(ctx, append(tt.mdArray, members...))
			before := getVolumeForTest(t, cli, tt.volume)

			err = meshstor.UpdateVolumePartitionStatesByMDName(ctx, &before, "node-a", "md0")
			if !errors.Is(err, k8s.ErrMDArrayNotOperational) {
				t.Fatalf("stats write: err = %v, want ErrMDArrayNotOperational", err)
			}
			got := getVolumeForTest(t, cli, tt.volume)
			for index, partition := range got.Status.Partitions {
				want := before.Status.Partitions[index]
				if partition.State != want.State || k8s.GenerationValue(partition) != k8s.GenerationValue(want) {
					t.Fatalf("entry %s changed: state %s gen %d, want state %s gen %d",
						partition.NodeID, partition.State, k8s.GenerationValue(partition), want.State, k8s.GenerationValue(want))
				}
			}
			if got.ResourceVersion != before.ResourceVersion {
				t.Fatalf("refused stats write advanced resourceVersion %s -> %s", before.ResourceVersion, got.ResourceVersion)
			}
		})
	}
}
