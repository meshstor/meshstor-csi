// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package k8s_test

import (
	"context"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/test/testenv"
)

// columnFieldOwners returns the SSA field managers that own .column for any
// partition entry, by scanning the managedFields fieldsV1 JSON for "f:column".
func columnFieldOwners(mfs []metav1.ManagedFieldsEntry) []string {
	owners := make([]string, 0)
	for _, mf := range mfs {
		if mf.FieldsV1 != nil && strings.Contains(string(mf.FieldsV1.Raw), `"f:column"`) {
			owners = append(owners, mf.Manager)
		}
	}

	return owners
}

// TestEnvtest_UpdatePartitionStates_RecordsColumn pins that the observed snapshot
// records each member's DeviceInfo.Column (a reliable column, >= 1), and leaves
// Column absent (nil) for an entry with no matching device and no prior reliable
// value — the -1 sentinel must never be written. Mirrors
// TestEnvtest_UpdatePartitionStates_RecordsSlot.
//
//nolint:paralleltest // envtest apiserver is shared per-process; integration scenario
func TestEnvtest_UpdatePartitionStates_RecordsColumn(t *testing.T) {
	ctx := devicecache.NewContext(context.Background())
	cli := testenv.Start(t)
	meshstor := k8s.NewClient(cli)
	testenv.SeedVolume(t, cli, "pvc-columnrec")
	err := meshstor.UpdateVolumeNodeName(ctx, "pvc-columnrec", "node-a")
	if err != nil {
		t.Fatalf("claim owner: %v", err)
	}

	const uuidA = "77777770-aaaa-4000-8000-000000000001"
	const uuidB = "77777770-bbbb-4000-8000-000000000002"
	err = meshstor.ApplyVolumeIntentPartition(ctx, "pvc-columnrec",
		meshstorv1.MeshStorVolumePartition{NodeID: "node-a", NVMEoFNamespaceID: 1, PartitionUUID: uuidA, State: k8s.StateCreated})
	if err != nil {
		t.Fatalf("intent apply A: %v", err)
	}
	err = meshstor.ApplyVolumeIntentPartition(ctx, "pvc-columnrec",
		meshstorv1.MeshStorVolumePartition{NodeID: "node-b", NVMEoFNamespaceID: 2, PartitionUUID: uuidB, State: k8s.StateCreated})
	if err != nil {
		t.Fatalf("intent apply B: %v", err)
	}
	err = meshstor.ApplyVolumeObservedPartitions(ctx, "pvc-columnrec",
		[]meshstorv1.MeshStorVolumePartition{
			{NodeID: "node-a", NVMEoFNamespaceID: 1, State: k8s.StateSynced},
			{NodeID: "node-b", NVMEoFNamespaceID: 2, State: k8s.StateSynced},
		})
	if err != nil {
		t.Fatalf("seed observed: %v", err)
	}

	// A matches a member device reporting column 2; B has no matching device.
	devicecache.Preload(ctx, []blkid.DeviceInfo{
		{Name: "nvme0n1p1", PartitionUUID: uuidA, Holders: []string{"md0"}, MDState: "in_sync", Slot: 3, Column: 2},
		operationalAnchor("md0"),
	})

	latest, err := meshstor.GetVolume(ctx, "pvc-columnrec")
	if err != nil {
		t.Fatalf("get volume: %v", err)
	}
	err = meshstor.UpdateVolumePartitionStatesByMDName(ctx, latest, "node-a", "md0")
	if err != nil {
		t.Fatalf("update states: %v", err)
	}

	var got meshstorv1.MeshStorVolume
	err = cli.Get(ctx, client.ObjectKey{Name: "pvc-columnrec"}, &got)
	if err != nil {
		t.Fatalf("get: %v", err)
	}

	columns := map[string]*int{}
	for _, p := range got.Status.Partitions {
		columns[p.NodeID] = p.Column
	}
	if columns["node-a"] == nil || *columns["node-a"] != 2 {
		t.Errorf("node-a column = %v, want 2 (matched device DeviceInfo.Column)", columns["node-a"])
	}
	if columns["node-b"] != nil {
		t.Errorf("node-b column = %d, want nil (no matching device, no prior reliable value; the -1 sentinel must not be written)", *columns["node-b"])
	}
}

