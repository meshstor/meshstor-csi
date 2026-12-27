// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume //nolint:testpackage // patches unexported collaborators

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/apimachinery/pkg/types"
	mountutils "k8s.io/mount-utils"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/mdraid"
	"github.com/meshstor/meshstor-csi/internal/nodeinfo"
	"github.com/meshstor/meshstor-csi/internal/nvmeof"
	"github.com/meshstor/meshstor-csi/internal/volumeid"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

var (
	errBumpInjected = errors.New("bump: etcd down")
	// errSecretForbidden stands in for an authentication Secret the node
	// cannot read while the API server is reachable.
	errSecretForbidden = errors.New(`secrets "meshstor-csi-nvmeof-auth" is forbidden`)
)

// chokepointRecord records which destructive collaborators the choke point reached.
type chokepointRecord struct {
	assembled bool
	stopped   bool
	bumped    bool
	argv      []string
	readings  map[string]blkid.MDSuperblock // the examine stub's readings by PartitionUUID; tests may add to it
}

// patchChokepoint stubs the choke point's collaborators: CR read, device scan,
// mount table (empty), mdadm, bump; the local candidate reads as a complete
// column-1 member.
func patchChokepoint(t *testing.T, volumeCR *meshstorv1.MeshStorVolume, liveDevices []blkid.DeviceInfo, bumpErr error) *chokepointRecord {
	t.Helper()
	record := &chokepointRecord{readings: map[string]blkid.MDSuperblock{uuidA: activeMember(1, 1)}}
	patchExamine(t, record.readings)
	withFakeMountPoints(t, nil)
	patches := gomonkey.ApplyMethodFunc(&k8s.Client{}, "GetVolume",
		func(_ context.Context, _ string) (*meshstorv1.MeshStorVolume, error) { return volumeCR, nil })
	patches.ApplyMethodFunc(&k8s.Client{}, "GetNVMeoFAuthenticationKeys",
		func(_ context.Context, _ types.NamespacedName) (nvmeof.AuthenticationKeys, error) {
			return tickKeys, nil
		})
	patches.ApplyFunc(devicecache.GetDevices,
		func(_ context.Context) ([]blkid.DeviceInfo, error) { return liveDevices, nil })
	patches.ApplyFunc(mdraid.Assemble,
		func(_ context.Context, _ string, paths []string, _ bool) error {
			record.assembled = true
			record.argv = slices.Clone(paths) // the caller's backing array may live on its stack

			return nil
		})
	patches.ApplyFunc(mdraid.Stop,
		func(_ context.Context, _ string) error { record.stopped = true; return nil })
	patches.ApplyFunc(UnmountMDDevice,
		func(_ context.Context, _ string) error { return nil })
	patches.ApplyFunc(mdraid.CalculateNextDeviceName, func(_ string) string { return "ms201" })
	patches.ApplyMethodFunc(&k8s.Client{}, "BumpObservedGenerations",
		func(_ context.Context, _ string, _ string, _ string, _ bool) error {
			record.bumped = true

			return bumpErr
		})
	t.Cleanup(patches.Reset)

	return record
}

// healthyMDDevice is an assembled array of the fixture volume with one in_sync member.
func healthyMDDevice() blkid.DeviceInfo {
	return blkid.DeviceInfo{
		Name: "ms200", DeviceType: blkid.TypeMD10,
		MDUUID:      "77777801-6223-44a4-9b2a-07d927c803a7",
		MDMembers:   map[string]string{"nvme0n1p1": "in_sync"},
		MDRaidDisks: 2, MDCopies: 2, MDMemberSlots: map[string]int{"nvme0n1p1": 0},
	}
}

// stageHealthyMDDevice mounts healthyMDDevice at a staging path: an array a
// previous call assembled, bumped and returned, now serving.
func stageHealthyMDDevice(t *testing.T) {
	t.Helper()
	withFakeMountPoints(t, []mountutils.MountPoint{{Device: "/dev/ms200", Path: "/var/lib/kubelet/plugins/meshstor/staging/pvc-00b37c01/globalmount"}})
}

func assembleFixture(volumeCR *meshstorv1.MeshStorVolume) (string, error) {
	return AssembleMDDevice(context.Background(), &k8s.Client{}, "node-this", volumeCR.Name, "md", "internal",
		[]blkid.DeviceInfo{candidateWithUUID(uuidA)}, nil)
}

