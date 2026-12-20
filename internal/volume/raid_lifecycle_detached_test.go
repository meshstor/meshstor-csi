// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume_test

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"testing"

	"github.com/agiledragon/gomonkey/v2"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/mdraid"
	"github.com/meshstor/meshstor-csi/internal/volume"
	"github.com/meshstor/meshstor-csi/internal/volumeid"
	"github.com/meshstor/meshstor-csi/internal/volumelock"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

const (
	detachedTestNodeID   = "ms-01-03"
	detachedTestVolumeID = "pvc-62626262-6262-4262-8262-626262626262"
)

var errFailDetachedRefused = errors.New("mdadm fail detached failed: mdadm: Cannot remove 259:1 from /dev/md0, array will be failed.: exit status 1")

// detachedTestRaid1 is a two-member raid1 of the test volume: nvme1n1 in slot 0
// and nvme2n1 in slot 1, in the given member states.
func detachedTestRaid1(stateOfNvme1n1 string, stateOfNvme2n1 string) blkid.DeviceInfo {
	return blkid.DeviceInfo{
		Name: testMDDeviceName, MDUUID: volumeid.GetMDDeviceUUID(detachedTestVolumeID), MDState: mdraid.MDArrayStateClean, MDAction: "idle",
		MDMembers:   map[string]string{"nvme1n1": stateOfNvme1n1, "nvme2n1": stateOfNvme2n1},
		MDRaidDisks: 2, MDCopies: 2, MDMemberSlots: map[string]int{"nvme1n1": 0, "nvme2n1": 1},
	}
}

// detachedTestVolume is the test volume's CR with the given owner, replica
// count and one partition entry per given state.
func detachedTestVolume(ownerNodeID string, replicaCount int, partitionStates ...string) meshstorv1.MeshStorVolume {
	volumeCR := meshstorv1.MeshStorVolume{}
	volumeCR.Name = detachedTestVolumeID
	volumeCR.Spec.ReplicaCount = replicaCount
	volumeCR.Spec.StripeWidth = 1
	volumeCR.Status.NodeName = ownerNodeID
	for i, state := range partitionStates {
		volumeCR.Status.Partitions = append(volumeCR.Status.Partitions, meshstorv1.MeshStorVolumePartition{PartitionUUID: "entry-" + strconv.Itoa(i), State: state})
	}

	return volumeCR
}

// runProcessMDDeviceRecordingDetachedCalls runs ProcessMDDevice on node
// detachedTestNodeID for the given md array and CR and returns, in call order,
// "bump" for the rank write, "fail-detached" for mdadm --fail detached and
// "remove <member>" for each mdadm --remove. bumpErr and failErr are what the
// rank write and the fail call return. Nothing is mounted.
func runProcessMDDeviceRecordingDetachedCalls(t *testing.T, device blkid.DeviceInfo, volumeCR meshstorv1.MeshStorVolume, bumpErr error, failErr error) []string {
	t.Helper()

	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	patches.ApplyFunc(volume.IsMountedDevice, func(_ string) (string, error) { return "", nil })
	patches.ApplyFunc(volume.PodMountPaths, func(_ string) ([]string, error) { return nil, nil })
	patches.ApplyFunc(devicecache.GetDevices, func(_ context.Context) ([]blkid.DeviceInfo, error) { return []blkid.DeviceInfo{device}, nil })
	patches.ApplyFunc(mdraid.Stop, func(_ context.Context, _ string) error { return nil })
	var calls []string
	patches.ApplyMethodFunc(&k8s.Client{}, "BumpObservedGenerations", func(_ context.Context, _ string, _ string, _ string, _ bool) error {
		calls = append(calls, "bump")

		return bumpErr
	})
	patches.ApplyMethodFunc(&k8s.Client{}, "DemoteNotInSyncPartitions", func(_ context.Context, _ string, _ string, _ string) error { return nil })
	patches.ApplyFunc(mdraid.FailDetachedMembers, func(_ context.Context, _ string) error {
		calls = append(calls, "fail-detached")

		return failErr
	})
	patches.ApplyFunc(mdraid.RemoveMember, func(_ context.Context, _ string, member string) error {
		calls = append(calls, "remove "+member)

		return nil
	})

	volume.ProcessMDDevice(context.Background(), &k8s.Client{}, &volumelock.Map{}, detachedTestNodeID, device,
		map[string]meshstorv1.MeshStorVolume{device.MDUUID: volumeCR}, map[string]blkid.DeviceInfo{})

	return calls
}

// md keeps a member whose block device is gone in_sync until I/O to it fails,
// and refuses its removal until then. The owner ranks the survivors, tells
// md, and only then removes the member.
//
//nolint:paralleltest // gomonkey patches process-global symbols
func TestProcessMDDevice_TellsMDAboutAMissingMemberBeforeRemovingIt(t *testing.T) {
	device := detachedTestRaid1(mdraid.MemberStateMissing, mdraid.MemberStateInSync)
	volumeCR := detachedTestVolume(detachedTestNodeID, 2, k8s.StateSynced, k8s.StateSynced)

	calls := runProcessMDDeviceRecordingDetachedCalls(t, device, volumeCR, nil, nil)

	want := []string{"bump", "fail-detached", "remove nvme1n1"}
	if !slices.Equal(calls, want) {
		t.Fatalf("calls = %v, want %v", calls, want)
	}
}

