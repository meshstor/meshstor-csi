// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume_test

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/samber/lo"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/mdraid"
	"github.com/meshstor/meshstor-csi/internal/nvmeof"
	"github.com/meshstor/meshstor-csi/internal/volume"
	"github.com/meshstor/meshstor-csi/internal/volumeid"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

// testAssembleMDUUID is the array UUID every fixture in this file belongs to.
const testAssembleMDUUID = "test-md-uuid"

// assembleSuperblocks stubs the AssembleMDDevice choke point: an owned,
// never-formatted CR (so the freshness gate stays out of the way), no live MD
// devices, a no-op stop and bump, and one superblock reading per device name.
// Returns the paths handed to mdadm --assemble.
func assembleSuperblocks(t *testing.T, readings map[string]blkid.MDSuperblock) *[]string {
	t.Helper()
	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)

	patches.ApplyFunc(mdraid.ResolveSubsystem, func(_ string, _ string) (string, error) { return "md", nil })
	patches.ApplyFunc(volumeid.GetMDDeviceUUID, func(_ string) string { return testAssembleMDUUID })
	patches.ApplyFunc(volumeid.IsMeshstorMDUUID, func(_ string) bool { return false })
	patches.ApplyFunc(nvmeof.NicePartitionName, func(d blkid.DeviceInfo, _ string) string { return d.Name })
	patches.ApplyFunc(volume.StopMDDevicesForVolume, func(_ context.Context, _ *k8s.Client, _ string, _ string) error { return nil })
	patches.ApplyFunc(devicecache.GetDevices, func(_ context.Context) ([]blkid.DeviceInfo, error) { return nil, nil })
	patches.ApplyFunc(mdraid.CalculateNextDeviceName, func(_ string) string { return "md101" })
	patches.ApplyMethodFunc(&k8s.Client{}, "GetVolume", func(_ context.Context, _ string) (*meshstorv1.MeshStorVolume, error) {
		volumeCR := &meshstorv1.MeshStorVolume{}
		volumeCR.Status.NodeName = "ms-01-03"

		return volumeCR, nil
	})
	patches.ApplyMethodFunc(&k8s.Client{}, "BumpObservedGenerations", func(_ context.Context, _ string, _ string, _ string, _ bool) error {
		return nil
	})
	patches.ApplyMethod(reflect.TypeFor[*blkid.DeviceInfo](), "ExamineMDSuperblock",
		func(device *blkid.DeviceInfo, _ context.Context) (blkid.MDSuperblock, error) {
			return readings[device.Name], nil
		})

	var assembledPaths []string
	patches.ApplyFunc(mdraid.Assemble, func(_ context.Context, _ string, partitionPaths []string, _ bool) error {
		assembledPaths = append(assembledPaths, partitionPaths...)

		return nil
	})

	return &assembledPaths
}

// inSyncMember is the superblock of a complete member: no recovery offset, an
// active role. mdadm --examine prints "Feature Map : 0x0" for it.
func inSyncMember() blkid.MDSuperblock {
	return blkid.MDSuperblock{Events: 42, Role: "Active device 0", RaidDisks: 2, Copies: 2}
}

// incompleteReplacement is the superblock mdadm --examine prints for the
// destination of an interrupted `mdadm --replace`: "Feature Map : 0x12"
// (MD_FEATURE_RECOVERY_OFFSET | MD_FEATURE_REPLACEMENT) and
// "Device Role : Replacement device 0". Verified on a live loop-device array.
func incompleteReplacement() blkid.MDSuperblock {
	return blkid.MDSuperblock{Events: 42, RecoveryOffset: true, Role: "Replacement device 0", RaidDisks: 2, Copies: 2}
}