// A caller on a node that is not the owner fails closed before any destructive action.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestChokepointRefusesNonOwner(t *testing.T) {
	volumeCR := gateVolumeCR(1, 1)
	volumeCR.Status.NodeName = "node-other"
	record := patchChokepoint(t, volumeCR, nil, nil)

	_, err := assembleFixture(volumeCR)
	if !errors.Is(err, k8s.ErrNotVolumeOwner) {
		t.Fatalf("err = %v, want ErrNotVolumeOwner", err)
	}
	if record.assembled || record.stopped {
		t.Fatal("non-owner call must not touch devices")
	}
}

// A mounted healthy array is serving a pod: it is returned unchanged, never
// stopped, even when the caller arrived with a stale device snapshot; a
// formatted volume still records the assembly epoch.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestChokepointReturnsMountedArrayUnstopped(t *testing.T) {
	volumeCR := gateVolumeCR(1, 1)
	record := patchChokepoint(t, volumeCR, []blkid.DeviceInfo{healthyMDDevice()}, nil)
	stageHealthyMDDevice(t)

	mdDeviceName, err := assembleFixture(volumeCR)
	if err != nil {
		t.Fatalf("healthy early-exit errored: %v", err)
	}
	if mdDeviceName != "ms200" {
		t.Fatalf("mdDeviceName = %q, want existing ms200", mdDeviceName)
	}
	if record.stopped || record.assembled {
		t.Fatal("healthy array must be returned unchanged, not stopped/reassembled")
	}
	if !record.bumped {
		t.Fatal("healthy early-exit on a formatted volume must record the assembly epoch (bump)")
	}
}

// The mounted early-exit fails closed when its bump fails but never stops the
// serving array.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestChokepointMountedArrayBumpFailureDoesNotStop(t *testing.T) {
	volumeCR := gateVolumeCR(1, 1)
	record := patchChokepoint(t, volumeCR, []blkid.DeviceInfo{healthyMDDevice()}, errBumpInjected)
	stageHealthyMDDevice(t)

	_, err := assembleFixture(volumeCR)
	if !errors.Is(err, errBumpInjected) {
		t.Fatalf("err = %v, want the bump error", err)
	}
	if record.stopped {
		t.Fatal("a mounted array must never be stopped on bump failure")
	}
}

// A never-formatted volume has no epoch to record: the mounted array comes back
// with no bump, no stop, no reassembly.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestChokepointMountedArrayNeverFormattedSkipsBump(t *testing.T) {
	volumeCR := gateVolumeCR(1, 1)
	volumeCR.Spec.FormattedAt = nil
	record := patchChokepoint(t, volumeCR, []blkid.DeviceInfo{healthyMDDevice()}, nil)
	stageHealthyMDDevice(t)

	mdDeviceName, err := assembleFixture(volumeCR)
	if err != nil {
		t.Fatalf("never-formatted healthy early-exit errored: %v", err)
	}
	if mdDeviceName != "ms200" {
		t.Fatalf("mdDeviceName = %q, want existing ms200", mdDeviceName)
	}
	if record.bumped || record.stopped || record.assembled {
		t.Fatalf("never-formatted healthy early-exit must not bump/stop/reassemble, got %+v", record)
	}
}

// A healthy array nobody serves from (udev auto-assembly, or a crash between
// assemble and bump) is not trusted: it is stopped and its members re-judged
// by the gate and by mdadm's events comparison.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestChokepointReassemblesAnUnmountedArray(t *testing.T) {
	volumeCR := gateVolumeCR(1, 1)
	record := patchChokepoint(t, volumeCR, []blkid.DeviceInfo{healthyMDDevice()}, nil)

	mdDeviceName, err := assembleFixture(volumeCR)
	if err != nil {
		t.Fatalf("unmounted array reassembly errored: %v", err)
	}
	if mdDeviceName != "ms201" {
		t.Fatalf("mdDeviceName = %q, want the fresh ms201", mdDeviceName)
	}
	if !record.stopped || !record.assembled || !record.bumped {
		t.Fatalf("want stop+assemble+bump, got %+v", record)
	}
}

