// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package csidriver //nolint:testpackage // drives the unexported nodeServer

import (
	"context"
	"fmt"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/mdraid"
	"github.com/meshstor/meshstor-csi/internal/volume"
	"github.com/meshstor/meshstor-csi/internal/volumeid"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/test/testenv"
)

const lateStatsMDDevice = "md101"

// lateStatsScan is a device scan on the owner: every mirror column has one
// partition of node-a and one of node-b, and node-a's read stateOnA.
func lateStatsScan(volumeID string, partitions []meshstorv1.MeshStorVolumePartition, stateOnA string) []blkid.DeviceInfo {
	mdDevice := blkid.DeviceInfo{
		Name: lateStatsMDDevice, DeviceType: blkid.TypeMD10, MDUUID: volumeid.GetMDDeviceUUID(volumeID), MDState: "clean", MDAction: mdraid.MDActionIdle,
		MDRaidDisks: len(partitions), MDCopies: 2, MDMembers: map[string]string{}, MDMemberSlots: map[string]int{},
	}
	devices := make([]blkid.DeviceInfo, 0, len(partitions)+1)
	for slot, partition := range partitions {
		device := blkid.DeviceInfo{
			Name: fmt.Sprintf("nvme%dn1", slot), PartitionUUID: partition.PartitionUUID, MDUUID: mdDevice.MDUUID,
			Holders: []string{mdDevice.Name}, MDState: mdraid.MemberStateInSync, Slot: slot, Column: slot/2 + 1,
		}
		if partition.NodeID == "node-a" && stateOnA != mdraid.MemberStateInSync {
			device.MDState, device.Slot, device.Column = stateOnA, -1, blkid.ColumnNone
		} else {
			mdDevice.MDMemberSlots[device.Name] = slot
		}
		mdDevice.MDMembers[device.Name] = device.MDState
		devices = append(devices, device)
	}

	return append(devices, mdDevice)
}

