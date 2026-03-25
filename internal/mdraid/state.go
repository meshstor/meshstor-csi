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

// ExpectedMissingMembers returns the number of "missing" placeholder slots
// in the MD array. When numberOfCopies=1, the array is created with
// effectiveCopies=2 (extra "missing" slots for future volume relocation),
// so the missing slots are expected and not a sign of degradation.
func ExpectedMissingMembers(numberOfCopies, drivesPerCopy int) int64 {
	//nolint:mnd // mirrors DetermineRAIDLevel logic: at least 2 copies for relocation support.
	effectiveMembers := int64(max(numberOfCopies, 2) * drivesPerCopy)
	realMembers := int64(numberOfCopies * drivesPerCopy)

	return effectiveMembers - realMembers
}

// HasAllMembers checks if an MD device has all expected members present.
// MDMembers only contains real devices from sysfs (dev-* directories), not
// the "missing" placeholder slots created by mdadm --create. So we compare
// against the real member count (numberOfCopies * drivesPerCopy), not the
// effective count that includes placeholders.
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

// CorrectedMDStat returns a copy of the MDStat with device counts adjusted
// to exclude the expected "missing" placeholder slots. When numberOfCopies=1,
// the MD array is created with effectiveCopies=2 (extra "missing" slots for
// future volume relocation). This function subtracts those expected missing
// slots from DisksTotal and DisksDown so external consumers see values that
// reflect only the real (user-requested) devices.
func CorrectedMDStat(mdStat *procfs.MDStat, numberOfCopies, drivesPerCopy int) *procfs.MDStat {
	if mdStat == nil {
		return nil
	}

	expectedMissing := ExpectedMissingMembers(numberOfCopies, drivesPerCopy)
	corrected := *mdStat
	corrected.DisksTotal -= expectedMissing
	corrected.DisksDown = max(corrected.DisksDown-expectedMissing, 0)

	return &corrected
}

// AreExpectedMembersSynced checks if the MD device has all expected members
// synced and is in a healthy active/clean state.
//
// When numberOfCopies=1, the MD array is created with effectiveCopies=2
// (1 real device + 1 "missing" slot) to support future volume relocation.
// The function accounts for this by checking that real partitions are active,
// while allowing the expected "missing" slots in DisksTotal and DisksDown.
func AreExpectedMembersSynced(mdStat *procfs.MDStat, numberOfCopies int, drivesPerCopy int) bool {
	realMembers := int64(numberOfCopies * drivesPerCopy)
	if mdStat == nil || realMembers <= 0 {
		return false
	}
	if IsSyncInProgress(mdStat) {
		return false
	}
	if mdStat.ActivityState != "active" && mdStat.ActivityState != "clean" {
		return false
	}

	// effectiveCopies mirrors DetermineRAIDLevel: at least 2 copies so the
	// array can resync data when a volume relocates to another node.
	//nolint:mnd // mirrors DetermineRAIDLevel logic
	effectiveMembers := int64(max(numberOfCopies, 2) * drivesPerCopy)
	expectedDown := effectiveMembers - realMembers

	if mdStat.DisksActive < realMembers || mdStat.DisksTotal != effectiveMembers {
		return false
	}

	if mdStat.DisksFailed > 0 || mdStat.DisksDown > expectedDown {
		return false
	}

	return true
}