// THE udev repro: the first partition the kernel saw was auto-assembled into a
// running array, but the column's ceiling lives on an unreachable member. The
// stale array is torn down and fenced, never returned or bumped.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestChokepointFencesAnUnmountedArrayBehindTheCeiling(t *testing.T) {
	volumeCR := gateVolumeCR(0, 1)
	record := patchChokepoint(t, volumeCR, []blkid.DeviceInfo{healthyMDDevice()}, nil)

	_, err := assembleFixture(volumeCR)
	if !errors.Is(err, ErrFreshnessFenced) {
		t.Fatalf("err = %v, want ErrFreshnessFenced", err)
	}
	if !record.stopped {
		t.Fatal("the auto-assembled stale array must be stopped")
	}
	if record.assembled || record.bumped {
		t.Fatalf("a fenced volume must neither assemble nor bump, got %+v", record)
	}
}

// A failing bump stops the freshly assembled array and fails closed: nothing
// may serve I/O before its epoch is recorded.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestChokepointStopsArrayOnBumpFailure(t *testing.T) {
	volumeCR := gateVolumeCR(1, 1)
	record := patchChokepoint(t, volumeCR, nil, errBumpInjected)

	_, err := assembleFixture(volumeCR)
	if !errors.Is(err, errBumpInjected) {
		t.Fatalf("err = %v, want the bump error", err)
	}
	if !record.assembled || !record.bumped || !record.stopped {
		t.Fatalf("want assemble+bump+stop, got %+v", record)
	}
}

// The fence: the column's ceiling witness is unreachable, so mdadm is never
// reached. A dead pre-existing array is still stopped first, so a witness it
// holds hostage is free for the caller's next retry.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestChokepointFencesBeforeAssembling(t *testing.T) {
	volumeCR := gateVolumeCR(0, 1)
	deadMD := healthyMDDevice()
	deadMD.Name = "ms199"
	deadMD.MDMembers = map[string]string{"nvme0n1p1": "faulty"}
	record := patchChokepoint(t, volumeCR, []blkid.DeviceInfo{deadMD}, nil)

	_, err := assembleFixture(volumeCR)
	if !errors.Is(err, ErrFreshnessFenced) {
		t.Fatalf("err = %v, want ErrFreshnessFenced", err)
	}
	if record.assembled {
		t.Fatal("fenced volume must never reach mdadm")
	}
	if !record.stopped {
		t.Fatal("dead array must be stopped before the gate fences")
	}
}

// A member whose counter is unknown is neither data-bearing nor blank: it is
// kept out of the assemble argv rather than handed to mdadm.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestChokepointKeepsAnUnknownMemberOutOfTheArgv(t *testing.T) {
	volumeCR := gateVolumeCR(1, 1)
	record := patchChokepoint(t, volumeCR, nil, nil)
	unknown := activeMember(1, 1)
	unknown.Events = blkid.EventsUnknown
	record.readings[uuidC] = unknown
	stranger := candidateWithUUID(uuidC)
	stranger.Name = "nvme0n1p2"

	_, err := AssembleMDDevice(context.Background(), &k8s.Client{}, "node-this", volumeCR.Name, "md", "internal",
		[]blkid.DeviceInfo{candidateWithUUID(uuidA), stranger}, nil)
	if err != nil {
		t.Fatalf("assemble errored: %v", err)
	}
	if len(record.argv) != 1 || record.argv[0] != "/dev/nvme0n1p1" {
		t.Fatalf("argv = %v, want only the data-bearing member", record.argv)
	}
}

// A never-formatted volume has nothing to protect: the gate is skipped.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestChokepointBypassesGateForNeverFormatted(t *testing.T) {
	volumeCR := gateVolumeCR(0, 1)
	volumeCR.Spec.FormattedAt = nil
	record := patchChokepoint(t, volumeCR, nil, nil)

	_, err := assembleFixture(volumeCR)
	if err != nil {
		t.Fatalf("never-formatted bypass errored: %v", err)
	}
	if !record.assembled {
		t.Fatal("never-formatted volume must assemble without fencing")
	}
}