// node-a's partitions fail after a stats call has scanned the devices, and
// the owner ranks them below node-b's before that call writes. The call must
// not write its old scan over those ranks: with equal ranks the volume could
// start from node-a alone, without the last writes.
//
//nolint:funlen,paralleltest // one flat fixture; gomonkey patches process-global state
func TestNodeGetVolumeStatsLeavesRanksThatChangedAfterItsScan(t *testing.T) {
	for _, stripeWidth := range []int{1, 2} {
		t.Run(fmt.Sprintf("stripeWidth %d", stripeWidth), func(t *testing.T) {
			ctx := context.Background()
			apiClient := testenv.Start(t)
			node := &nodeServer{k8sClient: k8s.NewClient(apiClient), nodeID: "node-c"}
			volumeID := fmt.Sprintf("pvc-458809c8-9d47-495f-ba1e-14a844a5e10%d", stripeWidth)
			volumeCR := &meshstorv1.MeshStorVolume{
				ObjectMeta: metav1.ObjectMeta{Name: volumeID},
				Spec: meshstorv1.MeshStorVolumeSpec{
					Capacity: *resource.NewQuantity(1<<30, resource.BinarySI), ReplicaCount: 2, StripeWidth: stripeWidth, NVMEoFNamespaceIDs: []uint32{1, 2, 3, 4},
				},
			}
			require.NoError(t, apiClient.Create(ctx, volumeCR))
			volumeCR.Status.NodeName = node.nodeID
			for slot := range 2 * stripeWidth {
				partitionUUID, _, err := volumeid.NewReplacementPartitionIdentity(volumeID, slot/2+1, nil)
				require.NoError(t, err)
				volumeCR.Status.Partitions = append(volumeCR.Status.Partitions, meshstorv1.MeshStorVolumePartition{
					NodeID: []string{"node-a", "node-b"}[slot%2], NVMEoFNamespaceID: uint32(slot + 1), PartitionUUID: partitionUUID, State: k8s.StateCreated, //nolint:gosec // 1 to 4
				})
			}
			require.NoError(t, apiClient.Status().Update(ctx, volumeCR))

			stateOnA := mdraid.MemberStateInSync
			afterScan := func() {}
			patches := gomonkey.NewPatches()
			t.Cleanup(patches.Reset)
			patches.ApplyFunc(blkid.ProcessAllDevices, func(context.Context) ([]blkid.DeviceInfo, error) {
				devices := lateStatsScan(volumeID, volumeCR.Status.Partitions, stateOnA)
				change := afterScan
				afterScan = func() {} // the change scans too
				change()

				return devices, nil
			})
			patches.ApplyFunc(volume.IsMountedDeviceAndPath, func(string, string) (bool, error) { return true, nil })
			patches.ApplyFunc(blkid.GetMDDeviceSyncedPercent, func(string) float64 { return 0 })
			patches.ApplyFunc(volume.GetVolumeUsage, func(string) ([]*csi.VolumeUsage, error) { return nil, nil })
			partitionsAfterStats := func() []meshstorv1.MeshStorVolumePartition {
				_, err := node.NodeGetVolumeStats(devicecache.NewContext(ctx), &csi.NodeGetVolumeStatsRequest{VolumeId: volumeID, VolumePath: "/mount"})
				require.NoError(t, err)
				after := &meshstorv1.MeshStorVolume{}
				require.NoError(t, apiClient.Get(ctx, client.ObjectKey{Name: volumeID}, after))
				require.Len(t, after.Status.Partitions, 2*stripeWidth)

				return after.Status.Partitions
			}

			for _, partition := range partitionsAfterStats() {
				require.Equal(t, int64(1), k8s.GenerationValue(partition), "%s in sync", partition.NodeID)
			}

			afterScan = func() {
				stateOnA = "faulty"
				require.NoError(t, node.k8sClient.DemoteNotInSyncPartitions(devicecache.NewContext(ctx), volumeID, node.nodeID, lateStatsMDDevice))
			}
			late := partitionsAfterStats()
			for slot := 0; slot < len(late); slot += 2 {
				assert.Less(t, k8s.GenerationValue(late[slot]), k8s.GenerationValue(late[slot+1]), "column %d: node-a's partition misses writes", slot/2+1)
			}

			stateOnA = "spare"
			for slot, partition := range partitionsAfterStats() {
				want := []string{k8s.StateSyncing, k8s.StateSynced}[slot%2]
				assert.Equal(t, want, partition.State, "the next call writes what it sees, %s", partition.NodeID)
			}

			// They fail, are complete again, and fail once more while a call
			// waits. The msvol has them Faulty and below since the first failure,
			// so nothing in it tells that call that its scan is old.
			fail := func() {
				stateOnA = "faulty"
				require.NoError(t, node.k8sClient.DemoteNotInSyncPartitions(devicecache.NewContext(ctx), volumeID, node.nodeID, lateStatsMDDevice))
			}
			fail()
			partitionsAfterStats()
			stateOnA = mdraid.MemberStateInSync
			afterScan = fail
			for slot, late := 0, partitionsAfterStats(); slot < len(late); slot += 2 {
				assert.Less(t, k8s.GenerationValue(late[slot]), k8s.GenerationValue(late[slot+1]), "column %d: node-a's partition failed again", slot/2+1)
			}

			// The call after the first one that sees them complete can be late too.
			stateOnA = mdraid.MemberStateInSync
			partitionsAfterStats()
			afterScan = fail
			for slot, late := 0, partitionsAfterStats(); slot < len(late); slot += 2 {
				assert.Less(t, k8s.GenerationValue(late[slot]), k8s.GenerationValue(late[slot+1]), "column %d: node-a's partition failed a third time", slot/2+1)
			}

			stateOnA = mdraid.MemberStateInSync
			partitionsAfterStats()
			for slot, back := 0, partitionsAfterStats(); slot < len(back); slot += 2 {
				assert.Equal(t, k8s.StateSynced, back[slot].State, "column %d: node-a's partition stays complete", slot/2+1)
				assert.Equal(t, k8s.GenerationValue(back[slot+1]), k8s.GenerationValue(back[slot]), "column %d: level again", slot/2+1)
			}
		})
	}
}