// TestAssembleMDDevice_SkipsIncompleteReplacementMember is the round-trip
// locality regression (e2e 2c1d-data-persistence-across-nodes-roundtrip).
//
// A --replace is started while the workload host is cordoned, then the workload
// returns to the node whose member is the --replace SOURCE. The re-stage
// assembles, and handing the half-synced destination to `mdadm --assemble`
// makes the kernel resume the replacement ("started with 2 drives and 1
// rebuilding"): the source's want_replacement does not survive a stop, but the
// replacement role lives in the destination's own superblock. The resumed
// replacement then completes and retires the workload host's only local copy.
//
// AddPartitionsToMDDevice already refuses such a member; the assemble path must
// refuse it too. The destination holds only a subset of an in_sync source's
// data, so leaving it out cannot reduce redundancy.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestAssembleMDDevice_SkipsIncompleteReplacementMember(t *testing.T) {
	ctx := context.Background()

	assembledPaths := assembleSuperblocks(t, map[string]blkid.MDSuperblock{
		"nvme0n1p1":   inSyncMember(),          // the workload host's own copy (the --replace source)
		"nvme1c0n1p1": inSyncMember(),          // the surviving remote
		"nvme2c0n1p1": incompleteReplacement(), // the abandoned --replace destination
	})

	localPartitions := []blkid.DeviceInfo{{Name: "nvme0n1p1", MDUUID: testAssembleMDUUID}}
	nonEmptyPartitions := []blkid.DeviceInfo{
		{Name: "nvme1c0n1p1", MDUUID: testAssembleMDUUID},
		{Name: "nvme2c0n1p1", MDUUID: testAssembleMDUUID},
	}

	_, err := volume.AssembleMDDevice(ctx, &k8s.Client{}, "ms-01-03", "vol", "md", "internal", localPartitions, nonEmptyPartitions)
	if err != nil {
		t.Fatalf("AssembleMDDevice() returned error: %v", err)
	}

	if slices.Contains(*assembledPaths, "/dev/nvme2c0n1p1") {
		t.Errorf("incomplete replacement destination was assembled (the kernel resumes the replacement and retires the host's own copy): assembled=%v", *assembledPaths)
	}
	if !slices.Contains(*assembledPaths, "/dev/nvme0n1p1") {
		t.Errorf("the workload host's in_sync local member was not assembled: assembled=%v", *assembledPaths)
	}
	if !slices.Contains(*assembledPaths, "/dev/nvme1c0n1p1") {
		t.Errorf("the in_sync remote member was not assembled: assembled=%v", *assembledPaths)
	}
}

// TestAssembleMDDevice_AssemblesCompletedReplacement guards the other side: a
// replacement that FINISHED has no recovery offset, so it is a normal member
// and must still be assembled. Filtering on the role alone would drop it and
// lose a complete copy.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestAssembleMDDevice_AssemblesCompletedReplacement(t *testing.T) {
	ctx := context.Background()

	completed := blkid.MDSuperblock{Events: 42, RecoveryOffset: false, Role: "Replacement device 0", RaidDisks: 2, Copies: 2}
	assembledPaths := assembleSuperblocks(t, map[string]blkid.MDSuperblock{"nvme2c0n1p1": completed})

	nonEmptyPartitions := []blkid.DeviceInfo{{Name: "nvme2c0n1p1", MDUUID: testAssembleMDUUID}}

	_, err := volume.AssembleMDDevice(ctx, &k8s.Client{}, "ms-01-03", "vol", "md", "internal", nil, nonEmptyPartitions)
	if err != nil {
		t.Fatalf("AssembleMDDevice() returned error: %v", err)
	}

	if !slices.Contains(*assembledPaths, "/dev/nvme2c0n1p1") {
		t.Errorf("a completed replacement was dropped from the assemble: assembled=%v", *assembledPaths)
	}
}