// The NodePublish self-heal path inherits the fence as a typed error.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestReassembleMDDeviceInheritsFence(t *testing.T) {
	volumeCR := gateVolumeCR(0, 1) // the fresher remote copy never connects
	patchChokepoint(t, volumeCR, nil, nil)
	patches := gomonkey.ApplyFunc(nodeinfo.ListNodes,
		func(_ context.Context, _ *k8s.Client, _ string) (map[string]nodeinfo.NodeInfo, error) {
			return map[string]nodeinfo.NodeInfo{}, nil
		})
	patches.ApplyFunc(ConnectRemotePartitions,
		func(_ context.Context, _ []meshstorv1.MeshStorVolume, _ string, _ map[string]nodeinfo.NodeInfo, _ nvmeof.AuthenticationKeys) ([]blkid.DeviceInfo, []blkid.DeviceInfo, error) {
			return nil, nil, nil
		})
	patches.ApplyFunc(volumeid.FindPartitionsByVolumeID,
		func(_ context.Context, _ string) ([]blkid.DeviceInfo, error) {
			return []blkid.DeviceInfo{candidateWithUUID(uuidA)}, nil
		})
	t.Cleanup(patches.Reset)

	_, err := ReassembleMDDevice(context.Background(), &k8s.Client{}, "node-this", volumeCR.Name, testAuthenticationSecret)
	if !errors.Is(err, ErrFreshnessFenced) {
		t.Fatalf("self-heal must inherit the fence: err = %v", err)
	}
}

// The NodePublish self-heal never assembles this node's quarantined u1, whose
// superblock would seat it: its scan keeps u1 and the gate drops it. The node's
// counted copy A still goes.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestReassembleMDDevice_QuarantinedNotAssembled(t *testing.T) {
	volumeCR := gateVolumeCR(1, 1)
	volumeCR.Status.QuarantinedPartitions = []meshstorv1.MeshStorVolumePartition{quarantineRecord("node-this", quarantineU1)}
	record := patchChokepoint(t, volumeCR, nil, nil)
	record.readings[quarantineU1] = activeMember(1, 1)
	patches := gomonkey.ApplyFunc(nodeinfo.ListNodes,
		func(_ context.Context, _ *k8s.Client, _ string) (map[string]nodeinfo.NodeInfo, error) {
			return map[string]nodeinfo.NodeInfo{}, nil
		})
	patches.ApplyFunc(ConnectRemotePartitions,
		func(_ context.Context, _ []meshstorv1.MeshStorVolume, _ string, _ map[string]nodeinfo.NodeInfo, _ nvmeof.AuthenticationKeys) ([]blkid.DeviceInfo, []blkid.DeviceInfo, error) {
			return nil, nil, nil
		})
	patches.ApplyFunc(volumeid.FindPartitionsByVolumeID,
		func(_ context.Context, _ string) ([]blkid.DeviceInfo, error) {
			return []blkid.DeviceInfo{quarantinePartition("nvme0n1p2", quarantineU1), candidateWithUUID(uuidA)}, nil
		})
	t.Cleanup(patches.Reset)

	_, err := ReassembleMDDevice(context.Background(), &k8s.Client{}, "node-this", volumeCR.Name, testAuthenticationSecret)
	if err != nil {
		t.Fatalf("self-heal errored: %v", err)
	}
	if !slices.Equal(record.argv, []string{"/dev/nvme0n1p1"}) {
		t.Fatalf("assemble argv = %v, want [/dev/nvme0n1p1] (A): the quarantined u1 is never assembled", record.argv)
	}
}

