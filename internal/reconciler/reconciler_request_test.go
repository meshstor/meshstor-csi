// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package reconciler //nolint:testpackage // tests unexported functions

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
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
	testNodeA             = "node-a"
	testNodeC             = "node-c"
	testNodeD             = "node-d"
	testNodeE             = "node-e"
	testRequestVolumeName = "pvc-0000aaaa-aaaa-4aa4-9aa2-07d927c803a7"
)

// requestRecorder holds the k8s writes of requestMissingPartitionsForVolume runs.
type requestRecorder struct {
	applied    []meshstorv1.MeshStorVolumePartition
	marked     map[string]string // partition UUID -> state passed to RequestVolumePartitionStateUpdate
	relabels   int               // UpdateVolumeNodeLabels calls
	relabelErr error             // returned by the patched UpdateVolumeNodeLabels
}

// recordRequestWrites patches ApplyVolumeIntentPartition, RequestVolumePartitionStateUpdate and
// UpdateVolumeNodeLabels on k8sClient into the returned recorder, and nodeinfo.ScoreNodes to offer
// offered (in order, HasEnoughSpace) on every call; patches are reset on t.Cleanup.
func recordRequestWrites(t *testing.T, k8sClient *k8s.Client, offered ...string) *requestRecorder {
	t.Helper()
	rec := &requestRecorder{marked: make(map[string]string)}
	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	patches.ApplyMethodFunc(k8sClient, "ApplyVolumeIntentPartition",
		func(_ context.Context, _ string, partition meshstorv1.MeshStorVolumePartition) error {
			rec.applied = append(rec.applied, partition)

			return nil
		})
	patches.ApplyMethodFunc(k8sClient, "RequestVolumePartitionStateUpdate",
		func(_ context.Context, _ *meshstorv1.MeshStorVolume, partitionUUID string, state string) error {
			rec.marked[partitionUUID] = state

			return nil
		})
	patches.ApplyMethodFunc(k8sClient, "UpdateVolumeNodeLabels",
		func(_ context.Context, _ *meshstorv1.MeshStorVolume) error {
			rec.relabels++

			return rec.relabelErr
		})
	patches.ApplyFunc(nodeinfo.ScoreNodes,
		func(_ context.Context, _ map[string]nodeinfo.NodeInfo, _ string, _ uint64, _ int, _ uint16) []nodeinfo.NodeScore {
			scores := make([]nodeinfo.NodeScore, 0, len(offered))
			for _, nodeID := range offered {
				scores = append(scores, nodeinfo.NodeScore{NodeID: nodeID, HasEnoughSpace: true, Latency: time.Millisecond})
			}

			return scores
		})

	return rec
}

// countRequestsOn returns how many StateRequested applies applied holds for nodeID.
func countRequestsOn(applied []meshstorv1.MeshStorVolumePartition, nodeID string) int {
	count := 0
	for _, partition := range applied {
		if partition.NodeID == nodeID && partition.State == k8s.StateRequested {
			count++
		}
	}

	return count
}

// pendingVolume is a replicaCount=2 volume of the given stripeWidth owned by
// testNodeA, holding entries.
func pendingVolume(stripeWidth int, entries ...meshstorv1.MeshStorVolumePartition) *meshstorv1.MeshStorVolume {
	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Name = testRequestVolumeName
	volumeCR.Spec.ReplicaCount = 2
	volumeCR.Spec.StripeWidth = stripeWidth
	volumeCR.Spec.Capacity = *resource.NewQuantity(1<<30, resource.BinarySI) // 1 GiB
	volumeCR.Spec.MemberMissingTimeout = 900
	volumeCR.Spec.NVMEoFNamespaceIDs = []uint32{1, 2, 3, 4}
	volumeCR.Status.NodeName = testNodeA
	volumeCR.Status.Partitions = entries

	return volumeCR
}

// memberEntry is a carved member of nodeID in column, with a parsable
// partition UUID whose second group is fragment.
func memberEntry(nodeID string, fragment string, column int, state string) meshstorv1.MeshStorVolumePartition {
	now := metav1.Time{Time: time.Now()}

	return meshstorv1.MeshStorVolumePartition{
		NodeID:            nodeID,
		PartitionUUID:     fmt.Sprintf("777777%02d-%s-44a4-9b2a-07d927c803a7", column, fragment),
		NVMEoFNamespaceID: uint32(column), //nolint:gosec // small test value
		State:             state,
		UpdatedAt:         &now,
	}
}

// fullCopy is a Synced member of nodeID in every column 1..stripeWidth.
func fullCopy(nodeID string, fragment string, stripeWidth int) []meshstorv1.MeshStorVolumePartition {
	entries := make([]meshstorv1.MeshStorVolumePartition, 0, stripeWidth)
	for column := 1; column <= stripeWidth; column++ {
		entries = append(entries, memberEntry(nodeID, fragment, column, k8s.StateSynced))
	}

	return entries
}

// mdDeviceScan is a device scan that holds the volume's running md array, with
// room for three partitions per column, and the device of each of its members:
// every partition of members that has a UUID, faulty when its state is Faulty,
// in_sync otherwise.
func mdDeviceScan(volumeCR *meshstorv1.MeshStorVolume, members ...meshstorv1.MeshStorVolumePartition) []blkid.DeviceInfo {
	const copies = 3
	mdDevice := blkid.DeviceInfo{
		Name: "md0", DeviceType: blkid.TypeMD, MDUUID: volumeid.GetMDDeviceUUID(volumeCR.Name),
		MDMembers: make(map[string]string), MDMemberSlots: make(map[string]int),
		MDRaidDisks: volumeCR.Spec.StripeWidth * copies, MDCopies: copies,
	}
	scan := make([]blkid.DeviceInfo, 0, len(members)+1)
	membersInColumn := make(map[int]int)
	for index, partition := range members {
		if partition.PartitionUUID == "" {
			continue
		}
		column := int(partition.NVMEoFNamespaceID)
		device := blkid.DeviceInfo{
			Name: fmt.Sprintf("nvme%dn1", index), DeviceType: blkid.TypeDisk, DeviceTransport: blkid.TransportNVMEoF,
			PartitionUUID: partition.PartitionUUID, Holders: []string{mdDevice.Name}, MDState: "in_sync",
		}
		if partition.State == k8s.StateFaulty {
			device.MDState = "faulty"
		} else {
			mdDevice.MDMemberSlots[device.Name] = (column-1)*copies + membersInColumn[column]
			membersInColumn[column]++
		}
		mdDevice.MDMembers[device.Name] = device.MDState
		scan = append(scan, device)
	}

	return append(scan, mdDevice)
}

// stubDeviceScan makes every device scan return scan until the test ends.
func stubDeviceScan(t *testing.T, scan []blkid.DeviceInfo) {
	t.Helper()
	patches := gomonkey.ApplyFunc(devicecache.GetDevices,
		func(_ context.Context) ([]blkid.DeviceInfo, error) { return scan, nil })
	t.Cleanup(patches.Reset)
}

// requestedEntry is a not-yet-carved request (empty UUID) on nodeID, stamped
// at (nil allowed).
func requestedEntry(nodeID string, nsid uint32, at *metav1.Time) meshstorv1.MeshStorVolumePartition {
	return meshstorv1.MeshStorVolumePartition{NodeID: nodeID, NVMEoFNamespaceID: nsid, State: k8s.StateRequested, UpdatedAt: at}
}

// appliedHasRequest reports whether applied contains a StateRequested apply on
// nodeID. A doomed deficit node's surviving member is marked WantReplacement
// after provisioning, so the fresh request is no longer guaranteed to be the
// final apply — assert on its presence, not its position.
func appliedHasRequest(applied []meshstorv1.MeshStorVolumePartition, nodeID string) bool {
	for _, partition := range applied {
		if partition.NodeID == nodeID && partition.State == k8s.StateRequested {
			return true
		}
	}

	return false
}

//nolint:paralleltest,funlen // gomonkey patches global functions
func TestRequestMissingPartitions_ExpireTimedOutMissing(t *testing.T) {
	ctx := context.Background()
	expired := metav1.Time{Time: time.Now().Add(-20 * time.Minute)}
	fresh := metav1.Time{Time: time.Now().Add(-1 * time.Minute)}

	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Name = testRequestVolumeName
	volumeCR.Spec.ReplicaCount = 2
	volumeCR.Spec.StripeWidth = 1
	volumeCR.Spec.Capacity = *resource.NewQuantity(1<<30, resource.BinarySI) // 1 GiB
	volumeCR.Spec.MemberMissingTimeout = 900
	volumeCR.Spec.NVMEoFNamespaceIDs = []uint32{1, 2}
	volumeCR.Status.NodeName = testNodeA
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: testNodeA, PartitionUUID: "uuid-a", State: k8s.StateSynced, UpdatedAt: &fresh},
		{NodeID: "node-b", PartitionUUID: "uuid-b", State: k8s.StateMissing, UpdatedAt: &expired},
	}

	var applied []meshstorv1.MeshStorVolumePartition
	k8sClient := &k8s.Client{}

	patches := gomonkey.NewPatches()
	patches.ApplyMethodFunc(k8sClient, "ApplyVolumeIntentPartition",
		func(_ context.Context, _ string, partition meshstorv1.MeshStorVolumePartition) error {
			applied = append(applied, partition)
			return nil
		})
	patches.ApplyMethodFunc(k8sClient, "UpdateVolumeNodeLabels",
		func(_ context.Context, _ *meshstorv1.MeshStorVolume) error { return nil })
	patches.ApplyFunc(nodeinfo.ScoreNodes,
		func(_ context.Context, _ map[string]nodeinfo.NodeInfo, _ string, _ uint64, _ int, _ uint16) []nodeinfo.NodeScore {
			return []nodeinfo.NodeScore{{NodeID: testNodeC, HasEnoughSpace: true}}
		})
	// The owner's array is serving (an in_sync member): only then may the
	// expiry retire a member absent past the timeout.
	patches.ApplyFunc(devicecache.GetDevices,
		func(_ context.Context) ([]blkid.DeviceInfo, error) {
			return []blkid.DeviceInfo{{
				Name: expiryMDName, DeviceType: blkid.TypeMD, MDUUID: volumeid.GetMDDeviceUUID(testRequestVolumeName), MDMembers: map[string]string{"nvme0n1p1": "in_sync"},
				MDRaidDisks: 2, MDCopies: 2, MDMemberSlots: map[string]int{"nvme0n1p1": 0},
			}}, nil
		})
	t.Cleanup(patches.Reset)

	nodes := map[string]nodeinfo.NodeInfo{testNodeA: {}, testNodeC: {}}
	err := requestMissingPartitionsForVolume(ctx, k8sClient, volumeCR, testNodeA, nodes)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(applied) < 1 {
		t.Fatal("expected at least one partition apply")
	}

	// First apply persists Missing→Deleting transition for uuid-b
	if applied[0].PartitionUUID != "uuid-b" || applied[0].State != k8s.StateDeleting {
		t.Errorf("expected first apply = {uuid-b, Deleting}, got {%q, %q}",
			applied[0].PartitionUUID, applied[0].State)
	}

	// A StateRequested replacement must be requested on node-c (it need not be
	// the final apply: the local survivor is marked WantReplacement afterward).
	// Generation zeroing for such a new-at-key entry happens inside
	// ApplyVolumeIntentPartition and is pinned by the internal/k8s tests.
	if !appliedHasRequest(applied, testNodeC) {
		t.Errorf("expected a {node-c, Requested} apply, got %v", applied)
	}
}

