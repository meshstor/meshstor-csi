// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume //nolint:testpackage // tests unexported functions

import (
	"context"
	"testing"

	"github.com/agiledragon/gomonkey/v2"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/mdraid"
	"github.com/meshstor/meshstor-csi/internal/nodeinfo"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

// The incident on pvc-298c7c11 (the 2c1d-node-drain
// post-check of an e2e all.sh run): replicaCount 2, stripeWidth 1. The owner
// changed while the `--replace` of 7984@ms-01-02 by a553@ms-01-03 was still
// syncing. The new owner ms-01-01 assembled from its own local copy alone:
// the connect wait skipped the Replacing source and the assemble skipped the
// incomplete replacement. The array holds ONE in_sync member of two; the
// Replacing source is a complete copy that is merely not connected.
const (
	handoffLocalNodeID = "ms-01-01"
	handoffLocalUUID   = "77777701-6f62-43e9-bfee-4531312002e4" // local, the only array member
	handoffSourceUUID  = "77777701-7984-43e9-bfee-4531312002e4" // Replacing source
	handoffReplUUID    = "77777701-a553-43e9-bfee-4531312002e4" // incomplete replacement, Missing
	handoffSourceName  = "nvme3n1"                              // the source's NVMe-oF namespace when connected
)

func handoffVolumeCR() *meshstorv1.MeshStorVolume {
	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Spec.ReplicaCount = 2
	volumeCR.Spec.StripeWidth = 1
	volumeCR.Status.NodeName = handoffLocalNodeID
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: handoffLocalNodeID, PartitionUUID: handoffLocalUUID, State: k8s.StateSynced},
		{NodeID: "ms-01-02", PartitionUUID: handoffSourceUUID, State: k8s.StateReplacing},
		{NodeID: "ms-01-03", PartitionUUID: handoffReplUUID, State: k8s.StateMissing},
	}

	return volumeCR
}

func handoffOneMemberArray(t *testing.T) blkid.DeviceInfo {
	t.Helper()
	mdDevice := blkid.DeviceInfo{
		Name:      "ms102",
		MDAction:  "idle",
		MDState:   "active",
		MDMembers: map[string]string{testPartition0n1: "in_sync"},
	}
	if mdraid.AreDeviceMembersSynced(mdDevice, 2, 1) {
		t.Fatal("fixture error: a one-member replicaCount=2 array must not read as fully redundant")
	}

	return mdDevice
}

