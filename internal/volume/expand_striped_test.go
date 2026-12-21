// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume //nolint:testpackage // it tests internal functions

import (
	"context"
	"errors"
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

const (
	stripedColumn1UUID   = "77777701-aaaa-44a4-9b2a-07d927c803a7"
	stripedColumn2UUID   = "77777702-aaaa-44a4-9b2a-07d927c803a7"
	stripedSpareUUID     = "77777702-bbbb-44a4-9b2a-07d927c803a7"
	stripedColumn1Drive  = "nvme0n1"
	stripedColumn2Drive  = "nvme1n1"
	stripedFreeDrive     = "nvme2n1"
	stripedColumn1Member = stripedColumn1Drive + "p1"
	stripedColumn2Member = stripedColumn2Drive + "p1"
	stripedSpare         = stripedFreeDrive + "p1"
	stripedImport        = "nvme9n1"
)

// TestExpandLocalPartitions_StripedSingleCopyPinsIntoTheMembersColumn: a
// replicaCount 1, stripeWidth 2 array holds slots 0-1 (column 1) and 2-3
// (column 2), one of each empty. Column 1 has grown in place already, so the
// lowest free slot of the array is column 1's: the bigger partition of column
// 2 must be pinned to slot 3, or md would rebuild it from column 1's data. A
// column with no free slot (a relocation holds it) takes no partition: md
// would keep it as an idle spare and seat it in any column later.
func TestExpandLocalPartitions_StripedSingleCopyPinsIntoTheMembersColumn(t *testing.T) { //nolint:paralleltest,funlen // gomonkey
	tests := []struct {
		name      string
		slots     map[string]int
		wantSlots []int
	}{
		{name: "free slot in the column", slots: map[string]int{stripedColumn1Member: 0, stripedColumn2Member: 2}, wantSlots: []int{3}},
		{name: "member in the column's second slot", slots: map[string]int{stripedColumn1Member: 0, stripedColumn2Member: 3}, wantSlots: []int{2}},
		{name: "column full", slots: map[string]int{stripedColumn1Member: 0, stripedColumn2Member: 2, stripedImport: 3}, wantSlots: nil},
	}
	for _, tt := range tests { //nolint:paralleltest // gomonkey patches package-level funcs
		t.Run(tt.name, func(t *testing.T) {
			volumeCR := &meshstorv1.MeshStorVolume{}
			volumeCR.Name = "pvc-striped-single-copy"
			volumeCR.Spec.ReplicaCount = 1
			volumeCR.Spec.StripeWidth = 2

			column1 := blkid.DeviceInfo{Name: stripedColumn1Member, ParentName: stripedColumn1Drive, PartitionUUID: stripedColumn1UUID, Size: 2 << 30, Column: 1}
			column2 := blkid.DeviceInfo{Name: stripedColumn2Member, ParentName: stripedColumn2Drive, PartitionUUID: stripedColumn2UUID, Size: 1 << 30, Column: 2}
			members := make(map[string]string, len(tt.slots))
			for name := range tt.slots {
				members[name] = mdraid.MemberStateInSync
			}

			var gotSlots []int
			patches := gomonkey.NewPatches()
			t.Cleanup(patches.Reset)
			patches.ApplyFunc(volumeid.FindPartitionsByVolumeID, func(_ context.Context, _ string) ([]blkid.DeviceInfo, error) {
				return []blkid.DeviceInfo{column1, column2}, nil
			})
			patches.ApplyFunc(FindMDDeviceByVolumeID, func(_ context.Context, _ string) (*blkid.DeviceInfo, error) {
				return &blkid.DeviceInfo{Name: "md0", MDRaidDisks: 4, MDCopies: 2, MDMembers: members, MDMemberSlots: tt.slots}, nil
			})
			patches.ApplyFunc(deviceInfoByName, func(_ context.Context) (map[string]blkid.DeviceInfo, error) {
				return map[string]blkid.DeviceInfo{
					stripedColumn1Member: column1,
					stripedColumn2Member: column2,
					stripedImport:        {Name: stripedImport, Column: 2},
				}, nil
			})
			patches.ApplyFunc(goparted.GrowPartition, func(_ context.Context, _ string, _ string, _ uint64) error {
				return errNoFreeSpaceForExpansion
			})
			patches.ApplyFunc(findOrStageExpansionSpare,
				func(_ context.Context, _ SplitBrainClient, _ *meshstorv1.MeshStorVolume, _ nodeinfo.NodeInfo, _ uint64, _ int) (*blkid.DeviceInfo, error) {
					return &blkid.DeviceInfo{Name: stripedSpare, PartitionUUID: stripedSpareUUID, Size: 2 << 30}, nil
				})
			patches.ApplyFunc((*k8s.Client).UpdateVolumeLocalPartition,
				func(_ *k8s.Client, _ context.Context, volumeCR *meshstorv1.MeshStorVolume, _ string, _ string, _ string, _ int64) (*meshstorv1.MeshStorVolume, error) {
					return volumeCR, nil
				})
			patches.ApplyFunc(mdraid.AddMember, func(_ context.Context, _ string, _ string, _ bool, slot int) error {
				gotSlots = append(gotSlots, slot)

				return nil
			})
			patches.ApplyFunc(mdraid.WaitForMember, func(_ context.Context, _ string, _ string) error { return nil })
			patches.ApplyFunc(devicecache.Invalidate, func(_ context.Context) {})

			err := ExpandLocalPartitions(context.Background(), &k8s.Client{}, volumeCR, nodeinfo.NodeInfo{NodeID: "local"}, 2<<30)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(gotSlots) != len(tt.wantSlots) || (len(gotSlots) == 1 && gotSlots[0] != tt.wantSlots[0]) {
				t.Fatalf("the bigger partition of column 2 was added to slots %v, want %v", gotSlots, tt.wantSlots)
			}
		})
	}
}

// TestCreateExpansionPartition_KeepsOneColumnPerDrive: the bigger partition of
// column 1 goes to column 1's own drive or to a drive without a partition of
// the volume, never to column 2's drive, whose loss would then take both
// columns. With nothing else to choose from the resize fails closed.
func TestCreateExpansionPartition_KeepsOneColumnPerDrive(t *testing.T) { //nolint:paralleltest // gomonkey
	tests := []struct {
		name       string
		withRoom   []string // drives with room for the new partition, the most free space first
		wantDrives []string
	}{
		{name: "own drive preferred", withRoom: []string{stripedColumn2Drive, stripedFreeDrive, stripedColumn1Drive}, wantDrives: []string{stripedColumn1Drive}},
		{name: "own drive full", withRoom: []string{stripedColumn2Drive, stripedFreeDrive}, wantDrives: []string{stripedFreeDrive}},
		{name: "only the other column's drive has room", withRoom: []string{stripedColumn2Drive}, wantDrives: nil},
	}
	for _, tt := range tests { //nolint:paralleltest // gomonkey patches package-level funcs
		t.Run(tt.name, func(t *testing.T) {
			volumeCR := &meshstorv1.MeshStorVolume{}
			volumeCR.Name = quarantineVolume
			volumeCR.Spec.StripeWidth = 2
			localNode := nodeinfo.NodeInfo{NodeID: "local"}
			for _, drive := range tt.withRoom {
				localNode.PreSelectedDevices = append(localNode.PreSelectedDevices, meshstorv1.MeshStorNodeDevice{Spec: meshstorv1.MeshStorNodeDeviceSpec{Device: drive}})
			}
			existing := []blkid.DeviceInfo{
				{Name: stripedColumn1Member, ParentName: stripedColumn1Drive, PartitionUUID: stripedColumn1UUID, Size: 1 << 30},
				{Name: stripedColumn2Member, ParentName: stripedColumn2Drive, PartitionUUID: stripedColumn2UUID, Size: 1 << 30},
			}

			var gotDrives []string
			patches := gomonkey.ApplyFunc(goparted.CreatePartition,
				func(_ context.Context, deviceName string, partitionUUID string, _ string, sizeBytes uint64) (*blkid.DeviceInfo, error) {
					gotDrives = append(gotDrives, deviceName)

					return &blkid.DeviceInfo{Name: deviceName + "p2", ParentName: deviceName, PartitionUUID: partitionUUID, Size: sizeBytes}, nil
				})
			t.Cleanup(patches.Reset)

			_, err := createExpansionPartition(context.Background(), volumeCR, localNode, existing, 2<<30, 1)
			if len(tt.wantDrives) == 0 {
				if !errors.Is(err, errNoFreeSpaceForExpansion) || len(gotDrives) != 0 {
					t.Fatalf("carved on %v, error = %v; want no partition and %v", gotDrives, err, errNoFreeSpaceForExpansion)
				}

				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(gotDrives) != 1 || gotDrives[0] != tt.wantDrives[0] {
				t.Fatalf("carved on %v, want %v", gotDrives, tt.wantDrives)
			}
		})
	}
}
