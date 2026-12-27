// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/mdraid"
	"github.com/meshstor/meshstor-csi/internal/volume"
	"github.com/meshstor/meshstor-csi/internal/volumeid"
	"github.com/meshstor/meshstor-csi/internal/volumelock"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/test/testenv"
)

const (
	doubleFailureOwner = "node-c"
	doubleFailureMD    = "md101"
)

// doubleFailureVolume creates a formatted volume of node-a and node-b, two md
// slots per column, and returns the PartitionUUIDs in slot order. node-a's
// partitions are ranked 5. node-b's were rebuilt after the last rank write, so
// they are at rank 0; their column is recorded only when a stats call ran
// while they were rebuilt.
//
//nolint:revive // columnRecorded is the fixture's starting state, not a mode switch
func doubleFailureVolume(t *testing.T, cli client.Client, volumeID string, stripeWidth int, columnRecorded bool) []string {
	t.Helper()
	ctx := context.Background()
	k8sClient := k8s.NewClient(cli)
	requireNoError := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	requireNoError(cli.Create(ctx, &meshstorv1.MeshStorVolume{
		ObjectMeta: metav1.ObjectMeta{Name: volumeID},
		Spec: meshstorv1.MeshStorVolumeSpec{
			Capacity: *resource.NewQuantity(1<<30, resource.BinarySI), ReplicaCount: 2, StripeWidth: stripeWidth, NVMEoFNamespaceIDs: []uint32{1, 2}[:stripeWidth],
		},
	}))
	uuids := make([]string, 0, 2*stripeWidth)
	observed := make([]meshstorv1.MeshStorVolumePartition, 0, 2*stripeWidth)
	for slot := range 2 * stripeWidth {
		column, nsid := slot/2+1, uint32(slot/2+1) //nolint:gosec // 1 or 2
		uuid, _, err := volumeid.NewReplacementPartitionIdentity(volumeID, column, nil)
		requireNoError(err)
		uuids = append(uuids, uuid)
		entry := meshstorv1.MeshStorVolumePartition{NodeID: "node-a", NVMEoFNamespaceID: nsid, State: k8s.StateSynced, Slot: &slot, Column: &column, Generation: new(int64)}
		if slot%2 == 0 {
			*entry.Generation = 5
		} else {
			entry.NodeID, entry.State = "node-b", k8s.StateSyncing
		}
		requireNoError(k8sClient.ApplyVolumeIntentPartition(ctx, volumeID, meshstorv1.MeshStorVolumePartition{
			NodeID: entry.NodeID, NVMEoFNamespaceID: nsid, PartitionUUID: uuid, State: k8s.StateCreated,
		}))
		if slot%2 == 0 || columnRecorded {
			observed = append(observed, entry)
		}
	}
	requireNoError(cli.Status().Apply(ctx, client.ApplyConfigurationFromUnstructured(k8s.NewVolumeStatusApplyObj(volumeID, observed)),
		client.FieldOwner(k8s.FieldManagerObserved), client.ForceOwnership))
	requireNoError(k8sClient.UpdateVolumeNodeName(ctx, volumeID, doubleFailureOwner))
	volumeCR, err := k8sClient.GetVolume(ctx, volumeID)
	requireNoError(err)
	requireNoError(k8sClient.UpdateVolumeFormattedAt(ctx, volumeCR))

	return uuids
}

// doubleFailureScan returns the md array and its partitions as a scan reads
// them: a partition whose slot has failed is faulty and reads no slot.
func doubleFailureScan(volumeID string, uuids []string, mdState string, hasFailed func(slot int) bool) []blkid.DeviceInfo {
	mdDevice := blkid.DeviceInfo{
		Name: doubleFailureMD, DeviceType: blkid.TypeMD10, MDUUID: volumeid.GetMDDeviceUUID(volumeID), MDState: mdState, MDAction: "idle",
		MDRaidDisks: len(uuids), MDCopies: 2, MDMembers: map[string]string{}, MDMemberSlots: map[string]int{},
	}
	devices := make([]blkid.DeviceInfo, 0, len(uuids)+1)
	for slot, uuid := range uuids {
		partition := blkid.DeviceInfo{
			Name: fmt.Sprintf("nvme%dn1", slot), PartitionUUID: uuid, MDUUID: mdDevice.MDUUID, Holders: []string{doubleFailureMD},
			MDState: mdraid.MemberStateInSync, Slot: slot, Column: slot/2 + 1,
		}
		if hasFailed(slot) {
			partition.MDState, partition.Slot, partition.Column = mdraid.MemberStateFaulty, -1, blkid.ColumnNone
		} else {
			mdDevice.MDMemberSlots[partition.Name] = slot
		}
		mdDevice.MDMembers[partition.Name] = partition.MDState
		devices = append(devices, partition)
	}

	return append(devices, mdDevice)
}

// doubleFailureMachine is what the driver finds on the owner: the devices a
// scan reads, and the partitions the last mdadm --assemble was given.
type doubleFailureMachine struct {
	devices       []blkid.DeviceInfo
	assembledFrom []string
}

