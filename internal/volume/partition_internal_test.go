// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume //nolint:testpackage // tests unexported helper

import (
	"context"
	"testing"

	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

// mustQuantity parses a human-readable size, treating "" as the zero
// Quantity (resource.MustParse panics on an empty string).
func mustQuantity(s string) resource.Quantity {
	if s == "" {
		return resource.Quantity{}
	}

	return resource.MustParse(s)
}

//nolint:funlen // table-driven tests
func TestSortDevicesByFreeSpace(t *testing.T) {
	t.Parallel()

	makeDevice := func(name, free string) meshstorv1.MeshStorNodeDevice {
		return meshstorv1.MeshStorNodeDevice{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec:       meshstorv1.MeshStorNodeDeviceSpec{Device: name},
			Status:     meshstorv1.MeshStorNodeDeviceStatus{BiggestUsableFreeSpace: mustQuantity(free)},
		}
	}

	deviceNames := func(devices []meshstorv1.MeshStorNodeDevice) []string {
		out := make([]string, len(devices))
		for i, d := range devices {
			out[i] = d.Spec.Device
		}

		return out
	}

	tests := []struct {
		name  string
		input []meshstorv1.MeshStorNodeDevice
		want  []string
	}{
		{
			name: "biggest_free_first",
			input: []meshstorv1.MeshStorNodeDevice{
				makeDevice("nvme0n1", "300Gi"),
				makeDevice("nvme1n1", "100Gi"),
				makeDevice("nvme2n1", "500Gi"),
			},
			want: []string{"nvme2n1", "nvme0n1", "nvme1n1"},
		},
		{
			name: "tie_preserves_input_order",
			input: []meshstorv1.MeshStorNodeDevice{
				makeDevice("nvme0n1", "300Gi"),
				makeDevice("nvme1n1", "300Gi"),
				makeDevice("nvme2n1", "100Gi"),
			},
			want: []string{"nvme0n1", "nvme1n1", "nvme2n1"},
		},
		{
			name: "zero_free_sorts_last",
			input: []meshstorv1.MeshStorNodeDevice{
				makeDevice("nvme0n1", ""),
				makeDevice("nvme1n1", "100Gi"),
				makeDevice("nvme2n1", "500Gi"),
			},
			want: []string{"nvme2n1", "nvme1n1", "nvme0n1"},
		},
		{
			name:  "empty_input",
			input: []meshstorv1.MeshStorNodeDevice{},
			want:  []string{},
		},
		{
			name: "single_device",
			input: []meshstorv1.MeshStorNodeDevice{
				makeDevice("nvme0n1", "100Gi"),
			},
			want: []string{"nvme0n1"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			devices := append([]meshstorv1.MeshStorNodeDevice(nil), tt.input...)
			sortDevicesByFreeSpace(devices)
			got := deviceNames(devices)
			if len(got) != len(tt.want) {
				t.Fatalf("len = %d, want %d (got %v)", len(got), len(tt.want), got)
			}
			for i := range got {
				if got[i] != tt.want[i] {
					t.Fatalf("order = %v, want %v", got, tt.want)
				}
			}
		})
	}
}

// TestFilterFreshLocalPartitions covers the relocation race exercised by
// test-1c1d-pod-recycle.sh: a stale local partition (CR state Deleting)
// must be dropped from the kernel-scan list before NodeStage uses it for
// MD assembly, while non-Deleting CR states and missing CR entries are
// preserved.
//
//nolint:funlen // table-driven tests
func TestFilterFreshLocalPartitions(t *testing.T) {
	t.Parallel()

	const localNode = "node-local"
	deviceWithUUID := func(name, uuid string) blkid.DeviceInfo {
		return blkid.DeviceInfo{Name: name, PartitionUUID: uuid}
	}
	crPartition := func(uuid, state string) meshstorv1.MeshStorVolumePartition {
		return meshstorv1.MeshStorVolumePartition{NodeID: localNode, PartitionUUID: uuid, State: state}
	}

	tests := []struct {
		name           string
		volumeCR       *meshstorv1.MeshStorVolume
		input          []blkid.DeviceInfo
		wantPartitions []string
	}{
		{
			name: "deleting_partition_is_dropped",
			volumeCR: &meshstorv1.MeshStorVolume{
				Status: meshstorv1.MeshStorVolumeStatus{
					Partitions: []meshstorv1.MeshStorVolumePartition{
						crPartition("uuid-stale", k8s.StateDeleting),
					},
				},
			},
			input:          []blkid.DeviceInfo{deviceWithUUID("nvme0n1p8", "uuid-stale")},
			wantPartitions: []string{},
		},
		{
			name: "synced_partition_is_kept",
			volumeCR: &meshstorv1.MeshStorVolume{
				Status: meshstorv1.MeshStorVolumeStatus{
					Partitions: []meshstorv1.MeshStorVolumePartition{
						crPartition("uuid-fresh", k8s.StateSynced),
					},
				},
			},
			input:          []blkid.DeviceInfo{deviceWithUUID("nvme0n1p8", "uuid-fresh")},
			wantPartitions: []string{"nvme0n1p8"},
		},
		{
			name: "replacing_partition_is_kept_conservative_filter",
			volumeCR: &meshstorv1.MeshStorVolume{
				Status: meshstorv1.MeshStorVolumeStatus{
					Partitions: []meshstorv1.MeshStorVolumePartition{
						crPartition("uuid-replacing", k8s.StateReplacing),
					},
				},
			},
			input:          []blkid.DeviceInfo{deviceWithUUID("nvme0n1p8", "uuid-replacing")},
			wantPartitions: []string{"nvme0n1p8"},
		},
		{
			name: "kernel_partition_with_no_cr_entry_is_kept",
			volumeCR: &meshstorv1.MeshStorVolume{
				Status: meshstorv1.MeshStorVolumeStatus{
					Partitions: []meshstorv1.MeshStorVolumePartition{},
				},
			},
			input:          []blkid.DeviceInfo{deviceWithUUID("nvme0n1p8", "uuid-orphan")},
			wantPartitions: []string{"nvme0n1p8"},
		},
		{
			name: "deleting_on_other_node_does_not_filter_local",
			volumeCR: &meshstorv1.MeshStorVolume{
				Status: meshstorv1.MeshStorVolumeStatus{
					Partitions: []meshstorv1.MeshStorVolumePartition{
						{NodeID: "node-remote", PartitionUUID: "uuid-fresh", State: k8s.StateDeleting},
					},
				},
			},
			input:          []blkid.DeviceInfo{deviceWithUUID("nvme0n1p8", "uuid-fresh")},
			wantPartitions: []string{"nvme0n1p8"},
		},
		{
			name: "mixed_keeps_fresh_and_drops_stale",
			volumeCR: &meshstorv1.MeshStorVolume{
				Status: meshstorv1.MeshStorVolumeStatus{
					Partitions: []meshstorv1.MeshStorVolumePartition{
						crPartition("uuid-stale", k8s.StateDeleting),
						crPartition("uuid-fresh", k8s.StateSynced),
					},
				},
			},
			input: []blkid.DeviceInfo{
				deviceWithUUID("nvme0n1p7", "uuid-stale"),
				deviceWithUUID("nvme0n1p8", "uuid-fresh"),
			},
			wantPartitions: []string{"nvme0n1p8"},
		},
		{
			name:           "nil_cr_returns_input_unchanged",
			volumeCR:       nil,
			input:          []blkid.DeviceInfo{deviceWithUUID("nvme0n1p8", "uuid-anything")},
			wantPartitions: []string{"nvme0n1p8"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, _ := FilterFreshLocalPartitions(context.Background(), tt.input, tt.volumeCR, localNode)
			gotNames := make([]string, len(got))
			for i, p := range got {
				gotNames[i] = p.Name
			}
			if len(gotNames) != len(tt.wantPartitions) {
				t.Fatalf("got %v, want %v", gotNames, tt.wantPartitions)
			}
			for i := range gotNames {
				if gotNames[i] != tt.wantPartitions[i] {
					t.Fatalf("got %v, want %v", gotNames, tt.wantPartitions)
				}
			}
		})
	}
}

// TestFilterFreshLocalPartitions_ReportsStale is the regression test for the
// 1c1d-pod-recycle orphan-partition leak: a StateDeleting local partition that
// is still physically present must be reported in the stale return so
// NodeStage can defer (release the volume lock, let the reconciler remove it)
// instead of creating a fresh partition that reuses the same
// (nodeID, nvmeofNamespaceID) CR list-map key and clobbers the StateDeleting
// bookkeeping entry — which strands the kernel partition as an orphan.
func TestFilterFreshLocalPartitions_ReportsStale(t *testing.T) {
	t.Parallel()

	const localNode = "node-local"
	volumeCR := &meshstorv1.MeshStorVolume{
		Status: meshstorv1.MeshStorVolumeStatus{
			Partitions: []meshstorv1.MeshStorVolumePartition{
				{NodeID: localNode, PartitionUUID: "uuid-stale", State: k8s.StateDeleting},
				{NodeID: localNode, PartitionUUID: "uuid-fresh", State: k8s.StateSynced},
			},
		},
	}
	input := []blkid.DeviceInfo{
		{Name: "nvme0n1p7", PartitionUUID: "uuid-stale"},
		{Name: "nvme0n1p8", PartitionUUID: "uuid-fresh"},
	}

	fresh, stale := FilterFreshLocalPartitions(context.Background(), input, volumeCR, localNode)

	if len(fresh) != 1 || fresh[0].Name != "nvme0n1p8" {
		t.Fatalf("fresh: got %v, want [nvme0n1p8]", fresh)
	}
	if len(stale) != 1 || stale[0].Name != "nvme0n1p7" {
		t.Fatalf("stale: got %v, want [nvme0n1p7]", stale)
	}
}

// TestFilterFreshLocalPartitions_NoStaleWhenAbsent verifies that a StateDeleting
// CR entry whose kernel partition is already gone (reconciler removed it)
// produces no stale entry, so NodeStage proceeds normally instead of looping.
func TestFilterFreshLocalPartitions_NoStaleWhenAbsent(t *testing.T) {
	t.Parallel()

	const localNode = "node-local"
	volumeCR := &meshstorv1.MeshStorVolume{
		Status: meshstorv1.MeshStorVolumeStatus{
			Partitions: []meshstorv1.MeshStorVolumePartition{
				{NodeID: localNode, PartitionUUID: "uuid-stale", State: k8s.StateDeleting},
			},
		},
	}
	// kernel scan no longer sees uuid-stale (already removed)
	input := []blkid.DeviceInfo{{Name: "nvme0n1p8", PartitionUUID: "uuid-fresh"}}

	fresh, stale := FilterFreshLocalPartitions(context.Background(), input, volumeCR, localNode)

	if len(fresh) != 1 || fresh[0].Name != "nvme0n1p8" {
		t.Fatalf("fresh: got %v, want [nvme0n1p8]", fresh)
	}
	if len(stale) != 0 {
		t.Fatalf("stale: got %v, want []", stale)
	}
}

// TestCountLocalPartitions_FiltersStateDeleting is the regression test for
// the 1c1d-pod-recycle data-loss bug: counting a StateDeleting local
// partition deflates expectedRemoteCount in WaitForPartitionsConnected
// and lets the wait exit before the surviving remote member connects.
func TestCountLocalPartitions_FiltersStateDeleting(t *testing.T) {
	t.Parallel()

	const localNode = "node-local"
	tests := []struct {
		name      string
		partition []meshstorv1.MeshStorVolumePartition
		want      int
	}{
		{
			name: "deleting_local_is_excluded",
			partition: []meshstorv1.MeshStorVolumePartition{
				{NodeID: localNode, PartitionUUID: "u1", State: k8s.StateDeleting},
			},
			want: 0,
		},
		{
			name: "synced_local_is_counted",
			partition: []meshstorv1.MeshStorVolumePartition{
				{NodeID: localNode, PartitionUUID: "u1", State: k8s.StateSynced},
			},
			want: 1,
		},
		{
			name: "remote_partitions_not_counted_regardless_of_state",
			partition: []meshstorv1.MeshStorVolumePartition{
				{NodeID: "node-remote", PartitionUUID: "u1", State: k8s.StateSynced},
				{NodeID: "node-remote", PartitionUUID: "u2", State: k8s.StateDeleting},
			},
			want: 0,
		},
		{
			name: "mixed_local_states_counts_only_non_deleting",
			partition: []meshstorv1.MeshStorVolumePartition{
				{NodeID: localNode, PartitionUUID: "u1", State: k8s.StateSynced},
				{NodeID: localNode, PartitionUUID: "u2", State: k8s.StateDeleting},
				{NodeID: localNode, PartitionUUID: "u3", State: k8s.StateSyncing},
			},
			want: 2,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			volumeCR := &meshstorv1.MeshStorVolume{
				Status: meshstorv1.MeshStorVolumeStatus{Partitions: tt.partition},
			}
			got := countLocalPartitions(volumeCR, localNode)
			if got != tt.want {
				t.Fatalf("countLocalPartitions = %d, want %d", got, tt.want)
			}
		})
	}
}