//nolint:paralleltest // gomonkey patches global functions
func TestRequestMissingPartitions_ReplicaCountIncreased(t *testing.T) {
	ctx := context.Background()
	now := metav1.Time{Time: time.Now()}

	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Spec.ReplicaCount = 3 // increased from 2
	volumeCR.Spec.StripeWidth = 1
	volumeCR.Spec.Capacity = *resource.NewQuantity(1<<30, resource.BinarySI)
	volumeCR.Spec.MemberMissingTimeout = 900
	volumeCR.Spec.NVMEoFNamespaceIDs = []uint32{1, 2}
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: testNodeA, PartitionUUID: "uuid-a", State: k8s.StateSynced, UpdatedAt: &now},
		{NodeID: "node-b", PartitionUUID: "uuid-b", State: k8s.StateSynced, UpdatedAt: &now},
	}

	var applied []meshstorv1.MeshStorVolumePartition
	k8sClient := &k8s.Client{}

	patches := gomonkey.NewPatches()
	patches.ApplyMethodFunc(k8sClient, "ApplyVolumeIntentPartition",
		func(_ context.Context, _ string, partition meshstorv1.MeshStorVolumePartition) error {
			applied = append(applied, partition)
			return nil
		})
	patches.ApplyMethodFunc(k8sClient, "UpdateVolumeNodeLabels",
		func(_ context.Context, _ *meshstorv1.MeshStorVolume) error { return nil })
	patches.ApplyFunc(nodeinfo.ScoreNodes,
		func(_ context.Context, _ map[string]nodeinfo.NodeInfo, _ string, _ uint64, _ int, _ uint16) []nodeinfo.NodeScore {
			return []nodeinfo.NodeScore{{NodeID: testNodeC, HasEnoughSpace: true}}
		})
	t.Cleanup(patches.Reset)

	nodes := map[string]nodeinfo.NodeInfo{
		testNodeA: {},
		testNodeC: {},
	}

	err := requestMissingPartitionsForVolume(ctx, k8sClient, volumeCR, testNodeA, nodes)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	requestedCount := 0
	for _, p := range applied {
		if p.State == k8s.StateRequested {
			requestedCount++
		}
	}
	if requestedCount != 1 {
		t.Errorf("expected 1 StateRequested apply, got %d", requestedCount)
	}
	if !appliedHasRequest(applied, testNodeC) {
		t.Errorf("expected the StateRequested apply on node-c, got %v", applied)
	}
}

func TestRequestMissingPartitions_SkipsWhenReplacing(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	expired := metav1.Time{Time: time.Now().Add(-20 * time.Minute)}

	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Spec.ReplicaCount = 2
	volumeCR.Spec.StripeWidth = 1
	volumeCR.Spec.MemberMissingTimeout = 900
	volumeCR.Spec.NVMEoFNamespaceIDs = []uint32{1, 2}
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: testNodeA, PartitionUUID: "uuid-a", State: k8s.StateSynced, UpdatedAt: &expired},
		{NodeID: "node-b", PartitionUUID: "uuid-b", State: k8s.StateReplacing, UpdatedAt: &expired},
	}

	// hasReplacing=true: a replacement is already in progress, so the function
	// returns early without error and makes no API calls (nil client is safe here).
	err := requestMissingPartitionsForVolume(ctx, nil, volumeCR, testNodeA, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestRequestMissingPartitions_NoDeficit(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	now := metav1.Time{Time: time.Now()}

	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Spec.ReplicaCount = 2
	volumeCR.Spec.StripeWidth = 1
	volumeCR.Spec.MemberMissingTimeout = 900
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: testNodeA, PartitionUUID: "uuid-a", State: k8s.StateSynced, UpdatedAt: &now},
		{NodeID: "node-b", PartitionUUID: "uuid-b", State: k8s.StateSynced, UpdatedAt: &now},
	}

	// deficit = 2 - 2 = 0 → no action
	err := requestMissingPartitionsForVolume(ctx, nil, volumeCR, testNodeA, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

//nolint:paralleltest,funlen // gomonkey patches global functions
func TestRequestMissingPartitions_ExcludesExistingNodes(t *testing.T) {
	ctx := context.Background()
	expired := metav1.Time{Time: time.Now().Add(-20 * time.Minute)}
	now := metav1.Time{Time: time.Now()}

	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Spec.ReplicaCount = 2
	volumeCR.Spec.StripeWidth = 1
	volumeCR.Spec.Capacity = *resource.NewQuantity(1<<30, resource.BinarySI)
	volumeCR.Spec.MemberMissingTimeout = 900
	volumeCR.Spec.NVMEoFNamespaceIDs = []uint32{1, 2}
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: testNodeA, PartitionUUID: "uuid-a", State: k8s.StateSynced, UpdatedAt: &now},
		{NodeID: "node-b", PartitionUUID: "uuid-b", State: k8s.StateMissing, UpdatedAt: &expired},
	}

	var applied []meshstorv1.MeshStorVolumePartition
	k8sClient := &k8s.Client{}

	patches := gomonkey.NewPatches()
	patches.ApplyMethodFunc(k8sClient, "ApplyVolumeIntentPartition",
		func(_ context.Context, _ string, partition meshstorv1.MeshStorVolumePartition) error {
			applied = append(applied, partition)
			return nil
		})
	patches.ApplyMethodFunc(k8sClient, "UpdateVolumeNodeLabels",
		func(_ context.Context, _ *meshstorv1.MeshStorVolume) error { return nil })
	// ScoreNodes returns node-b (the missing one) and node-c
	// Only node-c should be selected because node-b has an existing partition
	patches.ApplyFunc(nodeinfo.ScoreNodes,
		func(_ context.Context, _ map[string]nodeinfo.NodeInfo, _ string, _ uint64, _ int, _ uint16) []nodeinfo.NodeScore {
			return []nodeinfo.NodeScore{
				{NodeID: "node-b", HasEnoughSpace: true},
				{NodeID: testNodeC, HasEnoughSpace: true},
			}
		})
	t.Cleanup(patches.Reset)

	nodes := map[string]nodeinfo.NodeInfo{
		testNodeA: {},
		"node-b":  {},
		testNodeC: {},
	}

	err := requestMissingPartitionsForVolume(ctx, k8sClient, volumeCR, testNodeA, nodes)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if appliedHasRequest(applied, "node-b") {
		t.Error("node-b should be excluded (has existing partition)")
	}
	if !appliedHasRequest(applied, testNodeC) {
		t.Errorf("expected a {node-c, Requested} apply, got %v", applied)
	}
}

//nolint:paralleltest // gomonkey patches global functions
func TestRequestMissingPartitions_NoReRequestWhenPending(t *testing.T) {
	fresh := metav1.Time{Time: time.Now().Add(-1 * time.Minute)}
	volumeCR := pendingVolume(1, append(fullCopy(testNodeA, "aaaa", 1), requestedEntry(testNodeC, 1, &fresh))...)
	k8sClient := &k8s.Client{}
	rec := recordRequestWrites(t, k8sClient, testNodeD)
	nodes := map[string]nodeinfo.NodeInfo{
		testNodeA: {NodeID: testNodeA, Ready: true},
		testNodeC: {NodeID: testNodeC, Ready: true},
		testNodeD: {NodeID: testNodeD, Ready: true},
	}

	// node-c's fresh request counts as the second copy: deficit = 2 - 2 = 0.
	err := requestMissingPartitionsForVolume(context.Background(), k8sClient, volumeCR, testNodeA, nodes)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(rec.applied) != 0 {
		t.Fatalf("expected no request while node-c's request is fresh, got %+v", rec.applied)
	}
}

