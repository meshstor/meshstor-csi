// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package mdraid

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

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

	// MemberStateIdleSpare is a synthetic state indicating a spare member with
	// slot=none — a true idle hot-spare available for --replace operations.
	// Members with the kernel "spare" flag but a numeric slot are rebuilding.
	MemberStateIdleSpare = blkid.MDMemberStateIdleSpare
)

// Array states (array_state sysfs, DeviceInfo.MDState) the driver acts on, from
// https://github.com/torvalds/linux/blob/v6.18/drivers/md/md.c (array_states[]).
// The scan reads broken from the stat file, which prints it first.
const (
	MDArrayStateActive = "active"
	MDArrayStateClean  = "clean"
	MDArrayStateBroken = blkid.MDArrayStateBroken
)

// Sync actions (sync_action sysfs, DeviceInfo.MDAction) the driver tells
// apart, from https://github.com/torvalds/linux/blob/v6.18/drivers/md/md.c
// (action_name[]): idle; a recovery, which rebuilds the members that are not
// in_sync and is the one action mdadm pauses around a pin; and frozen, which
// NodeGetVolumeStats shows in the msvol's mdState. The others (resync, check,
// repair, reshape) are only ever read as "not idle", and so is frozen
// everywhere else.
const (
	MDActionIdle    = "idle"
	MDActionRecover = "recover"
	MDActionFrozen  = "frozen"
)

// HasMemberStateFlag checks if a comma-separated member state string contains
// a specific flag. The kernel exposes MD member state via sysfs as a
// comma-separated list of flags (e.g. "in_sync,want_replacement").
// https://github.com/torvalds/linux/blob/v6.18/drivers/md/md.c#L2984-L3024
func HasMemberStateFlag(memberState, flag string) bool {
	for f := range strings.SplitSeq(memberState, ",") {
		if f == flag {
			return true
		}
	}

	return false
}

// IsPositionedInSyncMember reports whether the member reads in_sync and holds
// a raid slot in a mirror column, so it can serve its column's data.
func IsPositionedInSyncMember(member blkid.DeviceInfo) bool {
	return HasMemberStateFlag(member.MDState, MemberStateInSync) && member.Slot >= 0 && member.Column >= 1
}

// IsMemberFaulty checks if a member state indicates a faulty or missing device.
func IsMemberFaulty(memberState string) bool {
	return HasMemberStateFlag(memberState, MemberStateFaulty) || memberState == MemberStateMissing
}

// IsMemberBeingReplaced reports whether an MD RAID member is being replaced by
// a live replacement (mdadm --manage --replace).
//
// The kernel sets want_replacement on the original device and keeps it until
// the replacement sync completes. After the replacement member drops, the flag
// stays set forever with nothing left to finish the operation, so the flag
// alone does not mean in progress. The operation is in progress only while the
// member is positioned (it has a slot) and another, non-faulty member carries
// the replacement flag at the same slot. Reads only the array's own sysfs view.
func IsMemberBeingReplaced(mdDevice blkid.DeviceInfo, memberName string) bool {
	if !HasMemberStateFlag(mdDevice.MDMembers[memberName], MemberStateWantReplacement) {
		return false
	}

	slot, positioned := mdDevice.MDMemberSlots[memberName]
	if !positioned {
		return false
	}

	for otherName, otherState := range mdDevice.MDMembers {
		if otherName == memberName || IsMemberFaulty(otherState) || !HasMemberStateFlag(otherState, MemberStateReplacement) {
			continue
		}
		otherSlot, otherPositioned := mdDevice.MDMemberSlots[otherName]
		if otherPositioned && otherSlot == slot {
			return true
		}
	}

	return false
}

// IsUnsyncedReplacementMember checks if an MD RAID member is a new replacement
// partition that has not yet finished syncing.
//
// The kernel sets the Replacement flag on the new device added to replace an
// existing member. While syncing, the device lacks the In_sync flag and appears
// as a spare. Once sync completes, the kernel clears the Replacement flag and
// sets In_sync, promoting the device to a regular active member.
//
// Typical state while syncing: "spare,replacement".
func IsUnsyncedReplacementMember(memberState string) bool {
	return HasMemberStateFlag(memberState, MemberStateReplacement) &&
		!HasMemberStateFlag(memberState, MemberStateInSync)
}