// runHandoffReplacementPass drives ProcessPartitionReplacement over the
// given device scan and returns the single state transition it requested.
func runHandoffReplacementPass(t *testing.T, volumeCR *meshstorv1.MeshStorVolume, mdDevice blkid.DeviceInfo, devices []blkid.DeviceInfo) (string, string) {
	t.Helper()
	var updatedUUID, updatedState string
	patches := gomonkey.NewPatches()
	patches.ApplyFunc(devicecache.GetDevices, func(_ context.Context) ([]blkid.DeviceInfo, error) {
		return devices, nil
	})
	patches.ApplyMethodFunc(&k8s.Client{}, "RequestVolumePartitionStateUpdate",
		func(_ context.Context, _ *meshstorv1.MeshStorVolume, uuid string, state string) error {
			updatedUUID, updatedState = uuid, state

			return nil
		})
	t.Cleanup(patches.Reset)

	err := ProcessPartitionReplacement(context.Background(), nil, volumeCR, mdDevice, handoffLocalNodeID, map[string]nodeinfo.NodeInfo{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	return updatedUUID, updatedState
}

// The source is not reachable from the new owner at all (its node's re-export
// has not landed): release it to the missing-member lifecycle — Missing, so
// the import path re-adds it when it connects and memberMissingTimeout
// retires it if it never does — instead of deleting the only other copy.
//
//nolint:paralleltest // gomonkey patches global functions
func TestProcessPartitionReplacementReleasesUnreachableSourceAsMissing(t *testing.T) {
	volumeCR := handoffVolumeCR()
	mdDevice := handoffOneMemberArray(t)
	local := blkid.DeviceInfo{Name: testPartition0n1, PartitionUUID: handoffLocalUUID, Slot: 0, Column: 1, MDState: "in_sync"}

	updatedUUID, updatedState := runHandoffReplacementPass(t, volumeCR, mdDevice, []blkid.DeviceInfo{local, mdDevice})

	if updatedUUID != handoffSourceUUID || updatedState != k8s.StateMissing {
		t.Fatalf("expected the unreachable Replacing source %s to become %q, got %s -> %q",
			handoffSourceUUID, k8s.StateMissing, updatedUUID, updatedState)
	}
}

// The source has connected (its namespace is in the device scan) but is not
// an array member yet. Still Missing — the same rule as the unreachable case:
// the Probe's import step, which runs after this pass, re-adds a Missing
// member this very tick, and the observed updater then records its real
// state. Holding the entry Replacing instead would wedge the volume behind
// hasReplacing for good if the re-add were refused on every tick.
//
//nolint:paralleltest // gomonkey patches global functions
func TestProcessPartitionReplacementReleasesConnectedSourceAsMissing(t *testing.T) {
	volumeCR := handoffVolumeCR()
	mdDevice := handoffOneMemberArray(t)
	local := blkid.DeviceInfo{Name: testPartition0n1, PartitionUUID: handoffLocalUUID, Slot: 0, Column: 1, MDState: "in_sync"}
	source := blkid.DeviceInfo{
		Name: handoffSourceName, PartitionUUID: handoffSourceUUID,
		DeviceTransport: blkid.TransportNVMEoF, NVMEoFQualifiedName: testRemoteNQN,
	}

	updatedUUID, updatedState := runHandoffReplacementPass(t, volumeCR, mdDevice, []blkid.DeviceInfo{local, source, mdDevice})

	if updatedUUID != handoffSourceUUID || updatedState != k8s.StateMissing {
		t.Fatalf("expected the connected Replacing source %s to become %q, got %s -> %q",
			handoffSourceUUID, k8s.StateMissing, updatedUUID, updatedState)
	}
}

// The source is a LOCAL partition of this node (the workload came back to the
// source's node mid-replace) that the stage refused to assemble. Nothing
// re-adds a local partition into a running array — the import step takes
// remote partitions only, host revival needs a fully synced array — so only
// the missing-member lifecycle (re-add if it ever joins, retire on timeout)
// can resolve it. Missing, like any other absent member.
//
//nolint:paralleltest // gomonkey patches global functions
func TestProcessPartitionReplacementReleasesUnassembledLocalSourceAsMissing(t *testing.T) {
	volumeCR := handoffVolumeCR()
	volumeCR.Status.Partitions[1].NodeID = handoffLocalNodeID
	mdDevice := handoffOneMemberArray(t)
	local := blkid.DeviceInfo{Name: testPartition0n1, PartitionUUID: handoffLocalUUID, Slot: 0, Column: 1, MDState: "in_sync"}
	source := blkid.DeviceInfo{Name: testPartition1n1, PartitionUUID: handoffSourceUUID}

	updatedUUID, updatedState := runHandoffReplacementPass(t, volumeCR, mdDevice, []blkid.DeviceInfo{local, source, mdDevice})

	if updatedUUID != handoffSourceUUID || updatedState != k8s.StateMissing {
		t.Fatalf("expected the unassembled local Replacing source %s to become %q, got %s -> %q",
			handoffSourceUUID, k8s.StateMissing, updatedUUID, updatedState)
	}
}

// Two-column fixtures (replicaCount 2, stripeWidth 2). The Replacing source
// belongs to column 1; whether it may be deleted depends on ITS column alone.
const (
	twoColSourceUUID = "77777701-0001-4845-ac4d-951d23573858" // column 1, Replacing, absent
	twoColMember1a   = "77777701-0a0a-4845-ac4d-951d23573858"
	twoColMember1b   = "77777701-0b0b-4845-ac4d-951d23573858"
	twoColMember2a   = "77777702-0a0a-4845-ac4d-951d23573858"
	twoColMember2b   = "77777702-0b0b-4845-ac4d-951d23573858"
	twoColMember2c   = "77777702-0c0c-4845-ac4d-951d23573858"
)

func twoColumnVolumeCR() *meshstorv1.MeshStorVolume {
	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Spec.ReplicaCount = 2
	volumeCR.Spec.StripeWidth = 2
	volumeCR.Status.NodeName = handoffLocalNodeID
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: "ms-01-02", PartitionUUID: twoColSourceUUID, State: k8s.StateReplacing},
	}

	return volumeCR
}

