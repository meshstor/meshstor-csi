// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume //nolint:testpackage // tests unexported functions

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/samber/lo"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/mdraid"
	"github.com/meshstor/meshstor-csi/internal/nodeinfo"
	"github.com/meshstor/meshstor-csi/internal/volumeid"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/pkg/goparted"
)

func TestAllMDMembersExpanded(t *testing.T) { //nolint:paralleltest,funlen,maintidx // gomonkey; the length is the table of cases
	ctx := context.Background()

	tests := []struct {
		name         string
		replicaCount int
		drivesPer    int
		mdDevice     *blkid.DeviceInfo
		findMDErr    error
		devices      []blkid.DeviceInfo
		targetSize   uint64
		wantReady    bool
		wantErr      bool
	}{
		{
			name:         "empty_array",
			replicaCount: 2, drivesPer: 1,
			mdDevice:   &blkid.DeviceInfo{Name: "md0", MDMembers: map[string]string{}},
			devices:    []blkid.DeviceInfo{},
			targetSize: 2 << 30,
			wantReady:  false,
		},
		{
			name:         "all_in_sync_at_target",
			replicaCount: 2, drivesPer: 1,
			mdDevice: &blkid.DeviceInfo{Name: "md0", MDMembers: map[string]string{
				"nvme0n1p5": mdraid.MemberStateInSync,
				"nvme1n1":   mdraid.MemberStateInSync,
			}},
			devices: []blkid.DeviceInfo{
				{Name: "nvme0n1p5", Size: 2 << 30, MDState: mdraid.MemberStateInSync},
				{Name: "nvme1n1", Size: 2 << 30, MDState: mdraid.MemberStateInSync},
			},
			targetSize: 2 << 30,
			wantReady:  true,
		},
		{
			name:         "one_undersized",
			replicaCount: 2, drivesPer: 1,
			mdDevice: &blkid.DeviceInfo{Name: "md0", MDMembers: map[string]string{
				"nvme0n1p5": mdraid.MemberStateInSync,
				"nvme1n1":   mdraid.MemberStateInSync,
			}},
			devices: []blkid.DeviceInfo{
				{Name: "nvme0n1p5", Size: 2 << 30, MDState: mdraid.MemberStateInSync},
				{Name: "nvme1n1", Size: 1 << 30, MDState: mdraid.MemberStateInSync},
			},
			targetSize: 2 << 30,
			wantReady:  false,
		},
		{
			name:         "local_done_remote_not_yet",
			replicaCount: 2, drivesPer: 1,
			mdDevice: &blkid.DeviceInfo{Name: "md0", MDMembers: map[string]string{
				"nvme0n1p5": mdraid.MemberStateInSync,
			}},
			devices: []blkid.DeviceInfo{
				{Name: "nvme0n1p5", Size: 2 << 30, MDState: mdraid.MemberStateInSync},
			},
			targetSize: 2 << 30,
			wantReady:  false,
		},
		{
			name:         "spare_replacement_mid_sync",
			replicaCount: 2, drivesPer: 1,
			mdDevice: &blkid.DeviceInfo{Name: "md0", MDMembers: map[string]string{
				"nvme0n1p4": mdraid.MemberStateInSync,
				"nvme0n1p5": "spare,replacement",
			}},
			devices: []blkid.DeviceInfo{
				{Name: "nvme0n1p4", Size: 1 << 30, MDState: mdraid.MemberStateInSync},
				{Name: "nvme0n1p5", Size: 2 << 30, MDState: "spare,replacement"},
			},
			targetSize: 2 << 30,
			wantReady:  false,
		},
		{
			name:         "faulty_old_plus_in_sync_at_target",
			replicaCount: 2, drivesPer: 1,
			mdDevice: &blkid.DeviceInfo{Name: "md0", MDMembers: map[string]string{
				"nvme0n1p4": "faulty",
				"nvme0n1p5": mdraid.MemberStateInSync,
				"nvme1n1":   mdraid.MemberStateInSync,
			}},
			devices: []blkid.DeviceInfo{
				{Name: "nvme0n1p4", Size: 1 << 30, MDState: "faulty"},
				{Name: "nvme0n1p5", Size: 2 << 30, MDState: mdraid.MemberStateInSync},
				{Name: "nvme1n1", Size: 2 << 30, MDState: mdraid.MemberStateInSync},
			},
			targetSize: 2 << 30,
			wantReady:  false,
		},
		{
			name:         "excess_in_sync_at_target",
			replicaCount: 2, drivesPer: 1,
			mdDevice: &blkid.DeviceInfo{Name: "md0", MDMembers: map[string]string{
				"nvme0n1p4": mdraid.MemberStateInSync,
				"nvme0n1p5": mdraid.MemberStateInSync,
				"nvme1n1":   mdraid.MemberStateInSync,
			}},
			devices: []blkid.DeviceInfo{
				{Name: "nvme0n1p4", Size: 2 << 30, MDState: mdraid.MemberStateInSync},
				{Name: "nvme0n1p5", Size: 2 << 30, MDState: mdraid.MemberStateInSync},
				{Name: "nvme1n1", Size: 2 << 30, MDState: mdraid.MemberStateInSync},
			},
			targetSize: 2 << 30,
			wantReady:  false,
		},
		{
			// An undersized idle spare caps mdadm --grow --size=max at its own
			// size and still returns 0 (checked on md and ms_mod), so it must
			// hold the finish.
			name:         "undersized_idle_spare",
			replicaCount: 2, drivesPer: 1,
			mdDevice: &blkid.DeviceInfo{Name: "md0", MDMembers: map[string]string{
				"nvme0n1p5": mdraid.MemberStateInSync,
				"nvme1n1":   mdraid.MemberStateInSync,
				"nvme2n1":   "spare,idle-spare",
			}},
			devices: []blkid.DeviceInfo{
				{Name: "nvme0n1p5", Size: 2 << 30, MDState: mdraid.MemberStateInSync},
				{Name: "nvme1n1", Size: 2 << 30, MDState: mdraid.MemberStateInSync},
				{Name: "nvme2n1", Size: 1 << 30, MDState: "spare,idle-spare"},
			},
			targetSize: 2 << 30,
			wantReady:  false,
		},
		{
			// An at-target idle spare does not cap the grow, but the exact
			// member count still holds the finish until a heal uses or
			// retires the spare (which is why heals must run while Expanding).
			name:         "at_target_idle_spare",
			replicaCount: 2, drivesPer: 1,
			mdDevice: &blkid.DeviceInfo{Name: "md0", MDMembers: map[string]string{
				"nvme0n1p5": mdraid.MemberStateInSync,
				"nvme1n1":   mdraid.MemberStateInSync,
				"nvme2n1":   "spare,idle-spare",
			}},
			devices: []blkid.DeviceInfo{
				{Name: "nvme0n1p5", Size: 2 << 30, MDState: mdraid.MemberStateInSync},
				{Name: "nvme1n1", Size: 2 << 30, MDState: mdraid.MemberStateInSync},
				{Name: "nvme2n1", Size: 2 << 30, MDState: "spare,idle-spare"},
			},
			targetSize: 2 << 30,
			wantReady:  false,
		},
		{
			name:         "want_replacement_in_array",
			replicaCount: 3, drivesPer: 1,
			mdDevice: &blkid.DeviceInfo{Name: "md0", MDMembers: map[string]string{
				"nvme0n1p5": "in_sync,want_replacement",
				"nvme1n1":   mdraid.MemberStateInSync,
				"nvme2n1":   "in_sync,replacement",
			}, MDMemberSlots: map[string]int{"nvme0n1p5": 0, "nvme1n1": 1, "nvme2n1": 0}},
			devices: []blkid.DeviceInfo{
				{Name: "nvme0n1p5", Size: 2 << 30, MDState: "in_sync,want_replacement"},
				{Name: "nvme1n1", Size: 2 << 30, MDState: mdraid.MemberStateInSync},
				{Name: "nvme2n1", Size: 2 << 30, MDState: "in_sync,replacement"},
			},
			targetSize: 2 << 30,
			wantReady:  false,
		},
		{
			name:         "under_expected_count",
			replicaCount: 2, drivesPer: 1,
			mdDevice: &blkid.DeviceInfo{Name: "md0", MDMembers: map[string]string{
				"nvme0n1p5": mdraid.MemberStateInSync,
			}},
			devices: []blkid.DeviceInfo{
				{Name: "nvme0n1p5", Size: 2 << 30, MDState: mdraid.MemberStateInSync},
			},
			targetSize: 2 << 30,
			wantReady:  false,
		},
		{
			name:         "mixed_in_sync_and_replacement_at_target",
			replicaCount: 2, drivesPer: 1,
			mdDevice: &blkid.DeviceInfo{Name: "md0", MDMembers: map[string]string{
				"nvme0n1p4": "in_sync,want_replacement",
				"nvme0n1p5": mdraid.MemberStateInSync,
				"nvme1n1":   mdraid.MemberStateInSync,
			}},
			devices: []blkid.DeviceInfo{
				{Name: "nvme0n1p4", Size: 2 << 30, MDState: "in_sync,want_replacement"},
				{Name: "nvme0n1p5", Size: 2 << 30, MDState: mdraid.MemberStateInSync},
				{Name: "nvme1n1", Size: 2 << 30, MDState: mdraid.MemberStateInSync},
			},
			targetSize: 2 << 30,
			wantReady:  false,
		},
		{
			name:         "find_md_device_error",
			replicaCount: 2, drivesPer: 1,
			findMDErr:  ErrGetMDUUIDFailed,
			targetSize: 2 << 30,
			wantErr:    true,
		},
	}

	for _, tt := range tests { //nolint:paralleltest // gomonkey patches are global
		t.Run(tt.name, func(t *testing.T) {
			patches := gomonkey.NewPatches()
			patches.ApplyFunc(FindMDDeviceByVolumeID,
				func(_ context.Context, _ string) (*blkid.DeviceInfo, error) {
					return tt.mdDevice, tt.findMDErr
				})
			if tt.mdDevice != nil {
				members, slots := tt.mdDevice.MDMembers, tt.mdDevice.MDMemberSlots
				patches.ApplyFunc(blkid.MDDeviceMembersFromDir, func(_ string) (map[string]string, map[string]int) { return members, slots })
				// What an older device scan says must not count.
				tt.mdDevice.MDMembers, tt.mdDevice.MDMemberSlots = map[string]string{"stale": "in_sync"}, nil
			}
			patches.ApplyFunc(blkid.GetDeviceSize, func(name string) uint64 {
				for _, device := range tt.devices {
					if device.Name == name {
						return device.Size
					}
				}

				return 0
			})
			t.Cleanup(patches.Reset)

			volumeCR := &meshstorv1.MeshStorVolume{
				Spec: meshstorv1.MeshStorVolumeSpec{
					ReplicaCount: tt.replicaCount,
					StripeWidth:  tt.drivesPer,
				},
			}
			volumeCR.Name = "pvc-test"

			ready, err := AllMDMembersExpanded(ctx, volumeCR, tt.targetSize)
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected error, got nil")
				}

				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if ready != tt.wantReady {
				t.Fatalf("AllMDMembersExpanded() = %v, want %v", ready, tt.wantReady)
			}
		})
	}
}