// The NodePublish self-heal hands no local partition to mdadm that is still
// being zeroed: an md superblock read from it would be a leftover.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestReassembleMDDevice_CreatingLocalNotAssembled(t *testing.T) {
	volumeCR := gateVolumeCR(1, 1)
	volumeCR.Status.Partitions = append(volumeCR.Status.Partitions, meshstorv1.MeshStorVolumePartition{
		NodeID: "node-this", NVMEoFNamespaceID: 3, State: k8s.StateCreating, PartitionUUID: uuidC, Column: ptrInt(1), Generation: ptr64(1),
	})
	creating := candidateWithUUID(uuidC)
	creating.Name = testLocalFresh
	creating.PartitionType = blkid.CreatingPartitionType
	record := patchChokepoint(t, volumeCR, nil, nil)
	record.readings[uuidC] = activeMember(1, 1)
	patches := gomonkey.ApplyFunc(nodeinfo.ListNodes,
		func(_ context.Context, _ *k8s.Client, _ string) (map[string]nodeinfo.NodeInfo, error) {
			return map[string]nodeinfo.NodeInfo{}, nil
		})
	patches.ApplyFunc(ConnectRemotePartitions,
		func(_ context.Context, _ []meshstorv1.MeshStorVolume, _ string, _ map[string]nodeinfo.NodeInfo, _ nvmeof.AuthenticationKeys) ([]blkid.DeviceInfo, []blkid.DeviceInfo, error) {
			return nil, nil, nil
		})
	patches.ApplyFunc(volumeid.FindPartitionsByVolumeID,
		func(_ context.Context, _ string) ([]blkid.DeviceInfo, error) {
			return []blkid.DeviceInfo{creating, candidateWithUUID(uuidA)}, nil
		})
	t.Cleanup(patches.Reset)

	_, err := ReassembleMDDevice(context.Background(), &k8s.Client{}, "node-this", volumeCR.Name, testAuthenticationSecret)
	if err != nil {
		t.Fatalf("self-heal errored: %v", err)
	}
	if !slices.Equal(record.argv, []string{"/dev/nvme0n1p1"}) {
		t.Fatalf("assemble argv = %v, want only the ready /dev/nvme0n1p1", record.argv)
	}
}

// Without readable keys the self-heal refuses before it touches the array:
// stopping first and then failing the reconnect would leave a healthy array
// down until the keys return.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestReassembleMDDeviceFailsClosedWithoutKeys(t *testing.T) {
	patches := gomonkey.ApplyMethodFunc(&k8s.Client{}, "GetNVMeoFAuthenticationKeys",
		func(_ context.Context, _ types.NamespacedName) (nvmeof.AuthenticationKeys, error) {
			return nvmeof.AuthenticationKeys{}, errSecretForbidden
		})
	patches.ApplyFunc(StopMDDevicesForVolume, func(_ context.Context, _ *k8s.Client, _ string, _ string) error {
		t.Fatal("stopped the array although the keys were unreadable")

		return nil
	})
	patches.ApplyFunc(mdraid.Stop, func(_ context.Context, _ string) error {
		t.Fatal("stopped an MD device although the keys were unreadable")

		return nil
	})
	patches.ApplyFunc(ConnectRemotePartitions,
		func(_ context.Context, _ []meshstorv1.MeshStorVolume, _ string, _ map[string]nodeinfo.NodeInfo, _ nvmeof.AuthenticationKeys) ([]blkid.DeviceInfo, []blkid.DeviceInfo, error) {
			t.Fatal("connected remote partitions although the keys were unreadable")

			return nil, nil, nil
		})
	t.Cleanup(patches.Reset)

	_, err := ReassembleMDDevice(context.Background(), &k8s.Client{}, "node-this", gateVolumeCR(1, 1).Name, testAuthenticationSecret)
	if status.Code(err) != codes.Unavailable {
		t.Fatalf("self-heal without keys: err = %v, want codes.Unavailable", err)
	}
}

// A restage after a takeover: the old owner's local copy ran alone while the
// top-ranked remote copy ran without it, so mdadm never sees the local path
// and cannot pick it by its higher events counter.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestChokepointLeavesTheOtherSideOfASplitOutOfTheArgv(t *testing.T) {
	volumeCR := gateVolumeCR(1, 2)
	record := patchChokepoint(t, volumeCR, nil, nil)
	record.readings[uuidA] = blkid.MDSuperblock{Events: 44, Role: "Active device 0", ArrayState: "A.", RaidDisks: 2, Copies: 2}
	record.readings[uuidB] = blkid.MDSuperblock{Events: 8, Role: "Active device 1", ArrayState: ".A", RaidDisks: 2, Copies: 2}
	remote := candidateWithUUID(uuidB)
	remote.Name = "nvme1n1"

	_, err := AssembleMDDevice(context.Background(), &k8s.Client{}, "node-this", volumeCR.Name, "md", "internal",
		[]blkid.DeviceInfo{candidateWithUUID(uuidA)}, []blkid.DeviceInfo{remote})
	if err != nil {
		t.Fatalf("assemble errored: %v", err)
	}
	if !slices.Equal(record.argv, []string{"/dev/nvme1n1"}) {
		t.Fatalf("argv = %v, want only the new owner's copy", record.argv)
	}
}

