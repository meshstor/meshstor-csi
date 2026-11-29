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

// The owner's only member is still serving in_sync at the entry's slot, but
// its identity could not be read, so the UUID match left the entry Missing
// until the timer ran out. The expiry must not delete a live member: it marks
// the entry WantReplacement so the data is copied off the unidentifiable
// partition first and the old member leaves through the replacement flow.
//
//nolint:paralleltest // gomonkey patches global functions
func TestRequestMissingPartitions_ExpiredUnreadableHolderIsReplacedNotDeleted(t *testing.T) {
	volumeCR := expiredVolume(expiredEntry(testNodeA, 1, expiryLocalUUID, 0))
	mdDevice := blkid.DeviceInfo{
		Name: expiryMDName, MDMembers: map[string]string{"nvme0n1p1": "in_sync"},
		MDRaidDisks: 2, MDCopies: 2, MDMemberSlots: map[string]int{"nvme0n1p1": 0},
	}
	devices := []blkid.DeviceInfo{{
		Name: "nvme0n1p1", DeviceType: blkid.TypePartition, DeviceTransport: blkid.TransportNVME,
		PartitionUUID: "", MediaUnreadable: true, Holders: []string{expiryMDName}, MDState: "in_sync", Slot: 0, Column: 1,
	}}
	k8sClient := &k8s.Client{}
	applied := stubExpiryEnvironment(t, k8sClient, mdDevice, devices)

	nodes := map[string]nodeinfo.NodeInfo{testNodeA: {NodeID: testNodeA, Ready: true}}
	err := requestMissingPartitionsForVolume(context.Background(), k8sClient, volumeCR, testNodeA, nodes)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(*applied) != 1 || (*applied)[0].PartitionUUID != expiryLocalUUID || (*applied)[0].State != k8s.StateWantReplacement {
		t.Fatalf("applied = %+v, want exactly {%s, WantReplacement}: the only copy is a live member whose identity is unreadable", *applied, expiryLocalUUID)
	}
}

// Two unreadable holders share the entry's slot (a replacement in flight), so
// the entry cannot be attributed: it is held Missing, never Deleting.
//
//nolint:paralleltest // gomonkey patches global functions
func TestRequestMissingPartitions_AmbiguousUnreadableHoldersHoldTheEntry(t *testing.T) {
	volumeCR := expiredVolume(expiredEntry(testNodeA, 1, expiryLocalUUID, 0))
	mdDevice := blkid.DeviceInfo{
		Name: expiryMDName, MDMembers: map[string]string{"nvme0n1p1": "in_sync,want_replacement", "nvme1n1p1": "spare,replacement"},
		MDRaidDisks: 2, MDCopies: 2, MDMemberSlots: map[string]int{"nvme0n1p1": 0, "nvme1n1p1": 0},
	}
	unreadable := func(name, mdState string) blkid.DeviceInfo {
		return blkid.DeviceInfo{
			Name: name, DeviceType: blkid.TypePartition, DeviceTransport: blkid.TransportNVME,
			PartitionUUID: "", MediaUnreadable: true, Holders: []string{expiryMDName}, MDState: mdState, Slot: 0, Column: 1,
		}
	}
	k8sClient := &k8s.Client{}
	applied := stubExpiryEnvironment(t, k8sClient, mdDevice, []blkid.DeviceInfo{unreadable("nvme0n1p1", "in_sync,want_replacement"), unreadable("nvme1n1p1", "spare,replacement")})

	nodes := map[string]nodeinfo.NodeInfo{testNodeA: {NodeID: testNodeA, Ready: true}}
	err := requestMissingPartitionsForVolume(context.Background(), k8sClient, volumeCR, testNodeA, nodes)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(*applied) != 0 {
		t.Fatalf("applied = %+v, want nothing: an entry that may be either unreadable holder is held, not deleted", *applied)
	}
}

// A remote entry is identified by its nguid; an unreadable local holder is
// never its member, so a remote entry keeps expiring to Deleting.
//
//nolint:paralleltest // gomonkey patches global functions
func TestRequestMissingPartitions_RemoteEntryStillExpiresBesideUnreadableLocalHolder(t *testing.T) {
	fresh := metav1.Time{Time: time.Now().Add(-time.Minute)}
	local := meshstorv1.MeshStorVolumePartition{NodeID: testNodeA, NVMEoFNamespaceID: 1, PartitionUUID: expiryLocalUUID, State: k8s.StateSynced, UpdatedAt: &fresh}
	volumeCR := expiredVolume(local, expiredEntry("node-b", 2, expiryRemoteUUID, 0))
	volumeCR.Spec.ReplicaCount = 2
	mdDevice := blkid.DeviceInfo{
		Name: expiryMDName, MDMembers: map[string]string{"nvme0n1p1": "in_sync"},
		MDRaidDisks: 2, MDCopies: 2, MDMemberSlots: map[string]int{"nvme0n1p1": 0},
	}
	devices := []blkid.DeviceInfo{{
		Name: "nvme0n1p1", DeviceType: blkid.TypePartition, DeviceTransport: blkid.TransportNVME,
		PartitionUUID: "", MediaUnreadable: true, Holders: []string{expiryMDName}, MDState: "in_sync", Slot: 0, Column: 1,
	}}
	k8sClient := &k8s.Client{}
	applied := stubExpiryEnvironment(t, k8sClient, mdDevice, devices)

	nodes := map[string]nodeinfo.NodeInfo{testNodeA: {NodeID: testNodeA, Ready: true}, "node-b": {NodeID: "node-b", Ready: true}}
	err := requestMissingPartitionsForVolume(context.Background(), k8sClient, volumeCR, testNodeA, nodes)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(*applied) < 1 || (*applied)[0].PartitionUUID != expiryRemoteUUID || (*applied)[0].State != k8s.StateDeleting {
		t.Fatalf("applied = %+v, want the remote entry's Missing→Deleting first", *applied)
	}
}