// TestCountLocalPartitions_FiltersStateReplacing is the regression test for the
// 1c1d-pod-recycle data-loss recurrence (logs: recycle-cycle-2 written and
// read-back OK, then genuinely absent after the next recycle). After a
// single-replica volume relocates away from a node, the leftover local member
// is marked StateReplacing by initiateFailRemove and only later StateDeleting by
// completeFailRemove. If the pod relocates BACK onto that node during the
// StateReplacing window, counting the stale leftover deflates expectedRemoteCount
// to 0 in WaitForPartitionsConnected, so NodeStage stops waiting for the
// authoritative remote member and assembles from the stale local copy — splitting
// the volume into two divergent copies. A StateReplacing local leftover must be
// excluded from the count, exactly like the already-filtered StateDeleting.
func TestCountLocalPartitions_FiltersStateReplacing(t *testing.T) {
	t.Parallel()

	const localNode = "node-local"
	// Mid-relocation CR: the leftover local member (StateReplacing) is being
	// decommissioned; the authoritative copy is the Synced remote member.
	volumeCR := &meshstorv1.MeshStorVolume{
		Status: meshstorv1.MeshStorVolumeStatus{
			Partitions: []meshstorv1.MeshStorVolumePartition{
				{NodeID: localNode, PartitionUUID: "uuid-leftover", State: k8s.StateReplacing},
				{NodeID: "node-remote", PartitionUUID: "uuid-survivor", State: k8s.StateSynced},
			},
		},
	}

	got := countLocalPartitions(volumeCR, localNode)
	if got != 0 {
		t.Fatalf("countLocalPartitions = %d, want 0: a StateReplacing local leftover must not be counted; "+
			"counting it deflates expectedRemoteCount and assembles from the stale local copy", got)
	}
}