// TestAssembleMDDevice_SkipsSpareRoleMember: a partition carrying this array's
// superblock with the spare role (a failed pin's leftover) holds no data, and
// handed to `mdadm --assemble` the kernel seats it into the lowest free slot of
// any column at start. It is left out and pinned by the add that follows.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestAssembleMDDevice_SkipsSpareRoleMember(t *testing.T) {
	ctx := context.Background()

	assembledPaths := assembleSuperblocks(t, map[string]blkid.MDSuperblock{
		"nvme0n1p1":   inSyncMember(),
		"nvme1c0n1p1": {Events: 42, Role: "spare", RaidDisks: 2, Copies: 2},
	})

	localPartitions := []blkid.DeviceInfo{{Name: "nvme0n1p1", MDUUID: testAssembleMDUUID}}
	nonEmptyPartitions := []blkid.DeviceInfo{{Name: "nvme1c0n1p1", MDUUID: testAssembleMDUUID}}

	_, err := volume.AssembleMDDevice(ctx, &k8s.Client{}, "ms-01-03", "vol", "md", "internal", localPartitions, nonEmptyPartitions)
	if err != nil {
		t.Fatalf("AssembleMDDevice() returned error: %v", err)
	}

	if slices.Contains(*assembledPaths, "/dev/nvme1c0n1p1") {
		t.Errorf("spare-role member was assembled (the kernel seats it column-blind at start): assembled=%v", *assembledPaths)
	}
	if !slices.Contains(*assembledPaths, "/dev/nvme0n1p1") {
		t.Errorf("the in_sync local member was not assembled: assembled=%v", *assembledPaths)
	}
}

// errAPIRefused stands for an API server that refuses the driver's writes.
var errAPIRefused = errors.New("api refused")

