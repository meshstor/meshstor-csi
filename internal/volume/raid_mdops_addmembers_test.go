// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume_test

import (
	"context"
	"slices"
	"testing"

	"github.com/agiledragon/gomonkey/v2"

	"github.com/meshstor/meshstor-csi/internal/mdraid"
	"github.com/meshstor/meshstor-csi/internal/nvmeof"
	"github.com/meshstor/meshstor-csi/internal/volume"
	"github.com/meshstor/meshstor-csi/internal/volumeid"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

// TestAddPartitionsToMDDevice_SkipsLocalPartitionAlreadyMember reproduces the
// re-stage wedge seen in the mount-options e2e suite: when a pod relocates onto
// a node that already hosts a replica, NodeStageVolume assembles the array
// (incorporating the local partition) and then calls AddPartitionsToMDDevice
// with the localPartitions snapshot captured *before* the assemble. That
// snapshot's Holders is stale (empty), so the partition is re-added with
// `mdadm --add` and fails with "Cannot open /dev/...: Resource busy".
//
// AddPartitionsToMDDevice must consult the live holder state and skip a local
// partition that is already a member, while still adding a genuinely-free
// remote partition.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestAddPartitionsToMDDevice_SkipsLocalPartitionAlreadyMember(t *testing.T) {
	ctx := context.Background()

	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)

	patches.ApplyFunc(volumeid.IsMDUUIDMismatch, func(_ string, _ string) bool {
		return false
	})
	patches.ApplyFunc(nvmeof.NicePartitionName, func(d blkid.DeviceInfo, _ string) string {
		return d.Name
	})
	// Live sysfs state: the local partition is already an active member of the
	// just-assembled array; the freshly-connected remote partition is free.
	patches.ApplyFunc(blkid.GetDeviceHolders, func(deviceName string, _ bool) []string {
		if deviceName == "nvme0n1p1" {
			return []string{"md101"}
		}

		return nil
	})

	var addedPaths []string
	patches.ApplyFunc(mdraid.AddMembers, func(_ context.Context, _ string, partitionPaths []string, _ bool) error {
		addedPaths = append(addedPaths, partitionPaths...)

		return nil
	})

	// localPartitions snapshot has an empty Holders (captured before assemble).
	localPartitions := []blkid.DeviceInfo{
		{Name: "nvme0n1p1", MDUUID: "test-md-uuid", Holders: nil},
	}
	// A fresh remote partition that genuinely needs adding.
	emptyPartitions := []blkid.DeviceInfo{
		{Name: "nvme2c0n1p1", MDUUID: "test-md-uuid", Holders: nil},
	}

	err := volume.AddPartitionsToMDDevice(ctx, "ms-01-02", "test-md-uuid", "md101", true, localPartitions, emptyPartitions)
	if err != nil {
		t.Fatalf("AddPartitionsToMDDevice() returned error: %v", err)
	}

	if slices.Contains(addedPaths, "/dev/nvme0n1p1") {
		t.Errorf("local partition already a member was re-added (would cause 'Resource busy'): added=%v", addedPaths)
	}
	if !slices.Contains(addedPaths, "/dev/nvme2c0n1p1") {
		t.Errorf("free remote partition was not added: added=%v", addedPaths)
	}
}
