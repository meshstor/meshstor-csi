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

func TestAllPartitionsExpanded(t *testing.T) { //nolint:funlen // table-driven test with many cases
	t.Parallel()

	tests := []struct {
		name       string
		volumeCR   *meshstorv1.MeshStorVolume
		wantResult bool
	}{
		{
			name: "all_partitions_at_target_size",
			volumeCR: &meshstorv1.MeshStorVolume{
				Spec: meshstorv1.MeshStorVolumeSpec{
					CapacityBytes:  2 << 30,
					NumberOfCopies: 2,
					DrivesPerCopy:  1,
				},
				Status: meshstorv1.MeshStorVolumeStatus{
					Partitions: []meshstorv1.MeshStorVolumePartition{
						{State: k8s.StateSynced, SizeBytes: 2 << 30},
						{State: k8s.StateSynced, SizeBytes: 2 << 30},
					},
				},
			},
			wantResult: true,
		},
		{
			name: "one_partition_undersized",
			volumeCR: &meshstorv1.MeshStorVolume{
				Spec: meshstorv1.MeshStorVolumeSpec{
					CapacityBytes:  2 << 30,
					NumberOfCopies: 2,
					DrivesPerCopy:  1,
				},
				Status: meshstorv1.MeshStorVolumeStatus{
					Partitions: []meshstorv1.MeshStorVolumePartition{
						{State: k8s.StateSynced, SizeBytes: 2 << 30},
						{State: k8s.StateSynced, SizeBytes: 1 << 30},
					},
				},
			},
			wantResult: false,
		},
		{
			name: "replacing_partitions_excluded",
			volumeCR: &meshstorv1.MeshStorVolume{
				Spec: meshstorv1.MeshStorVolumeSpec{
					CapacityBytes:  2 << 30,
					NumberOfCopies: 2,
					DrivesPerCopy:  1,
				},
				Status: meshstorv1.MeshStorVolumeStatus{
					Partitions: []meshstorv1.MeshStorVolumePartition{
						{State: k8s.StateSynced, SizeBytes: 2 << 30},
						{State: k8s.StateReplacing, SizeBytes: 2 << 30},
						{State: k8s.StateSynced, SizeBytes: 2 << 30},
					},
				},
			},
			wantResult: true,
		},
		{
			name: "drives_per_copy_2",
			volumeCR: &meshstorv1.MeshStorVolume{
				Spec: meshstorv1.MeshStorVolumeSpec{
					CapacityBytes:  4 << 30,
					NumberOfCopies: 2,
					DrivesPerCopy:  2,
				},
				Status: meshstorv1.MeshStorVolumeStatus{
					Partitions: []meshstorv1.MeshStorVolumePartition{
						{State: k8s.StateSynced, SizeBytes: 2 << 30},
						{State: k8s.StateSynced, SizeBytes: 2 << 30},
						{State: k8s.StateSynced, SizeBytes: 2 << 30},
						{State: k8s.StateSynced, SizeBytes: 2 << 30},
					},
				},
			},
			wantResult: true,
		},
		{
			name: "deleting_partitions_excluded",
			volumeCR: &meshstorv1.MeshStorVolume{
				Spec: meshstorv1.MeshStorVolumeSpec{
					CapacityBytes:  2 << 30,
					NumberOfCopies: 2,
					DrivesPerCopy:  1,
				},
				Status: meshstorv1.MeshStorVolumeStatus{
					Partitions: []meshstorv1.MeshStorVolumePartition{
						{State: k8s.StateSynced, SizeBytes: 2 << 30},
						{State: k8s.StateDeleting, SizeBytes: 2 << 30},
					},
				},
			},
			wantResult: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := AllPartitionsExpanded(tt.volumeCR)
			if got != tt.wantResult {
				t.Fatalf("AllPartitionsExpanded() = %v, want %v", got, tt.wantResult)
			}
		})
	}
}

