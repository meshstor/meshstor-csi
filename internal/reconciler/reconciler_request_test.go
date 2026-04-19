// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package reconciler //nolint:testpackage // tests unexported functions

import (
	"context"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/nodeinfo"
)

//nolint:paralleltest,funlen // gomonkey patches global functions
func TestRequestMissingPartitions_ExpireTimedOutMissing(t *testing.T) {
	ctx := context.Background()
	expired := metav1.Time{Time: time.Now().Add(-20 * time.Minute)}
	fresh := metav1.Time{Time: time.Now().Add(-1 * time.Minute)}

	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Spec.NumberOfCopies = 2
	volumeCR.Spec.DrivesPerCopy = 1
	volumeCR.Spec.CapacityBytes = 1 << 30 // 1 GiB
	volumeCR.Spec.MemberMissingTimeout = 900
	volumeCR.Spec.NVMEoFNamespaceIDs = []uint32{1, 2}
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: "node-a", PartitionUUID: "uuid-a", State: k8s.StateSynced, UpdatedAt: &fresh},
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
		func(_ context.Context, _ map[string]nodeinfo.NodeInfo, _ string, _ uint64, _ int) []nodeinfo.NodeScore {
			return []nodeinfo.NodeScore{{NodeID: "node-c", HasEnoughSpace: true}}
		})
	t.Cleanup(patches.Reset)

	nodes := map[string]nodeinfo.NodeInfo{"node-a": {}, "node-c": {}}
	err := requestMissingPartitionsForVolume(ctx, k8sClient, volumeCR, "node-a", nodes)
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
	if lastApply.State != k8s.StateRequested || lastApply.NodeID != "node-c" {
		t.Errorf("expected last apply = {node-c, Requested}, got {%q, %q}",
			lastApply.NodeID, lastApply.State)
	}
}

//nolint:paralleltest // gomonkey patches global functions
func TestRequestMissingPartitions_NumberOfCopiesIncreased(t *testing.T) {
	ctx := context.Background()
	now := metav1.Time{Time: time.Now()}

	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Spec.NumberOfCopies = 3 // increased from 2
	volumeCR.Spec.DrivesPerCopy = 1
	volumeCR.Spec.CapacityBytes = 1 << 30
	volumeCR.Spec.MemberMissingTimeout = 900
	volumeCR.Spec.NVMEoFNamespaceIDs = []uint32{1, 2}
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: "node-a", PartitionUUID: "uuid-a", State: k8s.StateSynced, UpdatedAt: &now},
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
		func(_ context.Context, _ map[string]nodeinfo.NodeInfo, _ string, _ uint64, _ int) []nodeinfo.NodeScore {
			return []nodeinfo.NodeScore{{NodeID: "node-c", HasEnoughSpace: true}}
		})
	t.Cleanup(patches.Reset)

	nodes := map[string]nodeinfo.NodeInfo{
		"node-a": {},
		"node-c": {},
	}

	err := requestMissingPartitionsForVolume(ctx, k8sClient, volumeCR, "node-a", nodes)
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
	volumeCR.Spec.NumberOfCopies = 2
	volumeCR.Spec.DrivesPerCopy = 1
	volumeCR.Spec.MemberMissingTimeout = 900
	volumeCR.Spec.NVMEoFNamespaceIDs = []uint32{1, 2}
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: "node-a", PartitionUUID: "uuid-a", State: k8s.StateSynced, UpdatedAt: &expired},
		{NodeID: "node-b", PartitionUUID: "uuid-b", State: k8s.StateReplacing, UpdatedAt: &expired},
	}

	// hasReplacing=true, deficit=0 (only Deleting/Replacing excluded from active count,
	// and no partitions transitioned to Deleting), so function returns early with no update.
	err := requestMissingPartitionsForVolume(ctx, nil, volumeCR, "node-a", nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestRequestMissingPartitions_NoDeficit(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	now := metav1.Time{Time: time.Now()}

	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Spec.NumberOfCopies = 2
	volumeCR.Spec.DrivesPerCopy = 1
	volumeCR.Spec.MemberMissingTimeout = 900
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: "node-a", PartitionUUID: "uuid-a", State: k8s.StateSynced, UpdatedAt: &now},
		{NodeID: "node-b", PartitionUUID: "uuid-b", State: k8s.StateSynced, UpdatedAt: &now},
	}

	// deficit = 2 - 2 = 0 → no action
	err := requestMissingPartitionsForVolume(ctx, nil, volumeCR, "node-a", nil)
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
	volumeCR.Spec.NumberOfCopies = 2
	volumeCR.Spec.DrivesPerCopy = 1
	volumeCR.Spec.CapacityBytes = 1 << 30
	volumeCR.Spec.MemberMissingTimeout = 900
	volumeCR.Spec.NVMEoFNamespaceIDs = []uint32{1, 2}
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: "node-a", PartitionUUID: "uuid-a", State: k8s.StateSynced, UpdatedAt: &now},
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
		func(_ context.Context, _ map[string]nodeinfo.NodeInfo, _ string, _ uint64, _ int) []nodeinfo.NodeScore {
			return []nodeinfo.NodeScore{
				{NodeID: "node-b", HasEnoughSpace: true},
				{NodeID: "node-c", HasEnoughSpace: true},
			}
		})
	t.Cleanup(patches.Reset)

	nodes := map[string]nodeinfo.NodeInfo{
		"node-a": {},
		"node-b": {},
		"node-c": {},
	}

	err := requestMissingPartitionsForVolume(ctx, k8sClient, volumeCR, "node-a", nodes)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	for _, p := range applied {
		if p.State == k8s.StateRequested && p.NodeID == "node-b" {
			t.Error("node-b should be excluded (has existing partition)")
		}
		if p.State == k8s.StateRequested && p.NodeID == "node-c" {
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
	volumeCR.Spec.NumberOfCopies = 2
	volumeCR.Spec.DrivesPerCopy = 1
	volumeCR.Spec.MemberMissingTimeout = 900
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: "node-a", PartitionUUID: "uuid-a", State: k8s.StateSynced, UpdatedAt: &now},
		{NodeID: "node-c", State: k8s.StateRequested, UpdatedAt: &now},
	}

	// StateRequested counts as active, deficit = 2 - 2 = 0 → no action
	err := requestMissingPartitionsForVolume(ctx, nil, volumeCR, "node-a", nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}
