// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

func TestBuildClaims(t *testing.T) {
	t.Parallel()

	volumes := []meshstorv1.MeshStorVolume{
		{
			ObjectMeta: metav1.ObjectMeta{Name: "pvc-00b37c01-6223-44a4-9b2a-07d927c803a7"},
			Status: meshstorv1.MeshStorVolumeStatus{
				Partitions: []meshstorv1.MeshStorVolumePartition{
					{NodeID: "node-1", PartitionUUID: "77777770-aaaa-bbbb-cccc-000000000001"},
					{NodeID: "node-2", PartitionUUID: "77777770-aaaa-bbbb-cccc-000000000002"},
					{NodeID: "node-2", PartitionUUID: ""},
				},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "pvc-deadbeef-0000-0000-0000-000000000000"},
			Status: meshstorv1.MeshStorVolumeStatus{
				Partitions: []meshstorv1.MeshStorVolumePartition{
					{NodeID: "node-2", PartitionUUID: "77777770-aaaa-bbbb-cccc-000000000003"},
				},
			},
		},
	}

	claims := buildClaims(volumes)

	mustHave := []claimKey{
		{nodeID: "node-1", partitionUUID: "77777770-aaaa-bbbb-cccc-000000000001"},
		{nodeID: "node-2", partitionUUID: "77777770-aaaa-bbbb-cccc-000000000002"},
		{nodeID: "node-2", partitionUUID: "77777770-aaaa-bbbb-cccc-000000000003"},
	}
	for _, k := range mustHave {
		if _, ok := claims[k]; !ok {
			t.Errorf("missing claim %+v", k)
		}
	}

	if _, ok := claims[claimKey{nodeID: "node-2", partitionUUID: ""}]; ok {
		t.Error("claims should skip entries with empty partitionUUID")
	}

	if len(claims) != 3 {
		t.Errorf("claims size=%d, want 3", len(claims))
	}
}

// TestBuildClaims_RecordAndNewCopyOnOneNode: node-a holds the quarantined
// partition u1 and its new copy u3 of the same column (same YY). Only u1 is
// split-brain; u3 stays claimed.
func TestBuildClaims_RecordAndNewCopyOnOneNode(t *testing.T) {
	t.Parallel()

	const (
		volumeName = "pvc-00b37c01-6223-44a4-9b2a-07d927c803a7"
		recordUUID = "77777701-1111-44a4-9b2a-07d927c803a7"
		entryUUID  = "77777701-3333-44a4-9b2a-07d927c803a7"
		label      = "meshstor-01-1111-pvc-00b37c01-6223"
	)
	volumes := []meshstorv1.MeshStorVolume{
		{
			ObjectMeta: metav1.ObjectMeta{Name: volumeName},
			Status: meshstorv1.MeshStorVolumeStatus{
				Partitions: []meshstorv1.MeshStorVolumePartition{
					{NodeID: "node-a", PartitionUUID: entryUUID},
					{NodeID: "node-b", PartitionUUID: "77777701-2222-44a4-9b2a-07d927c803a7"},
				},
				QuarantinedPartitions: []meshstorv1.MeshStorVolumePartition{
					{NodeID: "node-a", PartitionUUID: recordUUID, State: k8s.StateSplitBrain},
				},
			},
		},
	}

	claims := buildClaims(volumes)
	prefixes := buildVolumePrefixes(volumes)

	gotRecord := claims[claimKey{nodeID: "node-a", partitionUUID: recordUUID}]
	if gotRecord != volumeName {
		t.Errorf("record claim=%q, want %q", gotRecord, volumeName)
	}
	gotEntry := claims[claimKey{nodeID: "node-a", partitionUUID: entryUUID}]
	if gotEntry != "" {
		t.Errorf("entry claim=%q, want \"\" for an entry", gotEntry)
	}

	recordPartition := blkid.DeviceInfo{Name: "nvme0n1p1", DeviceType: blkid.TypePartition, PartitionUUID: recordUUID, PartitionLabel: label}
	entryPartition := blkid.DeviceInfo{Name: "nvme0n1p2", DeviceType: blkid.TypePartition, PartitionUUID: entryUUID, PartitionLabel: label}
	got := classify(recordPartition, "node-a", claims, prefixes, true).bucket
	if got != bucketSplitBrain {
		t.Errorf("record partition bucket=%v, want %v", got, bucketSplitBrain)
	}
	got = classify(entryPartition, "node-a", claims, prefixes, true).bucket
	if got != bucketClaimed {
		t.Errorf("new copy bucket=%v, want %v", got, bucketClaimed)
	}
}