// TestAssembleMDDevice_MarksAbsentReplacedPartitionsMissing: the start's bump
// marks Missing every mounted partition the md array does not hold, but not one
// marked for replacement. The start marks that one itself, so a fresh partition
// later seated into its slot vouches for nothing at a later start. A local
// partition is left alone while a local member's identity is unreadable, as it
// may be that member; a failed mark or rescan stops the md array.
//
//nolint:paralleltest,funlen // gomonkey rewrites process-global symbols; one table of start outcomes
func TestAssembleMDDevice_MarksAbsentReplacedPartitionsMissing(t *testing.T) {
	remoteMember := blkid.DeviceInfo{Name: "nvme1c0n1p1", DeviceType: blkid.TypePartition, DeviceTransport: blkid.TransportNVMEoF, PartitionUUID: "uuid-b", Slot: 1}
	heldMarked := blkid.DeviceInfo{Name: "nvme2c0n1p1", DeviceType: blkid.TypePartition, DeviceTransport: blkid.TransportNVMEoF, PartitionUUID: "uuid-a", Slot: 0}
	unreadableLocal := blkid.DeviceInfo{Name: "nvme0n1p1", DeviceType: blkid.TypePartition, Slot: 0}
	tests := []struct {
		name      string
		entries   []meshstorv1.MeshStorVolumePartition
		members   []blkid.DeviceInfo
		markErr   error
		scanErr   error
		wantMarks []string
		wantScans int
		wantErr   bool
	}{
		{
			name: "partitions marked for replacement or being replaced that the md array does not hold are marked Missing, after one rescan",
			entries: []meshstorv1.MeshStorVolumePartition{
				{NodeID: "ms-01-01", PartitionUUID: "uuid-a", State: k8s.StateWantReplacement},
				{NodeID: "ms-01-02", PartitionUUID: "uuid-b", State: k8s.StateSynced},
				{NodeID: "ms-01-04", PartitionUUID: "uuid-c", State: k8s.StateReplacing},
			},
			members:   []blkid.DeviceInfo{remoteMember},
			wantMarks: []string{"uuid-a", "uuid-c"},
			wantScans: 1,
		},
		{
			name: "a partition marked for replacement that the md array holds keeps its mark",
			entries: []meshstorv1.MeshStorVolumePartition{
				{NodeID: "ms-01-01", PartitionUUID: "uuid-a", State: k8s.StateWantReplacement},
				{NodeID: "ms-01-02", PartitionUUID: "uuid-b", State: k8s.StateSynced},
			},
			members:   []blkid.DeviceInfo{heldMarked, remoteMember},
			wantScans: 1,
		},
		{
			name: "a start with no partition marked for replacement does not rescan",
			entries: []meshstorv1.MeshStorVolumePartition{
				{NodeID: "ms-01-02", PartitionUUID: "uuid-b", State: k8s.StateSynced},
				{NodeID: "ms-01-01", PartitionUUID: "uuid-a", State: k8s.StateMissing},
			},
			members: []blkid.DeviceInfo{remoteMember},
		},
		{
			name: "a local partition being replaced keeps its mark while a local member's identity is unreadable",
			entries: []meshstorv1.MeshStorVolumePartition{
				{NodeID: "ms-01-03", PartitionUUID: "uuid-x", State: k8s.StateReplacing, Slot: lo.ToPtr(0)},
				{NodeID: "ms-01-03", PartitionUUID: "uuid-y", State: k8s.StateSyncing, Slot: lo.ToPtr(0)},
				{NodeID: "ms-01-02", PartitionUUID: "uuid-b", State: k8s.StateSynced, Slot: lo.ToPtr(1)},
			},
			members:   []blkid.DeviceInfo{unreadableLocal, remoteMember},
			wantScans: 1,
		},
		{
			name: "a remote partition marked for replacement is marked Missing while a local member's identity is unreadable",
			entries: []meshstorv1.MeshStorVolumePartition{
				{NodeID: "ms-01-01", PartitionUUID: "uuid-a", State: k8s.StateWantReplacement, Slot: lo.ToPtr(0)},
				{NodeID: "ms-01-02", PartitionUUID: "uuid-b", State: k8s.StateSynced, Slot: lo.ToPtr(1)},
			},
			members:   []blkid.DeviceInfo{unreadableLocal, remoteMember},
			wantMarks: []string{"uuid-a"},
			wantScans: 1,
		},
		{
			name: "a failed mark stops the md array",
			entries: []meshstorv1.MeshStorVolumePartition{
				{NodeID: "ms-01-01", PartitionUUID: "uuid-a", State: k8s.StateWantReplacement},
			},
			members:   []blkid.DeviceInfo{remoteMember},
			markErr:   errAPIRefused,
			wantMarks: []string{"uuid-a"},
			wantScans: 1,
			wantErr:   true,
		},
		{
			name: "a failed rescan stops the md array",
			entries: []meshstorv1.MeshStorVolumePartition{
				{NodeID: "ms-01-01", PartitionUUID: "uuid-a", State: k8s.StateWantReplacement},
			},
			members:   []blkid.DeviceInfo{remoteMember},
			scanErr:   errAPIRefused,
			wantScans: 1,
			wantErr:   true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assembleSuperblocks(t, map[string]blkid.MDSuperblock{"nvme1c0n1p1": inSyncMember()})
			patches := gomonkey.NewPatches()
			t.Cleanup(patches.Reset)
			patches.ApplyMethodFunc(&k8s.Client{}, "GetVolume", func(_ context.Context, _ string) (*meshstorv1.MeshStorVolume, error) {
				volumeCR := &meshstorv1.MeshStorVolume{}
				volumeCR.Status.NodeName = "ms-01-03"
				volumeCR.Status.Partitions = slices.Clone(tt.entries)

				return volumeCR, nil
			})
			mdDevice := blkid.DeviceInfo{Name: "md101", MDMembers: map[string]string{}}
			for _, member := range tt.members {
				mdDevice.MDMembers[member.Name] = "in_sync"
			}
			scans := 0
			patches.ApplyFunc(devicecache.Invalidate, func(_ context.Context) { scans++ })
			patches.ApplyFunc(devicecache.GetDevices, func(_ context.Context) ([]blkid.DeviceInfo, error) {
				if scans > 0 && tt.scanErr != nil {
					return nil, tt.scanErr
				}

				return append(slices.Clone(tt.members), mdDevice), nil
			})
			var marks []string
			patches.ApplyMethodFunc(&k8s.Client{}, "RequestVolumePartitionStateUpdate", func(_ context.Context, _ *meshstorv1.MeshStorVolume, uuid string, state string) error {
				if state == k8s.StateMissing {
					marks = append(marks, uuid)
				}

				return tt.markErr
			})
			stopped := false
			patches.ApplyFunc(mdraid.Stop, func(_ context.Context, _ string) error { stopped = true; return nil })

			_, err := volume.AssembleMDDevice(context.Background(), &k8s.Client{}, "ms-01-03", "vol", "md", "internal",
				nil, []blkid.DeviceInfo{{Name: "nvme1c0n1p1", MDUUID: testAssembleMDUUID}})
			if (err != nil) != tt.wantErr || stopped != tt.wantErr {
				t.Fatalf("err = %v, stopped = %t, want error and stop = %t", err, stopped, tt.wantErr)
			}
			if !slices.Equal(marks, tt.wantMarks) {
				t.Errorf("marked Missing %v, want %v", marks, tt.wantMarks)
			}
			if scans != tt.wantScans {
				t.Errorf("rescanned %d times, want %d", scans, tt.wantScans)
			}
		})
	}
}