// A restage after the new owner seated a copy into the old owner's slot: every
// table reads that slot active again, and the old owner's local copy, Missing
// since the new owner's md array started without it, still never reaches mdadm.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestChokepointLeavesACopyWhoseSlotWasReusedOutOfTheArgv(t *testing.T) {
	uuidL := "77777701-1111-44a4-9b2a-07d927c803a7"
	volumeCR := gateVolumeCR(1, 2)
	volumeCR.Spec.ReplicaCount = 2
	volumeCR.Status.Partitions[0].State = k8s.StateMissing
	volumeCR.Status.Partitions[0].Slot = ptrInt(0)
	volumeCR.Status.Partitions[1].Slot = ptrInt(1)
	volumeCR.Status.Partitions = append(volumeCR.Status.Partitions, meshstorv1.MeshStorVolumePartition{
		NodeID: "node-new", NVMEoFNamespaceID: 3, State: k8s.StateSynced,
		PartitionUUID: uuidL, Column: ptrInt(1), Slot: ptrInt(0), Generation: ptr64(2),
	})
	record := patchChokepoint(t, volumeCR, nil, nil)
	record.readings[uuidA] = *splitMember(42, 0, 2, "A.")
	record.readings[uuidB] = *splitMember(21, 1, 2, "AA")
	record.readings[uuidL] = *splitMember(21, 0, 2, "AA")
	survivor := candidateWithUUID(uuidB)
	survivor.Name = "nvme3n1"
	seated := candidateWithUUID(uuidL)
	seated.Name = "nvme2n1"

	_, err := AssembleMDDevice(context.Background(), &k8s.Client{}, "node-this", volumeCR.Name, "md", "internal",
		[]blkid.DeviceInfo{candidateWithUUID(uuidA)}, []blkid.DeviceInfo{survivor, seated})
	if err != nil {
		t.Fatalf("assemble errored: %v", err)
	}
	if !slices.Equal(record.argv, []string{"/dev/nvme3n1", "/dev/nvme2n1"}) {
		t.Fatalf("argv = %v, want only the new owner's copies", record.argv)
	}
}

// selfHealSplitFixture is the self-heal story at stripeWidth 1: node-this owns
// the volume and holds no partition; part-A on node-A was failed first, so its
// superblock still reads both slots active (events 4), while part-B on node-B
// recorded part-A faulty (events 5) and holds the last writes. The examine stub
// reads both; the returned devices are their imports, part-A then part-B.
func selfHealSplitFixture(t *testing.T) (*meshstorv1.MeshStorVolume, *chokepointRecord, []blkid.DeviceInfo) {
	t.Helper()
	volumeCR := gateVolumeCR(1, 1)
	volumeCR.Spec.ReplicaCount = 2
	volumeCR.Status.Partitions[0].NodeID = "node-A"
	volumeCR.Status.Partitions[0].Slot = ptrInt(0)
	volumeCR.Status.Partitions[1].NodeID = "node-B"
	volumeCR.Status.Partitions[1].Slot = ptrInt(1)
	record := patchChokepoint(t, volumeCR, nil, nil)
	record.readings[uuidA] = *splitMember(4, 0, 2, "AA")
	record.readings[uuidB] = *splitMember(5, 1, 2, ".A")
	partitionA := candidateWithUUID(uuidA)
	partitionA.Name = "nvme3n1"
	partitionB := candidateWithUUID(uuidB)
	partitionB.Name = "nvme4n1"
	patches := gomonkey.ApplyFunc(nodeinfo.ListNodes,
		func(_ context.Context, _ *k8s.Client, _ string) (map[string]nodeinfo.NodeInfo, error) {
			return map[string]nodeinfo.NodeInfo{"node-A": {Ready: true}, "node-B": {Ready: true}}, nil
		})
	patches.ApplyFunc(volumeid.FindPartitionsByVolumeID,
		func(_ context.Context, _ string) ([]blkid.DeviceInfo, error) { return nil, nil })
	patches.ApplyFunc(time.Sleep, func(_ time.Duration) {})
	t.Cleanup(patches.Reset)

	return volumeCR, record, []blkid.DeviceInfo{partitionA, partitionB}
}

