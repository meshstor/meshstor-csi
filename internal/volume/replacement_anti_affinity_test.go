// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume //nolint:testpackage // tests unexported functions

import (
	"testing"

	"github.com/meshstor/meshstor-csi/internal/mdraid"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

// TestHostHasInArrayMemberForStripe_UnknownLocalColumnBlocks: a host-local
// kernel member whose column cannot be determined this tick (unpositioned AND
// its identity unreadable — an idle spare, or a hot-removed faulty member, on a
// dying local drive) may be a member of ANY column, so the anti-affinity guard
// must fail closed and report the column as held.
func TestHostHasInArrayMemberForStripe_UnknownLocalColumnBlocks(t *testing.T) {
	t.Parallel()

	mdDevice := blkid.DeviceInfo{
		Name:      testMDName,
		MDMembers: map[string]string{"nvme0n1p1": blkid.MDMemberStateIdleSpare, "nvme1n1": mdraid.MemberStateInSync},
	}
	deviceByName := map[string]blkid.DeviceInfo{
		"nvme0n1p1": {Name: "nvme0n1p1", PartitionUUID: "", Slot: -1, Stripe: -1, MediaUnreadable: true},
		"nvme1n1": {
			Name: "nvme1n1", PartitionUUID: testColumn1AUUID, Slot: 0, Stripe: 1,
			NVMEoFQualifiedName: blkid.NVMEoFSubsystemPrefix + ":tcp:" + testNodeA + ":" + testNodeC,
		},
	}

	if !hostHasInArrayMemberForStripe(mdDevice, deviceByName, testNodeC, 2) {
		t.Fatal("hostHasInArrayMemberForStripe() = false with a local member of unknown column; must fail closed (true)")
	}
}

// TestHostHasInArrayMemberForStripe_PositionedBlankUUIDOtherColumnDoesNotBlock:
// a host-local member whose identity is unreadable but which the kernel holds
// in a known slot HAS a column — its physical Stripe wins over the blank UUID —
// so it blocks only its own column, not every column.
func TestHostHasInArrayMemberForStripe_PositionedBlankUUIDOtherColumnDoesNotBlock(t *testing.T) {
	t.Parallel()

	mdDevice := blkid.DeviceInfo{
		Name:      testMDName,
		MDMembers: map[string]string{"nvme0n1p1": mdraid.MemberStateInSync, "nvme1n1": mdraid.MemberStateInSync},
	}
	deviceByName := map[string]blkid.DeviceInfo{
		"nvme0n1p1": {Name: "nvme0n1p1", PartitionUUID: "", Slot: 2, Stripe: 2, MediaUnreadable: true},
		"nvme1n1": {
			Name: "nvme1n1", PartitionUUID: testColumn1AUUID, Slot: 0, Stripe: 1,
			NVMEoFQualifiedName: blkid.NVMEoFSubsystemPrefix + ":tcp:" + testNodeA + ":" + testNodeC,
		},
	}

	if hostHasInArrayMemberForStripe(mdDevice, deviceByName, testNodeC, 1) {
		t.Fatal("hostHasInArrayMemberForStripe() = true for column 1; the only local member is positioned in column 2 (Stripe wins over its blank UUID)")
	}
	if !hostHasInArrayMemberForStripe(mdDevice, deviceByName, testNodeC, 2) {
		t.Fatal("hostHasInArrayMemberForStripe() = false for column 2; the local member is physically positioned there")
	}
}