// TestBuildClaims_EntryWinsOverRecord: a partition in both lists stays
// claimed, so the tool never erases a counted partition.
func TestBuildClaims_EntryWinsOverRecord(t *testing.T) {
	t.Parallel()

	const partitionUUID = "77777701-1111-44a4-9b2a-07d927c803a7"
	volumes := []meshstorv1.MeshStorVolume{
		{
			ObjectMeta: metav1.ObjectMeta{Name: "pvc-00b37c01-6223-44a4-9b2a-07d927c803a7"},
			Status: meshstorv1.MeshStorVolumeStatus{
				Partitions: []meshstorv1.MeshStorVolumePartition{
					{NodeID: "node-a", PartitionUUID: partitionUUID, State: k8s.StateSynced},
					{NodeID: "node-b", PartitionUUID: "77777701-2222-44a4-9b2a-07d927c803a7"},
				},
				QuarantinedPartitions: []meshstorv1.MeshStorVolumePartition{
					{NodeID: "node-a", PartitionUUID: partitionUUID, State: k8s.StateSplitBrain},
				},
			},
		},
	}

	got, ok := buildClaims(volumes)[claimKey{nodeID: "node-a", partitionUUID: partitionUUID}]
	if !ok {
		t.Fatal("partition in both lists is not claimed")
	}
	if got != "" {
		t.Fatalf("claim=%q, want the entry's \"\"", got)
	}
}

func TestBuildVolumePrefixes(t *testing.T) {
	t.Parallel()

	volumes := []meshstorv1.MeshStorVolume{
		{ObjectMeta: metav1.ObjectMeta{Name: "pvc-00b37c01-6223-44a4-9b2a-07d927c803a7"}},
		{ObjectMeta: metav1.ObjectMeta{Name: "pvc-deadbeef-0000-0000-0000-000000000000"}},
		{ObjectMeta: metav1.ObjectMeta{Name: "short-name"}},
	}

	prefixes := buildVolumePrefixes(volumes)

	wantPresent := []string{"pvc-00b37c01-6223", "pvc-deadbeef-0000"}
	for _, p := range wantPresent {
		if _, ok := prefixes[p]; !ok {
			t.Errorf("missing prefix %q", p)
		}
	}
	if _, ok := prefixes["short-name"]; ok {
		t.Error("short-name should not produce a prefix")
	}
	if len(prefixes) != 2 {
		t.Errorf("prefixes size=%d, want 2", len(prefixes))
	}
}

func TestLocalDriveNames(t *testing.T) {
	t.Parallel()

	const localNode = "node-2"
	devices := map[string]meshstorv1.MeshStorNodeDevice{
		"node-1-nvme0n1": {Spec: meshstorv1.MeshStorNodeDeviceSpec{Node: "node-1", Device: "nvme0n1"}},
		"node-2-nvme0n1": {Spec: meshstorv1.MeshStorNodeDeviceSpec{Node: "node-2", Device: "nvme0n1"}},
		"node-2-nvme1n1": {Spec: meshstorv1.MeshStorNodeDeviceSpec{Node: "node-2", Device: "nvme1n1"}},
	}

	got := localDriveNames(devices, localNode)
	want := []string{"nvme0n1", "nvme1n1"}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	gotSet := map[string]struct{}{}
	for _, d := range got {
		gotSet[d] = struct{}{}
	}
	for _, d := range want {
		if _, ok := gotSet[d]; !ok {
			t.Errorf("missing drive %q", d)
		}
	}
}