// A big array replaces members one column at a time. The source's column 1
// already holds two in_sync copies without it (its replacement completed and
// a previous Probe's --remove succeeded but the CR write was lost) while
// column 2 is still rebuilding: the array as a whole is not synced, the
// source's column is. Delete it — holding it would stall the missed-remove
// recovery behind every other column's resync.
//
//nolint:paralleltest // gomonkey patches global functions
func TestProcessPartitionReplacementDeletesSourceWhoseColumnIsRedundantWhileAnotherRebuilds(t *testing.T) {
	volumeCR := twoColumnVolumeCR()
	members := []blkid.DeviceInfo{
		{Name: testPartition0n1, PartitionUUID: twoColMember1a, Slot: 0, Column: 1, MDState: "in_sync"},
		{Name: testPartition1n1, PartitionUUID: twoColMember1b, Slot: 1, Column: 1, MDState: "in_sync"},
		{Name: testPartition2n1, PartitionUUID: twoColMember2a, Slot: 2, Column: 2, MDState: "in_sync"},
		{Name: testPartition3n1, PartitionUUID: twoColMember2b, Slot: 3, Column: 2, MDState: "spare"},
	}
	mdDevice := blkid.DeviceInfo{
		Name:     "ms102",
		MDAction: "recover",
		MDState:  "active",
		MDMembers: map[string]string{
			testPartition0n1: "in_sync", testPartition1n1: "in_sync",
			testPartition2n1: "in_sync", testPartition3n1: "spare",
		},
	}
	if mdraid.AreDeviceMembersSynced(mdDevice, 2, 2) {
		t.Fatal("fixture error: an array with a rebuilding column must not read as fully synced")
	}

	updatedUUID, updatedState := runHandoffReplacementPass(t, volumeCR, mdDevice, append(members, mdDevice))

	if updatedUUID != twoColSourceUUID || updatedState != k8s.StateDeleting {
		t.Fatalf("expected the source of a fully redundant column to become %q, got %s -> %q",
			k8s.StateDeleting, updatedUUID, updatedState)
	}
}

// The array-wide in_sync count reaches replicaCount*stripeWidth only because
// column 2 is over-provisioned; the source's column 1 holds a single copy.
// The source is still that column's second copy: it must not be deleted.
//
//nolint:paralleltest // gomonkey patches global functions
func TestProcessPartitionReplacementKeepsSourceWhoseColumnHasOneCopyDespiteExcessElsewhere(t *testing.T) {
	volumeCR := twoColumnVolumeCR()
	members := []blkid.DeviceInfo{
		{Name: testPartition0n1, PartitionUUID: twoColMember1a, Slot: 0, Column: 1, MDState: "in_sync"},
		{Name: testPartition1n1, PartitionUUID: twoColMember2a, Slot: 2, Column: 2, MDState: "in_sync"},
		{Name: testPartition2n1, PartitionUUID: twoColMember2b, Slot: 3, Column: 2, MDState: "in_sync"},
		{Name: testPartition3n1, PartitionUUID: twoColMember2c, Slot: 3, Column: 2, MDState: "in_sync"},
	}
	mdDevice := blkid.DeviceInfo{
		Name:     "ms102",
		MDAction: "idle",
		MDState:  "active",
		MDMembers: map[string]string{
			testPartition0n1: "in_sync", testPartition1n1: "in_sync",
			testPartition2n1: "in_sync", testPartition3n1: "in_sync",
		},
	}
	if !mdraid.AreDeviceMembersSynced(mdDevice, 2, 2) {
		t.Fatal("fixture error: the array-wide count must read as synced for this test to mean anything")
	}

	updatedUUID, updatedState := runHandoffReplacementPass(t, volumeCR, mdDevice, append(members, mdDevice))

	if updatedUUID != twoColSourceUUID || updatedState != k8s.StateMissing {
		t.Fatalf("expected the source of a one-copy column to become %q, got %s -> %q",
			k8s.StateMissing, updatedUUID, updatedState)
	}
}