//nolint:paralleltest // gomonkey patches global functions
func TestRequestMissingPartitions_DeletingOnLiveNode_NoAppend(t *testing.T) {
	ctx := context.Background()
	now := metav1.Time{Time: time.Now()}

	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Spec.ReplicaCount = 2
	volumeCR.Spec.StripeWidth = 1
	volumeCR.Spec.Capacity = *resource.NewQuantity(1<<30, resource.BinarySI)
	volumeCR.Spec.MemberMissingTimeout = 900
	volumeCR.Spec.NVMEoFNamespaceIDs = []uint32{1, 2}
	volumeCR.Status.NodeName = testNodeA
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: testNodeA, PartitionUUID: "uuid-a", State: k8s.StateSynced, UpdatedAt: &now},
		{NodeID: "node-b", PartitionUUID: "uuid-b", State: k8s.StateDeleting, UpdatedAt: &now},
	}

	var applied []meshstorv1.MeshStorVolumePartition
	k8sClient := &k8s.Client{}
	patches := gomonkey.NewPatches()
	patches.ApplyMethodFunc(k8sClient, "ApplyVolumeIntentPartition",
		func(_ context.Context, _ string, partition meshstorv1.MeshStorVolumePartition) error {
			applied = append(applied, partition)
			return nil
		})
	patches.ApplyFunc(nodeinfo.ScoreNodes,
		func(_ context.Context, _ map[string]nodeinfo.NodeInfo, _ string, _ uint64, _ int, _ uint16) []nodeinfo.NodeScore {
			return []nodeinfo.NodeScore{{NodeID: testNodeC, HasEnoughSpace: true}}
		})
	t.Cleanup(patches.Reset)

	nodes := map[string]nodeinfo.NodeInfo{
		testNodeA: {NodeID: testNodeA, Ready: true},
		"node-b":  {NodeID: "node-b", Ready: true},
		testNodeC: {NodeID: testNodeC, Ready: true},
	}
	err := requestMissingPartitionsForVolume(ctx, k8sClient, volumeCR, testNodeA, nodes)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(applied) != 0 {
		t.Fatalf("expected no applies (live owner should drain Deleting first), got %d: %+v", len(applied), applied)
	}
}

//nolint:paralleltest // gomonkey patches global functions
func TestRequestMissingPartitions_DeletingOnStaleNode_Appends(t *testing.T) {
	ctx := context.Background()
	now := metav1.Time{Time: time.Now()}

	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Spec.ReplicaCount = 2
	volumeCR.Spec.StripeWidth = 1
	volumeCR.Spec.Capacity = *resource.NewQuantity(1<<30, resource.BinarySI)
	volumeCR.Spec.MemberMissingTimeout = 900
	volumeCR.Spec.NVMEoFNamespaceIDs = []uint32{1, 2}
	volumeCR.Status.NodeName = testNodeA
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: testNodeA, PartitionUUID: "uuid-a", State: k8s.StateSynced, UpdatedAt: &now},
		{NodeID: "node-b", PartitionUUID: "uuid-b", State: k8s.StateDeleting, UpdatedAt: &now},
	}

	var applied []meshstorv1.MeshStorVolumePartition
	k8sClient := &k8s.Client{}
	patches := gomonkey.NewPatches()
	patches.ApplyMethodFunc(k8sClient, "ApplyVolumeIntentPartition",
		func(_ context.Context, _ string, partition meshstorv1.MeshStorVolumePartition) error {
			applied = append(applied, partition)
			return nil
		})
	patches.ApplyMethodFunc(k8sClient, "UpdateVolumeNodeLabels",
		func(_ context.Context, _ *meshstorv1.MeshStorVolume) error { return nil })
	patches.ApplyFunc(nodeinfo.ScoreNodes,
		func(_ context.Context, _ map[string]nodeinfo.NodeInfo, _ string, _ uint64, _ int, _ uint16) []nodeinfo.NodeScore {
			return []nodeinfo.NodeScore{{NodeID: testNodeC, HasEnoughSpace: true}}
		})
	t.Cleanup(patches.Reset)

	nodes := map[string]nodeinfo.NodeInfo{
		testNodeA: {NodeID: testNodeA, Ready: true},
		"node-b":  {NodeID: "node-b", Ready: false},
		testNodeC: {NodeID: testNodeC, Ready: true},
	}
	err := requestMissingPartitionsForVolume(ctx, k8sClient, volumeCR, testNodeA, nodes)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(applied) == 0 {
		t.Fatal("expected a StateRequested apply on node-c (owner driver is stale, escape hatch)")
	}
	if !appliedHasRequest(applied, testNodeC) {
		t.Errorf("expected a {node-c, Requested} apply, got %v", applied)
	}
}

//nolint:paralleltest // gomonkey patches global functions
func TestRequestMissingPartitions_DeletingOnAbsentNode_Appends(t *testing.T) {
	ctx := context.Background()
	now := metav1.Time{Time: time.Now()}

	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Spec.ReplicaCount = 2
	volumeCR.Spec.StripeWidth = 1
	volumeCR.Spec.Capacity = *resource.NewQuantity(1<<30, resource.BinarySI)
	volumeCR.Spec.MemberMissingTimeout = 900
	volumeCR.Spec.NVMEoFNamespaceIDs = []uint32{1, 2}
	volumeCR.Status.NodeName = testNodeA
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: testNodeA, PartitionUUID: "uuid-a", State: k8s.StateSynced, UpdatedAt: &now},
		{NodeID: "node-b", PartitionUUID: "uuid-b", State: k8s.StateDeleting, UpdatedAt: &now},
	}

	var applied []meshstorv1.MeshStorVolumePartition
	k8sClient := &k8s.Client{}
	patches := gomonkey.NewPatches()
	patches.ApplyMethodFunc(k8sClient, "ApplyVolumeIntentPartition",
		func(_ context.Context, _ string, partition meshstorv1.MeshStorVolumePartition) error {
			applied = append(applied, partition)
			return nil
		})
	patches.ApplyMethodFunc(k8sClient, "UpdateVolumeNodeLabels",
		func(_ context.Context, _ *meshstorv1.MeshStorVolume) error { return nil })
	patches.ApplyFunc(nodeinfo.ScoreNodes,
		func(_ context.Context, _ map[string]nodeinfo.NodeInfo, _ string, _ uint64, _ int, _ uint16) []nodeinfo.NodeScore {
			return []nodeinfo.NodeScore{{NodeID: testNodeC, HasEnoughSpace: true}}
		})
	t.Cleanup(patches.Reset)

	// node-b is intentionally absent from the map; guard's !present branch fires.
	nodes := map[string]nodeinfo.NodeInfo{
		testNodeA: {NodeID: testNodeA, Ready: true},
		testNodeC: {NodeID: testNodeC, Ready: true},
	}
	err := requestMissingPartitionsForVolume(ctx, k8sClient, volumeCR, testNodeA, nodes)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(applied) == 0 {
		t.Fatal("expected a StateRequested apply on node-c (owner absent from nodes map, escape hatch)")
	}
	if !appliedHasRequest(applied, testNodeC) {
		t.Errorf("expected a {node-c, Requested} apply, got %v", applied)
	}
}

// A Ready node's removal of a Deleting partition is waited for only while it
// is recent. One pending far longer than a removal takes no longer holds the
// replacement back, whether it sits on another node or on the owner's own.
//
//nolint:paralleltest // gomonkey patches global functions
func TestRequestMissingPartitions_DeletingOnLiveNode_WaitIsBounded(t *testing.T) {
	deletingFor := func(nodeID string, fragment string, age time.Duration) meshstorv1.MeshStorVolumePartition {
		entry := memberEntry(nodeID, fragment, 1, k8s.StateDeleting)
		entry.UpdatedAt = &metav1.Time{Time: time.Now().Add(-age)}

		return entry
	}
	unstamped := memberEntry("node-b", "bbbb", 1, k8s.StateDeleting)
	unstamped.UpdatedAt = nil

	tests := []struct {
		name         string
		entries      []meshstorv1.MeshStorVolumePartition
		wantRequests int // on node-c, the only node offered
	}{
		{
			name:         "another node, Deleting for a minute: waits",
			entries:      []meshstorv1.MeshStorVolumePartition{memberEntry(testNodeA, "aaaa", 1, k8s.StateSynced), deletingFor("node-b", "bbbb", time.Minute)},
			wantRequests: 0,
		},
		{
			name:         "another node, Deleting for an hour: asks the free node",
			entries:      []meshstorv1.MeshStorVolumePartition{memberEntry(testNodeA, "aaaa", 1, k8s.StateSynced), deletingFor("node-b", "bbbb", time.Hour)},
			wantRequests: 1,
		},
		{
			name:         "the owner's node, Deleting for an hour: asks the free node",
			entries:      []meshstorv1.MeshStorVolumePartition{deletingFor(testNodeA, "aaaa", time.Hour), memberEntry("node-b", "bbbb", 1, k8s.StateSynced)},
			wantRequests: 1,
		},
		{
			name:         "another node, Deleting with no timestamp: asks the free node",
			entries:      []meshstorv1.MeshStorVolumePartition{memberEntry(testNodeA, "aaaa", 1, k8s.StateSynced), unstamped},
			wantRequests: 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			volumeCR := pendingVolume(1, tt.entries...)
			k8sClient := &k8s.Client{}
			rec := recordRequestWrites(t, k8sClient, testNodeC)
			nodes := map[string]nodeinfo.NodeInfo{
				testNodeA: {NodeID: testNodeA, Ready: true},
				"node-b":  {NodeID: "node-b", Ready: true},
				testNodeC: {NodeID: testNodeC, Ready: true},
			}

			err := requestMissingPartitionsForVolume(context.Background(), k8sClient, volumeCR, testNodeA, nodes)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			requests := countRequestsOn(rec.applied, testNodeC)
			if requests != tt.wantRequests {
				t.Fatalf("requests on node-c = %d, want %d (applied %+v)", requests, tt.wantRequests, rec.applied)
			}
		})
	}
}