// IsMDDeviceOperational checks if an MD device is alive: it is not broken and has
// a member carrying the in_sync flag in every mirror column — i.e. each column
// has a member that holds usable data and can serve I/O.
//
// "Non-faulty" is not enough: a spare member is not faulty but has no data,
// and the kernel cannot promote it to in_sync without an existing in_sync
// source to copy from. When the last in_sync member fails before a re-added
// spare finishes recovery, the array can get stuck as {spare, missing} —
// mdadm --remove on the missing slot fails because the kernel still treats
// it as the only data source. Treating that state as "active" strands
// consumer pods on a broken array indefinitely, so we require an actual
// in_sync member here.
//
// An in_sync member is not enough either: an array in MDArrayStateBroken keeps
// its in_sync flags but serves no writes, and nothing clears that but a stop.
// Reporting it alive would leave a dead FS mounted forever and let
// NodeStageVolume's already-staged early exit hand it to new pods, so it is
// reported inactive and ProcessMDDevice takes the evict + stop + reassemble
// path, the same one an all-faulty array takes.
//
// One in_sync member is not enough for a raid10 either: a column whose only
// in_sync member lost its block device reads missing and serves nothing,
// while the other columns keep their in_sync members. A member counts for the
// column its slot and the md array's geometry give it; a geometry or a slot
// that does not read, as inside a stop, counts for none.
func IsMDDeviceOperational(mdDevice blkid.DeviceInfo) bool {
	if mdDevice.MDState == MDArrayStateBroken {
		return false
	}
	if mdDevice.MDCopies == 0 {
		return false
	}
	stripeWidth := mdDevice.MDRaidDisks / mdDevice.MDCopies
	inSyncColumns := make(map[int]bool, stripeWidth)
	for memberName, memberState := range mdDevice.MDMembers {
		slot, positioned := mdDevice.MDMemberSlots[memberName]
		if positioned && HasMemberStateFlag(memberState, MemberStateInSync) {
			inSyncColumns[slot/mdDevice.MDCopies+1] = true
		}
	}
	for column := 1; column <= stripeWidth; column++ {
		if !inSyncColumns[column] {
			return false
		}
	}

	return stripeWidth > 0
}

// ExpectedMissingMembers returns the number of "missing" placeholder slots
// in the MD array. When replicaCount=1, the array is created with
// effectiveReplicaCount=2 (extra "missing" slots for future volume relocation),
// so the missing slots are expected and not a sign of degradation.
func ExpectedMissingMembers(replicaCount, stripeWidth int) int64 {
	//nolint:mnd // mirrors DetermineRAIDLevel logic: at least 2 replicas for relocation support.
	effectiveMembers := int64(max(replicaCount, 2) * stripeWidth)
	realMembers := int64(replicaCount * stripeWidth)

	return effectiveMembers - realMembers
}

// HasAllMembers checks if an MD device has all expected members present.
// MDMembers only contains real devices from sysfs (dev-* directories), not
// the "missing" placeholder slots created by mdadm --create. So we compare
// against the real member count (replicaCount * stripeWidth), not the
// effective count that includes placeholders.
func HasAllMembers(mdDevice blkid.DeviceInfo, replicaCount int, stripeWidth int) bool {
	expectedMembers := replicaCount * stripeWidth
	return len(mdDevice.MDMembers) >= expectedMembers
}

// HasExcessMembers checks if an MD device has more members than the user
// requested (replicaCount * stripeWidth). This happens after volume
// relocation fills the "missing" placeholder slots that were reserved by
// effectiveReplicaCount = max(replicaCount, 2). The excess remote member must
// be removed once the new local member finishes syncing.
func HasExcessMembers(mdDevice blkid.DeviceInfo, replicaCount int, stripeWidth int) bool {
	expectedMembers := replicaCount * stripeWidth
	return len(mdDevice.MDMembers) > expectedMembers
}

