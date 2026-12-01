// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"testing"

	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

//nolint:funlen // table-driven test
func TestClassify(t *testing.T) {
	t.Parallel()

	const localNode = "node-2"

	mkPartition := func(uuid, label string) blkid.DeviceInfo {
		return blkid.DeviceInfo{
			Name:           "nvme0n1p3",
			ParentName:     "nvme0n1",
			DeviceType:     blkid.TypePartition,
			PartitionUUID:  uuid,
			PartitionLabel: label,
		}
	}

	tests := []struct {
		name           string
		partition      blkid.DeviceInfo
		claims         map[claimKey]string
		volumePrefixes map[string]struct{}
		force          bool
		wantBucket     bucket
	}{
		{
			name:      "claimed_in_default_mode",
			partition: mkPartition("77777770-1111-aaaa-bbbb-deadbeef0001", "meshstor-01-1111-pvc-deadbeef-0001"),
			claims: map[claimKey]string{
				{nodeID: localNode, partitionUUID: "77777770-1111-aaaa-bbbb-deadbeef0001"}: "",
			},
			volumePrefixes: map[string]struct{}{"pvc-deadbeef-0001": {}},
			force:          false,
			wantBucket:     bucketClaimed,
		},
		{
			name:      "claimed_in_force_mode",
			partition: mkPartition("77777770-1111-aaaa-bbbb-deadbeef0001", "meshstor-01-1111-pvc-deadbeef-0001"),
			claims: map[claimKey]string{
				{nodeID: localNode, partitionUUID: "77777770-1111-aaaa-bbbb-deadbeef0001"}: "",
			},
			volumePrefixes: map[string]struct{}{"pvc-deadbeef-0001": {}},
			force:          true,
			wantBucket:     bucketClaimed,
		},
		{
			name:           "unknown_volume_cr_gone",
			partition:      mkPartition("77777770-1111-aaaa-bbbb-deadbeef0002", "meshstor-01-1111-pvc-deadbeef-0002"),
			claims:         map[claimKey]string{},
			volumePrefixes: map[string]struct{}{},
			force:          false,
			wantBucket:     bucketUnknown,
		},
		{
			name:      "stale_default_skipped",
			partition: mkPartition("77777770-1111-aaaa-bbbb-deadbeef0003", "meshstor-01-1111-pvc-deadbeef-0003"),
			claims: map[claimKey]string{
				{nodeID: "node-9", partitionUUID: "77777770-1111-aaaa-bbbb-deadbeef0003"}: "",
			},
			volumePrefixes: map[string]struct{}{"pvc-deadbeef-0003": {}},
			force:          false,
			wantBucket:     bucketStale,
		},
		{
			name:      "stale_force_retires",
			partition: mkPartition("77777770-1111-aaaa-bbbb-deadbeef0003", "meshstor-01-1111-pvc-deadbeef-0003"),
			claims: map[claimKey]string{
				{nodeID: "node-9", partitionUUID: "77777770-1111-aaaa-bbbb-deadbeef0003"}: "",
			},
			volumePrefixes: map[string]struct{}{"pvc-deadbeef-0003": {}},
			force:          true,
			wantBucket:     bucketStale,
		},
		{
			name:      "classify_split_brain_bucket_default",
			partition: mkPartition("77777701-1111-aaaa-bbbb-deadbeef0006", "meshstor-01-1111-pvc-deadbeef-0006"),
			claims: map[claimKey]string{
				{nodeID: localNode, partitionUUID: "77777701-1111-aaaa-bbbb-deadbeef0006"}: "pvc-deadbeef-0006-0000-0000-000000000000",
			},
			volumePrefixes: map[string]struct{}{"pvc-deadbeef-0006": {}},
			force:          false,
			wantBucket:     bucketSplitBrain,
		},
		{
			name:      "classify_split_brain_bucket_force",
			partition: mkPartition("77777701-1111-aaaa-bbbb-deadbeef0006", "meshstor-01-1111-pvc-deadbeef-0006"),
			claims: map[claimKey]string{
				{nodeID: localNode, partitionUUID: "77777701-1111-aaaa-bbbb-deadbeef0006"}: "pvc-deadbeef-0006-0000-0000-000000000000",
			},
			volumePrefixes: map[string]struct{}{"pvc-deadbeef-0006": {}},
			force:          true,
			wantBucket:     bucketSplitBrain,
		},
		{
			// A record is matched by (node, UUID): another node's record leaves this partition stale.
			name:      "split_brain_record_of_other_node_is_stale",
			partition: mkPartition("77777701-1111-aaaa-bbbb-deadbeef0006", "meshstor-01-1111-pvc-deadbeef-0006"),
			claims: map[claimKey]string{
				{nodeID: "node-9", partitionUUID: "77777701-1111-aaaa-bbbb-deadbeef0006"}: "pvc-deadbeef-0006-0000-0000-000000000000",
			},
			volumePrefixes: map[string]struct{}{"pvc-deadbeef-0006": {}},
			force:          true,
			wantBucket:     bucketStale,
		},
		{
			name:           "malformed_label_garbage",
			partition:      mkPartition("77777770-1111-aaaa-bbbb-deadbeef0004", "garbage-label"),
			claims:         map[claimKey]string{},
			volumePrefixes: map[string]struct{}{},
			force:          false,
			wantBucket:     bucketMalformed,
		},
		{
			name:           "malformed_empty_label",
			partition:      mkPartition("77777770-1111-aaaa-bbbb-deadbeef0005", ""),
			claims:         map[claimKey]string{},
			volumePrefixes: map[string]struct{}{},
			force:          false,
			wantBucket:     bucketMalformed,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := classify(tt.partition, localNode, tt.claims, tt.volumePrefixes, tt.force)
			if got.bucket != tt.wantBucket {
				t.Fatalf("classify(%q): bucket=%v, want %v (reason=%q)", tt.partition.PartitionUUID, got.bucket, tt.wantBucket, got.reason)
			}
		})
	}
}

func TestShouldRetire(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		bucket     bucket
		force      bool
		wantRetire bool
	}{
		{name: "claimed_default", bucket: bucketClaimed, force: false, wantRetire: false},
		{name: "claimed_force", bucket: bucketClaimed, force: true, wantRetire: false},
		{name: "unknown_default", bucket: bucketUnknown, force: false, wantRetire: true},
		{name: "unknown_force", bucket: bucketUnknown, force: true, wantRetire: true},
		{name: "stale_default", bucket: bucketStale, force: false, wantRetire: false},
		{name: "stale_force", bucket: bucketStale, force: true, wantRetire: true},
		{name: "malformed_default", bucket: bucketMalformed, force: false, wantRetire: true},
		{name: "malformed_force", bucket: bucketMalformed, force: true, wantRetire: true},
		{name: "split_brain_default", bucket: bucketSplitBrain, force: false, wantRetire: false},
		{name: "split_brain_force", bucket: bucketSplitBrain, force: true, wantRetire: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := shouldRetire(tt.bucket, tt.force)
			if got != tt.wantRetire {
				t.Fatalf("shouldRetire(%v, force=%v)=%v, want %v", tt.bucket, tt.force, got, tt.wantRetire)
			}
		})
	}
}

func TestBucketString_SplitBrain(t *testing.T) {
	t.Parallel()

	got := bucketSplitBrain.String()
	if got != "split-brain" {
		t.Fatalf("bucketSplitBrain.String()=%q, want %q", got, "split-brain")
	}
}