// A lost node takes one member of every column of a raid10 with it. One call
// covers them all: mdadm examines every member itself.
//
//nolint:paralleltest // gomonkey patches process-global symbols
func TestProcessMDDevice_TellsMDOnceAboutTwoMissingMembers(t *testing.T) {
	device := blkid.DeviceInfo{
		Name: testMDDeviceName, MDUUID: volumeid.GetMDDeviceUUID(detachedTestVolumeID), MDState: mdraid.MDArrayStateClean, MDAction: "idle",
		MDMembers: map[string]string{
			"nvme0n1p1": mdraid.MemberStateInSync, "nvme1n1": mdraid.MemberStateMissing,
			"nvme0n2p1": mdraid.MemberStateInSync, "nvme1n2": mdraid.MemberStateMissing,
		},
		MDRaidDisks: 4, MDCopies: 2, MDMemberSlots: map[string]int{"nvme0n1p1": 0, "nvme1n1": 1, "nvme0n2p1": 2, "nvme1n2": 3},
	}
	volumeCR := detachedTestVolume(detachedTestNodeID, 2, k8s.StateSynced, k8s.StateSynced, k8s.StateSynced, k8s.StateSynced)
	volumeCR.Spec.StripeWidth = 2

	calls := runProcessMDDeviceRecordingDetachedCalls(t, device, volumeCR, nil, nil)

	if len(calls) != 4 || calls[0] != "bump" || calls[1] != "fail-detached" {
		t.Fatalf("calls = %v, want one bump, then one fail-detached, then both removals", calls)
	}
	removals := slices.Sorted(slices.Values(calls[2:]))
	wantRemovals := []string{"remove nvme1n1", "remove nvme1n2"}
	if !slices.Equal(removals, wantRemovals) {
		t.Fatalf("removals = %v, want %v", removals, wantRemovals)
	}
}

// mdadm refuses the call, or is killed inside it: the pass goes on and still
// tries the removal, which md answers as before the call.
//
//nolint:paralleltest // gomonkey patches process-global symbols
func TestProcessMDDevice_RemovesTheMissingMemberWhenTellingMDFails(t *testing.T) {
	device := detachedTestRaid1(mdraid.MemberStateMissing, mdraid.MemberStateInSync)
	volumeCR := detachedTestVolume(detachedTestNodeID, 2, k8s.StateSynced, k8s.StateSynced)

	calls := runProcessMDDeviceRecordingDetachedCalls(t, device, volumeCR, nil, errFailDetachedRefused)

	want := []string{"bump", "fail-detached", "remove nvme1n1"}
	if !slices.Equal(calls, want) {
		t.Fatalf("calls = %v, want %v", calls, want)
	}
}

// The call is for the owner's operational md array with a member whose device
// is gone, after the survivors were ranked.
//
//nolint:paralleltest // gomonkey patches process-global symbols
func TestProcessMDDevice_DoesNotTellMD(t *testing.T) {
	for _, testCase := range []struct {
		name     string
		device   blkid.DeviceInfo
		volumeCR meshstorv1.MeshStorVolume
		bumpErr  error
		want     []string
	}{
		{
			name:     "another node owns the volume",
			device:   detachedTestRaid1(mdraid.MemberStateMissing, mdraid.MemberStateInSync),
			volumeCR: detachedTestVolume("ms-01-01", 2, k8s.StateSynced, k8s.StateSynced),
			want:     []string{"remove nvme1n1"},
		},
		{
			name:     "the rank write fails",
			device:   detachedTestRaid1(mdraid.MemberStateMissing, mdraid.MemberStateInSync),
			volumeCR: detachedTestVolume(detachedTestNodeID, 2, k8s.StateSynced, k8s.StateSynced),
			bumpErr:  errRankWriteFailed,
			want:     []string{"bump"},
		},
		{
			name:     "md failed the member itself and no block device is gone",
			device:   detachedTestRaid1(mdraid.MemberStateFaulty, mdraid.MemberStateInSync),
			volumeCR: detachedTestVolume(detachedTestNodeID, 2, k8s.StateSynced, k8s.StateSynced),
			want:     []string{"bump", "remove nvme1n1"},
		},
		{
			name:     "the md array is not operational",
			device:   detachedTestRaid1(mdraid.MemberStateMissing, mdraid.MemberStateFaulty),
			volumeCR: detachedTestVolume(detachedTestNodeID, 2, k8s.StateSynced, k8s.StateSynced),
			want:     nil,
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			calls := runProcessMDDeviceRecordingDetachedCalls(t, testCase.device, testCase.volumeCR, testCase.bumpErr, nil)

			if !slices.Equal(calls, testCase.want) {
				t.Fatalf("calls = %v, want %v", calls, testCase.want)
			}
		})
	}
}

// A Replacing entry does not hold the call back. With two or more copies it
// can last a whole rebuild, and another node's lost member must not stay in
// the md array for all of it; a single-copy volume's is retired once its
// member has left.
//
//nolint:paralleltest // gomonkey patches process-global symbols
func TestProcessMDDevice_TellsMDWhileAnEntryIsReplacing(t *testing.T) {
	for _, testCase := range []struct {
		name     string
		volumeCR meshstorv1.MeshStorVolume
	}{
		{name: "a two-copy volume", volumeCR: detachedTestVolume(detachedTestNodeID, 2, k8s.StateReplacing, k8s.StateSynced, k8s.StateSyncing)},
		{name: "a single-copy volume", volumeCR: detachedTestVolume(detachedTestNodeID, 1, k8s.StateReplacing, k8s.StateSynced)},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			device := detachedTestRaid1(mdraid.MemberStateMissing, mdraid.MemberStateInSync)

			calls := runProcessMDDeviceRecordingDetachedCalls(t, device, testCase.volumeCR, nil, nil)

			want := []string{"bump", "fail-detached", "remove nvme1n1"}
			if !slices.Equal(calls, want) {
				t.Fatalf("calls = %v, want %v", calls, want)
			}
		})
	}
}