// A WantReplacement entry is a copy on its way out and must not count as its
// node's copy: a member the expiry marked has nothing else of its node
// Deleting, so unless the mark itself opens the deficit no replacement copy
// is ever provisioned. The owner becomes a deficit node and a fresh node is
// requested, exactly as for a doomed copy.
//
//nolint:paralleltest // gomonkey patches global functions
func TestRequestMissingPartitions_WantReplacementCopyOpensTheDeficit(t *testing.T) {
	fresh := metav1.Time{Time: time.Now().Add(-time.Minute)}
	slot := 0
	owner := meshstorv1.MeshStorVolumePartition{NodeID: testNodeA, NVMEoFNamespaceID: 1, PartitionUUID: expiryLocalUUID, State: k8s.StateWantReplacement, UpdatedAt: &fresh, Slot: &slot}
	remote := meshstorv1.MeshStorVolumePartition{NodeID: "node-b", NVMEoFNamespaceID: 2, PartitionUUID: expiryRemoteUUID, State: k8s.StateSynced, UpdatedAt: &fresh}
	volumeCR := expiredVolume(owner, remote)
	volumeCR.Spec.ReplicaCount = 2

	var applied []meshstorv1.MeshStorVolumePartition
	k8sClient := &k8s.Client{}
	patches := gomonkey.ApplyMethodFunc(k8sClient, "ApplyVolumeIntentPartition",
		func(_ context.Context, _ string, partition meshstorv1.MeshStorVolumePartition) error {
			applied = append(applied, partition)

			return nil
		})
	patches.ApplyMethodFunc(k8sClient, "UpdateVolumeNodeLabels",
		func(_ context.Context, _ *meshstorv1.MeshStorVolume) error { return nil })
	t.Cleanup(patches.Reset)
	patches.ApplyFunc(nodeinfo.ScoreNodes,
		func(_ context.Context, _ map[string]nodeinfo.NodeInfo, _ string, _ uint64, _ int, _ uint16) []nodeinfo.NodeScore {
			return []nodeinfo.NodeScore{{NodeID: testNodeC, HasEnoughSpace: true}}
		})

	nodes := map[string]nodeinfo.NodeInfo{testNodeA: {NodeID: testNodeA, Ready: true}, "node-b": {NodeID: "node-b", Ready: true}, testNodeC: {NodeID: testNodeC, Ready: true}}
	err := requestMissingPartitionsForVolume(context.Background(), k8sClient, volumeCR, testNodeA, nodes)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !appliedHasRequest(applied, testNodeC) {
		t.Fatalf("applied = %+v, want a {%s, Requested} copy: the owner's WantReplacement member is not a copy to count on", applied, testNodeC)
	}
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

// expiryRecord is node-b's record of expiryRemoteUUID, quarantined an hour ago.
func expiryRecord() meshstorv1.MeshStorVolumePartition {
	return meshstorv1.MeshStorVolumePartition{
		NodeID: "node-b", PartitionUUID: expiryRemoteUUID, State: k8s.StateSplitBrain,
		UpdatedAt: &metav1.Time{Time: time.Now().Add(-time.Hour)},
	}
}

// A record is not an entry: however old, step 1 never expires it or writes
// anything for its partition (review finding 15).
//
//nolint:paralleltest // gomonkey patches global functions
func TestRequestMissingPartitions_QuarantinedIsNeverExpired(t *testing.T) {
	fresh := metav1.Time{Time: time.Now().Add(-time.Minute)}
	local := meshstorv1.MeshStorVolumePartition{NodeID: testNodeA, NVMEoFNamespaceID: 1, PartitionUUID: expiryLocalUUID, State: k8s.StateSynced, UpdatedAt: &fresh}
	volumeCR := expiredVolume(local)
	volumeCR.Status.QuarantinedPartitions = []meshstorv1.MeshStorVolumePartition{expiryRecord()}
	mdDevice := blkid.DeviceInfo{
		Name: expiryMDName, MDMembers: map[string]string{"nvme0n1p1": "in_sync"},
		MDRaidDisks: 2, MDCopies: 2, MDMemberSlots: map[string]int{"nvme0n1p1": 0},
	}
	devices := []blkid.DeviceInfo{{
		Name: "nvme0n1p1", DeviceType: blkid.TypePartition, DeviceTransport: blkid.TransportNVME,
		PartitionUUID: expiryLocalUUID, Holders: []string{expiryMDName}, MDState: "in_sync", Slot: 0, Column: 1,
	}}
	k8sClient := &k8s.Client{}
	applied := stubExpiryEnvironment(t, k8sClient, mdDevice, devices)

	nodes := map[string]nodeinfo.NodeInfo{testNodeA: {NodeID: testNodeA, Ready: true}}
	err := requestMissingPartitionsForVolume(context.Background(), k8sClient, volumeCR, testNodeA, nodes)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	for _, partition := range *applied {
		if partition.PartitionUUID == expiryRemoteUUID {
			t.Fatalf("applied %+v: a quarantined partition is never expired", partition)
		}
	}
}
