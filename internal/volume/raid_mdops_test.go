// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume_test

import (
	"context"
	"crypto/sha256"
	"fmt"
	"slices"
	"testing"

	"github.com/agiledragon/gomonkey/v2"

	"github.com/meshstor/meshstor-csi/internal/volume"
	"github.com/meshstor/meshstor-csi/internal/volumeid"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

//nolint:funlen // table-driven test with many cases
func TestInterleaveMDPartitions(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	// volumeID is the volume every kept partition belongs to. Membership matches
	// FindPartitionsByVolumeID: a meshstor partition whose UUID carries the
	// volume's suffix (volumeID[18:40]). foreignVolumeID is an unrelated volume
	// whose members carry a different suffix and must be rejected.
	const volumeID = "pvc-00b37c01-6223-44a4-9b2a-07d927c803a7"
	const foreignVolumeID = "pvc-deadbeef-1111-2222-3333-444455556666"

	// part builds a meshstor partition belonging to vol, in column yy, with
	// the 4-hex discriminator disc (keeps mirror members within a slot distinct)
	// and, for members reached over NVMe-oF, namespace ID nsid. DeviceType plus the
	// volume-suffixed UUID make the partition pass the membership filter; YY drives
	// the column grouping. The label is irrelevant to this function and omitted.
	part := func(name string, vol string, yy int, disc string, nsid uint32) blkid.DeviceInfo {
		return blkid.DeviceInfo{
			Name:              name,
			DeviceType:        blkid.TypePartition,
			NVMEoFNamespaceID: nsid,
			PartitionUUID:     fmt.Sprintf("777777%02d-%s-%s", yy, disc, vol[18:]),
		}
	}

	// local is a GPT partition on this node (DeviceType=part, no NVMe-oF identity).
	local := func(name string, yy int, disc string) blkid.DeviceInfo {
		return part(name, volumeID, yy, disc, 0)
	}
	// remote is a member imported over NVMe-oF. A real import surfaces as a whole
	// namespace, so DeviceType is "disk" (NOT "part") and the meshstor partition
	// UUID is recovered from the namespace nguid (see pkg/blkid sysfs.go). The
	// membership filter must therefore admit it by NVMe-oF identity, not by
	// DeviceType==part — modelling it as TypePartition hid a --create regression.
	remote := func(name string, yy int, disc string, nsid uint32) blkid.DeviceInfo {
		di := part(name, volumeID, yy, disc, nsid)
		di.DeviceType = blkid.TypeDisk
		di.NVMEoFQualifiedName = blkid.NVMEoFSubsystemPrefix + ":node:" + name

		return di
	}

	testCases := []struct {
		name                string
		replicaCount        int
		stripeWidth         int
		localPartitions     []blkid.DeviceInfo
		connectedPartitions []blkid.DeviceInfo
		expectedPaths       []string
	}{
		{
			name:         "raid10_2x2_local_first_per_group",
			replicaCount: 2,
			stripeWidth:  2,
			localPartitions: []blkid.DeviceInfo{
				local("nvme0n1p1", 1, "aaaa"),
				local("nvme1n1p1", 2, "bbbb"),
			},
			connectedPartitions: []blkid.DeviceInfo{
				remote("nvme2c0n1p1", 1, "cccc", 1),
				remote("nvme2c0n2p1", 2, "dddd", 2),
			},
			expectedPaths: []string{
				"/dev/nvme0n1p1", "/dev/nvme2c0n1p1",
				"/dev/nvme1n1p1", "/dev/nvme2c0n2p1",
			},
		},
		{
			// The decisive case: NSIDs are NOT in YY order. Old NSID-sort code
			// would mispair; YY-grouping must still pair YY=1 with YY=1.
			name:         "raid10_2x2_non_monotonic_nsid_pairs_by_yy",
			replicaCount: 2,
			stripeWidth:  2,
			localPartitions: []blkid.DeviceInfo{
				local("nvme0n1p1", 1, "aaaa"),
				local("nvme1n1p1", 2, "bbbb"),
			},
			connectedPartitions: []blkid.DeviceInfo{
				remote("nvme2c0n1p1", 1, "cccc", 900),
				remote("nvme2c0n2p1", 2, "dddd", 50),
			},
			expectedPaths: []string{
				"/dev/nvme0n1p1", "/dev/nvme2c0n1p1", // both YY=1
				"/dev/nvme1n1p1", "/dev/nvme2c0n2p1", // both YY=2
			},
		},
		{
			name:         "raid10_3x2_three_replicas",
			replicaCount: 3,
			stripeWidth:  2,
			localPartitions: []blkid.DeviceInfo{
				local("nvme0n1p1", 1, "aaaa"),
				local("nvme1n1p1", 2, "bbbb"),
			},
			connectedPartitions: []blkid.DeviceInfo{
				remote("nvme2c0n1p1", 1, "cc01", 1),
				remote("nvme2c0n2p1", 2, "cc02", 2),
				remote("nvme3c0n1p1", 1, "dd01", 1),
				remote("nvme3c0n2p1", 2, "dd02", 2),
			},
			expectedPaths: []string{
				"/dev/nvme0n1p1", "/dev/nvme2c0n1p1", "/dev/nvme3c0n1p1",
				"/dev/nvme1n1p1", "/dev/nvme2c0n2p1", "/dev/nvme3c0n2p1",
			},
		},
		{
			name:         "raid10_degraded_1x2_local_with_missing",
			replicaCount: 1,
			stripeWidth:  2,
			localPartitions: []blkid.DeviceInfo{
				local("nvme0n1p1", 1, "aaaa"),
				local("nvme1n1p1", 2, "bbbb"),
			},
			connectedPartitions: []blkid.DeviceInfo{},
			expectedPaths: []string{
				"/dev/nvme0n1p1", "missing",
				"/dev/nvme1n1p1", "missing",
			},
		},
		{
			name:            "raid10_2x2_no_local_partitions",
			replicaCount:    2,
			stripeWidth:     2,
			localPartitions: []blkid.DeviceInfo{},
			connectedPartitions: []blkid.DeviceInfo{
				remote("nvme2c0n1p1", 1, "cccc", 1),
				remote("nvme2c0n2p1", 2, "dddd", 2),
				remote("nvme3c0n1p1", 1, "eeee", 1),
				remote("nvme3c0n2p1", 2, "ffff", 2),
			},
			expectedPaths: []string{
				"/dev/nvme2c0n1p1", "/dev/nvme3c0n1p1",
				"/dev/nvme2c0n2p1", "/dev/nvme3c0n2p1",
			},
		},
		{
			name:         "raid10_2x2_partial_remote",
			replicaCount: 2,
			stripeWidth:  2,
			localPartitions: []blkid.DeviceInfo{
				local("nvme0n1p1", 1, "aaaa"),
				local("nvme1n1p1", 2, "bbbb"),
			},
			connectedPartitions: []blkid.DeviceInfo{
				remote("nvme2c0n1p1", 1, "cccc", 1),
			},
			expectedPaths: []string{
				"/dev/nvme0n1p1", "/dev/nvme2c0n1p1",
				"/dev/nvme1n1p1", "missing",
			},
		},
		{
			name:                "no_partitions_returns_nil",
			replicaCount:        2,
			stripeWidth:         2,
			localPartitions:     []blkid.DeviceInfo{},
			connectedPartitions: []blkid.DeviceInfo{},
			expectedPaths:       nil,
		},
		{
			// Members belonging to a different volume carry a different UUID suffix
			// and must be excluded by the membership filter. Here the local YY=2
			// is foreign, so that column holds only the remote member and a
			// "missing" rather than another volume's data.
			name:         "foreign_volume_skipped",
			replicaCount: 2,
			stripeWidth:  2,
			localPartitions: []blkid.DeviceInfo{
				local("nvme0n1p1", 1, "aaaa"),
				part("nvme1n1p1", foreignVolumeID, 2, "bbbb", 0),
			},
			connectedPartitions: []blkid.DeviceInfo{
				remote("nvme2c0n1p1", 1, "cccc", 1),
				remote("nvme2c0n2p1", 2, "dddd", 2),
			},
			expectedPaths: []string{
				"/dev/nvme0n1p1", "/dev/nvme2c0n1p1",
				"/dev/nvme2c0n2p1", "missing",
			},
		},
		{
			// A node without a local copy builds from remote copies only, and
			// each column's copies zero on their own: here column 2 has none
			// connected yet. mdadm would write the array's superblock to the
			// column 1 members and then fail to start an array missing a whole
			// mirror, so the layout fails closed.
			name:            "column_without_member_fails_closed",
			replicaCount:    2,
			stripeWidth:     2,
			localPartitions: []blkid.DeviceInfo{},
			connectedPartitions: []blkid.DeviceInfo{
				remote("nvme2c0n1p1", 1, "cccc", 1),
				remote("nvme3c0n1p1", 1, "eeee", 1),
			},
			expectedPaths: nil,
		},
		{
			// At replicaCount 1 a column's only copy is its whole mirror.
			name:         "column_without_member_fails_closed_at_rc1",
			replicaCount: 1,
			stripeWidth:  2,
			localPartitions: []blkid.DeviceInfo{
				local("nvme0n1p1", 1, "aaaa"),
			},
			connectedPartitions: []blkid.DeviceInfo{},
			expectedPaths:       nil,
		},
		{
			// A non-meshstor partition (no decodable identity) fails IsMeshstorPartition
			// and is excluded, leaving its slot to a real member.
			name:         "non_meshstor_partition_skipped",
			replicaCount: 2,
			stripeWidth:  1,
			localPartitions: []blkid.DeviceInfo{
				{Name: "nvme0n1p1", PartitionUUID: "not-a-meshstor-uuid"},
			},
			connectedPartitions: []blkid.DeviceInfo{
				remote("nvme2c0n1p1", 1, "cccc", 1),
			},
			expectedPaths: []string{
				"/dev/nvme2c0n1p1", "missing",
			},
		},
		{
			// Over-populated column (three YY=1 members → exceeds
			// effectiveReplicaCount=2): must fail closed (return nil), never
			// silently drop a member.
			name:         "over_populated_column_fails_closed",
			replicaCount: 1,
			stripeWidth:  1,
			localPartitions: []blkid.DeviceInfo{
				local("nvme0n1p1", 1, "aaaa"),
				local("nvme0n1p2", 1, "bbbb"),
				local("nvme0n1p3", 1, "cccc"), // third YY=1 → 3 > effectiveReplicaCount(2)
			},
			connectedPartitions: []blkid.DeviceInfo{},
			expectedPaths:       nil,
		},
		{
			// Out-of-range column: a connected member decodes to YY=3 while
			// stripeWidth=2. The emit loop only iterates YY=1..stripeWidth, so this
			// member would be silently dropped from the --create layout. Must fail
			// closed (return nil) instead, like the over-population check.
			name:         "out_of_range_yy_fails_closed",
			replicaCount: 2,
			stripeWidth:  2,
			localPartitions: []blkid.DeviceInfo{
				local("nvme0n1p1", 1, "aaaa"),
				local("nvme1n1p1", 2, "bbbb"),
			},
			connectedPartitions: []blkid.DeviceInfo{
				remote("nvme2c0n1p1", 1, "cccc", 1),
				remote("nvme2c0n2p1", 2, "dddd", 2),
				remote("nvme3c0n1p1", 3, "eeee", 3), // YY=3 > stripeWidth(2)
			},
			expectedPaths: nil,
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			result := volume.InterleaveMDPartitions(ctx, volumeID, testCase.replicaCount, testCase.stripeWidth, testCase.localPartitions, testCase.connectedPartitions)

			if !slices.Equal(result, testCase.expectedPaths) {
				t.Errorf("InterleaveMDPartitions() =\n  %v\nwant:\n  %v", result, testCase.expectedPaths)
			}
		})
	}
}