// md with a bad-block log fails single blocks of a member and still calls it
// in sync, so the driver's partitions carry none. One that does, handed to
// mdadm, fails the assembly, named, before mdadm runs.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestAssembleMDDevice_BadBlockLogFailsTheAssembly(t *testing.T) {
	withLog := inSyncMember()
	withLog.Role, withLog.BadBlockLog = "Active device 1", true
	assembledPaths := assembleSuperblocks(t, map[string]blkid.MDSuperblock{"nvme0n1p1": inSyncMember(), "nvme1c0n1p1": withLog})

	localPartitions := []blkid.DeviceInfo{{Name: "nvme0n1p1", MDUUID: testAssembleMDUUID}}
	nonEmptyPartitions := []blkid.DeviceInfo{{Name: "nvme1c0n1p1", MDUUID: testAssembleMDUUID}}
	_, err := volume.AssembleMDDevice(context.Background(), &k8s.Client{}, "ms-01-03", "vol", "md", "internal", localPartitions, nonEmptyPartitions)
	if !errors.Is(err, volume.ErrBadBlockLog) || !strings.Contains(err.Error(), "nvme1c0n1p1") {
		t.Errorf("AssembleMDDevice() error = %v, want ErrBadBlockLog naming nvme1c0n1p1", err)
	}
	if len(*assembledPaths) != 0 {
		t.Errorf("mdadm --assemble was handed %v, want no call", *assembledPaths)
	}
}

// Only a partition that goes to mdadm is checked for a log: a spare-role one
// and the destination of an interrupted replacement carry a log and the
// assembly goes on without them.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestAssembleMDDevice_LeftOutPartitionWithALogDoesNotFail(t *testing.T) {
	spareWithLog := blkid.MDSuperblock{Events: 42, Role: "spare", RaidDisks: 2, Copies: 2, BadBlockLog: true}
	replacementWithLog := incompleteReplacement()
	replacementWithLog.BadBlockLog = true
	assembledPaths := assembleSuperblocks(t, map[string]blkid.MDSuperblock{
		"nvme0n1p1": inSyncMember(), "nvme1c0n1p1": spareWithLog, "nvme2c0n1p1": replacementWithLog,
	})

	localPartitions := []blkid.DeviceInfo{{Name: "nvme0n1p1", MDUUID: testAssembleMDUUID}}
	nonEmptyPartitions := []blkid.DeviceInfo{{Name: "nvme1c0n1p1", MDUUID: testAssembleMDUUID}, {Name: "nvme2c0n1p1", MDUUID: testAssembleMDUUID}}
	_, err := volume.AssembleMDDevice(context.Background(), &k8s.Client{}, "ms-01-03", "vol", "md", "internal", localPartitions, nonEmptyPartitions)
	if err != nil {
		t.Fatalf("AssembleMDDevice() returned error: %v", err)
	}
	if !slices.Equal(*assembledPaths, []string{"/dev/nvme0n1p1"}) {
		t.Errorf("mdadm --assemble was handed %v, want only /dev/nvme0n1p1", *assembledPaths)
	}
}
