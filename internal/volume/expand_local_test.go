// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume //nolint:testpackage // tests unexported functions

import (
	"context"
	"testing"

	"github.com/agiledragon/gomonkey/v2"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/mdraid"
	"github.com/meshstor/meshstor-csi/internal/nodeinfo"
	"github.com/meshstor/meshstor-csi/internal/volumeid"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/pkg/goparted"
)

func TestAllMDMembersExpanded(t *testing.T) { //nolint:paralleltest,funlen // gomonkey
	ctx := context.Background()

	tests := []struct {
		name          string
		replicaCount  int
		drivesPer     int
		mdDevice      *blkid.DeviceInfo
		findMDErr     error
		devices       []blkid.DeviceInfo
		getDevicesErr error
		targetSize    uint64
		wantReady     bool
		wantErr       bool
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
			name:         "want_replacement_in_array",
			replicaCount: 2, drivesPer: 1,
			mdDevice: &blkid.DeviceInfo{Name: "md0", MDMembers: map[string]string{
				"nvme0n1p5": "in_sync,want_replacement",
				"nvme1n1":   mdraid.MemberStateInSync,
			}},
			devices: []blkid.DeviceInfo{
				{Name: "nvme0n1p5", Size: 2 << 30, MDState: "in_sync,want_replacement"},
				{Name: "nvme1n1", Size: 2 << 30, MDState: mdraid.MemberStateInSync},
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
			patches.ApplyFunc(devicecache.GetDevices,
				func(_ context.Context) ([]blkid.DeviceInfo, error) {
					return tt.devices, tt.getDevicesErr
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
		state string
		want  bool
	}{
		{"in_sync", false},
		{"in_sync,want_replacement", true},
		{"spare,replacement", true},
		{"idle-spare", false},
		{"faulty", false},
	}

	for _, tt := range tests {
		t.Run(tt.state, func(t *testing.T) {
			t.Parallel()
			got := isMemberInReplacementOperation(tt.state)
			if got != tt.want {
				t.Fatalf("isMemberInReplacementOperation(%q) = %v, want %v", tt.state, got, tt.want)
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
	}

	undersized := filterUndersizedNotReplacing(members, 2<<30)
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

func TestExpandLocalPartitions_CreatesReplacementAndInitiatesReplace(t *testing.T) { //nolint:paralleltest,funlen // gomonkey
	ctx := context.Background()

	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Name = "pvc-replace"
	volumeCR.Spec.StripeWidth = 1

	replaceCalled := false
	addMemberCalled := false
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
	patches.ApplyFunc(goparted.GrowPartition,
		func(_ context.Context, _ string, _ string, _ uint64) error {
			return errNoFreeSpaceForExpansion // in-place grow fails
		})
	patches.ApplyFunc(findOrStageExpansionSpare,
		func(_ context.Context, _ *meshstorv1.MeshStorVolume, _ nodeinfo.NodeInfo, _ uint64, _ int) (*blkid.DeviceInfo, error) {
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
			return nil
		})
	patches.ApplyFunc(devicecache.Invalidate, func(_ context.Context) {})
	t.Cleanup(patches.Reset)

	err := ExpandLocalPartitions(ctx, &k8s.Client{}, volumeCR, nodeinfo.NodeInfo{NodeID: "local"}, 2<<30)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !addMemberCalled {
		t.Fatal("expected AddMember to be called")
	}
	if !replaceCalled {
		t.Fatal("expected ReplaceMember to be called")
	}
}

// TestExpandLocalPartitions_MidReplaceIsNoOp verifies that when a slot is
// already mid-replace (old member want_replacement, new spare spare,replacement),
// the actionable set is empty: no spare is created, no ReplaceMember(nil,…).
func TestExpandLocalPartitions_MidReplaceIsNoOp(t *testing.T) { //nolint:paralleltest // gomonkey
	ctx := context.Background()

	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Name = "pvc-mid-replace"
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
			}, nil
		})
	patches.ApplyFunc(findOrStageExpansionSpare,
		func(_ context.Context, _ *meshstorv1.MeshStorVolume, _ nodeinfo.NodeInfo, _ uint64, _ int) (*blkid.DeviceInfo, error) {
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
// where AddMember succeeded on a prior call but ReplaceMember was not reached.
// The replacement partition is now a spare member. The function must skip
// AddMember and proceed directly to ReplaceMember.
func TestExpandLocalPartitions_RetryAfterAddMemberSucceeded(t *testing.T) { //nolint:paralleltest,funlen // gomonkey
	ctx := context.Background()

	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Name = "pvc-retry-replace"
	volumeCR.Spec.StripeWidth = 1

	addMemberCalled := false
	replaceCalled := false
	patches := gomonkey.NewPatches()
	// Disk shows both old undersized member and new resized partition.
	patches.ApplyFunc(volumeid.FindPartitionsByVolumeID,
		func(_ context.Context, _ string) ([]blkid.DeviceInfo, error) {
			return []blkid.DeviceInfo{
				{Name: "nvme0n1p1", ParentName: "nvme0n1", PartitionUUID: "77777701-aaaa-44a4-9b2a-07d927c803a7", Size: 1 << 30},
				{Name: "nvme1n1p1", ParentName: "nvme1n1", PartitionUUID: "77777701-bbbb-44a4-9b2a-07d927c803a7", Size: 2 << 30},
			}, nil
		})
	// MD device shows nvme1n1p1 as spare — it was added on the prior call.
	patches.ApplyFunc(FindMDDeviceByVolumeID,
		func(_ context.Context, _ string) (*blkid.DeviceInfo, error) {
			return &blkid.DeviceInfo{
				Name: "md0",
				MDMembers: map[string]string{
					"nvme0n1p1": "in_sync",
					"nvme1n1p1": "spare",
				},
			}, nil
		})
	patches.ApplyFunc(goparted.GrowPartition,
		func(_ context.Context, _ string, _ string, _ uint64) error {
			return errNoFreeSpaceForExpansion
		})
	// Step 2 finds existing partition on disk — no new creation needed.
	patches.ApplyFunc(findOrStageExpansionSpare,
		func(_ context.Context, _ *meshstorv1.MeshStorVolume, _ nodeinfo.NodeInfo, _ uint64, _ int) (*blkid.DeviceInfo, error) {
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
			return nil
		})
	patches.ApplyFunc(devicecache.Invalidate, func(_ context.Context) {})
	t.Cleanup(patches.Reset)

	err := ExpandLocalPartitions(ctx, &k8s.Client{}, volumeCR, nodeinfo.NodeInfo{NodeID: "local"}, 2<<30)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if addMemberCalled {
		t.Fatal("AddMember should NOT be called — partition is already a spare member")
	}
	if !replaceCalled {
		t.Fatal("expected ReplaceMember to be called")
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
	// In-place grow fails (no free space) so the loop would otherwise reach ReplaceMember.
	patches.ApplyFunc(goparted.GrowPartition,
		func(_ context.Context, _ string, _ string, _ uint64) error {
			return errNoFreeSpaceForExpansion
		})
	patches.ApplyFunc(findOrStageExpansionSpare,
		func(_ context.Context, _ *meshstorv1.MeshStorVolume, _ nodeinfo.NodeInfo, _ uint64, _ int) (*blkid.DeviceInfo, error) {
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
