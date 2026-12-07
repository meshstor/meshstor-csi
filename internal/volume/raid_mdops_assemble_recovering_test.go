// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume_test

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"testing"

	"github.com/agiledragon/gomonkey/v2"

	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/volume"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

// First rebuild and cut catch-up, as `mdadm --examine` prints the feature map
// of a partition md was still copying into when its md array went down.
const (
	featureFirstRebuild = 0x3
	featureCutCatchUp   = 0x83
)

// member is the superblock of a partition in the given slot of a raid1
// (raidDisks 2) or two-column raid10 (raidDisks 4) md array with two copies.
func member(slot string, events int, raidDisks int) blkid.MDSuperblock {
	return blkid.MDSuperblock{Events: events, Role: "Active device " + slot, RaidDisks: raidDisks, Copies: 2}
}

// rebuilding is member with a recovery offset: md had not finished its copy.
func rebuilding(slot string, events int, raidDisks int, featureMap uint64) blkid.MDSuperblock {
	superblock := member(slot, events, raidDisks)
	superblock.RecoveryOffset = true
	superblock.FeatureMap = featureMap

	return superblock
}

// A raid10 resync takes the first partition of a mirror column that reads as
// its source, with no in-sync test: started after an unclean stop with a
// partition still being rebuilt in the lower slot, md copies it over the
// column's only complete partition and reports the column in sync. raid1
// resumes the rebuild at its old offset and never levels a write that was in
// flight at the crash. So the assembly hands mdadm no partition with a recovery
// offset, in either slot, at either level, after either kind of rebuild.
//
//nolint:funlen,paralleltest // a table of superblocks; gomonkey rewrites process-global symbols
func TestAssembleMDDevice_LeavesOutAPartitionStillBeingRebuilt(t *testing.T) {
	cases := []struct {
		name      string
		readings  map[string]blkid.MDSuperblock
		wantPaths []string
	}{
		{
			name: "raid10, first rebuild in the lower slot",
			readings: map[string]blkid.MDSuperblock{
				"nvme0n1p1": rebuilding("0", 42, 4, featureFirstRebuild), "nvme1c0n1p1": member("1", 42, 4),
				"nvme0n1p2": member("2", 42, 4), "nvme1c0n1p2": member("3", 42, 4),
			},
			wantPaths: []string{"/dev/nvme0n1p2", "/dev/nvme1c0n1p1", "/dev/nvme1c0n1p2"},
		},
		{
			name: "raid10, cut catch-up in the lower slot",
			readings: map[string]blkid.MDSuperblock{
				"nvme0n1p1": rebuilding("0", 42, 4, featureCutCatchUp), "nvme1c0n1p1": member("1", 42, 4),
				"nvme0n1p2": member("2", 42, 4), "nvme1c0n1p2": member("3", 42, 4),
			},
			wantPaths: []string{"/dev/nvme0n1p2", "/dev/nvme1c0n1p1", "/dev/nvme1c0n1p2"},
		},
		{
			name: "raid10, first rebuild in the upper slot",
			readings: map[string]blkid.MDSuperblock{
				"nvme0n1p1": member("0", 42, 4), "nvme1c0n1p1": member("1", 42, 4),
				"nvme0n1p2": member("2", 42, 4), "nvme1c0n1p2": rebuilding("3", 42, 4, featureFirstRebuild),
			},
			wantPaths: []string{"/dev/nvme0n1p1", "/dev/nvme0n1p2", "/dev/nvme1c0n1p1"},
		},
		{
			name: "raid1, first rebuild in the lower slot",
			readings: map[string]blkid.MDSuperblock{
				"nvme0n1p1": rebuilding("0", 42, 2, featureFirstRebuild), "nvme1c0n1p1": member("1", 42, 2),
			},
			wantPaths: []string{"/dev/nvme1c0n1p1"},
		},
		{
			name: "raid1, cut catch-up in the upper slot",
			readings: map[string]blkid.MDSuperblock{
				"nvme0n1p1": member("0", 42, 2), "nvme1c0n1p1": rebuilding("1", 42, 2, featureCutCatchUp),
			},
			wantPaths: []string{"/dev/nvme0n1p1"},
		},
		{
			// A crash between two superblock writes leaves members one event apart.
			name: "raid1, the partition being rebuilt is one event ahead",
			readings: map[string]blkid.MDSuperblock{
				"nvme0n1p1": rebuilding("0", 43, 2, featureFirstRebuild), "nvme1c0n1p1": member("1", 42, 2),
			},
			wantPaths: []string{"/dev/nvme1c0n1p1"},
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			assembledPaths := assembleSuperblocks(t, testCase.readings)
			var localPartitions, nonEmptyPartitions []blkid.DeviceInfo
			for _, name := range []string{"nvme0n1p1", "nvme0n1p2"} {
				_, present := testCase.readings[name]
				if present {
					localPartitions = append(localPartitions, blkid.DeviceInfo{Name: name, MDUUID: testAssembleMDUUID})
				}
			}
			for _, name := range []string{"nvme1c0n1p1", "nvme1c0n1p2"} {
				_, present := testCase.readings[name]
				if present {
					nonEmptyPartitions = append(nonEmptyPartitions, blkid.DeviceInfo{Name: name, MDUUID: testAssembleMDUUID})
				}
			}

			_, err := volume.AssembleMDDevice(context.Background(), &k8s.Client{}, "ms-01-03", "vol", "md", "internal", localPartitions, nonEmptyPartitions)
			if err != nil {
				t.Fatalf("AssembleMDDevice() returned error: %v", err)
			}
			if !slices.Equal(*assembledPaths, testCase.wantPaths) {
				t.Errorf("mdadm --assemble was handed %v, want only the complete partitions %v", *assembledPaths, testCase.wantPaths)
			}
		})
	}
}