// TestFilterFreshLocalPartitions_SoleReplacingMemberKept pins the data-safety
// counterpart of the countLocalPartitions StateReplacing fix: a StateReplacing
// member may be the ONLY copy with the latest data (its Synced sibling can vanish
// after initiateFailRemove marks it). It must therefore stay assembly-eligible —
// FilterFreshLocalPartitions must KEEP it (return it fresh, not stale), so the
// degraded-assemble path can still mount it. countLocalPartitions only stops it
// from suppressing the remote-keeper wait; it must never be dropped from assembly.
// Guards against a future "exclude StateReplacing everywhere" change that would
// reintroduce the single-replica data loss.
func TestFilterFreshLocalPartitions_SoleReplacingMemberKept(t *testing.T) {
	t.Parallel()

	const localNode = "node-local"
	volumeCR := &meshstorv1.MeshStorVolume{
		Status: meshstorv1.MeshStorVolumeStatus{
			Partitions: []meshstorv1.MeshStorVolumePartition{
				{NodeID: localNode, PartitionUUID: "uuid-sole-latest", State: k8s.StateReplacing},
			},
		},
	}
	input := []blkid.DeviceInfo{{Name: "nvme0n1p9", PartitionUUID: "uuid-sole-latest"}}

	fresh, stale := FilterFreshLocalPartitions(context.Background(), input, volumeCR, localNode)

	if len(fresh) != 1 || fresh[0].Name != "nvme0n1p9" {
		t.Fatalf("fresh: got %v, want [nvme0n1p9]: a sole StateReplacing member holds the only latest data and must stay assembly-eligible", fresh)
	}
	if len(stale) != 0 {
		t.Fatalf("stale: got %v, want []: a StateReplacing member must never be dropped from assembly", stale)
	}
}

