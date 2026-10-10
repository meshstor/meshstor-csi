// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package reconciler //nolint:testpackage // tests unexported functions

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/nodeinfo"
	"github.com/meshstor/meshstor-csi/internal/volumeid"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

const (
	expiryLocalUUID  = "77777701-aaaa-44a4-9b2a-07d927c803a7"
	expiryRemoteUUID = "77777701-bbbb-44a4-9b2a-07d927c803a7"
	expiryMDName     = "md0"
	expiryVolumeName = "pvc-0000eeee-eeee-4ee4-9ee2-07d927c803a7"
)

// expiredVolume is a replicaCount=1 volume staged on testNodeA whose only
// member's entry has been Missing for longer than memberMissingTimeout.
func expiredVolume(entries ...meshstorv1.MeshStorVolumePartition) *meshstorv1.MeshStorVolume {
	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Name = expiryVolumeName
	volumeCR.Spec.ReplicaCount = 1
	volumeCR.Spec.StripeWidth = 1
	volumeCR.Spec.Capacity = *resource.NewQuantity(1<<30, resource.BinarySI)
	volumeCR.Spec.MemberMissingTimeout = 900
	volumeCR.Spec.NVMEoFNamespaceIDs = []uint32{1, 2}
	volumeCR.Status.NodeName = testNodeA
	volumeCR.Status.Partitions = entries

	return volumeCR
}

func expiredEntry(nodeID string, nsid uint32, partitionUUID string, slot int) meshstorv1.MeshStorVolumePartition {
	expired := metav1.Time{Time: time.Now().Add(-20 * time.Minute)}
	column := 1

	return meshstorv1.MeshStorVolumePartition{NodeID: nodeID, NVMEoFNamespaceID: nsid, PartitionUUID: partitionUUID, State: k8s.StateMissing, UpdatedAt: &expired, Slot: &slot, Column: &column}
}

// stubExpiryEnvironment patches the intent apply (recording every transition),
// node scoring (no fresh node), and the owner's device scan, with the live
// array faked among the devices.
func stubExpiryEnvironment(t *testing.T, k8sClient *k8s.Client, mdDevice blkid.DeviceInfo, devices []blkid.DeviceInfo) *[]meshstorv1.MeshStorVolumePartition {
	t.Helper()
	applied := &[]meshstorv1.MeshStorVolumePartition{}
	patches := gomonkey.ApplyMethodFunc(k8sClient, "ApplyVolumeIntentPartition",
		func(_ context.Context, _ string, partition meshstorv1.MeshStorVolumePartition) error {
			*applied = append(*applied, partition)

			return nil
		})
	t.Cleanup(patches.Reset)
	patches.ApplyFunc(nodeinfo.ScoreNodes,
		func(_ context.Context, _ map[string]nodeinfo.NodeInfo, _ string, _ uint64, _ int, _ uint16) []nodeinfo.NodeScore {
			return nil
		})
	mdDevice.DeviceType = blkid.TypeMD
	mdDevice.MDUUID = volumeid.GetMDDeviceUUID(expiryVolumeName)
	scan := append(slices.Clone(devices), mdDevice)
	patches.ApplyFunc(devicecache.GetDevices,
		func(_ context.Context) ([]blkid.DeviceInfo, error) { return scan, nil })

	return applied
}

// The owner's array is not serving (no in_sync member), so nothing can be
// shown about an entry absent past the timeout: the reconciler evicts the
// pods and stops such an array before kubelet's unstage clears the owner, and
// in that window the remote copy may be the only intact one. Nothing is
// applied — no Deleting, and no request either, since a held entry still
// counts as its node's copy.
//
//nolint:paralleltest // gomonkey patches global functions
func TestRequestMissingPartitions_HoldsExpiredEntriesWithoutServingArray(t *testing.T) {
	fresh := metav1.Time{Time: time.Now().Add(-time.Minute)}
	local := meshstorv1.MeshStorVolumePartition{NodeID: testNodeA, NVMEoFNamespaceID: 1, PartitionUUID: expiryLocalUUID, State: k8s.StateFaulty, UpdatedAt: &fresh}
	volumeCR := expiredVolume(local, expiredEntry("node-b", 2, expiryRemoteUUID, 1))
	volumeCR.Spec.ReplicaCount = 2
	mdDevice := blkid.DeviceInfo{Name: expiryMDName, MDMembers: map[string]string{"nvme0n1p1": "faulty"}}
	devices := []blkid.DeviceInfo{{
		Name: "nvme0n1p1", DeviceType: blkid.TypePartition, DeviceTransport: blkid.TransportNVME,
		PartitionUUID: expiryLocalUUID, Holders: []string{expiryMDName}, MDState: "faulty", Slot: 0, Column: 1,
	}}
	k8sClient := &k8s.Client{}
	applied := stubExpiryEnvironment(t, k8sClient, mdDevice, devices)

	nodes := map[string]nodeinfo.NodeInfo{testNodeA: {NodeID: testNodeA, Ready: true}, "node-b": {NodeID: "node-b", Ready: true}}
	err := requestMissingPartitionsForVolume(context.Background(), k8sClient, volumeCR, testNodeA, nodes)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(*applied) != 0 {
		t.Fatalf("applied = %+v, want nothing: without a serving array no entry can be shown absent", *applied)
	}
}