// The NodePublish self-heal connects node-A and node-B, but part-B's block
// device appears only after the first scan: the self-heal must scan again and
// hand part-B to mdadm, instead of starting from part-A alone and losing
// part-B's last writes.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestReassembleMDDevice_WaitsForAPartitionThatAppearsLate(t *testing.T) {
	volumeCR, record, imports := selfHealSplitFixture(t)
	partitionA, partitionB := imports[0], imports[1]
	connectCalls := 0
	patches := gomonkey.ApplyFunc(ConnectRemotePartitions,
		func(_ context.Context, _ []meshstorv1.MeshStorVolume, _ string, _ map[string]nodeinfo.NodeInfo, _ nvmeof.AuthenticationKeys) ([]blkid.DeviceInfo, []blkid.DeviceInfo, error) {
			connectCalls++
			if connectCalls == 1 {
				return nil, []blkid.DeviceInfo{partitionA}, nil
			}

			return nil, []blkid.DeviceInfo{partitionA, partitionB}, nil
		})
	t.Cleanup(patches.Reset)

	_, err := ReassembleMDDevice(context.Background(), &k8s.Client{}, "node-this", volumeCR.Name, testAuthenticationSecret)
	if err != nil {
		t.Fatalf("self-heal errored: %v", err)
	}
	if !slices.Contains(record.argv, "/dev/nvme4n1") {
		t.Fatalf("assemble argv = %v, want part-B (/dev/nvme4n1) in it: the self-heal scanned once and missed the partition that appeared late", record.argv)
	}
}

// part-B never appears although node-B is Ready: the self-heal waits only its
// own timeout, not NodeStageVolume's, then starts from what it has.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols and the package timeouts
func TestReassembleMDDevice_StopsWaitingAtItsOwnTimeout(t *testing.T) {
	volumeCR, record, imports := selfHealSplitFixture(t)
	partitionA := imports[0]
	origSelfHeal, origStage := selfHealConnectionTimeout, PartitionConnectionTimeout
	selfHealConnectionTimeout, PartitionConnectionTimeout = 50*time.Millisecond, time.Hour
	t.Cleanup(func() { selfHealConnectionTimeout, PartitionConnectionTimeout = origSelfHeal, origStage })
	patches := gomonkey.ApplyFunc(ConnectRemotePartitions,
		func(_ context.Context, _ []meshstorv1.MeshStorVolume, _ string, _ map[string]nodeinfo.NodeInfo, _ nvmeof.AuthenticationKeys) ([]blkid.DeviceInfo, []blkid.DeviceInfo, error) {
			return nil, []blkid.DeviceInfo{partitionA}, nil
		})
	t.Cleanup(patches.Reset)

	start := time.Now()
	_, err := ReassembleMDDevice(context.Background(), &k8s.Client{}, "node-this", volumeCR.Name, testAuthenticationSecret)
	if waited := time.Since(start); waited > 10*time.Second {
		t.Fatalf("the self-heal waited %v: it used NodeStageVolume's timeout, not its own", waited)
	}
	if err != nil {
		t.Fatalf("self-heal errored: %v", err)
	}
	if !slices.Equal(record.argv, []string{"/dev/nvme3n1"}) {
		t.Fatalf("assemble argv = %v, want [/dev/nvme3n1]: past its timeout the self-heal starts from the partitions it found", record.argv)
	}
}

// A NodePublishVolume call cancelled during the wait assembles nothing and
// answers Unavailable, so kubelet retries.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestReassembleMDDevice_CancelledWaitAssemblesNothing(t *testing.T) {
	volumeCR, record, imports := selfHealSplitFixture(t)
	partitionA := imports[0]
	ctx, cancel := context.WithCancel(context.Background())
	patches := gomonkey.ApplyFunc(ConnectRemotePartitions,
		func(_ context.Context, _ []meshstorv1.MeshStorVolume, _ string, _ map[string]nodeinfo.NodeInfo, _ nvmeof.AuthenticationKeys) ([]blkid.DeviceInfo, []blkid.DeviceInfo, error) {
			cancel()

			return nil, []blkid.DeviceInfo{partitionA}, nil
		})
	t.Cleanup(patches.Reset)

	_, err := ReassembleMDDevice(ctx, &k8s.Client{}, "node-this", volumeCR.Name, testAuthenticationSecret)
	if status.Code(err) != codes.Unavailable {
		t.Fatalf("cancelled self-heal: err = %v, want codes.Unavailable", err)
	}
	if record.assembled {
		t.Fatal("a cancelled self-heal assembled the md array")
	}
}