func TestFilterDevicesBySectorSize(t *testing.T) {
	t.Parallel()

	devs := []meshstorv1.MeshStorNodeDevice{
		{Spec: meshstorv1.MeshStorNodeDeviceSpec{Device: "a", SectorSize: 512}},
		{Spec: meshstorv1.MeshStorNodeDeviceSpec{Device: "b", SectorSize: 4096}},
	}
	got := filterDevicesBySectorSize(devs, 4096)
	if len(got) != 1 || got[0].Spec.Device != "b" {
		t.Fatalf("want only b, got %+v", got)
	}
	if len(filterDevicesBySectorSize(devs, 0)) != 2 {
		t.Fatal("sectorSize 0 must be unconstrained")
	}

	// A device with an unknown (0) SectorSize is excluded for a constrained
	// volume: declared sectorSize is authoritative, so an unconfirmable device
	// must not seed or join the array.
	withUnknown := []meshstorv1.MeshStorNodeDevice{
		{Spec: meshstorv1.MeshStorNodeDeviceSpec{Device: "a", SectorSize: 512}},
		{Spec: meshstorv1.MeshStorNodeDeviceSpec{Device: "b", SectorSize: 4096}},
		{Spec: meshstorv1.MeshStorNodeDeviceSpec{Device: "z", SectorSize: 0}},
	}
	got = filterDevicesBySectorSize(withUnknown, 4096)
	if len(got) != 1 || got[0].Spec.Device != "b" {
		t.Fatalf("want only b (4096); 512 and unknown(0) dropped; got %+v", got)
	}
}
