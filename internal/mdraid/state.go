// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package mdraid

import (
	"github.com/prometheus/procfs"

	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

// Member states from https://github.com/torvalds/linux/blob/v6.18/drivers/md/md.c#L2984-L3024
const (
	MemberStateFaulty          = "faulty"
	MemberStateInSync          = "in_sync"
	MemberStateJournal         = "journal"
	MemberStateWriteMostly     = "write_mostly"
	MemberStateBlocked         = "blocked"
	MemberStateSpare           = "spare"
	MemberStateWriteError      = "write_error"
	MemberStateWantReplacement = "want_replacement"
	MemberStateReplacement     = "replacement"
	MemberStateExternalBBL     = "external_bbl"
	MemberStateFailfast        = "failfast"

	// MemberStateMissing is invented by us state to indicate that device in not connected
	// but still a member of the MD device.
	MemberStateMissing = blkid.MDMemberStateMissing
)

// IsMemberFaulty checks if a member state indicates a faulty or missing device.
func IsMemberFaulty(memberState string) bool {
	return memberState == MemberStateFaulty || memberState == MemberStateMissing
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
func HasAllMembers(mdDevice blkid.DeviceInfo, numberOfCopies int, drivesPerCopy int) bool {
	expectedMembers := numberOfCopies * drivesPerCopy
	return len(mdDevice.MDMembers) == expectedMembers
}

// GetMDStat reads /proc/mdstat and returns the stats for a specific MD device.
func GetMDStat(mdDeviceName string) (*procfs.MDStat, error) {
	fs, err := procfs.NewFS("/proc")
	if err != nil {
		return nil, err
	}

	mdStats, err := fs.MDStat()
	if err != nil {
		return nil, err
	}

	for _, stat := range mdStats {
		if stat.Name == mdDeviceName {
			return &stat, nil
		}
	}

	return nil, nil //nolint:nilnil // we return nil if the device is not found
}

// IsSyncInProgress checks if the MD device is currently syncing/recovering.
func IsSyncInProgress(mdStat *procfs.MDStat) bool {
	if mdStat == nil {
		return false
	}

	// valid states from procfs/mdstat.go:parseMDStat
	switch mdStat.ActivityState {
	case "recovering", "reshaping", "checking", "resyncing":
		return true
	default:
		return false
	}
}

// AreExpectedMembersSynced checks if the MD device has all expected members
// synced and is in a healthy active/clean state.
func AreExpectedMembersSynced(mdStat *procfs.MDStat, numberOfCopies int, drivesPerCopy int) bool {
	expectedMembers := int64(numberOfCopies * drivesPerCopy)
	if mdStat == nil || expectedMembers <= 0 {
		return false
	}
	if IsSyncInProgress(mdStat) {
		return false
	}
	if mdStat.ActivityState != "active" && mdStat.ActivityState != "clean" {
		return false
	}

	if mdStat.DisksActive < expectedMembers || mdStat.DisksTotal < expectedMembers {
		return false
	}

	if mdStat.DisksFailed > 0 || mdStat.DisksDown > 0 {
		return false
	}

	return true
}