// GetMDStat reads /proc/{md,ms}stat (chosen by the device-name prefix)
// and returns the stats for a specific MD/MS device. Returns nil, nil
// when the proc file is absent or the device isn't listed.
// A file that does not answer in time is an error: md holds its readers
// while a member's bitmap write hangs.
//
// The upstream prometheus/procfs.MDStat() helper hardcodes the file name
// "mdstat" under the FS root. To reuse that parser without copying it, the
// chosen file's contents are staged into a per-call os.MkdirTemp directory
// as "mdstat" and procfs.NewFS(tmpDir).MDStat() is invoked there.
func GetMDStat(mdDeviceName string) (*procfs.MDStat, error) {
	procStatPath := blkid.ProcStatPath(mdDeviceName)

	data, err := blkid.ReadMDStat(procStatPath)
	if err != nil {
		return nil, err
	}
	if data == nil {
		return nil, nil //nolint:nilnil // matches "device not found" return
	}

	tmpDir, err := os.MkdirTemp("", "meshstor-mdstat-")
	if err != nil {
		return nil, fmt.Errorf("mkdtemp: %w", err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	err = os.WriteFile(filepath.Join(tmpDir, "mdstat"), data, 0o600) //nolint:gosec,mnd // tmpDir is from os.MkdirTemp, file name is a constant; 0o600 is rw for owner only
	if err != nil {
		return nil, fmt.Errorf("stage mdstat copy: %w", err)
	}

	fs, err := procfs.NewFS(tmpDir)
	if err != nil {
		return nil, fmt.Errorf("procfs.NewFS: %w", err)
	}

	mdStats, err := fs.MDStat()
	if err != nil {
		return nil, fmt.Errorf("parse mdstat: %w", err)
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
// to exclude the expected "missing" placeholder slots. When replicaCount=1,
// the MD array is created with effectiveReplicaCount=2 (extra "missing" slots for
// future volume relocation). This function subtracts those expected missing
// slots from DisksTotal and DisksDown so external consumers see values that
// reflect only the real (user-requested) devices.
func CorrectedMDStat(mdStat *procfs.MDStat, replicaCount, stripeWidth int) *procfs.MDStat {
	if mdStat == nil {
		return nil
	}

	expectedMissing := ExpectedMissingMembers(replicaCount, stripeWidth)
	corrected := *mdStat
	corrected.DisksTotal -= expectedMissing
	corrected.DisksDown = max(corrected.DisksDown-expectedMissing, 0)

	return &corrected
}

// AreDeviceMembersSynced checks if the MD device has all expected members
// synced using the scan's data in DeviceInfo. It reads nothing itself, which
// suits the reconciler's replacement path.
//
// Uses MDAction (from sync_action sysfs) for sync detection, MDState
// (array_state sysfs, or broken from the stat file) for array health, and
// MDMembers for disk counts.
func AreDeviceMembersSynced(mdDevice blkid.DeviceInfo, replicaCount int, stripeWidth int) bool {
	realMembers := replicaCount * stripeWidth
	if realMembers <= 0 {
		return false
	}

	// sync_action must be "idle" — any other value means sync in progress
	if mdDevice.MDAction != "" && mdDevice.MDAction != MDActionIdle {
		return false
	}

	// array_state must be "active" or "clean"
	if mdDevice.MDState != MDArrayStateActive && mdDevice.MDState != MDArrayStateClean {
		return false
	}

	inSyncCount := 0
	for _, memberState := range mdDevice.MDMembers {
		if HasMemberStateFlag(memberState, MemberStateInSync) {
			inSyncCount++
		}
	}

	return inSyncCount >= realMembers
}

// IsDeviceSyncInProgress reports whether the MD device is mid
// recovery/resync/reshape/check, read from the sysfs sync_action (MDAction).
// A redundancy-reducing action (member fail/remove, or a --replace that
// evicts an active member) must not be initiated while a sync is running:
// reducing redundancy during resync risks permanent data loss. Mirrors the
// MDAction gate in AreDeviceMembersSynced.
func IsDeviceSyncInProgress(mdDevice blkid.DeviceInfo) bool {
	return mdDevice.MDAction != "" && mdDevice.MDAction != MDActionIdle
}

// AreExpectedMembersSynced checks if the MD device has all expected members
// synced and is in a healthy active/clean state.
//
// When replicaCount=1, the MD array is created with effectiveReplicaCount=2
// (1 real device + 1 "missing" slot) to support future volume relocation.
// The function accounts for this by checking that real partitions are active,
// while allowing the expected "missing" slots in DisksTotal and DisksDown.
func AreExpectedMembersSynced(mdStat *procfs.MDStat, replicaCount int, stripeWidth int) bool {
	realMembers := int64(replicaCount * stripeWidth)
	if mdStat == nil || realMembers <= 0 {
		return false
	}
	if IsSyncInProgress(mdStat) {
		return false
	}
	if mdStat.ActivityState != "active" && mdStat.ActivityState != "clean" {
		return false
	}

	// effectiveReplicaCount mirrors DetermineRAIDLevel: at least 2 replicas so the
	// array can resync data when a volume relocates to another node.
	//nolint:mnd // mirrors DetermineRAIDLevel logic
	effectiveMembers := int64(max(replicaCount, 2) * stripeWidth)
	expectedDown := effectiveMembers - realMembers

	if mdStat.DisksActive < realMembers || mdStat.DisksTotal != effectiveMembers {
		return false
	}

	if mdStat.DisksFailed > 0 || mdStat.DisksDown > expectedDown {
		return false
	}

	return true
}
