// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package reconciler //nolint:testpackage // tests unexported functions

import (
	"context"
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
	testRequestVolumeName = "pvc-0000aaaa-aaaa-4aa4-9aa2-07d927c803a7"
)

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

func TestRequestMissingPartitions_NoReRequestWhenPending(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	now := metav1.Time{Time: time.Now()}

	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Spec.ReplicaCount = 2
	volumeCR.Spec.StripeWidth = 1
	volumeCR.Spec.MemberMissingTimeout = 900
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: testNodeA, PartitionUUID: "uuid-a", State: k8s.StateSynced, UpdatedAt: &now},
		{NodeID: testNodeC, State: k8s.StateRequested, UpdatedAt: &now},
	}

	// StateRequested counts as active, deficit = 2 - 2 = 0 → no action
	err := requestMissingPartitionsForVolume(ctx, nil, volumeCR, testNodeA, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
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
	patches.ApplyFunc(nodeinfo.ScoreNodes,
		func(_ context.Context, _ map[string]nodeinfo.NodeInfo, _ string, _ uint64, _ int, _ uint16) []nodeinfo.NodeScore {
			return []nodeinfo.NodeScore{{NodeID: testNodeC, HasEnoughSpace: true}}
		})
	t.Cleanup(patches.Reset)

	nodes := map[string]nodeinfo.NodeInfo{testNodeA: {}, testNodeC: {}}
	// deficit = 1 missing copy; node-a holds a full copy (YY 1 and 2) so it is
	// excluded from selection (it is present in Status.Partitions). The fresh node
	// must get a WHOLE stripeWidth copy — one member of every column.
	err := selectAndRequestPartitions(ctx, k8sClient, volumeCR, testNodeA, nodes, 1, map[string]bool{}, now)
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
	k8sClient := &k8s.Client{}

	patches := gomonkey.NewPatches()
	patches.ApplyMethodFunc(k8sClient, "ApplyVolumeIntentPartition",
		func(_ context.Context, _ string, partition meshstorv1.MeshStorVolumePartition) error {
			applied = append(applied, partition)
			return nil
		})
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
	k8sClient := &k8s.Client{}

	patches := gomonkey.NewPatches()
	patches.ApplyMethodFunc(k8sClient, "ApplyVolumeIntentPartition",
		func(_ context.Context, _ string, partition meshstorv1.MeshStorVolumePartition) error {
			applied = append(applied, partition)
			return nil
		})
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