// patchDoubleFailure stubs the scan, the mount table, mdadm and the superblocks
// of an md array whose even slots (node-a) failed before its odd ones (node-b).
func patchDoubleFailure(t *testing.T, volumeID string, uuids []string) *doubleFailureMachine {
	t.Helper()
	isOnNodeA := func(slot int) bool { return slot%2 == 0 }
	// md keeps node-b's partitions in sync: they were their columns' last.
	machine := &doubleFailureMachine{devices: doubleFailureScan(volumeID, uuids, mdraid.MDArrayStateBroken, isOnNodeA)}
	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	patches.ApplyFunc(blkid.ProcessAllDevices, func(_ context.Context) ([]blkid.DeviceInfo, error) { return slices.Clone(machine.devices), nil })
	patches.ApplyFunc(volume.IsMountedDevice, func(_ string) (string, error) { return "", nil })
	patches.ApplyFunc(volume.MountPathsForDevice, func(_ string) ([]string, error) { return nil, nil })
	patches.ApplyFunc(blkid.SettleMDDeviceState, func(_ context.Context, _ string) string { return mdraid.MDArrayStateClean })
	patches.ApplyFunc(mdraid.RemoveMember, func(_ context.Context, _ string, _ string) error { return nil })
	patches.ApplyFunc(mdraid.FailDetachedMembers, func(_ context.Context, _ string) error { return nil })
	patches.ApplyFunc(mdraid.CalculateNextDeviceName, func(_ string) string { return doubleFailureMD })
	patches.ApplyFunc(mdraid.Stop, func(_ context.Context, _ string) error {
		machine.devices = nil

		return nil
	})
	patches.ApplyFunc(mdraid.Assemble, func(_ context.Context, _ string, paths []string, _ bool) error {
		machine.assembledFrom = slices.Clone(paths)
		machine.devices = doubleFailureScan(volumeID, uuids, mdraid.MDArrayStateClean, func(slot int) bool {
			return !slices.Contains(paths, fmt.Sprintf("/dev/nvme%dn1", slot))
		})

		return nil
	})
	// node-a's superblocks stopped at the first failure and show every slot
	// active; node-b's went on and show node-a's slots missing.
	readSuperblock := func(device *blkid.DeviceInfo, _ context.Context) (blkid.MDSuperblock, error) {
		slot := slices.Index(uuids, device.PartitionUUID)
		superblock := blkid.MDSuperblock{Events: 40, Role: fmt.Sprintf("Active device %d", slot), ArrayState: strings.Repeat("A", len(uuids)), RaidDisks: len(uuids), Copies: 2}
		if !isOnNodeA(slot) {
			superblock.Events, superblock.ArrayState = 44, strings.Repeat(".A", len(uuids)/2)
		}

		return superblock, nil
	}
	patches.ApplyMethod(&blkid.DeviceInfo{}, "ExamineMDSuperblock", readSuperblock)
	patches.ApplyMethod(&blkid.DeviceInfo{}, "RereadMDSuperblock", readSuperblock)

	return machine
}

// node-a's partitions fail, node-b's fresh ones take the later writes and drop
// within the same reconcile pass. Only node-b holds those writes, so node-a's
// partitions must not start the volume alone, and node-b's must.
//
//nolint:paralleltest // gomonkey patches process-global symbols; envtest apiserver is shared per-process
func TestEnvtest_OnlyTheLastWrittenPartitionsStartTheVolumeAfterADoubleFailure(t *testing.T) {
	for index, tt := range []struct {
		stripeWidth    int
		columnRecorded bool
	}{{1, true}, {1, false}, {2, true}, {2, false}} {
		t.Run(fmt.Sprintf("stripeWidth %d, column recorded %v", tt.stripeWidth, tt.columnRecorded), func(t *testing.T) {
			cli := testenv.Start(t)
			k8sClient := k8s.NewClient(cli)
			volumeID := fmt.Sprintf("pvc-458809c8-9d47-495f-ba1e-14a844a5b7%02d", index)
			uuids := doubleFailureVolume(t, cli, volumeID, tt.stripeWidth, tt.columnRecorded)
			machine := patchDoubleFailure(t, volumeID, uuids)

			err := volume.StopMDDevices(devicecache.NewContext(context.Background()), doubleFailureOwner, k8sClient, &volumelock.Map{})
			if err != nil || machine.devices != nil {
				t.Fatalf("the pass: err = %v, md array stopped = %v; want it stopped without an error", err, machine.devices == nil)
			}
			// startFrom starts the volume from the partitions at every second slot.
			startFrom := func(firstSlot int) error {
				candidates := make([]blkid.DeviceInfo, 0, tt.stripeWidth)
				for slot := firstSlot; slot < len(uuids); slot += 2 {
					candidates = append(candidates, blkid.DeviceInfo{Name: fmt.Sprintf("nvme%dn1", slot), PartitionUUID: uuids[slot], MDUUID: volumeid.GetMDDeviceUUID(volumeID)})
				}
				_, startErr := volume.AssembleMDDevice(devicecache.NewContext(context.Background()), k8sClient, doubleFailureOwner, volumeID, "md", "internal", nil, candidates)

				return startErr
			}

			err = startFrom(0)
			if !errors.Is(err, volume.ErrFreshnessFenced) || machine.assembledFrom != nil {
				t.Fatalf("start from node-a alone: err = %v, mdadm got %v; want ErrFreshnessFenced and no mdadm call", err, machine.assembledFrom)
			}
			err = startFrom(1)
			if err != nil || len(machine.assembledFrom) != tt.stripeWidth {
				t.Fatalf("start from node-b alone: err = %v, mdadm got %v; want a start from its %d partitions", err, machine.assembledFrom, tt.stripeWidth)
			}
		})
	}
}