//nolint:paralleltest,funlen // gomonkey patches global functions
func TestSelectAndRequestPartitions_RequestsWholeColumn(t *testing.T) {
	ctx := context.Background()
	now := time.Now()

	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Spec.ReplicaCount = 2
	volumeCR.Spec.StripeWidth = 2
	volumeCR.Spec.Capacity = *resource.NewQuantity(1<<30, resource.BinarySI)
	volumeCR.Spec.NVMEoFNamespaceIDs = []uint32{1, 2, 3, 4}
	// node-a's full column (2 partitions) survives; node-b's column is gone.
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: testNodeA, PartitionUUID: "77777701-aaaa-44a4-9b2a-07d927c803a7", NVMEoFNamespaceID: 1, State: k8s.StateSynced},
		{NodeID: testNodeA, PartitionUUID: "77777702-aaaa-44a4-9b2a-07d927c803a7", NVMEoFNamespaceID: 2, State: k8s.StateSynced},
	}

	var applied []meshstorv1.MeshStorVolumePartition
	k8sClient := &k8s.Client{}
	patches := gomonkey.NewPatches()
	patches.ApplyMethodFunc(k8sClient, "ApplyVolumeIntentPartition",
		func(_ context.Context, _ string, partition meshstorv1.MeshStorVolumePartition) error {
			applied = append(applied, partition)
			return nil
		})
	patches.ApplyMethodFunc(k8sClient, "UpdateVolumeNodeLabels",
		func(_ context.Context, _ *meshstorv1.MeshStorVolume) error { return nil })
	patches.ApplyFunc(nodeinfo.ScoreNodes,
		func(_ context.Context, _ map[string]nodeinfo.NodeInfo, _ string, _ uint64, _ int, _ uint16) []nodeinfo.NodeScore {
			return []nodeinfo.NodeScore{{NodeID: testNodeC, HasEnoughSpace: true}}
		})
	t.Cleanup(patches.Reset)

	nodes := map[string]nodeinfo.NodeInfo{testNodeA: {}, testNodeC: {}}
	// deficit = 1 missing copy; node-a holds a full copy (YY 1 and 2) so it is
	// excluded from selection (it is present in Status.Partitions). The fresh node
	// must get a WHOLE stripeWidth copy — one member of every column.
	err := selectAndRequestPartitions(ctx, k8sClient, volumeCR, testNodeA, nodes, 1, map[string]bool{}, nil, now)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	requestedOnC := 0
	for _, p := range applied {
		if p.State != k8s.StateRequested {
			continue
		}
		if p.NodeID != testNodeC {
			t.Fatalf("requested partition on unexpected node %q", p.NodeID)
		}
		requestedOnC++
	}
	if requestedOnC != 2 {
		t.Fatalf("expected a whole column of 2 requested partitions on node-c, got %d", requestedOnC)
	}
}

// A replacement stays where it is placed, so it waits for the pass in which the
// latency of every node to choose from is known. Without a choice it does not wait.
//
//nolint:paralleltest // gomonkey patches global functions
func TestSelectAndRequestPartitions_WaitsForTheLatency(t *testing.T) {
	const testNodeD = "node-d"
	measuredC := nodeinfo.NodeScore{NodeID: testNodeC, HasEnoughSpace: true, Latency: 2 * time.Millisecond}
	unmeasuredD := nodeinfo.NodeScore{NodeID: testNodeD, HasEnoughSpace: true}
	failingD := nodeinfo.NodeScore{NodeID: testNodeD, HasEnoughSpace: true, Latency: -1}
	unmeasuredHolder := nodeinfo.NodeScore{NodeID: testNodeA, HasEnoughSpace: true}
	tests := []struct {
		name      string
		scores    []nodeinfo.NodeScore
		deficit   int
		wantNodes []string
	}{
		{name: "one of two nodes is not measured", scores: []nodeinfo.NodeScore{unmeasuredD, measuredC}, deficit: 1},
		{name: "a node whose connects fail does not hold it", scores: []nodeinfo.NodeScore{failingD, measuredC}, deficit: 1, wantNodes: []string{testNodeD}},
		{name: "a single node is no choice", scores: []nodeinfo.NodeScore{unmeasuredD}, deficit: 1, wantNodes: []string{testNodeD}},
		{name: "every node is needed", scores: []nodeinfo.NodeScore{unmeasuredD, measuredC}, deficit: 2, wantNodes: []string{testNodeD, testNodeC}},
		{name: "a node that holds a partition does not hold it", scores: []nodeinfo.NodeScore{unmeasuredHolder, measuredC, failingD}, deficit: 1, wantNodes: []string{testNodeC}},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			volumeCR := &meshstorv1.MeshStorVolume{}
			volumeCR.Spec.ReplicaCount = testCase.deficit + 1
			volumeCR.Spec.StripeWidth = 1
			volumeCR.Spec.Capacity = *resource.NewQuantity(1<<30, resource.BinarySI)
			volumeCR.Spec.NVMEoFNamespaceIDs = []uint32{1, 2}
			volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
				{NodeID: testNodeA, PartitionUUID: "77777701-aaaa-44a4-9b2a-07d927c803a7", NVMEoFNamespaceID: 1, State: k8s.StateSynced},
			}
			var requestedNodes []string
			k8sClient := &k8s.Client{}
			patches := gomonkey.ApplyMethodFunc(k8sClient, "ApplyVolumeIntentPartition",
				func(_ context.Context, _ string, partition meshstorv1.MeshStorVolumePartition) error {
					requestedNodes = append(requestedNodes, partition.NodeID)

					return nil
				})
			t.Cleanup(patches.Reset)
			patches.ApplyMethodFunc(k8sClient, "UpdateVolumeNodeLabels", func(_ context.Context, _ *meshstorv1.MeshStorVolume) error { return nil })
			patches.ApplyFunc(nodeinfo.ScoreNodes,
				func(_ context.Context, _ map[string]nodeinfo.NodeInfo, _ string, _ uint64, _ int, _ uint16) []nodeinfo.NodeScore {
					return testCase.scores
				})

			err := selectAndRequestPartitions(context.Background(), k8sClient, volumeCR, testNodeA, nil, testCase.deficit, map[string]bool{}, nil, time.Now())
			if err != nil {
				t.Fatalf("selectAndRequestPartitions() err = %v", err)
			}
			if !slices.Equal(requestedNodes, testCase.wantNodes) {
				t.Fatalf("requested on %v, want %v", requestedNodes, testCase.wantNodes)
			}
		})
	}
}

// TestRequestMissingPartitions_TwoDoomedRemotePartials drives the worst case the
// copy-counting reframe exists to fix: replicaCount=2, stripeWidth=2 with node-a
// holding a complete copy (YY 1+2) while remote node-b and node-c each hold one
// surviving member. Flat-member math sees activeCount == expected (4) and a
// deficit of 0, so it would request nothing and leave the volume below
// redundancy forever. Copy-counting sees one full copy, a deficit of one copy,
// opens a single fresh node with a whole stripeWidth copy, and marks the two
// remote survivors for eviction. This also exercises the counter with decodable
// UUIDs (the inner-map write that previously panicked).
//
//nolint:paralleltest,funlen // gomonkey patches global functions
func TestRequestMissingPartitions_TwoDoomedRemotePartials(t *testing.T) {
	ctx := context.Background()
	now := metav1.Time{Time: time.Now()}

	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Name = testRequestVolumeName
	volumeCR.Spec.ReplicaCount = 2
	volumeCR.Spec.StripeWidth = 2
	volumeCR.Spec.Capacity = *resource.NewQuantity(1<<30, resource.BinarySI)
	volumeCR.Spec.MemberMissingTimeout = 900
	volumeCR.Spec.NVMEoFNamespaceIDs = []uint32{1, 2}
	const (
		nodeBSurvivorUUID = "77777701-bbbb-44a4-9b2a-07d927c803a7" // node-b's YY 1
		nodeCSurvivorUUID = "77777702-cccc-44a4-9b2a-07d927c803a7" // node-c's YY 2
	)
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: testNodeA, PartitionUUID: "77777701-aaaa-44a4-9b2a-07d927c803a7", NVMEoFNamespaceID: 1, State: k8s.StateSynced, UpdatedAt: &now},
		{NodeID: testNodeA, PartitionUUID: "77777702-aaaa-44a4-9b2a-07d927c803a7", NVMEoFNamespaceID: 2, State: k8s.StateSynced, UpdatedAt: &now},
		{NodeID: "node-b", PartitionUUID: nodeBSurvivorUUID, NVMEoFNamespaceID: 1, State: k8s.StateSynced, UpdatedAt: &now},
		{NodeID: "node-c", PartitionUUID: nodeCSurvivorUUID, NVMEoFNamespaceID: 2, State: k8s.StateSynced, UpdatedAt: &now},
	}

	var applied []meshstorv1.MeshStorVolumePartition
	marked := make(map[string]string)
	stubDeviceScan(t, mdDeviceScan(volumeCR, volumeCR.Status.Partitions...))
	k8sClient := &k8s.Client{}

	patches := gomonkey.NewPatches()
	patches.ApplyMethodFunc(k8sClient, "ApplyVolumeIntentPartition",
		func(_ context.Context, _ string, partition meshstorv1.MeshStorVolumePartition) error {
			applied = append(applied, partition)
			return nil
		})
	patches.ApplyMethodFunc(k8sClient, "UpdateVolumeNodeLabels",
		func(_ context.Context, _ *meshstorv1.MeshStorVolume) error { return nil })
	patches.ApplyMethodFunc(k8sClient, "RequestVolumePartitionStateUpdate",
		func(_ context.Context, _ *meshstorv1.MeshStorVolume, partitionUUID string, state string) error {
			marked[partitionUUID] = state
			return nil
		})
	patches.ApplyFunc(nodeinfo.ScoreNodes,
		func(_ context.Context, _ map[string]nodeinfo.NodeInfo, _ string, _ uint64, _ int, _ uint16) []nodeinfo.NodeScore {
			return []nodeinfo.NodeScore{{NodeID: "node-d", HasEnoughSpace: true}}
		})
	t.Cleanup(patches.Reset)

	nodes := map[string]nodeinfo.NodeInfo{testNodeA: {}, "node-b": {}, "node-c": {}, "node-d": {}}

	err := requestMissingPartitionsForVolume(ctx, k8sClient, volumeCR, testNodeA, nodes)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	requestedOnD := 0
	for _, p := range applied {
		if p.State != k8s.StateRequested {
			continue
		}
		if p.NodeID != "node-d" {
			t.Fatalf("requested partition on unexpected node %q", p.NodeID)
		}
		requestedOnD++
	}
	if requestedOnD != 2 {
		t.Fatalf("expected one fresh node-d copy of 2 partitions, got %d", requestedOnD)
	}

	if marked[nodeBSurvivorUUID] != k8s.StateWantReplacement {
		t.Errorf("node-b survivor should be marked WantReplacement, got %q", marked[nodeBSurvivorUUID])
	}
	if marked[nodeCSurvivorUUID] != k8s.StateWantReplacement {
		t.Errorf("node-c survivor should be marked WantReplacement, got %q", marked[nodeCSurvivorUUID])
	}
	if _, found := marked["77777701-aaaa-44a4-9b2a-07d927c803a7"]; found {
		t.Error("node-a (local, full copy) must not be marked for eviction")
	}
}