// TestEnvtest_UpdatePartitionStates_PreservesColumnOnDrop pins that a reliably-read
// Column (>= 1) already stored in the CR is NOT dropped when a later observe tick
// reads an unreliable -1 (an unpositioned/unreadable-geometry member, or one not
// matched this tick). A fresh reliable read still updates it. Mirrors
// TestEnvtest_UpdatePartitionStates_PreservesSlotOnDrop.
//
//nolint:paralleltest,dupl // envtest apiserver is shared per-process; structurally mirrors TestEnvtest_UpdatePartitionStates_PreservesSlotOnDrop
func TestEnvtest_UpdatePartitionStates_PreservesColumnOnDrop(t *testing.T) {
	ctx := devicecache.NewContext(context.Background())
	cli := testenv.Start(t)
	meshstor := k8s.NewClient(cli)
	testenv.SeedVolume(t, cli, "pvc-columndrop")
	err := meshstor.UpdateVolumeNodeName(ctx, "pvc-columndrop", testNodeA)
	if err != nil {
		t.Fatalf("claim owner: %v", err)
	}

	const uuidA = "77777770-aaaa-4000-8000-000000000001"
	err = meshstor.ApplyVolumeIntentPartition(ctx, "pvc-columndrop",
		meshstorv1.MeshStorVolumePartition{NodeID: testNodeA, NVMEoFNamespaceID: 1, PartitionUUID: uuidA, State: k8s.StateCreated})
	if err != nil {
		t.Fatalf("intent apply: %v", err)
	}

	// observeColumn runs one observe tick where node-a's live member reports
	// deviceColumn, then returns the resulting CR-stored Column for node-a.
	observeColumn := func(deviceColumn int) *int {
		devicecache.Preload(ctx, []blkid.DeviceInfo{
			{Name: "nvme0n1p1", PartitionUUID: uuidA, Holders: []string{"md0"}, MDState: "in_sync", Column: deviceColumn},
			operationalAnchor("md0"),
		})
		latest, err := meshstor.GetVolume(ctx, "pvc-columndrop")
		if err != nil {
			t.Fatalf("get volume: %v", err)
		}
		err = meshstor.UpdateVolumePartitionStatesByMDName(ctx, latest, testNodeA, "md0")
		if err != nil {
			t.Fatalf("update states: %v", err)
		}
		var got meshstorv1.MeshStorVolume
		err = cli.Get(ctx, client.ObjectKey{Name: "pvc-columndrop"}, &got)
		if err != nil {
			t.Fatalf("get: %v", err)
		}
		for _, p := range got.Status.Partitions {
			if p.NodeID == testNodeA {
				return p.Column
			}
		}
		t.Fatal("node-a partition missing from snapshot")

		return nil
	}

	got := observeColumn(2)
	if got == nil || *got != 2 {
		t.Fatalf("after first reliable read: column = %v, want 2", got)
	}
	got = observeColumn(3)
	if got == nil || *got != 3 {
		t.Fatalf("after reliable update: column = %v, want 3", got)
	}
	got = observeColumn(-1)
	if got == nil {
		t.Error("after unreliable read: column = nil, want 3 preserved (must not drop a reliably-read value)")
	} else if *got != 3 {
		t.Errorf("after unreliable read: column = %d, want 3 preserved (must not drop a reliably-read value)", *got)
	}
}

// TestEnvtest_IntentApply_DoesNotClaimColumn pins that an intent apply which
// re-applies a CR-read partition (carrying the observed-written column) does NOT
// seize .column ownership from the observed manager. Mirrors
// TestEnvtest_IntentApply_DoesNotClaimSlot.
//
//nolint:paralleltest,dupl // envtest apiserver is shared per-process; structurally mirrors TestEnvtest_IntentApply_DoesNotClaimSlot
func TestEnvtest_IntentApply_DoesNotClaimColumn(t *testing.T) {
	ctx := devicecache.NewContext(context.Background())
	cli := testenv.Start(t)
	meshstor := k8s.NewClient(cli)
	testenv.SeedVolume(t, cli, "pvc-column")

	const uuid = "77777770-aaaa-4000-8000-000000000001"
	err := meshstor.ApplyVolumeIntentPartition(ctx, "pvc-column",
		meshstorv1.MeshStorVolumePartition{
			NodeID: "node-a", NVMEoFNamespaceID: 1,
			PartitionUUID: uuid, State: k8s.StateCreated,
		})
	if err != nil {
		t.Fatalf("intent apply: %v", err)
	}

	// observed claims .column = 2.
	column := 2
	err = meshstor.ApplyVolumeObservedPartitions(ctx, "pvc-column",
		[]meshstorv1.MeshStorVolumePartition{
			{NodeID: "node-a", NVMEoFNamespaceID: 1, State: k8s.StateSynced, Column: &column},
		})
	if err != nil {
		t.Fatalf("seed observed: %v", err)
	}

	// Intent re-applies a partition READ FROM THE CR (it carries Column=2).
	latest, err := meshstor.GetVolume(ctx, "pvc-column")
	if err != nil {
		t.Fatalf("get volume: %v", err)
	}
	if latest.Status.Partitions[0].Column == nil {
		t.Fatal("precondition: observed column not persisted")
	}
	err = meshstor.UpdatePartitionSize(ctx, latest, uuid, 6*1024*1024*1024)
	if err != nil {
		t.Fatalf("update size: %v", err)
	}

	var got meshstorv1.MeshStorVolume
	err = cli.Get(ctx, client.ObjectKey{Name: "pvc-column"}, &got)
	if err != nil {
		t.Fatalf("get: %v", err)
	}

	owners := columnFieldOwners(got.GetManagedFields())
	foundObserved := false
	for _, owner := range owners {
		if owner == k8s.FieldManagerObserved {
			foundObserved = true
		}
		if strings.HasPrefix(owner, k8s.FieldManagerIntent+"-") {
			t.Errorf("intent manager %q claimed .column; it must stay observed-only", owner)
		}
	}
	if !foundObserved {
		t.Errorf(".column owners = %v, want the observed manager %q to own it", owners, k8s.FieldManagerObserved)
	}
	if got.Status.Partitions[0].Column == nil || *got.Status.Partitions[0].Column != 2 {
		t.Errorf("column value = %v, want 2 (observed value must survive the intent apply)", got.Status.Partitions[0].Column)
	}
}