func TestAllMDMembersExpanded(t *testing.T) { //nolint:paralleltest,funlen // gomonkey
	ctx := context.Background()

	tests := []struct {
		name          string
		numberCopies  int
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
			numberCopies: 2, drivesPer: 1,
			mdDevice:   &blkid.DeviceInfo{Name: "md0", MDMembers: map[string]string{}},
			devices:    []blkid.DeviceInfo{},
			targetSize: 2 << 30,
			wantReady:  false,
		},
		{
			name:         "all_in_sync_at_target",
			numberCopies: 2, drivesPer: 1,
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
			numberCopies: 2, drivesPer: 1,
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
			numberCopies: 2, drivesPer: 1,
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
			numberCopies: 2, drivesPer: 1,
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
			numberCopies: 2, drivesPer: 1,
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
			wantReady:  true,
		},
		{
			name:         "find_md_device_error",
			numberCopies: 2, drivesPer: 1,
			findMDErr:  ErrGetMDUUIDFailed,
			targetSize: 2 << 30,
			wantErr:    true,
		},
	}

	for _, tt := range tests {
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
					NumberOfCopies: tt.numberCopies,
					DrivesPerCopy:  tt.drivesPer,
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

func TestCountResizedPartitions(t *testing.T) {
	t.Parallel()

	partitions := []blkid.DeviceInfo{
		{Name: "nvme0n1p1", Size: 2 << 30},
		{Name: "nvme0n1p2", Size: 1 << 30},
		{Name: "nvme1n1p1", Size: 2 << 30},
	}

	count := countResizedPartitions(partitions, 2<<30)
	if count != 2 {
		t.Fatalf("countResizedPartitions() = %d, want 2", count)
	}

	count = countResizedPartitions(partitions, 3<<30)
	if count != 0 {
		t.Fatalf("countResizedPartitions() = %d, want 0", count)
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

func TestFilterReplacementCandidates(t *testing.T) {
	t.Parallel()

	allPartitions := []blkid.DeviceInfo{
		{Name: "nvme0n1p1", Size: 2 << 30},
		{Name: "nvme1n1p1", Size: 1 << 30},
		{Name: "nvme2n1p1", Size: 2 << 30},
		{Name: "nvme3n1p1", Size: 2 << 30},
		{Name: "nvme4n1p1", Size: 2 << 30},
	}
	mdDevice := &blkid.DeviceInfo{
		MDMembers: map[string]string{
			"nvme0n1p1": "in_sync",
			"nvme3n1p1": "spare",             // added on prior call, replacement not initiated
			"nvme4n1p1": "spare,replacement", // active replacement — should be excluded
		},
	}

	candidates := filterReplacementCandidates(allPartitions, mdDevice, 2<<30)
	if len(candidates) != 2 {
		t.Fatalf("filterReplacementCandidates() returned %d, want 2", len(candidates))
	}
	if candidates[0].Name != "nvme2n1p1" {
		t.Fatalf("expected nvme2n1p1, got %s", candidates[0].Name)
	}
	if candidates[1].Name != "nvme3n1p1" {
		t.Fatalf("expected nvme3n1p1, got %s", candidates[1].Name)
	}
}

func TestExpandLocalPartitions_SkipsWhenAlreadyExpanded(t *testing.T) { //nolint:paralleltest // gomonkey
	ctx := context.Background()

	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Name = "pvc-already-expanded"
	volumeCR.Spec.DrivesPerCopy = 1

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
	volumeCR.Spec.DrivesPerCopy = 1

	growCalled := false
	patches := gomonkey.NewPatches()
	patches.ApplyFunc(volumeid.FindPartitionsByVolumeID,
		func(_ context.Context, _ string) ([]blkid.DeviceInfo, error) {
			size := uint64(1 << 30)
			if growCalled {
				size = 2 << 30
			}

			return []blkid.DeviceInfo{
				{Name: "nvme0n1p1", ParentName: "nvme0n1", PartitionUUID: "uuid-1", Size: size},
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
	volumeCR.Spec.DrivesPerCopy = 1

	replaceCalled := false
	addMemberCalled := false
	findCallCount := 0
	findMDCallCount := 0
	patches := gomonkey.NewPatches()
	patches.ApplyFunc(volumeid.FindPartitionsByVolumeID,
		func(_ context.Context, _ string) ([]blkid.DeviceInfo, error) {
			findCallCount++
			partitions := []blkid.DeviceInfo{
				{Name: "nvme0n1p1", ParentName: "nvme0n1", PartitionUUID: "uuid-old", Size: 1 << 30},
			}
			// After step 2 creates the replacement, include it in subsequent reads
			if findCallCount > 2 {
				partitions = append(partitions, blkid.DeviceInfo{
					Name: "nvme1n1p1", ParentName: "nvme1n1", PartitionUUID: "uuid-new", Size: 2 << 30,
				})
			}

			return partitions, nil
		})
	patches.ApplyFunc(FindMDDeviceByVolumeID,
		func(_ context.Context, _ string) (*blkid.DeviceInfo, error) {
			findMDCallCount++

			return &blkid.DeviceInfo{
				Name:      "md0",
				MDMembers: map[string]string{"nvme0n1p1": "in_sync"},
			}, nil
		})
	patches.ApplyFunc(goparted.GrowPartition,
		func(_ context.Context, _ string, _ string, _ uint64) error {
			return errNoFreeSpaceForExpansion // in-place grow fails
		})
	patches.ApplyFunc(findOrCreateExpansionPartition,
		func(_ context.Context, _ *meshstorv1.MeshStorVolume, _ nodeinfo.NodeInfo, _ uint64) (*blkid.DeviceInfo, error) {
			return &blkid.DeviceInfo{Name: "nvme1n1p1", PartitionUUID: "uuid-new", Size: 2 << 30}, nil
		})
	patches.ApplyFunc((*k8s.Client).UpdateVolumeLocalPartition,
		func(_ *k8s.Client, _ context.Context, volumeCR *meshstorv1.MeshStorVolume, _ string, _ string, _ string, _ int64) (*meshstorv1.MeshStorVolume, error) {
			return volumeCR, nil
		})
	patches.ApplyFunc(mdraid.AddMember, func(_ context.Context, _ string, _ string, _ bool) error {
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
	if findMDCallCount != 2 {
		t.Fatalf("FindMDDeviceByVolumeID called %d times, want 2", findMDCallCount)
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
	volumeCR.Spec.DrivesPerCopy = 1

	addMemberCalled := false
	replaceCalled := false
	patches := gomonkey.NewPatches()
	// Disk shows both old undersized member and new resized partition.
	patches.ApplyFunc(volumeid.FindPartitionsByVolumeID,
		func(_ context.Context, _ string) ([]blkid.DeviceInfo, error) {
			return []blkid.DeviceInfo{
				{Name: "nvme0n1p1", ParentName: "nvme0n1", PartitionUUID: "uuid-old", Size: 1 << 30},
				{Name: "nvme1n1p1", ParentName: "nvme1n1", PartitionUUID: "uuid-new", Size: 2 << 30},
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
	patches.ApplyFunc(findOrCreateExpansionPartition,
		func(_ context.Context, _ *meshstorv1.MeshStorVolume, _ nodeinfo.NodeInfo, _ uint64) (*blkid.DeviceInfo, error) {
			return &blkid.DeviceInfo{Name: "nvme1n1p1", PartitionUUID: "uuid-new", Size: 2 << 30}, nil
		})
	patches.ApplyFunc((*k8s.Client).UpdateVolumeLocalPartition,
		func(_ *k8s.Client, _ context.Context, volumeCR *meshstorv1.MeshStorVolume, _ string, _ string, _ string, _ int64) (*meshstorv1.MeshStorVolume, error) {
			return volumeCR, nil
		})
	patches.ApplyFunc(mdraid.AddMember, func(_ context.Context, _ string, _ string, _ bool) error {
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