// TestRequestMissingPartitions_DoomedLocalCopyRelocated covers a degraded copy on
// the workload (local) node: it lost a column past the Missing->Deleting
// grace, so it cannot be healed in place. The reconciler must (1) provision a
// fresh full copy on a remote node to restore redundancy and (2) mark the local
// survivor StateWantReplacement so the volume side relocates it onto that fresh
// copy (the operator is separately asked to reschedule the pod via an error log).
// The complete remote copy must never be marked.
//
//nolint:paralleltest,funlen // gomonkey patches global functions
func TestRequestMissingPartitions_DoomedLocalCopyRelocated(t *testing.T) {
	ctx := context.Background()
	now := metav1.Time{Time: time.Now()}

	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Name = testRequestVolumeName
	volumeCR.Spec.ReplicaCount = 2
	volumeCR.Spec.StripeWidth = 2
	volumeCR.Spec.Capacity = *resource.NewQuantity(1<<30, resource.BinarySI)
	volumeCR.Spec.MemberMissingTimeout = 900
	volumeCR.Spec.NVMEoFNamespaceIDs = []uint32{1, 2}
	volumeCR.Status.NodeName = testNodeA
	const (
		localSurvivorUUID = "77777701-aaaa-44a4-9b2a-07d927c803a7" // node-a YY1 (its YY2 column is gone)
		remoteY1UUID      = "77777701-bbbb-44a4-9b2a-07d927c803a7"
		remoteY2UUID      = "77777702-bbbb-44a4-9b2a-07d927c803a7"
	)
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		// Workload-local node-a holds only YY1 — its YY2 column was lost (degraded-local).
		{NodeID: testNodeA, PartitionUUID: localSurvivorUUID, NVMEoFNamespaceID: 1, State: k8s.StateSynced, UpdatedAt: &now},
		// Remote node-b holds a complete copy of both columns.
		{NodeID: "node-b", PartitionUUID: remoteY1UUID, NVMEoFNamespaceID: 1, State: k8s.StateSynced, UpdatedAt: &now},
		{NodeID: "node-b", PartitionUUID: remoteY2UUID, NVMEoFNamespaceID: 2, State: k8s.StateSynced, UpdatedAt: &now},
	}

	var applied []meshstorv1.MeshStorVolumePartition
	marked := make(map[string]string)
	stubDeviceScan(t, mdDeviceScan(volumeCR, volumeCR.Status.Partitions...))
	k8sClient := &k8s.Client{}

	patches := gomonkey.NewPatches()
	patches.ApplyMethodFunc(k8sClient, "ApplyVolumeIntentPartition",
		func(_ context.Context, _ string, partition meshstorv1.MeshStorVolumePartition) error {
			applied = append(applied, partition)
			return nil
		})
	patches.ApplyMethodFunc(k8sClient, "UpdateVolumeNodeLabels",
		func(_ context.Context, _ *meshstorv1.MeshStorVolume) error { return nil })
	patches.ApplyMethodFunc(k8sClient, "RequestVolumePartitionStateUpdate",
		func(_ context.Context, _ *meshstorv1.MeshStorVolume, partitionUUID string, state string) error {
			marked[partitionUUID] = state
			return nil
		})
	patches.ApplyFunc(nodeinfo.ScoreNodes,
		func(_ context.Context, _ map[string]nodeinfo.NodeInfo, _ string, _ uint64, _ int, _ uint16) []nodeinfo.NodeScore {
			return []nodeinfo.NodeScore{{NodeID: testNodeC, HasEnoughSpace: true}}
		})
	t.Cleanup(patches.Reset)

	nodes := map[string]nodeinfo.NodeInfo{testNodeA: {}, "node-b": {}, testNodeC: {}}

	err := requestMissingPartitionsForVolume(ctx, k8sClient, volumeCR, testNodeA, nodes)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// One fresh full copy (stripeWidth partitions) is provisioned on node-c: the
	// degraded-local node is not counted as a copy, so deficit == 1.
	requestedOnC := 0
	for _, p := range applied {
		if p.State != k8s.StateRequested {
			continue
		}
		if p.NodeID != testNodeC {
			t.Fatalf("requested partition on unexpected node %q", p.NodeID)
		}
		requestedOnC++
	}
	if requestedOnC != volumeCR.Spec.StripeWidth {
		t.Fatalf("expected one fresh node-c copy of %d partitions, got %d", volumeCR.Spec.StripeWidth, requestedOnC)
	}

	// The doomed-LOCAL survivor is marked WantReplacement so the volume side
	// relocates it onto the fresh remote copy (local eviction is enabled).
	if marked[localSurvivorUUID] != k8s.StateWantReplacement {
		t.Errorf("local survivor should be marked WantReplacement, got %q", marked[localSurvivorUUID])
	}
	// The complete remote copy must never be marked for eviction.
	if _, found := marked[remoteY1UUID]; found {
		t.Error("remote complete copy (YY1) must not be marked for eviction")
	}
	if _, found := marked[remoteY2UUID]; found {
		t.Error("remote complete copy (YY2) must not be marked for eviction")
	}
}

// A node holding only fresh Requested entries (nothing carved yet) is the copy
// it was asked to be: the owner must not ask a second node.
//
//nolint:paralleltest // gomonkey patches global functions
func TestRequestMissingPartitions_FreshRequestedOnlyBlocksSecondRequest(t *testing.T) {
	fresh := metav1.Time{Time: time.Now().Add(-1 * time.Minute)}
	volumeCR := pendingVolume(2, append(fullCopy(testNodeA, "aaaa", 2), requestedEntry(testNodeC, 1, &fresh), requestedEntry(testNodeC, 2, &fresh))...)
	k8sClient := &k8s.Client{}
	rec := recordRequestWrites(t, k8sClient, testNodeD)
	nodes := map[string]nodeinfo.NodeInfo{
		testNodeA: {NodeID: testNodeA, Ready: true},
		testNodeC: {NodeID: testNodeC, Ready: true},
		testNodeD: {NodeID: testNodeD, Ready: true},
	}

	err := requestMissingPartitionsForVolume(context.Background(), k8sClient, volumeCR, testNodeA, nodes)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(rec.applied) != 0 {
		t.Fatalf("expected no request while node-c's whole copy is requested and fresh, got %+v", rec.applied)
	}
}

// The owner's own request from tick 1 is still Requested on tick 2 (the fresh
// node has not carved yet): tick 2 must credit it and not ask another node.
//
//nolint:paralleltest // gomonkey patches global functions
func TestRequestMissingPartitions_SecondTickHonoursItsOwnRequest(t *testing.T) {
	volumeCR := pendingVolume(1, append(fullCopy(testNodeA, "aaaa", 1), memberEntry("node-b", "bbbb", 1, k8s.StateDeleting))...)
	k8sClient := &k8s.Client{}
	rec := recordRequestWrites(t, k8sClient, testNodeC, testNodeD)
	// node-b is dead: absent from nodes, so its Deleting entry does not hold the request back.
	nodes := map[string]nodeinfo.NodeInfo{
		testNodeA: {NodeID: testNodeA, Ready: true},
		testNodeC: {NodeID: testNodeC, Ready: true},
		testNodeD: {NodeID: testNodeD, Ready: true},
	}

	err := requestMissingPartitionsForVolume(context.Background(), k8sClient, volumeCR, testNodeA, nodes)
	if err != nil {
		t.Fatalf("tick 1: unexpected error: %v", err)
	}
	if countRequestsOn(rec.applied, testNodeC) != 1 {
		t.Fatalf("tick 1: expected one request on node-c, got %+v", rec.applied)
	}
	appliedAfterFirstTick := len(rec.applied)

	err = requestMissingPartitionsForVolume(context.Background(), k8sClient, volumeCR, testNodeA, nodes)
	if err != nil {
		t.Fatalf("tick 2: unexpected error: %v", err)
	}
	if len(rec.applied) != appliedAfterFirstTick {
		t.Errorf("tick 2: expected no new write, got %+v", rec.applied[appliedAfterFirstTick:])
	}
	if countRequestsOn(rec.applied, testNodeD) != 0 {
		t.Errorf("tick 2: node-d must not be asked while node-c's request is fresh, got %+v", rec.applied)
	}
}

// A node whose whole copy stayed Requested past memberRequestedTimeout no
// longer counts: the owner asks another node for a whole copy, and never
// writes to the expired entries (an owner write could erase a late carve).
//
//nolint:paralleltest // gomonkey patches global functions
func TestRequestMissingPartitions_ExpiredRequestedOnlyAsksAnotherNode(t *testing.T) {
	//nolint:paralleltest // gomonkey patches global functions
	for _, stripeWidth := range []int{1, 2} {
		t.Run("stripeWidth_"+strconv.Itoa(stripeWidth), func(t *testing.T) {
			expired := metav1.Time{Time: time.Now().Add(-10 * time.Minute)}
			entries := fullCopy(testNodeA, "aaaa", stripeWidth)
			for column := 1; column <= stripeWidth; column++ {
				entries = append(entries, requestedEntry(testNodeC, uint32(column), &expired)) //nolint:gosec // small test value
			}
			volumeCR := pendingVolume(stripeWidth, entries...)
			k8sClient := &k8s.Client{}
			rec := recordRequestWrites(t, k8sClient, testNodeC, testNodeD)
			nodes := map[string]nodeinfo.NodeInfo{
				testNodeA: {NodeID: testNodeA, Ready: true},
				testNodeC: {NodeID: testNodeC, Ready: true},
				testNodeD: {NodeID: testNodeD, Ready: true},
			}

			err := requestMissingPartitionsForVolume(context.Background(), k8sClient, volumeCR, testNodeA, nodes)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if countRequestsOn(rec.applied, testNodeD) != stripeWidth {
				t.Errorf("expected a whole copy of %d requests on node-d, got %+v", stripeWidth, rec.applied)
			}
			for _, partition := range rec.applied {
				if partition.NodeID == testNodeC {
					t.Errorf("the owner must not write to node-c's expired request, got %+v", partition)
				}
			}
		})
	}
}