// TestInterleaveMDPartitionsRemappedSuffix guards against the membership filter
// comparing a reconstructed volume ID against the raw volumeID. It mirrors
// sanity_test.go, which remaps GetVolumeIDSuffix to a SHA256-derived pvc ID: the
// partition's UUID then carries hash(volumeID)'s suffix, not volumeID's own. The
// filter MUST decide membership through GetVolumeIDSuffix (as FindPartitionsByVolumeID
// does), or it drops every legitimate member — the failure TestSanity surfaced as
// "Failed to create MD device: no partitions found".
//
// No t.Parallel: gomonkey patches process-global state, so this must run during
// the sequential phase, before the parallel table test above resumes.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestInterleaveMDPartitionsRemappedSuffix(t *testing.T) {
	patches := gomonkey.NewPatches()
	patches.ApplyFunc(volumeid.GetVolumeIDSuffix, func(volumeID string, offset int, end int) string {
		hash := fmt.Sprintf("%x", sha256.Sum256([]byte(volumeID)))
		newVolumeID := "pvc-" + hash[0:8] + "-" + hash[8:12] + "-" + hash[12:16] + "-" + hash[16:20] + "-" + hash[20:32]

		return newVolumeID[offset:end]
	})
	defer patches.Reset()

	volumeID := "pvc-00b37c01-6223-44a4-9b2a-07d927c803a7"
	partitionUUID, _, err := volumeid.NewReplacementPartitionIdentity(volumeID, 1, nil)
	if err != nil {
		t.Fatalf("NewReplacementPartitionIdentity: %v", err)
	}
	member := blkid.DeviceInfo{Name: "nvme0n1p1", DeviceType: blkid.TypePartition, PartitionUUID: partitionUUID}

	result := volume.InterleaveMDPartitions(context.Background(), volumeID, 1, 1, []blkid.DeviceInfo{member}, nil)

	want := []string{"/dev/nvme0n1p1", "missing"}
	if !slices.Equal(result, want) {
		t.Errorf("InterleaveMDPartitions() = %v, want %v (membership must use GetVolumeIDSuffix, not the raw volumeID)", result, want)
	}
}
