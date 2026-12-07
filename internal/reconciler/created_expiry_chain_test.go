// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package reconciler //nolint:testpackage // uses shared unexported fixtures

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/mdraid"
	"github.com/meshstor/meshstor-csi/internal/nodeinfo"
	"github.com/meshstor/meshstor-csi/internal/volume"
	"github.com/meshstor/meshstor-csi/internal/volumelock"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

// Node-c holds a Created column-1 partition that reads blank and no column-2
// partition at all: once both are old, the owner retires them and the deficit
// step asks the free node-d for a whole copy.
//
//nolint:paralleltest // gomonkey patches global functions
func TestCreatedExpiry_OpensTheDeficitForAFreeNode(t *testing.T) {
	old := metav1.Time{Time: time.Now().Add(-20 * time.Minute)}
	entryC1 := memberEntry(testNodeC, "cccc", 1, k8s.StateCreated)
	entryC2 := memberEntry(testNodeC, "cccc", 2, k8s.StateCreated)
	entryC1.UpdatedAt = &old
	entryC2.UpdatedAt = &old
	volumeCR := pendingVolume(2, fullCopy(testNodeA, "aaaa", 2)...)
	volumeCR.Status.Partitions = append(volumeCR.Status.Partitions, entryC1, entryC2)

	deviceC1 := blkid.DeviceInfo{
		Name: "nvme9n1", DeviceType: blkid.TypeDisk, DeviceTransport: blkid.TransportNVMEoF, PartitionUUID: entryC1.PartitionUUID,
		NVMEoFQualifiedName: blkid.NVMEoFSubsystemPrefix + ":tcp:" + testNodeC + ":" + testNodeA,
		Size:                1 << 30, Slot: -1, Column: blkid.ColumnNone,
	}
	mdDevice := blkid.DeviceInfo{
		Name: "md0", MDAction: "idle", MDState: "clean", MDRaidDisks: 4, MDCopies: 2, Size: 2 << 30,
		MDMembers:     map[string]string{"a1": mdraid.MemberStateInSync, "a2": mdraid.MemberStateInSync},
		MDMemberSlots: map[string]int{"a1": 0, "a2": 2},
	}
	k8sClient := &k8s.Client{}
	rec := recordRequestWrites(t, k8sClient, testNodeC, testNodeD)
	patches := gomonkey.ApplyFunc(blkid.GetDeviceHolders, func(_ string, _ bool) []string { return nil })
	t.Cleanup(patches.Reset)
	patches.ApplyFunc(blkid.MDDeviceMembersFromDir, func(string) (map[string]string, map[string]int) { return map[string]string{}, map[string]int{} })
	patches.ApplyMethod(reflect.TypeFor[*blkid.DeviceInfo](), "ExamineMDSuperblock",
		func(_ *blkid.DeviceInfo, _ context.Context) (blkid.MDSuperblock, error) {
			return blkid.MDSuperblock{Events: blkid.EventsNone}, nil
		})
	ctx := devicecache.NewContext(context.Background())
	devicecache.Preload(ctx, []blkid.DeviceInfo{deviceC1})

	err := volume.ExpireCreatedPartitions(ctx, k8sClient, &volumelock.Map{}, volumeCR, testNodeA, mdDevice)
	require.NoError(t, err)
	nodes := map[string]nodeinfo.NodeInfo{testNodeA: {Ready: true}, testNodeC: {Ready: false}, testNodeD: {Ready: true}}
	err = requestMissingPartitionsForVolume(ctx, k8sClient, volumeCR, testNodeA, nodes)
	require.NoError(t, err)

	deleting := map[string]bool{}
	for _, applied := range rec.applied {
		if applied.State == k8s.StateDeleting {
			deleting[applied.PartitionUUID] = true
		}
	}
	require.True(t, deleting[entryC1.PartitionUUID])
	require.True(t, deleting[entryC2.PartitionUUID])
	require.Equal(t, 2, countRequestsOn(rec.applied, testNodeD))
	require.Equal(t, 0, countRequestsOn(rec.applied, testNodeC))
}