// One expired request is replaced by one fresh request; on the next tick the
// fresh one is credited, so expiry asks one more node per timeout, not one per
// tick.
//
//nolint:paralleltest // gomonkey patches global functions
func TestRequestMissingPartitions_ExpiryAsksOneNodeNotOnePerTick(t *testing.T) {
	fresh := metav1.Time{Time: time.Now().Add(-1 * time.Minute)}
	expired := metav1.Time{Time: time.Now().Add(-10 * time.Minute)}
	volumeCR := pendingVolume(1, append(fullCopy(testNodeA, "aaaa", 1), requestedEntry(testNodeC, 1, &expired), requestedEntry(testNodeD, 1, &fresh))...)
	k8sClient := &k8s.Client{}
	rec := recordRequestWrites(t, k8sClient, testNodeE)
	nodes := map[string]nodeinfo.NodeInfo{
		testNodeA: {NodeID: testNodeA, Ready: true},
		testNodeC: {NodeID: testNodeC, Ready: true},
		testNodeD: {NodeID: testNodeD, Ready: true},
		testNodeE: {NodeID: testNodeE, Ready: true},
	}

	err := requestMissingPartitionsForVolume(context.Background(), k8sClient, volumeCR, testNodeA, nodes)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(rec.applied) != 0 {
		t.Fatalf("expected no request while node-d's request is fresh, got %+v", rec.applied)
	}
}

// A node with column 1 carved and column 2 still freshly Requested is on its
// way to a whole copy: no new request and no eviction mark.
//
//nolint:paralleltest // gomonkey patches global functions
func TestRequestMissingPartitions_PartlyCarvedFreshIsAFullCopy(t *testing.T) {
	fresh := metav1.Time{Time: time.Now().Add(-1 * time.Minute)}
	volumeCR := pendingVolume(2, append(fullCopy(testNodeA, "aaaa", 2), memberEntry(testNodeC, "cccc", 1, k8s.StateSynced), requestedEntry(testNodeC, 2, &fresh))...)
	stubDeviceScan(t, mdDeviceScan(volumeCR, volumeCR.Status.Partitions...))
	k8sClient := &k8s.Client{}
	rec := recordRequestWrites(t, k8sClient, testNodeD)
	nodes := map[string]nodeinfo.NodeInfo{
		testNodeA: {NodeID: testNodeA, Ready: true},
		testNodeC: {NodeID: testNodeC, Ready: true},
		testNodeD: {NodeID: testNodeD, Ready: true},
	}

	err := requestMissingPartitionsForVolume(context.Background(), k8sClient, volumeCR, testNodeA, nodes)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(rec.applied) != 0 || len(rec.marked) != 0 {
		t.Fatalf("expected no write while node-c's last column is freshly requested, got applied %+v, marked %v", rec.applied, rec.marked)
	}
}

// A node with column 1 carved and column 2 Requested past the timeout is a
// partial copy: a whole copy is requested elsewhere, and the carved member is
// marked for eviction once it is data-bearing (a Created member has no kernel
// member to evict yet).
//
//nolint:paralleltest // gomonkey patches global functions
func TestRequestMissingPartitions_PartlyCarvedExpiredIsRelocated(t *testing.T) {
	testCases := []struct {
		state      string
		wantMarked bool
	}{
		{state: k8s.StateSynced, wantMarked: true},
		{state: k8s.StateCreated, wantMarked: false},
	}
	//nolint:paralleltest // gomonkey patches global functions
	for _, testCase := range testCases {
		t.Run(testCase.state, func(t *testing.T) {
			expired := metav1.Time{Time: time.Now().Add(-10 * time.Minute)}
			carvedOnC := memberEntry(testNodeC, "cccc", 1, testCase.state)
			volumeCR := pendingVolume(2, append(fullCopy(testNodeA, "aaaa", 2), carvedOnC, requestedEntry(testNodeC, 2, &expired))...)
			stubDeviceScan(t, mdDeviceScan(volumeCR, volumeCR.Status.Partitions...))
			k8sClient := &k8s.Client{}
			rec := recordRequestWrites(t, k8sClient, testNodeD)
			nodes := map[string]nodeinfo.NodeInfo{
				testNodeA: {NodeID: testNodeA, Ready: true},
				testNodeC: {NodeID: testNodeC, Ready: true},
				testNodeD: {NodeID: testNodeD, Ready: true},
			}

			err := requestMissingPartitionsForVolume(context.Background(), k8sClient, volumeCR, testNodeA, nodes)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if countRequestsOn(rec.applied, testNodeD) != 2 {
				t.Errorf("expected a whole copy of 2 requests on node-d, got %+v", rec.applied)
			}
			markedState, found := rec.marked[carvedOnC.PartitionUUID]
			if testCase.wantMarked && markedState != k8s.StateWantReplacement {
				t.Errorf("expected node-c's carved member marked %s, got %q", k8s.StateWantReplacement, markedState)
			}
			if !testCase.wantMarked && found {
				t.Errorf("a %s member must not be marked, got %q", testCase.state, markedState)
			}
		})
	}
}

// The owner relabels the CR right after writing a request, so the fresh node
// sees it without waiting for the next stats poll; a tick that writes no
// request (the credit holds) does not relabel again.
//
//nolint:paralleltest // gomonkey patches global functions
func TestSelectAndRequestPartitions_RelabelsAfterRequest(t *testing.T) {
	volumeCR := pendingVolume(1, append(fullCopy(testNodeA, "aaaa", 1), memberEntry("node-b", "bbbb", 1, k8s.StateDeleting))...)
	k8sClient := &k8s.Client{}
	rec := recordRequestWrites(t, k8sClient, testNodeC, testNodeD)
	nodes := map[string]nodeinfo.NodeInfo{
		testNodeA: {NodeID: testNodeA, Ready: true},
		testNodeC: {NodeID: testNodeC, Ready: true},
		testNodeD: {NodeID: testNodeD, Ready: true},
	}

	err := requestMissingPartitionsForVolume(context.Background(), k8sClient, volumeCR, testNodeA, nodes)
	if err != nil {
		t.Fatalf("tick 1: unexpected error: %v", err)
	}
	if rec.relabels != 1 || len(rec.applied) != 1 {
		t.Fatalf("tick 1: expected one request and one relabel, got %d relabels, applied %+v", rec.relabels, rec.applied)
	}

	err = requestMissingPartitionsForVolume(context.Background(), k8sClient, volumeCR, testNodeA, nodes)
	if err != nil {
		t.Fatalf("tick 2: unexpected error: %v", err)
	}
	if rec.relabels != 1 || len(rec.applied) != 1 {
		t.Fatalf("tick 2: expected no new request and no new relabel, got %d relabels, applied %+v", rec.relabels, rec.applied)
	}
}

var errRelabelConflict = errors.New("conflict")

// A failed relabel only warns: the request stands (the stats poll relabels
// later) and the doomed copy is still marked.
//
//nolint:paralleltest // gomonkey patches global functions
func TestSelectAndRequestPartitions_RelabelErrorStillMarks(t *testing.T) {
	expired := metav1.Time{Time: time.Now().Add(-10 * time.Minute)}
	carvedOnC := memberEntry(testNodeC, "cccc", 1, k8s.StateSynced)
	volumeCR := pendingVolume(2, append(fullCopy(testNodeA, "aaaa", 2), carvedOnC, requestedEntry(testNodeC, 2, &expired))...)
	stubDeviceScan(t, mdDeviceScan(volumeCR, volumeCR.Status.Partitions...))
	k8sClient := &k8s.Client{}
	rec := recordRequestWrites(t, k8sClient, testNodeD)
	rec.relabelErr = errRelabelConflict
	nodes := map[string]nodeinfo.NodeInfo{
		testNodeA: {NodeID: testNodeA, Ready: true},
		testNodeC: {NodeID: testNodeC, Ready: true},
		testNodeD: {NodeID: testNodeD, Ready: true},
	}

	err := requestMissingPartitionsForVolume(context.Background(), k8sClient, volumeCR, testNodeA, nodes)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if countRequestsOn(rec.applied, testNodeD) != 2 {
		t.Errorf("expected a whole copy of 2 requests on node-d, got %+v", rec.applied)
	}
	if rec.marked[carvedOnC.PartitionUUID] != k8s.StateWantReplacement {
		t.Errorf("expected node-c's carved member marked %s, got %q", k8s.StateWantReplacement, rec.marked[carvedOnC.PartitionUUID])
	}
}

// A Requested entry without a stamp cannot be aged, so it counts as expired: an
// expired credit costs at most an extra copy, a stuck one a permanent hole.
//
//nolint:paralleltest // gomonkey patches global functions
func TestRequestMissingPartitions_NilUpdatedAtRequestCountsAsExpired(t *testing.T) {
	volumeCR := pendingVolume(1, append(fullCopy(testNodeA, "aaaa", 1), requestedEntry(testNodeC, 1, nil))...)
	k8sClient := &k8s.Client{}
	rec := recordRequestWrites(t, k8sClient, testNodeD)
	nodes := map[string]nodeinfo.NodeInfo{
		testNodeA: {NodeID: testNodeA, Ready: true},
		testNodeC: {NodeID: testNodeC, Ready: true},
		testNodeD: {NodeID: testNodeD, Ready: true},
	}

	err := requestMissingPartitionsForVolume(context.Background(), k8sClient, volumeCR, testNodeA, nodes)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if countRequestsOn(rec.applied, testNodeD) != 1 {
		t.Fatalf("expected one request on node-d, got %+v", rec.applied)
	}
}

