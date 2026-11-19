// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume_test

import (
	"context"
	"reflect"
	"slices"
	"testing"

	"github.com/agiledragon/gomonkey/v2"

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
	patches.ApplyFunc(mdraid.Assemble, func(_ context.Context, _ string, partitionPaths []string) error {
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
