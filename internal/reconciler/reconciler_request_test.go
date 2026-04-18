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

	var updates []*meshstorv1.MeshStorVolume
	k8sClient := &k8s.Client{}

	patches := gomonkey.NewPatches()
	patches.ApplyMethodFunc(k8sClient, "UpdateVolumeStatus",
		func(_ context.Context, cr *meshstorv1.MeshStorVolume) error {
			snapshot := *cr
			snapshot.Status.Partitions = make([]meshstorv1.MeshStorVolumePartition, len(cr.Status.Partitions))
			copy(snapshot.Status.Partitions, cr.Status.Partitions)
			updates = append(updates, &snapshot)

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
	if len(updates) < 1 {
		t.Fatal("expected at least one CR update")
	}

	// First update persists Missing→Deleting transition
	for _, p := range updates[0].Status.Partitions {
		if p.PartitionUUID == "uuid-b" && p.State != k8s.StateDeleting {
			t.Errorf("expected uuid-b State=%q in first update, got %q", k8s.StateDeleting, p.State)
		}
	}

	// Last update should include the StateRequested partition
	lastUpdate := updates[len(updates)-1]
	hasRequested := false
	for _, p := range lastUpdate.Status.Partitions {
		if p.State == k8s.StateRequested && p.NodeID == "node-c" {
			hasRequested = true
		}
	}
	if !hasRequested {
		t.Error("expected a StateRequested partition on node-c")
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

	var updatedCR *meshstorv1.MeshStorVolume
	k8sClient := &k8s.Client{}

	patches := gomonkey.NewPatches()
	patches.ApplyMethodFunc(k8sClient, "UpdateVolumeStatus",
		func(_ context.Context, cr *meshstorv1.MeshStorVolume) error {
			updatedCR = cr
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
	if updatedCR == nil {
		t.Fatal("expected CR update")
	}

	requestedCount := 0
	for _, p := range updatedCR.Status.Partitions {
		if p.State == k8s.StateRequested {
			requestedCount++
		}
	}
	if requestedCount != 1 {
		t.Errorf("expected 1 StateRequested partition, got %d", requestedCount)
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

	var lastUpdate *meshstorv1.MeshStorVolume
	k8sClient := &k8s.Client{}

	patches := gomonkey.NewPatches()
	patches.ApplyMethodFunc(k8sClient, "UpdateVolumeStatus",
		func(_ context.Context, cr *meshstorv1.MeshStorVolume) error {
			snapshot := *cr
			snapshot.Status.Partitions = make([]meshstorv1.MeshStorVolumePartition, len(cr.Status.Partitions))
			copy(snapshot.Status.Partitions, cr.Status.Partitions)
			lastUpdate = &snapshot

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
	if lastUpdate == nil {
		t.Fatal("expected CR update")
	}

	for _, p := range lastUpdate.Status.Partitions {
		if p.State == k8s.StateRequested && p.NodeID == "node-b" {
			t.Error("node-b should be excluded (has existing partition)")
		}
		if p.State == k8s.StateRequested && p.NodeID == "node-c" {
			return // success
		}
	}
	t.Error("expected StateRequested partition on node-c")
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