// A fresh request for fewer than stripeWidth columns is not a copy: the credit
// covers only the columns it names.
//
//nolint:paralleltest // gomonkey patches global functions
func TestRequestMissingPartitions_PartialFreshRequestIsNotACopy(t *testing.T) {
	fresh := metav1.Time{Time: time.Now().Add(-1 * time.Minute)}
	volumeCR := pendingVolume(2, append(fullCopy(testNodeA, "aaaa", 2), requestedEntry(testNodeC, 1, &fresh))...)
	k8sClient := &k8s.Client{}
	rec := recordRequestWrites(t, k8sClient, testNodeD)
	nodes := map[string]nodeinfo.NodeInfo{
		testNodeA: {NodeID: testNodeA, Ready: true},
		testNodeC: {NodeID: testNodeC, Ready: true},
		testNodeD: {NodeID: testNodeD, Ready: true},
	}

	err := requestMissingPartitionsForVolume(context.Background(), k8sClient, volumeCR, testNodeA, nodes)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if countRequestsOn(rec.applied, testNodeD) != 2 {
		t.Fatalf("expected a whole copy of 2 requests on node-d, got %+v", rec.applied)
	}
}

// The owner's own Requested entries can be filled only by a future NodeStage,
// so they are never credited: the missing copy is requested on another node.
//
//nolint:paralleltest // gomonkey patches global functions
func TestRequestMissingPartitions_OwnerRequestedIsNeverCredited(t *testing.T) {
	fresh := metav1.Time{Time: time.Now().Add(-1 * time.Minute)}
	volumeCR := pendingVolume(2, append([]meshstorv1.MeshStorVolumePartition{requestedEntry(testNodeA, 1, &fresh), requestedEntry(testNodeA, 2, &fresh)}, fullCopy("node-b", "bbbb", 2)...)...)
	k8sClient := &k8s.Client{}
	rec := recordRequestWrites(t, k8sClient, testNodeC)
	nodes := map[string]nodeinfo.NodeInfo{
		testNodeA: {NodeID: testNodeA, Ready: true},
		"node-b":  {NodeID: "node-b", Ready: true},
		testNodeC: {NodeID: testNodeC, Ready: true},
	}

	err := requestMissingPartitionsForVolume(context.Background(), k8sClient, volumeCR, testNodeA, nodes)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if countRequestsOn(rec.applied, testNodeC) != 2 {
		t.Fatalf("expected a whole copy of 2 requests on node-c, got %+v", rec.applied)
	}
}

// An owner that is partly carved and also holds its own Requested entry is not
// a full copy: it is a deficit node, so a whole copy is requested elsewhere and
// its carved member is marked WantReplacement.
//
//nolint:paralleltest // gomonkey patches global functions
func TestRequestMissingPartitions_PartlyCarvedOwnerIsNotAFullCopy(t *testing.T) {
	fresh := metav1.Time{Time: time.Now().Add(-1 * time.Minute)}
	carved := memberEntry(testNodeA, "aaaa", 1, k8s.StateSynced)
	volumeCR := pendingVolume(2, append([]meshstorv1.MeshStorVolumePartition{carved, requestedEntry(testNodeA, 2, &fresh)}, fullCopy("node-b", "bbbb", 2)...)...)
	stubDeviceScan(t, mdDeviceScan(volumeCR, volumeCR.Status.Partitions...))
	k8sClient := &k8s.Client{}
	rec := recordRequestWrites(t, k8sClient, testNodeC)
	nodes := map[string]nodeinfo.NodeInfo{
		testNodeA: {NodeID: testNodeA, Ready: true},
		"node-b":  {NodeID: "node-b", Ready: true},
		testNodeC: {NodeID: testNodeC, Ready: true},
	}

	err := requestMissingPartitionsForVolume(context.Background(), k8sClient, volumeCR, testNodeA, nodes)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if countRequestsOn(rec.applied, testNodeC) != 2 {
		t.Fatalf("expected a whole copy of 2 requests on node-c, got %+v", rec.applied)
	}
	if rec.marked[carved.PartitionUUID] != k8s.StateWantReplacement {
		t.Fatalf("expected the carved member marked %s, got %+v", k8s.StateWantReplacement, rec.marked)
	}
}

// A fresh request is credited even when its node is absent from nodes: the
// copy is restored only after the window runs out (the accepted delay).
//
//nolint:paralleltest // gomonkey patches global functions
func TestRequestMissingPartitions_FreshRequestOnAbsentNodeIsCredited(t *testing.T) {
	fresh := metav1.Time{Time: time.Now().Add(-1 * time.Minute)}
	volumeCR := pendingVolume(1, append(fullCopy(testNodeA, "aaaa", 1), requestedEntry(testNodeC, 1, &fresh))...)
	k8sClient := &k8s.Client{}
	rec := recordRequestWrites(t, k8sClient, testNodeD)
	// node-c is absent from nodes.
	nodes := map[string]nodeinfo.NodeInfo{
		testNodeA: {NodeID: testNodeA, Ready: true},
		testNodeD: {NodeID: testNodeD, Ready: true},
	}

	err := requestMissingPartitionsForVolume(context.Background(), k8sClient, volumeCR, testNodeA, nodes)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(rec.applied) != 0 {
		t.Fatalf("expected no request while node-c's request is fresh, got %+v", rec.applied)
	}
}

// The credit window is the volume's memberRequestedTimeout; a legacy CR
// without it (0) gets the default 300 s.
//
//nolint:paralleltest // gomonkey patches global functions
func TestRequestMissingPartitions_RequestedTimeoutFromSpec(t *testing.T) {
	testCases := []struct {
		timeoutSeconds int
		wantRequests   int
	}{
		{timeoutSeconds: 120, wantRequests: 1},
		{timeoutSeconds: 0, wantRequests: 0},
		{timeoutSeconds: 300, wantRequests: 0},
	}
	//nolint:paralleltest // gomonkey patches global functions
	for _, testCase := range testCases {
		t.Run("timeout_"+strconv.Itoa(testCase.timeoutSeconds), func(t *testing.T) {
			requestedAt := metav1.Time{Time: time.Now().Add(-200 * time.Second)}
			volumeCR := pendingVolume(1, append(fullCopy(testNodeA, "aaaa", 1), requestedEntry(testNodeC, 1, &requestedAt))...)
			volumeCR.Spec.MemberRequestedTimeout = testCase.timeoutSeconds
			k8sClient := &k8s.Client{}
			rec := recordRequestWrites(t, k8sClient, testNodeD)
			nodes := map[string]nodeinfo.NodeInfo{
				testNodeA: {NodeID: testNodeA, Ready: true},
				testNodeC: {NodeID: testNodeC, Ready: true},
				testNodeD: {NodeID: testNodeD, Ready: true},
			}

			err := requestMissingPartitionsForVolume(context.Background(), k8sClient, volumeCR, testNodeA, nodes)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if countRequestsOn(rec.applied, testNodeD) != testCase.wantRequests || len(rec.applied) != testCase.wantRequests {
				t.Fatalf("expected %d request(s) on node-d and nothing else, got %+v", testCase.wantRequests, rec.applied)
			}
		})
	}
}

// An owner that holds no partition (its NodeStage asked node-b for the only
// copy, and node-b is late) must not ask another node on its first tick after
// NodeStage returns, about 90 s after the request.
//
//nolint:paralleltest // gomonkey patches global functions
func TestRequestMissingPartitions_RemoteOnlyOwnerHonoursFirstStageRequest(t *testing.T) {
	requestedAt := metav1.Time{Time: time.Now().Add(-90 * time.Second)}
	volumeCR := pendingVolume(1, requestedEntry("node-b", 1, &requestedAt))
	volumeCR.Spec.ReplicaCount = 1
	k8sClient := &k8s.Client{}
	rec := recordRequestWrites(t, k8sClient, testNodeC)
	nodes := map[string]nodeinfo.NodeInfo{
		testNodeA: {NodeID: testNodeA, Ready: true},
		"node-b":  {NodeID: "node-b", Ready: true},
		testNodeC: {NodeID: testNodeC, Ready: true},
	}

	err := requestMissingPartitionsForVolume(context.Background(), k8sClient, volumeCR, testNodeA, nodes)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(rec.applied) != 0 {
		t.Fatalf("expected no request while node-b's request is fresh, got %+v", rec.applied)
	}
}

// A request stamped ahead of the owner's clock (an earlier owner's clock skew)
// is fresh.
//
//nolint:paralleltest // gomonkey patches global functions
func TestRequestMissingPartitions_FutureStampedRequestIsCredited(t *testing.T) {
	future := metav1.Time{Time: time.Now().Add(2 * time.Minute)}
	volumeCR := pendingVolume(1, append(fullCopy(testNodeA, "aaaa", 1), requestedEntry(testNodeC, 1, &future))...)
	k8sClient := &k8s.Client{}
	rec := recordRequestWrites(t, k8sClient, testNodeD)
	nodes := map[string]nodeinfo.NodeInfo{
		testNodeA: {NodeID: testNodeA, Ready: true},
		testNodeC: {NodeID: testNodeC, Ready: true},
		testNodeD: {NodeID: testNodeD, Ready: true},
	}

	err := requestMissingPartitionsForVolume(context.Background(), k8sClient, volumeCR, testNodeA, nodes)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(rec.applied) != 0 {
		t.Fatalf("expected no request while node-c's request is stamped in the future, got %+v", rec.applied)
	}
}

// Once a replacement copy is counted the tick reaches deficit <= 0 before the
// request step, so the doomed copy's marking must be retried there: the tick
// that requested may have failed to mark, or the member was not data-bearing
// yet. Only the doomed node's member is marked; the whole copy is untouched.
//
//nolint:paralleltest // gomonkey patches global functions
func TestRequestMissingPartitions_MarkingRetriedWhileReplacementIsCounted(t *testing.T) {
	fresh := metav1.Time{Time: time.Now().Add(-1 * time.Minute)}
	survivorOnB := memberEntry("node-b", "bbbb", 1, k8s.StateSynced)
	volumeCR := pendingVolume(2, append(fullCopy(testNodeA, "aaaa", 2), survivorOnB, requestedEntry(testNodeC, 1, &fresh), requestedEntry(testNodeC, 2, &fresh))...)
	stubDeviceScan(t, mdDeviceScan(volumeCR, volumeCR.Status.Partitions...))
	k8sClient := &k8s.Client{}
	rec := recordRequestWrites(t, k8sClient, testNodeD)
	nodes := map[string]nodeinfo.NodeInfo{
		testNodeA: {NodeID: testNodeA, Ready: true},
		"node-b":  {NodeID: "node-b", Ready: true},
		testNodeC: {NodeID: testNodeC, Ready: true},
		testNodeD: {NodeID: testNodeD, Ready: true},
	}

	err := requestMissingPartitionsForVolume(context.Background(), k8sClient, volumeCR, testNodeA, nodes)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(rec.applied) != 0 {
		t.Fatalf("expected no new request while node-c's copy is counted, got %+v", rec.applied)
	}
	if rec.marked[survivorOnB.PartitionUUID] != k8s.StateWantReplacement {
		t.Errorf("expected node-b's survivor marked %s, got %v", k8s.StateWantReplacement, rec.marked)
	}
	for _, member := range fullCopy(testNodeA, "aaaa", 2) {
		_, found := rec.marked[member.PartitionUUID]
		if found {
			t.Errorf("node-a's whole copy must not be marked, got %v", rec.marked)
		}
	}
}