// A partition still being rebuilt is the only one of its md array at hand: it
// holds no complete copy, so nothing is assembled from it.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestAssembleMDDevice_StartsNothingFromOnlyAPartitionStillBeingRebuilt(t *testing.T) {
	assembledPaths := assembleSuperblocks(t, map[string]blkid.MDSuperblock{"nvme0n1p1": rebuilding("0", 42, 2, featureFirstRebuild)})

	localPartitions := []blkid.DeviceInfo{{Name: "nvme0n1p1", MDUUID: testAssembleMDUUID}}
	_, err := volume.AssembleMDDevice(context.Background(), &k8s.Client{}, "ms-01-03", "vol", "md", "internal", localPartitions, nil)
	if err == nil {
		t.Error("AssembleMDDevice() returned no error with no complete partition at hand")
	}
	if len(*assembledPaths) != 0 {
		t.Errorf("mdadm --assemble was handed %v, want no call", *assembledPaths)
	}
}

// mdadm starts no member two or more events behind the newest one it is
// handed. Next to the partition being rebuilt, a complete partition that far
// behind was refused, and the md array stayed down; left alone it would start
// and could serve a stale copy. The left-out partition's events counter keeps
// that vote: the assembly is refused.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestAssembleMDDevice_RefusesWhenTheLeftOutPartitionIsTwoEventsAhead(t *testing.T) {
	assembledPaths := assembleSuperblocks(t, map[string]blkid.MDSuperblock{
		"nvme0n1p1":   rebuilding("0", 44, 2, featureFirstRebuild),
		"nvme1c0n1p1": member("1", 42, 2),
	})

	localPartitions := []blkid.DeviceInfo{{Name: "nvme0n1p1", MDUUID: testAssembleMDUUID}}
	nonEmptyPartitions := []blkid.DeviceInfo{{Name: "nvme1c0n1p1", MDUUID: testAssembleMDUUID}}
	_, err := volume.AssembleMDDevice(context.Background(), &k8s.Client{}, "ms-01-03", "vol", "md", "internal", localPartitions, nonEmptyPartitions)
	if !errors.Is(err, volume.ErrFreshnessFenced) {
		t.Errorf("AssembleMDDevice() error = %v, want ErrFreshnessFenced", err)
	}
	if len(*assembledPaths) != 0 {
		t.Errorf("mdadm --assemble was handed %v, want no call: the complete partition is two events behind the one left out", *assembledPaths)
	}
}

// The caller's scan memoizes each superblock before the assembly stops a
// leftover md array of the volume, and that md array may have started a
// catch-up since: the memo calls the partition complete, the media carries a
// recovery offset. The assembly judges a reading taken after the stop.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestAssembleMDDevice_JudgesASuperblockReadAfterTheStop(t *testing.T) {
	memo := map[string]blkid.MDSuperblock{"nvme0n1p1": member("0", 42, 2), "nvme1c0n1p1": member("1", 42, 2)}
	assembledPaths := assembleSuperblocks(t, memo) // ExamineMDSuperblock answers from the memo
	media := map[string]blkid.MDSuperblock{}       // what a fresh read finds; filled by the stop
	patches := gomonkey.ApplyFunc(volume.StopMDDevicesForVolume, func(_ context.Context, _ *k8s.Client, _ string, _ string) error {
		media["nvme0n1p1"] = rebuilding("0", 43, 2, featureCutCatchUp)
		media["nvme1c0n1p1"] = member("1", 43, 2)

		return nil
	})
	defer patches.Reset()
	patches.ApplyMethod(reflect.TypeFor[*blkid.DeviceInfo](), "RereadMDSuperblock",
		func(device *blkid.DeviceInfo, _ context.Context) (blkid.MDSuperblock, error) {
			fresh, stopped := media[device.Name]
			if stopped {
				memo[device.Name] = fresh
			}

			return memo[device.Name], nil
		})

	localPartitions := []blkid.DeviceInfo{{Name: "nvme0n1p1", MDUUID: testAssembleMDUUID}}
	nonEmptyPartitions := []blkid.DeviceInfo{{Name: "nvme1c0n1p1", MDUUID: testAssembleMDUUID}}
	_, err := volume.AssembleMDDevice(context.Background(), &k8s.Client{}, "ms-01-03", "vol", "md", "internal", localPartitions, nonEmptyPartitions)
	if err != nil {
		t.Fatalf("AssembleMDDevice() returned error: %v", err)
	}
	if !slices.Equal(*assembledPaths, []string{"/dev/nvme1c0n1p1"}) {
		t.Errorf("mdadm --assemble was handed %v, want only /dev/nvme1c0n1p1: /dev/nvme0n1p1 carries a recovery offset since the stop", *assembledPaths)
	}
}
