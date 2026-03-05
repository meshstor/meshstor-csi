// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package mdraid

import (
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

// IsMemberFaulty checks if a member state indicates a faulty or missing device.
func IsMemberFaulty(memberState string) bool {
	return memberState == "faulty" || memberState == "missing"
}

// HasActiveMembers checks if an MD device has at least one non-faulty member.
func HasActiveMembers(mdDevice blkid.DeviceInfo) bool {
	faultyCount := 0
	for _, memberState := range mdDevice.MDMembers {
		if IsMemberFaulty(memberState) {
			faultyCount++
		}
	}

	return faultyCount < len(mdDevice.MDMembers)
}

// HasAllMembers checks if an MD device has all expected members present.
func HasAllMembers(mdDevice blkid.DeviceInfo) bool {
	return len(mdDevice.MDMembers) == int(mdDevice.MDMembersTotal)
}