// While node-b's owner still has a Deleting entry to drain, Step 4b waits and
// nothing is requested or marked.
//
//nolint:paralleltest // gomonkey patches global functions
func TestRequestMissingPartitions_NoMarkingWhileWaitingForDrain(t *testing.T) {
	volumeCR := pendingVolume(2, append(fullCopy(testNodeA, "aaaa", 2), memberEntry("node-b", "bbbb", 1, k8s.StateSynced), memberEntry("node-b", "bbbb", 2, k8s.StateDeleting))...)
	stubDeviceScan(t, mdDeviceScan(volumeCR, volumeCR.Status.Partitions...))
	k8sClient := &k8s.Client{}
	rec := recordRequestWrites(t, k8sClient, testNodeD)
	nodes := map[string]nodeinfo.NodeInfo{
		testNodeA: {NodeID: testNodeA, Ready: true},
		"node-b":  {NodeID: "node-b", Ready: true},
		testNodeD: {NodeID: testNodeD, Ready: true},
	}

	err := requestMissingPartitionsForVolume(context.Background(), k8sClient, volumeCR, testNodeA, nodes)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(rec.applied) != 0 || len(rec.marked) != 0 {
		t.Fatalf("expected no request and no mark while node-b drains, got applied %+v, marked %v", rec.applied, rec.marked)
	}
}

// A late-carved member that is still mid-write (Created) is not data-bearing,
// so the retry at deficit <= 0 leaves it alone.
//
//nolint:paralleltest // gomonkey patches global functions
func TestRequestMissingPartitions_LateCarveMidWriteIsNotMarked(t *testing.T) {
	expired := metav1.Time{Time: time.Now().Add(-10 * time.Minute)}
	entries := append(fullCopy(testNodeA, "aaaa", 2), fullCopy(testNodeD, "dddd", 2)...)
	volumeCR := pendingVolume(2, append(entries, memberEntry(testNodeC, "cccc", 1, k8s.StateCreated), requestedEntry(testNodeC, 2, &expired))...)
	stubDeviceScan(t, mdDeviceScan(volumeCR, volumeCR.Status.Partitions...))
	k8sClient := &k8s.Client{}
	rec := recordRequestWrites(t, k8sClient, testNodeE)
	nodes := map[string]nodeinfo.NodeInfo{
		testNodeA: {NodeID: testNodeA, Ready: true},
		testNodeC: {NodeID: testNodeC, Ready: true},
		testNodeD: {NodeID: testNodeD, Ready: true},
		testNodeE: {NodeID: testNodeE, Ready: true},
	}

	err := requestMissingPartitionsForVolume(context.Background(), k8sClient, volumeCR, testNodeA, nodes)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(rec.applied) != 0 || len(rec.marked) != 0 {
		t.Fatalf("expected no request and no mark for a mid-write carve, got applied %+v, marked %v", rec.applied, rec.marked)
	}
}

// During a replace (a Replacing member on node-d) the retry marks only node-d's
// data-bearing member; two whole copies elsewhere stay whole and the Replacing
// one is not re-marked.
//
//nolint:paralleltest // gomonkey patches global functions
func TestRequestMissingPartitions_MarkingRetryDuringReplaceKeepsCopiesWhole(t *testing.T) {
	entries := append(fullCopy(testNodeA, "aaaa", 2), fullCopy(testNodeC, "cccc", 2)...)
	replacingOnD := memberEntry(testNodeD, "dddd", 1, k8s.StateReplacing)
	syncedOnD := memberEntry(testNodeD, "dddd", 2, k8s.StateSynced)
	volumeCR := pendingVolume(2, append(entries, replacingOnD, syncedOnD)...)
	stubDeviceScan(t, mdDeviceScan(volumeCR, volumeCR.Status.Partitions...))
	k8sClient := &k8s.Client{}
	rec := recordRequestWrites(t, k8sClient, testNodeE)
	nodes := map[string]nodeinfo.NodeInfo{
		testNodeA: {NodeID: testNodeA, Ready: true},
		testNodeC: {NodeID: testNodeC, Ready: true},
		testNodeD: {NodeID: testNodeD, Ready: true},
		testNodeE: {NodeID: testNodeE, Ready: true},
	}

	err := requestMissingPartitionsForVolume(context.Background(), k8sClient, volumeCR, testNodeA, nodes)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(rec.applied) != 0 {
		t.Fatalf("expected no request during a replace, got %+v", rec.applied)
	}
	want := map[string]string{syncedOnD.PartitionUUID: k8s.StateWantReplacement}
	if !reflect.DeepEqual(rec.marked, want) {
		t.Errorf("expected only node-d's data-bearing member marked, got %v", rec.marked)
	}
}

// A one-copy move of a striped volume from node-b to the owner node-a, one column
// already Replacing: node-b's other partition is marked for eviction only while
// the running md array lists it. The entries are the ones read at the start of
// the pass, so their state may predate the loss of node-b. A mark on a partition
// that left the md array would overwrite the state that retires its entry, and
// nothing acts on such a mark.
//
//nolint:paralleltest // gomonkey patches global functions
func TestRequestMissingPartitions_MarksOnlyMDMembers(t *testing.T) {
	testCases := []struct {
		name       string
		state      string
		listed     bool // the md array lists node-b's column 2 partition
		deviceGone bool // that partition's device is not in the scan
		wantMarked bool
	}{
		{name: "in sync at the start of the pass, left the md array since", state: k8s.StateSynced},
		{name: "failed and removed from the md array", state: k8s.StateFaulty},
		{name: "device gone, md still lists the member", state: k8s.StateSynced, listed: true, deviceGone: true},
		{name: "in-sync member", state: k8s.StateSynced, listed: true, wantMarked: true},
		{name: "failed member the md array still lists", state: k8s.StateFaulty, listed: true, wantMarked: true},
	}
	//nolint:paralleltest // gomonkey patches global functions
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			replacingOnB := memberEntry("node-b", "bbbb", 1, k8s.StateReplacing)
			otherOnB := memberEntry("node-b", "bbbb", 2, testCase.state)
			members := append(fullCopy(testNodeA, "aaaa", 2), replacingOnB)
			volumeCR := pendingVolume(2, append(slices.Clone(members), otherOnB)...)
			volumeCR.Spec.ReplicaCount = 1
			if testCase.listed {
				members = append(members, otherOnB)
			}
			scan := mdDeviceScan(volumeCR, members...)
			if testCase.deviceGone {
				scan = slices.DeleteFunc(scan, func(device blkid.DeviceInfo) bool { return device.PartitionUUID == otherOnB.PartitionUUID })
			}
			stubDeviceScan(t, scan)
			k8sClient := &k8s.Client{}
			rec := recordRequestWrites(t, k8sClient)
			nodes := map[string]nodeinfo.NodeInfo{
				testNodeA: {NodeID: testNodeA, Ready: true},
				"node-b":  {NodeID: "node-b", Ready: true},
			}

			err := requestMissingPartitionsForVolume(context.Background(), k8sClient, volumeCR, testNodeA, nodes)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			want := map[string]string{}
			if testCase.wantMarked {
				want[otherOnB.PartitionUUID] = k8s.StateWantReplacement
			}
			if !reflect.DeepEqual(rec.marked, want) {
				t.Errorf("marked = %v, want %v", rec.marked, want)
			}
		})
	}
}

// A node whose only trace of the volume is a quarantine record holds no counted
// copy and no entry, so the owner asks it for a new copy at the freed key.
//
//nolint:paralleltest // gomonkey patches global functions
func TestRequestMissingPartitions_HoldingNodeGetsNewCopy(t *testing.T) {
	const holdingNode = "node-b"
	volumeCR := pendingVolume(1, fullCopy(testNodeA, "aaaa", 1)...)
	volumeCR.Status.QuarantinedPartitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: holdingNode, PartitionUUID: "77777701-bbbb-44a4-9b2a-07d927c803a7", State: k8s.StateSplitBrain},
	}
	stubDeviceScan(t, mdDeviceScan(volumeCR, volumeCR.Status.Partitions...))
	k8sClient := &k8s.Client{}
	rec := recordRequestWrites(t, k8sClient, holdingNode)
	nodes := map[string]nodeinfo.NodeInfo{
		testNodeA:   {NodeID: testNodeA, Ready: true},
		holdingNode: {NodeID: holdingNode, Ready: true},
	}

	err := requestMissingPartitionsForVolume(context.Background(), k8sClient, volumeCR, testNodeA, nodes)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := []meshstorv1.MeshStorVolumePartition{{NodeID: holdingNode, NVMEoFNamespaceID: 1, State: k8s.StateRequested}}
	if len(rec.applied) != 1 || rec.applied[0].UpdatedAt == nil {
		t.Fatalf("applied %+v, want one stamped request on %s", rec.applied, holdingNode)
	}
	rec.applied[0].UpdatedAt = nil
	if !reflect.DeepEqual(rec.applied, want) {
		t.Fatalf("applied %+v, want %+v", rec.applied, want)
	}
	if len(rec.marked) != 0 {
		t.Fatalf("marked %v, want nothing: no counted copy is doomed", rec.marked)
	}
}
