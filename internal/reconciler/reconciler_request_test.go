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
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/nodeinfo"
)

const (
	testNodeA = "node-a"
	testNodeC = "node-c"
)

//nolint:paralleltest,funlen // gomonkey patches global functions
func TestRequestMissingPartitions_ExpireTimedOutMissing(t *testing.T) {
	ctx := context.Background()
	expired := metav1.Time{Time: time.Now().Add(-20 * time.Minute)}
	fresh := metav1.Time{Time: time.Now().Add(-1 * time.Minute)}

	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Spec.ReplicaCount = 2
	volumeCR.Spec.StripeWidth = 1
	volumeCR.Spec.Capacity = *resource.NewQuantity(1<<30, resource.BinarySI) // 1 GiB
	volumeCR.Spec.MemberMissingTimeout = 900
	volumeCR.Spec.NVMEoFNamespaceIDs = []uint32{1, 2}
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

	// Last apply should be a StateRequested partition on node-c
	lastApply := applied[len(applied)-1]
	if lastApply.State != k8s.StateRequested || lastApply.NodeID != testNodeC {
		t.Errorf("expected last apply = {node-c, Requested}, got {%q, %q}",
			lastApply.NodeID, lastApply.State)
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

//nolint:paralleltest // gomonkey patches global functions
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

	for _, p := range applied {
		if p.State == k8s.StateRequested && p.NodeID == "node-b" {
			t.Error("node-b should be excluded (has existing partition)")
		}
		if p.State == k8s.StateRequested && p.NodeID == testNodeC {
			return // success
		}
	}
	t.Error("expected StateRequested apply on node-c")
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
	last := applied[len(applied)-1]
	if last.State != k8s.StateRequested || last.NodeID != testNodeC {
		t.Errorf("expected last apply = {node-c, Requested}, got {%q, %q}", last.NodeID, last.State)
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
	last := applied[len(applied)-1]
	if last.State != k8s.StateRequested || last.NodeID != testNodeC {
		t.Errorf("expected last apply = {node-c, Requested}, got {%q, %q}", last.NodeID, last.State)
	}
}