func TestFilterMDMembers(t *testing.T) {
	t.Parallel()

	allPartitions := []blkid.DeviceInfo{
		{Name: "nvme0n1p1", PartitionUUID: "uuid-1"},
		{Name: "nvme1n1p1", PartitionUUID: "uuid-2"},
		{Name: "nvme2n1p1", PartitionUUID: "uuid-3"},
	}
	mdDevice := &blkid.DeviceInfo{
		MDMembers: map[string]string{
			"nvme0n1p1": "in_sync",
			"nvme1n1p1": "in_sync",
		},
	}

	members := filterMDMembers(allPartitions, mdDevice)
	if len(members) != 2 {
		t.Fatalf("filterMDMembers() returned %d, want 2", len(members))
	}
}

func TestIsMemberInReplacementOperation(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		mdDevice blkid.DeviceInfo
		member   blkid.DeviceInfo
		want     bool
	}{
		{name: "in_sync", member: blkid.DeviceInfo{Name: "old", MDState: "in_sync"}, want: false},
		{
			name: "want_replacement_without_replacement_at_slot",
			mdDevice: blkid.DeviceInfo{
				MDMembers:     map[string]string{"old": "in_sync,want_replacement"},
				MDMemberSlots: map[string]int{"old": 0},
			},
			member: blkid.DeviceInfo{Name: "old", MDState: "in_sync,want_replacement"},
			want:   false,
		},
		{
			name: "want_replacement_with_live_replacement_at_slot",
			mdDevice: blkid.DeviceInfo{
				MDMembers:     map[string]string{"old": "in_sync,want_replacement", "new": "spare,replacement"},
				MDMemberSlots: map[string]int{"old": 0, "new": 0},
			},
			member: blkid.DeviceInfo{Name: "old", MDState: "in_sync,want_replacement"},
			want:   true,
		},
		{name: "spare_replacement", member: blkid.DeviceInfo{Name: "new", MDState: "spare,replacement"}, want: true},
		{name: "idle-spare", member: blkid.DeviceInfo{Name: "x", MDState: "idle-spare"}, want: false},
		{name: "faulty", member: blkid.DeviceInfo{Name: "x", MDState: "faulty"}, want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := isMemberInReplacementOperation(tt.mdDevice, tt.member)
			if got != tt.want {
				t.Fatalf("isMemberInReplacementOperation(%q) = %v, want %v", tt.member.MDState, got, tt.want)
			}
		})
	}
}

func TestFilterUndersizedNotReplacing(t *testing.T) {
	t.Parallel()

	members := []blkid.DeviceInfo{
		{Name: "nvme0n1p1", Size: 1 << 30, MDState: "in_sync"},
		{Name: "nvme1n1p1", Size: 2 << 30, MDState: "in_sync"},
		{Name: "nvme2n1p1", Size: 1 << 30, MDState: "in_sync,want_replacement"},
		{Name: "nvme3n1p1", Size: 2 << 30, MDState: "spare,replacement"},
	}
	mdDevice := blkid.DeviceInfo{
		MDMembers: map[string]string{
			"nvme0n1p1": "in_sync", "nvme1n1p1": "in_sync",
			"nvme2n1p1": "in_sync,want_replacement", "nvme3n1p1": "spare,replacement",
		},
		MDMemberSlots: map[string]int{"nvme0n1p1": 0, "nvme1n1p1": 1, "nvme2n1p1": 2, "nvme3n1p1": 2},
	}

	undersized := filterUndersizedNotReplacing(mdDevice, members, 2<<30)
	if len(undersized) != 1 {
		t.Fatalf("filterUndersizedNotReplacing() returned %d, want 1", len(undersized))
	}
	if undersized[0].Name != "nvme0n1p1" {
		t.Fatalf("expected nvme0n1p1, got %s", undersized[0].Name)
	}
}

// TestExpandLocalPartitions_SkipsWhenAlreadyExpanded verifies the function returns nil when no member is undersized (empty actionable set).
func TestExpandLocalPartitions_SkipsWhenAlreadyExpanded(t *testing.T) { //nolint:paralleltest // gomonkey
	ctx := context.Background()

	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Name = "pvc-already-expanded"
	volumeCR.Spec.ReplicaCount = 1
	volumeCR.Spec.StripeWidth = 1

	patches := gomonkey.NewPatches()
	patches.ApplyFunc(volumeid.FindPartitionsByVolumeID,
		func(_ context.Context, _ string) ([]blkid.DeviceInfo, error) {
			return []blkid.DeviceInfo{
				{Name: "nvme0n1p1", Size: 2 << 30},
			}, nil
		})
	patches.ApplyFunc(FindMDDeviceByVolumeID,
		func(_ context.Context, _ string) (*blkid.DeviceInfo, error) {
			return &blkid.DeviceInfo{
				Name:      "md0",
				MDMembers: map[string]string{"nvme0n1p1": "in_sync"},
			}, nil
		})
	patches.ApplyFunc(deviceInfoByName,
		func(_ context.Context) (map[string]blkid.DeviceInfo, error) {
			return map[string]blkid.DeviceInfo{
				"nvme0n1p1": {Name: "nvme0n1p1", MDState: "in_sync", Slot: 0, Column: 1},
			}, nil
		})
	t.Cleanup(patches.Reset)

	err := ExpandLocalPartitions(ctx, nil, volumeCR, nodeinfo.NodeInfo{NodeID: "local"}, 2<<30)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestExpandLocalPartitions_GrowsInPlace(t *testing.T) { //nolint:paralleltest,funlen // gomonkey
	ctx := context.Background()

	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Name = "pvc-grow-inplace"
	volumeCR.Spec.ReplicaCount = 1
	volumeCR.Spec.StripeWidth = 1

	growCalled := false
	patches := gomonkey.NewPatches()
	patches.ApplyFunc(volumeid.FindPartitionsByVolumeID,
		func(_ context.Context, _ string) ([]blkid.DeviceInfo, error) {
			size := uint64(1 << 30)
			if growCalled {
				size = 2 << 30
			}

			return []blkid.DeviceInfo{
				{Name: "nvme0n1p1", ParentName: "nvme0n1", PartitionUUID: "77777701-aaaa-44a4-9b2a-07d927c803a7", Size: size},
			}, nil
		})
	patches.ApplyFunc(FindMDDeviceByVolumeID,
		func(_ context.Context, _ string) (*blkid.DeviceInfo, error) {
			return &blkid.DeviceInfo{
				Name:      "md0",
				MDMembers: map[string]string{"nvme0n1p1": "in_sync"},
			}, nil
		})
	patches.ApplyFunc(deviceInfoByName,
		func(_ context.Context) (map[string]blkid.DeviceInfo, error) {
			return map[string]blkid.DeviceInfo{
				"nvme0n1p1": {Name: "nvme0n1p1", MDState: "in_sync", Slot: 0, Column: 1},
			}, nil
		})
	patches.ApplyFunc(goparted.GrowPartition,
		func(_ context.Context, _ string, _ string, _ uint64) error {
			growCalled = true
			return nil
		})
	patches.ApplyFunc(devicecache.Invalidate, func(_ context.Context) {})
	patches.ApplyFunc((*k8s.Client).UpdatePartitionSize,
		func(_ *k8s.Client, _ context.Context, _ *meshstorv1.MeshStorVolume, _ string, _ int64) error {
			return nil
		})
	t.Cleanup(patches.Reset)

	err := ExpandLocalPartitions(ctx, &k8s.Client{}, volumeCR, nodeinfo.NodeInfo{NodeID: "local"}, 2<<30)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !growCalled {
		t.Fatal("expected GrowPartition to be called")
	}
}

// TestExpandLocalPartitions_SingleCopyAddsSpareWithoutReplace pins the
// replicaCount 1 path: the array keeps a second, empty slot, so the add seats
// the spare there and md rebuilds it from the member. NodeExpandVolume adds it
// once and stops: no --replace (mdadm refuses a --with device that holds a
// slot) and no Replacing write (the Probe marks the member once the spare is
// in_sync).
func TestExpandLocalPartitions_SingleCopyAddsSpareWithoutReplace(t *testing.T) { //nolint:paralleltest,funlen // gomonkey
	ctx := context.Background()

	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Name = "pvc-replace"
	volumeCR.Spec.ReplicaCount = 1
	volumeCR.Spec.StripeWidth = 1

	replaceCalled := false
	stateWrites := 0
	addMemberCount := 0
	findCallCount := 0
	patches := gomonkey.NewPatches()
	patches.ApplyFunc(volumeid.FindPartitionsByVolumeID,
		func(_ context.Context, _ string) ([]blkid.DeviceInfo, error) {
			findCallCount++
			partitions := []blkid.DeviceInfo{
				{Name: "nvme0n1p1", ParentName: "nvme0n1", PartitionUUID: "77777701-aaaa-44a4-9b2a-07d927c803a7", Size: 1 << 30},
			}
			// After step 2 creates the replacement, include it in subsequent reads
			if findCallCount > 2 {
				partitions = append(partitions, blkid.DeviceInfo{
					Name: "nvme1n1p1", ParentName: "nvme1n1", PartitionUUID: "77777701-bbbb-44a4-9b2a-07d927c803a7", Size: 2 << 30,
				})
			}

			return partitions, nil
		})
	patches.ApplyFunc(FindMDDeviceByVolumeID,
		func(_ context.Context, _ string) (*blkid.DeviceInfo, error) {
			return &blkid.DeviceInfo{
				Name:      "md0",
				MDMembers: map[string]string{"nvme0n1p1": "in_sync"},
			}, nil
		})
	patches.ApplyFunc(deviceInfoByName,
		func(_ context.Context) (map[string]blkid.DeviceInfo, error) {
			return map[string]blkid.DeviceInfo{
				"nvme0n1p1": {Name: "nvme0n1p1", MDState: "in_sync", Slot: 0, Column: 1},
			}, nil
		})
	patches.ApplyFunc(goparted.GrowPartition,
		func(_ context.Context, _ string, _ string, _ uint64) error {
			return errNoFreeSpaceForExpansion // in-place grow fails
		})
	patches.ApplyFunc(findOrStageExpansionSpare,
		func(_ context.Context, _ SplitBrainClient, _ *meshstorv1.MeshStorVolume, _ nodeinfo.NodeInfo, _ uint64, _ int) (*blkid.DeviceInfo, error) {
			return &blkid.DeviceInfo{Name: "nvme1n1p1", PartitionUUID: "77777701-bbbb-44a4-9b2a-07d927c803a7", Size: 2 << 30}, nil
		})
	patches.ApplyFunc((*k8s.Client).UpdateVolumeLocalPartition,
		func(_ *k8s.Client, _ context.Context, volumeCR *meshstorv1.MeshStorVolume, _ string, _ string, _ string, _ int64) (*meshstorv1.MeshStorVolume, error) {
			return volumeCR, nil
		})
	patches.ApplyFunc(mdraid.AddMember, func(_ context.Context, _ string, _ string, _ bool, _ int) error {
		addMemberCount++

		return nil
	})
	patches.ApplyFunc(mdraid.WaitForMember, func(_ context.Context, _ string, _ string) error { return nil })
	patches.ApplyFunc(mdraid.ReplaceMember,
		func(_ context.Context, _ string, _ string, _ string) error {
			replaceCalled = true

			return nil
		})
	patches.ApplyFunc((*k8s.Client).RequestVolumePartitionStateUpdate,
		func(_ *k8s.Client, _ context.Context, _ *meshstorv1.MeshStorVolume, _ string, _ string) error {
			stateWrites++

			return nil
		})
	patches.ApplyFunc(devicecache.Invalidate, func(_ context.Context) {})
	t.Cleanup(patches.Reset)

	err := ExpandLocalPartitions(ctx, &k8s.Client{}, volumeCR, nodeinfo.NodeInfo{NodeID: "local"}, 2<<30)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if addMemberCount != 1 {
		t.Fatalf("expected AddMember to be called once, got %d", addMemberCount)
	}
	if replaceCalled {
		t.Fatal("ReplaceMember must NOT be called at replicaCount 1: the add seats the spare in the free slot")
	}
	if stateWrites != 0 {
		t.Fatalf("NodeExpandVolume must not write a partition state at replicaCount 1 (the Probe marks the member), got %d writes", stateWrites)
	}
}

// TestExpandLocalPartitions_FullColumnReplacesWithoutAdd pins that at
// replicaCount >= 2 a whole column has no free slot: the staged spare is never
// added (no AddMember, no WaitForMember), the member is replaced by --replace
// --with, and Replacing is written.
func TestExpandLocalPartitions_FullColumnReplacesWithoutAdd(t *testing.T) { //nolint:paralleltest,funlen // gomonkey
	ctx := context.Background()

	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Name = "pvc-full-column"
	volumeCR.Spec.ReplicaCount = 2
	volumeCR.Spec.StripeWidth = 1

	var addCalls, waitCalls int
	var replaceOld, replaceWith, replacingUUID, replacingState string
	patches := gomonkey.NewPatches()
	patches.ApplyFunc(volumeid.FindPartitionsByVolumeID,
		func(_ context.Context, _ string) ([]blkid.DeviceInfo, error) {
			return []blkid.DeviceInfo{
				{Name: testPartition0n1, ParentName: "nvme0n1", PartitionUUID: "77777701-aaaa-44a4-9b2a-07d927c803a7", Size: 1 << 30},
			}, nil
		})
	patches.ApplyFunc(FindMDDeviceByVolumeID,
		func(_ context.Context, _ string) (*blkid.DeviceInfo, error) {
			return &blkid.DeviceInfo{
				Name:          "md0",
				MDRaidDisks:   2,
				MDCopies:      2,
				MDMembers:     map[string]string{testPartition0n1: "in_sync", "nvme5n1": "in_sync"},
				MDMemberSlots: map[string]int{testPartition0n1: 0, "nvme5n1": 1},
			}, nil
		})
	patches.ApplyFunc(deviceInfoByName,
		func(_ context.Context) (map[string]blkid.DeviceInfo, error) {
			return map[string]blkid.DeviceInfo{
				testPartition0n1: {Name: testPartition0n1, MDState: "in_sync", Slot: 0, Column: 1},
				"nvme5n1":        {Name: "nvme5n1", MDState: "in_sync", Slot: 1, Column: 1},
			}, nil
		})
	patches.ApplyFunc(goparted.GrowPartition,
		func(_ context.Context, _ string, _ string, _ uint64) error {
			return errNoFreeSpaceForExpansion
		})
	patches.ApplyFunc(findOrStageExpansionSpare,
		func(_ context.Context, _ SplitBrainClient, _ *meshstorv1.MeshStorVolume, _ nodeinfo.NodeInfo, _ uint64, _ int) (*blkid.DeviceInfo, error) {
			return &blkid.DeviceInfo{Name: testPartition1n1, PartitionUUID: "77777701-bbbb-44a4-9b2a-07d927c803a7", Size: 2 << 30}, nil
		})
	patches.ApplyFunc((*k8s.Client).UpdateVolumeLocalPartition,
		func(_ *k8s.Client, _ context.Context, volumeCR *meshstorv1.MeshStorVolume, _ string, _ string, _ string, _ int64) (*meshstorv1.MeshStorVolume, error) {
			return volumeCR, nil
		})
	patches.ApplyFunc(mdraid.AddMember, func(_ context.Context, _ string, _ string, _ bool, _ int) error {
		addCalls++

		return nil
	})
	patches.ApplyFunc(mdraid.WaitForMember, func(_ context.Context, _ string, _ string) error {
		waitCalls++

		return nil
	})
	patches.ApplyFunc(mdraid.ReplaceMember,
		func(_ context.Context, _ string, old string, with string) error {
			replaceOld, replaceWith = old, with

			return nil
		})
	patches.ApplyFunc((*k8s.Client).RequestVolumePartitionStateUpdate,
		func(_ *k8s.Client, _ context.Context, _ *meshstorv1.MeshStorVolume, partitionUUID string, state string) error {
			replacingUUID, replacingState = partitionUUID, state

			return nil
		})
	patches.ApplyFunc(devicecache.Invalidate, func(_ context.Context) {})
	t.Cleanup(patches.Reset)

	err := ExpandLocalPartitions(ctx, &k8s.Client{}, volumeCR, nodeinfo.NodeInfo{NodeID: "local"}, 2<<30)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if addCalls != 0 || waitCalls != 0 {
		t.Fatalf("a full column has no free slot: AddMember calls=%d, WaitForMember calls=%d, want 0 and 0", addCalls, waitCalls)
	}
	if replaceOld != testPartition0n1 || replaceWith != testPartition1n1 {
		t.Fatalf("ReplaceMember(%q, %q), want (nvme0n1p1, nvme1n1p1)", replaceOld, replaceWith)
	}
	oldUUID := "77777701-aaaa-44a4-9b2a-07d927c803a7" //nolint:goconst // test fixture UUID
	if replacingUUID != oldUUID || replacingState != k8s.StateReplacing {
		t.Fatalf("Replacing write = (%q, %q), want the old member's entry marked %s", replacingUUID, replacingState, k8s.StateReplacing)
	}
}

// TestExpandLocalPartitions_MidReplaceIsNoOp verifies that when a slot is
// already mid-replace (old member want_replacement, new spare spare,replacement),
// the actionable set is empty: no spare is created, no ReplaceMember(nil,…).
func TestExpandLocalPartitions_MidReplaceIsNoOp(t *testing.T) { //nolint:paralleltest // gomonkey
	ctx := context.Background()

	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Name = "pvc-mid-replace"
	volumeCR.Spec.ReplicaCount = 1
	volumeCR.Spec.StripeWidth = 1

	stageCalled := false
	replaceCalled := false
	patches := gomonkey.NewPatches()
	patches.ApplyFunc(volumeid.FindPartitionsByVolumeID,
		func(_ context.Context, _ string) ([]blkid.DeviceInfo, error) {
			return []blkid.DeviceInfo{
				{Name: "nvme0n1p1", PartitionUUID: "77777701-aaaa-44a4-9b2a-07d927c803a7", Size: 1 << 30, MDState: "in_sync,want_replacement"},
				{Name: "nvme1n1p1", PartitionUUID: "77777701-bbbb-44a4-9b2a-07d927c803a7", Size: 2 << 30, MDState: "spare,replacement"},
			}, nil
		})
	patches.ApplyFunc(FindMDDeviceByVolumeID,
		func(_ context.Context, _ string) (*blkid.DeviceInfo, error) {
			return &blkid.DeviceInfo{
				Name: "md0",
				MDMembers: map[string]string{
					"nvme0n1p1": "in_sync,want_replacement",
					"nvme1n1p1": "spare,replacement",
				},
				MDMemberSlots: map[string]int{"nvme0n1p1": 0, "nvme1n1p1": 0},
			}, nil
		})
	patches.ApplyFunc(deviceInfoByName,
		func(_ context.Context) (map[string]blkid.DeviceInfo, error) {
			return map[string]blkid.DeviceInfo{
				"nvme0n1p1": {Name: "nvme0n1p1", MDState: "in_sync,want_replacement", Slot: 0, Column: 1},
				"nvme1n1p1": {Name: "nvme1n1p1", MDState: "spare,replacement", Slot: 1, Column: 1},
			}, nil
		})
	patches.ApplyFunc(findOrStageExpansionSpare,
		func(_ context.Context, _ SplitBrainClient, _ *meshstorv1.MeshStorVolume, _ nodeinfo.NodeInfo, _ uint64, _ int) (*blkid.DeviceInfo, error) {
			stageCalled = true
			return nil, nil //nolint:nilnil // test stub
		})
	patches.ApplyFunc(mdraid.ReplaceMember,
		func(_ context.Context, _ string, _ string, _ string) error {
			replaceCalled = true
			return nil
		})
	t.Cleanup(patches.Reset)

	err := ExpandLocalPartitions(ctx, &k8s.Client{}, volumeCR, nodeinfo.NodeInfo{NodeID: "local"}, 2<<30)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if stageCalled {
		t.Fatal("findOrStageExpansionSpare must NOT be called for a mid-replace slot")
	}
	if replaceCalled {
		t.Fatal("ReplaceMember must NOT be called for a mid-replace slot")
	}
}

// TestExpandLocalPartitions_RetryAfterAddMemberSucceeded simulates a retry
// at replicaCount 1 after a prior call added the spare: md seated it in the
// column's free slot and it still rebuilds there (spare at slot 1). The retry
// must neither add it again nor --replace (mdadm refuses a --with device that
// holds a slot) nor write a partition state; the Probe retires the member once
// the spare is in_sync.
func TestExpandLocalPartitions_RetryAfterAddMemberSucceeded(t *testing.T) { //nolint:paralleltest,funlen // gomonkey
	ctx := context.Background()

	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Name = "pvc-retry-replace"
	volumeCR.Spec.ReplicaCount = 1
	volumeCR.Spec.StripeWidth = 1

	addMemberCalled := false
	replaceCalled := false
	stateWrites := 0
	patches := gomonkey.NewPatches()
	// Disk shows both old undersized member and new resized partition.
	patches.ApplyFunc(volumeid.FindPartitionsByVolumeID,
		func(_ context.Context, _ string) ([]blkid.DeviceInfo, error) {
			return []blkid.DeviceInfo{
				{Name: "nvme0n1p1", ParentName: "nvme0n1", PartitionUUID: "77777701-aaaa-44a4-9b2a-07d927c803a7", Size: 1 << 30},
				{Name: "nvme1n1p1", ParentName: "nvme1n1", PartitionUUID: "77777701-bbbb-44a4-9b2a-07d927c803a7", Size: 2 << 30},
			}, nil
		})
	// MD device shows nvme1n1p1 rebuilding in slot 1 — it was added on the prior call.
	patches.ApplyFunc(FindMDDeviceByVolumeID,
		func(_ context.Context, _ string) (*blkid.DeviceInfo, error) {
			return &blkid.DeviceInfo{
				Name: "md0",
				MDMembers: map[string]string{
					"nvme0n1p1": "in_sync",
					"nvme1n1p1": "spare",
				},
				MDMemberSlots: map[string]int{"nvme0n1p1": 0, "nvme1n1p1": 1},
			}, nil
		})
	// Array is whole (the sole in_sync member covers column 1 for rc=1), so the
	// guard does not fire and the retry reaches the alreadyMember path.
	patches.ApplyFunc(deviceInfoByName,
		func(_ context.Context) (map[string]blkid.DeviceInfo, error) {
			return map[string]blkid.DeviceInfo{
				"nvme0n1p1": {Name: "nvme0n1p1", MDState: "in_sync", Slot: 0, Column: 1},
				"nvme1n1p1": {Name: "nvme1n1p1", MDState: "spare", Slot: 1, Column: 1},
			}, nil
		})
	patches.ApplyFunc(goparted.GrowPartition,
		func(_ context.Context, _ string, _ string, _ uint64) error {
			return errNoFreeSpaceForExpansion
		})
	// Step 2 finds existing partition on disk — no new creation needed.
	patches.ApplyFunc(findOrStageExpansionSpare,
		func(_ context.Context, _ SplitBrainClient, _ *meshstorv1.MeshStorVolume, _ nodeinfo.NodeInfo, _ uint64, _ int) (*blkid.DeviceInfo, error) {
			return &blkid.DeviceInfo{Name: "nvme1n1p1", PartitionUUID: "77777701-bbbb-44a4-9b2a-07d927c803a7", Size: 2 << 30}, nil
		})
	patches.ApplyFunc((*k8s.Client).UpdateVolumeLocalPartition,
		func(_ *k8s.Client, _ context.Context, volumeCR *meshstorv1.MeshStorVolume, _ string, _ string, _ string, _ int64) (*meshstorv1.MeshStorVolume, error) {
			return volumeCR, nil
		})
	patches.ApplyFunc(mdraid.AddMember, func(_ context.Context, _ string, _ string, _ bool, _ int) error {
		addMemberCalled = true

		return nil
	})
	patches.ApplyFunc(mdraid.WaitForMember, func(_ context.Context, _ string, _ string) error { return nil })
	patches.ApplyFunc(mdraid.ReplaceMember,
		func(_ context.Context, _ string, _ string, _ string) error {
			replaceCalled = true

			return nil
		})
	patches.ApplyFunc((*k8s.Client).RequestVolumePartitionStateUpdate,
		func(_ *k8s.Client, _ context.Context, _ *meshstorv1.MeshStorVolume, _ string, _ string) error {
			stateWrites++

			return nil
		})
	patches.ApplyFunc(devicecache.Invalidate, func(_ context.Context) {})
	t.Cleanup(patches.Reset)

	err := ExpandLocalPartitions(ctx, &k8s.Client{}, volumeCR, nodeinfo.NodeInfo{NodeID: "local"}, 2<<30)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if addMemberCalled {
		t.Fatal("AddMember should NOT be called — partition is already a member")
	}
	if replaceCalled {
		t.Fatal("ReplaceMember must NOT be called for a spare that already rebuilds in a slot")
	}
	if stateWrites != 0 {
		t.Fatalf("NodeExpandVolume must not write a partition state at replicaCount 1 (the Probe marks the member), got %d writes", stateWrites)
	}
}

// TestExpandLocalPartitions_StaysWithTheBiggerPartition: room behind a member
// can become free after a resize has made a bigger partition for its column. A
// grow in place would then leave the column with two partitions of the new
// size, so the resize goes on with the bigger one.
func TestExpandLocalPartitions_StaysWithTheBiggerPartition(t *testing.T) { //nolint:paralleltest,funlen // gomonkey
	const (
		oldColumn1    = "77777701-aaaa-44a4-9b2a-07d927c803a7"
		oldColumn2    = "77777702-aaaa-44a4-9b2a-07d927c803a7"
		biggerColumn1 = "77777701-bbbb-44a4-9b2a-07d927c803a7"
	)
	column1 := blkid.DeviceInfo{Name: "nvme0n1p1", ParentName: "nvme0n1", PartitionUUID: oldColumn1, Size: 1 << 30, MDState: "in_sync", Slot: 0, Column: 1}
	column2 := blkid.DeviceInfo{Name: "nvme1n1p1", ParentName: "nvme1n1", PartitionUUID: oldColumn2, Size: 1 << 30, MDState: "in_sync", Slot: 2, Column: 2}
	bigger := blkid.DeviceInfo{Name: "nvme0n1p3", ParentName: "nvme0n1", PartitionUUID: biggerColumn1, Size: 2 << 30, Slot: -1, Column: blkid.ColumnNone}
	cases := []struct {
		name        string
		partitions  []blkid.DeviceInfo
		mdDevice    blkid.DeviceInfo
		biggerState string
		wantGrown   []string
		wantAdded   []string
	}{
		{
			name:        "one column, before the copy",
			partitions:  []blkid.DeviceInfo{column1, bigger},
			mdDevice:    blkid.DeviceInfo{MDRaidDisks: 2, MDMembers: map[string]string{"nvme0n1p1": "in_sync"}, MDMemberSlots: map[string]int{"nvme0n1p1": 0}},
			biggerState: k8s.StateCreated,
			wantAdded:   []string{"/dev/nvme0n1p3"},
		},
		{
			name:       "one column, during the copy",
			partitions: []blkid.DeviceInfo{column1, bigger},
			mdDevice: blkid.DeviceInfo{
				MDRaidDisks: 2, MDMembers: map[string]string{"nvme0n1p1": "in_sync", "nvme0n1p3": "spare"},
				MDMemberSlots: map[string]int{"nvme0n1p1": 0, "nvme0n1p3": 1},
			},
			biggerState: k8s.StateSyncing,
		},
		{
			name:       "two columns, only column 1 has a bigger partition",
			partitions: []blkid.DeviceInfo{column1, column2, bigger},
			mdDevice: blkid.DeviceInfo{
				MDRaidDisks: 4, MDMembers: map[string]string{"nvme0n1p1": "in_sync", "nvme1n1p1": "in_sync"},
				MDMemberSlots: map[string]int{"nvme0n1p1": 0, "nvme1n1p1": 2},
			},
			biggerState: k8s.StateCreated,
			wantGrown:   []string{oldColumn2},
			wantAdded:   []string{"/dev/nvme0n1p3"},
		},
		{
			name:        "the bigger partition is being deleted",
			partitions:  []blkid.DeviceInfo{column1, bigger},
			mdDevice:    blkid.DeviceInfo{MDRaidDisks: 2, MDMembers: map[string]string{"nvme0n1p1": "in_sync"}, MDMemberSlots: map[string]int{"nvme0n1p1": 0}},
			biggerState: k8s.StateDeleting,
			wantGrown:   []string{oldColumn1},
		},
	}
	for _, testCase := range cases { //nolint:paralleltest // gomonkey
		t.Run(testCase.name, func(t *testing.T) {
			volumeCR := &meshstorv1.MeshStorVolume{}
			volumeCR.Name = "pvc-stays-with-the-bigger-partition"
			volumeCR.Spec.ReplicaCount = 1
			volumeCR.Spec.StripeWidth = testCase.mdDevice.MDRaidDisks / 2
			volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{{NodeID: "local", PartitionUUID: biggerColumn1, State: testCase.biggerState}}
			mdDevice := testCase.mdDevice
			mdDevice.Name = "md0"
			mdDevice.MDCopies = 2

			var grown, added []string
			patches := gomonkey.NewPatches()
			t.Cleanup(patches.Reset)
			patches.ApplyFunc(volumeid.FindPartitionsByVolumeID,
				func(_ context.Context, _ string) ([]blkid.DeviceInfo, error) {
					return slices.Clone(testCase.partitions), nil
				})
			patches.ApplyFunc(FindMDDeviceByVolumeID,
				func(_ context.Context, _ string) (*blkid.DeviceInfo, error) { return &mdDevice, nil })
			patches.ApplyFunc(deviceInfoByName,
				func(_ context.Context) (map[string]blkid.DeviceInfo, error) {
					return lo.KeyBy(testCase.partitions, func(partition blkid.DeviceInfo) string { return partition.Name }), nil
				})
			patches.ApplyFunc(goparted.GrowPartition,
				func(_ context.Context, _ string, partitionUUID string, _ uint64) error {
					grown = append(grown, partitionUUID)

					return nil
				})
			patches.ApplyFunc((*k8s.Client).UpdatePartitionSize,
				func(_ *k8s.Client, _ context.Context, _ *meshstorv1.MeshStorVolume, _ string, _ int64) error {
					return nil
				})
			patches.ApplyFunc(HoldSplitBrainCopy,
				func(_ context.Context, _ SplitBrainClient, _ string, _ string, _ *blkid.DeviceInfo) bool {
					return false
				})
			patches.ApplyFunc((*k8s.Client).UpdateVolumeLocalPartition,
				func(_ *k8s.Client, _ context.Context, volumeCR *meshstorv1.MeshStorVolume, _ string, _ string, _ string, _ int64) (*meshstorv1.MeshStorVolume, error) {
					return volumeCR, nil
				})
			patches.ApplyFunc(mdraid.AddMember, func(_ context.Context, _ string, partitionPath string, _ bool, _ int) error {
				added = append(added, partitionPath)

				return nil
			})
			patches.ApplyFunc(mdraid.WaitForMember, func(_ context.Context, _ string, _ string) error { return nil })
			patches.ApplyFunc(devicecache.Invalidate, func(_ context.Context) {})

			err := ExpandLocalPartitions(context.Background(), &k8s.Client{}, volumeCR, nodeinfo.NodeInfo{NodeID: "local"}, 2<<30)
			if err != nil {
				t.Fatalf("ExpandLocalPartitions() err = %v", err)
			}
			if !slices.Equal(grown, testCase.wantGrown) || !slices.Equal(added, testCase.wantAdded) {
				t.Fatalf("grown in place = %v, added = %v; want %v, %v", grown, added, testCase.wantGrown, testCase.wantAdded)
			}
		})
	}
}

// TestExpandLocalPartitions_PostReplaceFaultyIsNoOp verifies the window AFTER an
// --replace completes: the old member is faulty+undersized (want_replacement
// cleared), the spare is in_sync at target. ExpandLocalPartitions must NOT
// re-issue ReplaceMember against the faulty source (which would error); the slot
// is effectively done and the reconciler will remove the faulty member.
func TestExpandLocalPartitions_PostReplaceFaultyIsNoOp(t *testing.T) { //nolint:paralleltest // gomonkey
	ctx := context.Background()

	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Name = "pvc-post-replace-faulty"
	volumeCR.Spec.ReplicaCount = 1
	volumeCR.Spec.StripeWidth = 1

	replaceCalled := false
	patches := gomonkey.NewPatches()
	patches.ApplyFunc(volumeid.FindPartitionsByVolumeID,
		func(_ context.Context, _ string) ([]blkid.DeviceInfo, error) {
			return []blkid.DeviceInfo{
				{Name: "nvme0n1p1", ParentName: "nvme0n1", PartitionUUID: "77777701-aaaa-44a4-9b2a-07d927c803a7", Size: 1 << 30, MDState: "faulty"},
				{Name: "nvme1n1p1", ParentName: "nvme1n1", PartitionUUID: "77777701-bbbb-44a4-9b2a-07d927c803a7", Size: 2 << 30, MDState: "in_sync"},
			}, nil
		})
	patches.ApplyFunc(FindMDDeviceByVolumeID,
		func(_ context.Context, _ string) (*blkid.DeviceInfo, error) {
			return &blkid.DeviceInfo{
				Name: "md0",
				MDMembers: map[string]string{
					"nvme0n1p1": "faulty",
					"nvme1n1p1": "in_sync",
				},
			}, nil
		})
	// Array is whole for rc=1 (the in_sync spare covers column 1), so the guard
	// does not fire — the no-op is decided by the in_sync-spare skip, not a refusal.
	patches.ApplyFunc(deviceInfoByName,
		func(_ context.Context) (map[string]blkid.DeviceInfo, error) {
			return map[string]blkid.DeviceInfo{
				"nvme0n1p1": {Name: "nvme0n1p1", MDState: "faulty", Slot: 0, Column: 1},
				"nvme1n1p1": {Name: "nvme1n1p1", MDState: "in_sync", Slot: 1, Column: 1},
			}, nil
		})
	// In-place grow fails (no free space) so the loop would otherwise reach ReplaceMember.
	patches.ApplyFunc(goparted.GrowPartition,
		func(_ context.Context, _ string, _ string, _ uint64) error {
			return errNoFreeSpaceForExpansion
		})
	patches.ApplyFunc(findOrStageExpansionSpare,
		func(_ context.Context, _ SplitBrainClient, _ *meshstorv1.MeshStorVolume, _ nodeinfo.NodeInfo, _ uint64, _ int) (*blkid.DeviceInfo, error) {
			return &blkid.DeviceInfo{Name: "nvme1n1p1", PartitionUUID: "77777701-bbbb-44a4-9b2a-07d927c803a7", Size: 2 << 30}, nil
		})
	patches.ApplyFunc((*k8s.Client).UpdateVolumeLocalPartition,
		func(_ *k8s.Client, _ context.Context, volumeCR *meshstorv1.MeshStorVolume, _ string, _ string, _ string, _ int64) (*meshstorv1.MeshStorVolume, error) {
			return volumeCR, nil
		})
	patches.ApplyFunc(mdraid.ReplaceMember,
		func(_ context.Context, _ string, _ string, _ string) error {
			replaceCalled = true
			return nil
		})
	patches.ApplyFunc(devicecache.Invalidate, func(_ context.Context) {})
	t.Cleanup(patches.Reset)

	err := ExpandLocalPartitions(ctx, &k8s.Client{}, volumeCR, nodeinfo.NodeInfo{NodeID: "local"}, 2<<30)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if replaceCalled {
		t.Fatal("ReplaceMember must NOT be called against a faulty source when the in_sync spare already covers the slot")
	}
}

// TestExpandLocalPartitions_UndecodableMemberDoesNotAbort verifies that a single
// undersized member whose PartitionUUID does not decode does not abort expansion
// of every other member: the grow-in-place attempt (which needs no decoded YY)
// still runs, and if it succeeds the loop returns nil instead of aborting with
// ErrInvalidVolumeID.
func TestExpandLocalPartitions_UndecodableMemberDoesNotAbort(t *testing.T) { //nolint:paralleltest // gomonkey
	ctx := context.Background()
	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Name = "pvc-undecodable-uuid"
	volumeCR.Spec.ReplicaCount = 1
	volumeCR.Spec.StripeWidth = 1
	localNode := nodeinfo.NodeInfo{NodeID: "node-a"}

	// One undersized member with an undecodable UUID.
	badMember := blkid.DeviceInfo{Name: "nvme0n1p1", PartitionUUID: "corrupt-uuid", Size: 1 << 20}

	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	patches.ApplyFunc(volumeid.FindPartitionsByVolumeID,
		func(_ context.Context, _ string) ([]blkid.DeviceInfo, error) {
			return []blkid.DeviceInfo{badMember}, nil
		})
	patches.ApplyFunc(FindMDDeviceByVolumeID,
		func(_ context.Context, _ string) (*blkid.DeviceInfo, error) {
			return &blkid.DeviceInfo{Name: "md0", MDMembers: map[string]string{"nvme0n1p1": "in_sync"}}, nil
		})
	patches.ApplyFunc(deviceInfoByName,
		func(_ context.Context) (map[string]blkid.DeviceInfo, error) {
			return map[string]blkid.DeviceInfo{
				"nvme0n1p1": {Name: "nvme0n1p1", MDState: "in_sync", Slot: 0, Column: 1},
			}, nil
		})
	patches.ApplyFunc(filterMDMembers,
		func(parts []blkid.DeviceInfo, _ *blkid.DeviceInfo) []blkid.DeviceInfo { return parts })
	// Grow-in-place succeeds for the corrupt-UUID member — it needs no yy.
	grewCalled := false
	patches.ApplyFunc(tryGrowInPlace,
		func(_ context.Context, _ *k8s.Client, _ *meshstorv1.MeshStorVolume, _ string, _ blkid.DeviceInfo, _ uint64) (bool, error) {
			grewCalled = true

			return true, nil
		})

	err := ExpandLocalPartitions(ctx, &k8s.Client{}, volumeCR, localNode, 1<<30)
	if err != nil {
		t.Fatalf("expected nil (no abort) for an undecodable member that grew in place, got %v", err)
	}
	if !grewCalled {
		t.Fatal("expected tryGrowInPlace to be attempted before the yy decode")
	}
}

// TestExpandLocalPartitions_RefusesAddOnDegradedArray verifies that on a DEGRADED
// rc>=2 array (a mirror peer faulty), the unpinned `--add` in the stage-and-replace
// path is refused: the kernel would seat the expansion spare into the dead peer's
// free role, co-locating both copies of that mirror on this node (HA anti-affinity
// violation). A refusal is a skipped Probe tick, not an error.
//
// presentColumnsCount reads member STATE from the array's mdDevice.MDMembers map
// and only the COLUMN from the member's own DeviceInfo.Column — so the faulty peer
// MUST be marked faulty in the array map, not merely on its DeviceInfo, or the guard
// reads the array as whole and this test cannot detect its own bug.
func TestExpandLocalPartitions_RefusesAddOnDegradedArray(t *testing.T) { //nolint:paralleltest,funlen // gomonkey
	ctx := context.Background()

	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Name = "pvc-degraded-refuse"
	volumeCR.Spec.ReplicaCount = 2
	volumeCR.Spec.StripeWidth = 1

	stageCalled := false
	addMemberCalled := false
	replaceCalled := false
	patches := gomonkey.NewPatches()
	patches.ApplyFunc(volumeid.FindPartitionsByVolumeID,
		func(_ context.Context, _ string) ([]blkid.DeviceInfo, error) {
			return []blkid.DeviceInfo{
				{Name: "nvme0n1p1", ParentName: "nvme0n1", PartitionUUID: "77777701-aaaa-44a4-9b2a-07d927c803a7", Size: 1 << 30, MDState: "in_sync"},
			}, nil
		})
	patches.ApplyFunc(FindMDDeviceByVolumeID,
		func(_ context.Context, _ string) (*blkid.DeviceInfo, error) {
			return &blkid.DeviceInfo{
				Name:      "md0",
				MDMembers: map[string]string{"nvme0n1p1": "in_sync", "nvme1n1p1": "faulty"}, // faulty peer in the ARRAY map
			}, nil
		})
	// STATE comes from MDMembers above; only COLUMN is read here.
	patches.ApplyFunc(deviceInfoByName,
		func(_ context.Context) (map[string]blkid.DeviceInfo, error) {
			return map[string]blkid.DeviceInfo{
				"nvme0n1p1": {Name: "nvme0n1p1", MDState: "in_sync", Slot: 0, Column: 1},
				"nvme1n1p1": {Name: "nvme1n1p1", MDState: "faulty", Slot: 1, Column: 1}, // still slot-bound
			}, nil
		})
	patches.ApplyFunc(goparted.GrowPartition,
		func(_ context.Context, _ string, _ string, _ uint64) error {
			return errNoFreeSpaceForExpansion // in-place grow fails, would fall through to stage-and-replace
		})
	patches.ApplyFunc(findOrStageExpansionSpare,
		func(_ context.Context, _ SplitBrainClient, _ *meshstorv1.MeshStorVolume, _ nodeinfo.NodeInfo, _ uint64, _ int) (*blkid.DeviceInfo, error) {
			stageCalled = true

			return &blkid.DeviceInfo{Name: "nvme2n1p1", PartitionUUID: "77777701-cccc-44a4-9b2a-07d927c803a7", Size: 2 << 30}, nil
		})
	patches.ApplyFunc((*k8s.Client).UpdateVolumeLocalPartition,
		func(_ *k8s.Client, _ context.Context, volumeCR *meshstorv1.MeshStorVolume, _ string, _ string, _ string, _ int64) (*meshstorv1.MeshStorVolume, error) {
			return volumeCR, nil
		})
	patches.ApplyFunc(mdraid.AddMember, func(_ context.Context, _ string, _ string, _ bool, _ int) error {
		addMemberCalled = true

		return nil
	})
	patches.ApplyFunc(mdraid.WaitForMember, func(_ context.Context, _ string, _ string) error { return nil })
	patches.ApplyFunc(mdraid.ReplaceMember,
		func(_ context.Context, _ string, _ string, _ string) error {
			replaceCalled = true

			return nil
		})
	patches.ApplyFunc((*k8s.Client).RequestVolumePartitionStateUpdate,
		func(_ *k8s.Client, _ context.Context, _ *meshstorv1.MeshStorVolume, _ string, _ string) error {
			return nil
		})
	patches.ApplyFunc(devicecache.Invalidate, func(_ context.Context) {})
	t.Cleanup(patches.Reset)

	err := ExpandLocalPartitions(ctx, &k8s.Client{}, volumeCR, nodeinfo.NodeInfo{NodeID: "local"}, 2<<30)
	if err != nil {
		t.Fatalf("a refused expansion tick must return nil, got %v", err)
	}
	if stageCalled {
		t.Fatal("findOrStageExpansionSpare must NOT be called while the array is degraded (guard fires before staging)")
	}
	if addMemberCalled {
		t.Fatal("AddMember must NOT be called on a degraded rc>=2 array — the spare would seat into the dead peer's role")
	}
	if replaceCalled {
		t.Fatal("ReplaceMember must NOT be called on a degraded array")
	}
}

// TestExpandLocal_DoesNotAddCreatingSpare verifies that an expansion spare whose
// media still reads CREATING is registered as Creating and never added to the
// array: the call starts or resumes its zeroing and returns the retryable
// ErrExpansionSpareCreating, even when the zeroing gate refuses it this call.
func TestExpandLocal_DoesNotAddCreatingSpare(t *testing.T) { //nolint:paralleltest,funlen // gomonkey
	ctx := context.Background()

	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Name = "pvc-creating-spare"
	volumeCR.Spec.ReplicaCount = 1
	volumeCR.Spec.StripeWidth = 1

	creatingSpare := blkid.DeviceInfo{
		Name: "nvme1n1p1", ParentName: "nvme1n1", PartitionUUID: "77777701-bbbb-44a4-9b2a-07d927c803a7", Size: 2 << 30,
		PartitionType: blkid.CreatingPartitionType,
	}
	addMemberCalled := false
	replaceCalled := false
	ensureZeroingCount := 0
	var registeredState string
	patches := gomonkey.NewPatches()
	patches.ApplyFunc(volumeid.FindPartitionsByVolumeID,
		func(_ context.Context, _ string) ([]blkid.DeviceInfo, error) {
			return []blkid.DeviceInfo{
				{Name: "nvme0n1p1", ParentName: "nvme0n1", PartitionUUID: "77777701-aaaa-44a4-9b2a-07d927c803a7", Size: 1 << 30, MDState: "in_sync"},
				creatingSpare,
			}, nil
		})
	patches.ApplyFunc(FindMDDeviceByVolumeID,
		func(_ context.Context, _ string) (*blkid.DeviceInfo, error) {
			return &blkid.DeviceInfo{
				Name:      "md0",
				MDMembers: map[string]string{"nvme0n1p1": "in_sync"},
			}, nil
		})
	patches.ApplyFunc(deviceInfoByName,
		func(_ context.Context) (map[string]blkid.DeviceInfo, error) {
			return map[string]blkid.DeviceInfo{
				"nvme0n1p1": {Name: "nvme0n1p1", MDState: "in_sync", Slot: 0, Column: 1},
			}, nil
		})
	patches.ApplyFunc(goparted.GrowPartition,
		func(_ context.Context, _ string, _ string, _ uint64) error {
			return errNoFreeSpaceForExpansion // in-place grow fails, fall through to stage-and-replace
		})
	patches.ApplyFunc(findOrStageExpansionSpare,
		func(_ context.Context, _ SplitBrainClient, _ *meshstorv1.MeshStorVolume, _ nodeinfo.NodeInfo, _ uint64, _ int) (*blkid.DeviceInfo, error) {
			spare := creatingSpare

			return &spare, nil
		})
	patches.ApplyFunc((*k8s.Client).UpdateVolumeLocalPartition,
		func(_ *k8s.Client, _ context.Context, volumeCR *meshstorv1.MeshStorVolume, _ string, _ string, state string, _ int64) (*meshstorv1.MeshStorVolume, error) {
			registeredState = state

			return volumeCR, nil
		})
	patches.ApplyFunc(EnsureZeroing,
		func(_ context.Context, _ ZeroingClient, volumeID string, nodeID string, partition blkid.DeviceInfo) error {
			ensureZeroingCount++
			if volumeID != volumeCR.Name || nodeID != "local" || partition.PartitionUUID != creatingSpare.PartitionUUID {
				t.Fatalf("EnsureZeroing(%q, %q, %q), want the spare of %q on local", volumeID, nodeID, partition.PartitionUUID, volumeCR.Name)
			}

			return fmt.Errorf("%w: test refusal", ErrZeroingRefused)
		})
	patches.ApplyFunc(mdraid.AddMember, func(_ context.Context, _ string, _ string, _ bool, _ int) error {
		addMemberCalled = true

		return nil
	})
	patches.ApplyFunc(mdraid.WaitForMember, func(_ context.Context, _ string, _ string) error { return nil })
	patches.ApplyFunc(mdraid.ReplaceMember,
		func(_ context.Context, _ string, _ string, _ string) error {
			replaceCalled = true

			return nil
		})
	patches.ApplyFunc((*k8s.Client).RequestVolumePartitionStateUpdate,
		func(_ *k8s.Client, _ context.Context, _ *meshstorv1.MeshStorVolume, _ string, _ string) error {
			return nil
		})
	patches.ApplyFunc(devicecache.Invalidate, func(_ context.Context) {})
	t.Cleanup(patches.Reset)

	err := ExpandLocalPartitions(ctx, &k8s.Client{}, volumeCR, nodeinfo.NodeInfo{NodeID: "local"}, 2<<30)
	if !errors.Is(err, ErrExpansionSpareCreating) {
		t.Fatalf("expected ErrExpansionSpareCreating, got %v", err)
	}
	if errors.Is(err, ErrZeroingRefused) {
		t.Fatalf("a zeroing refusal must be logged, not returned: %v", err)
	}
	if ensureZeroingCount != 1 {
		t.Fatalf("expected EnsureZeroing to be called once, got %d", ensureZeroingCount)
	}
	if registeredState != k8s.StateCreating {
		t.Fatalf("expected the CREATING spare to register as %s, got %q", k8s.StateCreating, registeredState)
	}
	if addMemberCalled {
		t.Fatal("AddMember must NOT be called while the expansion spare is CREATING")
	}
	if replaceCalled {
		t.Fatal("ReplaceMember must NOT be called while the expansion spare is CREATING")
	}
}

// TestExpandLocalPartitions_AllowsAddOnHealthyRC1 verifies the guard does NOT wedge
// a healthy rc=1 array. Such an array is BORN with a structural "missing" pad
// (created 1-real + 1-missing), so the unpinned `--add` seats the expansion partition
// into that pad — mirroring the sole local copy onto the larger partition, same node,
// no cross-node mirror to co-locate. The add must proceed, and no --replace follows it.
func TestExpandLocalPartitions_AllowsAddOnHealthyRC1(t *testing.T) { //nolint:paralleltest,funlen // gomonkey
	ctx := context.Background()

	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Name = "pvc-healthy-rc1"
	volumeCR.Spec.ReplicaCount = 1
	volumeCR.Spec.StripeWidth = 1

	addMemberCount := 0
	replaceCalled := false
	patches := gomonkey.NewPatches()
	patches.ApplyFunc(volumeid.FindPartitionsByVolumeID,
		func(_ context.Context, _ string) ([]blkid.DeviceInfo, error) {
			return []blkid.DeviceInfo{
				{Name: "nvme0n1p1", ParentName: "nvme0n1", PartitionUUID: "77777701-aaaa-44a4-9b2a-07d927c803a7", Size: 1 << 30, MDState: "in_sync"},
			}, nil
		})
	patches.ApplyFunc(FindMDDeviceByVolumeID,
		func(_ context.Context, _ string) (*blkid.DeviceInfo, error) {
			return &blkid.DeviceInfo{
				Name:      "md0",
				MDMembers: map[string]string{"nvme0n1p1": "in_sync"}, // the other role is the structural missing pad
			}, nil
		})
	patches.ApplyFunc(deviceInfoByName,
		func(_ context.Context) (map[string]blkid.DeviceInfo, error) {
			return map[string]blkid.DeviceInfo{
				"nvme0n1p1": {Name: "nvme0n1p1", MDState: "in_sync", Slot: 0, Column: 1},
			}, nil
		})
	patches.ApplyFunc(goparted.GrowPartition,
		func(_ context.Context, _ string, _ string, _ uint64) error {
			return errNoFreeSpaceForExpansion // in-place grow fails, fall through to stage-and-replace
		})
	patches.ApplyFunc(findOrStageExpansionSpare,
		func(_ context.Context, _ SplitBrainClient, _ *meshstorv1.MeshStorVolume, _ nodeinfo.NodeInfo, _ uint64, _ int) (*blkid.DeviceInfo, error) {
			return &blkid.DeviceInfo{Name: "nvme1n1p1", PartitionUUID: "77777701-bbbb-44a4-9b2a-07d927c803a7", Size: 2 << 30}, nil
		})
	patches.ApplyFunc((*k8s.Client).UpdateVolumeLocalPartition,
		func(_ *k8s.Client, _ context.Context, volumeCR *meshstorv1.MeshStorVolume, _ string, _ string, _ string, _ int64) (*meshstorv1.MeshStorVolume, error) {
			return volumeCR, nil
		})
	patches.ApplyFunc(mdraid.AddMember, func(_ context.Context, _ string, _ string, _ bool, _ int) error {
		addMemberCount++

		return nil
	})
	patches.ApplyFunc(mdraid.WaitForMember, func(_ context.Context, _ string, _ string) error { return nil })
	patches.ApplyFunc(mdraid.ReplaceMember,
		func(_ context.Context, _ string, _ string, _ string) error {
			replaceCalled = true

			return nil
		})
	patches.ApplyFunc((*k8s.Client).RequestVolumePartitionStateUpdate,
		func(_ *k8s.Client, _ context.Context, _ *meshstorv1.MeshStorVolume, _ string, _ string) error {
			return nil
		})
	patches.ApplyFunc(devicecache.Invalidate, func(_ context.Context) {})
	t.Cleanup(patches.Reset)

	err := ExpandLocalPartitions(ctx, &k8s.Client{}, volumeCR, nodeinfo.NodeInfo{NodeID: "local"}, 2<<30)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if addMemberCount != 1 {
		t.Fatalf("expected AddMember to be called once on a healthy rc=1 array, got %d", addMemberCount)
	}
	if replaceCalled {
		t.Fatal("ReplaceMember must NOT follow the add on a healthy rc=1 array: the spare already holds the pad's slot")
	}
}

// TestExpandLocalPartitions_IgnoresQuarantined pins existing behaviour: only md
// members are grown or replaced, so the quarantined u1 beside u3 (both column 1)
// is never touched.
func TestExpandLocalPartitions_IgnoresQuarantined(t *testing.T) { //nolint:paralleltest,funlen // gomonkey
	const quarantineU4 = "77777702-4444-44a4-9b2a-07d927c803a7"
	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Name = quarantineVolume
	volumeCR.Spec.ReplicaCount = 1
	volumeCR.Spec.StripeWidth = 2
	volumeCR.Status.QuarantinedPartitions = []meshstorv1.MeshStorVolumePartition{quarantineRecord(quarantineNode, quarantineU1)}

	u4 := quarantinePartition("nvme1n1p1", quarantineU4)
	u4.ParentName = "nvme1n1"
	scan := []blkid.DeviceInfo{quarantinePartition("nvme0n1p1", quarantineU1), quarantinePartition("nvme0n1p2", quarantineU3), u4}
	for index := range scan {
		scan[index].Size = 1 << 30
	}

	var grown []string
	patches := gomonkey.NewPatches()
	patches.ApplyFunc(volumeid.FindPartitionsByVolumeID,
		func(_ context.Context, _ string) ([]blkid.DeviceInfo, error) { return scan, nil })
	patches.ApplyFunc(FindMDDeviceByVolumeID,
		func(_ context.Context, _ string) (*blkid.DeviceInfo, error) {
			return &blkid.DeviceInfo{
				Name:      "md0",
				MDMembers: map[string]string{"nvme0n1p2": "in_sync", "nvme1n1p1": "in_sync"},
			}, nil
		})
	patches.ApplyFunc(deviceInfoByName,
		func(_ context.Context) (map[string]blkid.DeviceInfo, error) {
			return map[string]blkid.DeviceInfo{
				"nvme0n1p2": {Name: "nvme0n1p2", MDState: "in_sync", Slot: 0, Column: 1},
				"nvme1n1p1": {Name: "nvme1n1p1", MDState: "in_sync", Slot: 2, Column: 2},
			}, nil
		})
	patches.ApplyFunc(goparted.GrowPartition,
		func(_ context.Context, _ string, partitionUUID string, _ uint64) error {
			grown = append(grown, partitionUUID)

			return nil
		})
	patches.ApplyFunc(devicecache.Invalidate, func(_ context.Context) {})
	patches.ApplyFunc((*k8s.Client).UpdatePartitionSize,
		func(_ *k8s.Client, _ context.Context, _ *meshstorv1.MeshStorVolume, _ string, _ int64) error {
			return nil
		})
	patches.ApplyFunc(findOrStageExpansionSpare,
		func(_ context.Context, _ SplitBrainClient, _ *meshstorv1.MeshStorVolume, _ nodeinfo.NodeInfo, _ uint64, _ int) (*blkid.DeviceInfo, error) {
			t.Fatal("no member needs a spare: each grows in place")

			return nil, errNoFreeSpaceForExpansion
		})
	t.Cleanup(patches.Reset)

	err := ExpandLocalPartitions(context.Background(), &k8s.Client{}, volumeCR, nodeinfo.NodeInfo{NodeID: quarantineNode}, 2<<30)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !slices.Equal(grown, []string{quarantineU3, quarantineU4}) {
		t.Fatalf("grown = %v, want [u3 u4]: the quarantined u1 is never grown", grown)
	}
}

// TestFinishExpansion_KeepsTheFilesystemWhenTheGrowFails pins the order that
// protects writes to the added space: XFS must not use it before a grow has
// succeeded. The stub returns the refusal that a repeated call gets while the
// added space syncs. The first call can have failed with the md array at its new
// size and no record of the added space in the bitmap, so both must stop XFS.
func TestFinishExpansion_KeepsTheFilesystemWhenTheGrowFails(t *testing.T) { //nolint:paralleltest // gomonkey
	growXFSCalls := 0
	patches := gomonkey.NewPatches()
	stageMDArray(t, patches, map[string]stagedMember{"nvme0n1p1": {state: "in_sync"}, "nvme5n1": {state: "in_sync"}})
	patches.ApplyFunc(mdraid.Grow,
		func(_ context.Context, _ string) error {
			return mdraid.ErrGrowResyncInProgress
		})
	patches.ApplyFunc(goparted.GrowXFS,
		func(_ context.Context, _ string) error {
			growXFSCalls++

			return nil
		})
	t.Cleanup(patches.Reset)

	err := FinishExpansion(context.Background(), finishVolumeCR(2, 1), finishTargetSize, "/mnt/pvc-grow-fails")
	if !errors.Is(err, mdraid.ErrGrowResyncInProgress) {
		t.Fatalf("error %v, want %v", err, mdraid.ErrGrowResyncInProgress)
	}
	if growXFSCalls != 0 {
		t.Fatalf("GrowXFS called %d times after a failed grow, want 0", growXFSCalls)
	}
}
