// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume

import (
	"context"
	"slices"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/mdraid"
	"github.com/meshstor/meshstor-csi/internal/nvmeof"
	"github.com/meshstor/meshstor-csi/internal/volumeid"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/pkg/csilog"
)

// IsUnidentifiedLocalPartition reports whether device is a local partition
// with no PartitionUUID this scan: its parent GPT or blkid read failed
// (DeviceInfo.MediaUnreadable), or the probe found no identity to read. A
// remote NVMe-oF namespace keeps its sysfs nguid whatever its media says, so
// it never qualifies. Such a partition matches no CR entry by UUID although
// it may be the very member an entry names.
func IsUnidentifiedLocalPartition(device blkid.DeviceInfo) bool {
	return device.DeviceType == blkid.TypePartition && device.DeviceTransport != blkid.TransportNVMEoF && device.PartitionUUID == ""
}

// ExpiredMissingState returns the state an expired Missing entry moves to,
// evaluated on the owner node. A Missing entry is one no live holder matched
// by UUID; once memberMissingTimeout has elapsed it is deleted (Deleting) —
// unless its member is in the array after all. Without a serving array on the
// owner — none assembled, or one broken or with a column that has no in_sync
// member (ClassifyMDDevices, the rule the re-add path uses) — nothing can be shown
// absent or redundant, so every entry of the volume is held (Missing,
// unchanged): the reconciler evicts and stops such an array, the owner is
// cleared only at the unstage that follows, and reassembly, not deletion, is
// the way out. Against a serving array, a holder carrying the entry's own UUID
// holds the entry whatever its node or slot: the member read again, or a
// remote namespace reconnected and was re-added, after the last observed
// snapshot — the only writer that moves an entry out of Missing — and the
// next snapshot re-states it. Otherwise the member is absent from the array
// and the entry is Deleting; the Deleting path never touches a partition it
// cannot name.
//
// Unless an unidentifiable local holder is the member after all. Only an
// owner entry can be the member such a holder hides: a remote entry carries
// its sysfs nguid and never hides behind an unidentified local partition. The
// member is paired by slot (unidentifiedMemberEntries), and the entry it pairs
// with is marked WantReplacement so the replacement flow copies the data off
// the unidentifiable partition before the member is retired. When the array
// holds unidentified local members but none pairs with the entry — the entry
// was never observed positioned (an observed snapshot records a slot only when
// it pairs the member positioned, so a spare observed idle and then positioned
// by a --replace has none until a snapshot reads it again), none sits at its
// slot, or the pairing is ambiguous — the entry is held (Missing, unchanged):
// its member may be any of them, and a Deleting entry is wiped the moment its
// partition reads back.
func ExpiredMissingState(ctx context.Context, volumeCR *meshstorv1.MeshStorVolume, entry meshstorv1.MeshStorVolumePartition) string {
	devices, err := devicecache.GetDevices(ctx)
	if err != nil {
		csilog.LogWarningS(ctx, "holding expired Missing partition: device scan failed", "partition", nvmeof.NiceMeshstorPartitionName(entry), "error", err.Error())

		return k8s.StateMissing
	}
	healthyMDDevices, _ := ClassifyMDDevices(ctx, devices)
	mdDevice, running := healthyMDDevices[volumeid.GetMDDeviceUUID(volumeCR.Name)]
	if !running {
		csilog.LogWarningS(ctx, "holding expired Missing partition: no serving array on the owner", "partition", nvmeof.NiceMeshstorPartitionName(entry))

		return k8s.StateMissing
	}
	localEntry := entry.NodeID == volumeCR.Status.NodeName
	unidentified := 0
	deviceByName := make(map[string]blkid.DeviceInfo, len(devices))
	for _, device := range devices {
		deviceByName[device.Name] = device
		if !slices.Contains(device.Holders, mdDevice.Name) {
			continue
		}
		if device.PartitionUUID != "" && device.PartitionUUID == entry.PartitionUUID {
			csilog.LogInfoS(ctx, "holding expired Missing partition: its member is back in the array; awaiting the next observed snapshot", "partition", nvmeof.NiceMeshstorPartitionName(entry))

			return k8s.StateMissing
		}
		if localEntry && IsUnidentifiedLocalPartition(device) {
			unidentified++
		}
	}
	for _, paired := range unidentifiedMemberEntries(volumeCR, mdDevice, deviceByName) {
		if paired.PartitionUUID == entry.PartitionUUID {
			return k8s.StateWantReplacement
		}
	}
	if unidentified > 0 {
		return k8s.StateMissing
	}

	return k8s.StateDeleting
}

// unidentifiedMemberEntries pairs the unidentified local members of mdDevice
// with the owner node's entries by slot: a member's slot is live sysfs, an
// entry carries the slot it was last observed at. Members and entries are
// grouped by slot, and a slot pairs its member with its entry only when it
// holds exactly one of each, so pairing from either side — an entry's member
// or a member's entry — gives one answer. A slot holding two members or two
// entries pairs nothing: a replacement in flight shares the slot of the member
// it replaces, and a local --replace leaves the source and its replacement
// recorded at one slot. Only an owner entry is grouped: a remote entry carries
// its sysfs nguid and never hides behind an unidentified local partition. An
// entry whose member the array carries by UUID is found, and whatever slot it
// records claims nothing. A Deleting entry is retired and is not grouped, and
// an entry never observed positioned has no slot to be grouped by.
//
// md unpositions a faulty member (slot "none", read as -1) as soon as no I/O
// is pending on it, which is how a --replace or --fail leaves the member it
// retires. Such a member is grouped at slot -1, and so is a WantReplacement or
// Replacing entry that finds no member at its own slot, so a replaced entry
// still pairs with the member it retires. Any other entry's failed member
// serves no data, has nothing to copy off, and is left to the faulty sweep;
// an unpositioned member that is not faulty (an idle spare) is not grouped.
func unidentifiedMemberEntries(volumeCR *meshstorv1.MeshStorVolume, mdDevice blkid.DeviceInfo, deviceByName map[string]blkid.DeviceInfo) map[string]meshstorv1.MeshStorVolumePartition {
	membersAtSlot := make(map[int][]string)
	for memberName, state := range mdDevice.MDMembers {
		device, known := deviceByName[memberName]
		if !known || !IsUnidentifiedLocalPartition(device) || (device.Slot < 0 && !mdraid.IsMemberFaulty(state)) {
			continue
		}
		membersAtSlot[device.Slot] = append(membersAtSlot[device.Slot], memberName)
	}
	entriesAtSlot := make(map[int][]meshstorv1.MeshStorVolumePartition)
	for _, entry := range volumeCR.Status.Partitions {
		if entry.NodeID != volumeCR.Status.NodeName || entry.PartitionUUID == "" || entry.State == k8s.StateDeleting || entry.Slot == nil || *entry.Slot < 0 {
			continue
		}
		found, _ := findMDMemberByUUIDMap(mdDevice.MDMembers, deviceByName, entry.PartitionUUID)
		if found != nil {
			continue
		}
		slot := *entry.Slot
		if len(membersAtSlot[slot]) == 0 && (entry.State == k8s.StateWantReplacement || entry.State == k8s.StateReplacing) {
			slot = -1
		}
		entriesAtSlot[slot] = append(entriesAtSlot[slot], entry)
	}
	entries := make(map[string]meshstorv1.MeshStorVolumePartition)
	for slot, members := range membersAtSlot {
		if len(members) == 1 && len(entriesAtSlot[slot]) == 1 {
			entries[members[0]] = entriesAtSlot[slot][0]
		}
	}

	return entries
}

// findMDMemberForEntry returns the entry's kernel member and its state: the
// member carrying the entry's PartitionUUID (findMDMemberByUUIDMap), or the
// unidentified local member paired with the entry (unidentifiedMemberEntries).
// nil when neither resolves: the member is gone, or an unidentified one cannot
// be told apart from another.
func findMDMemberForEntry(
	volumeCR *meshstorv1.MeshStorVolume,
	mdDevice blkid.DeviceInfo,
	deviceByName map[string]blkid.DeviceInfo,
	entry meshstorv1.MeshStorVolumePartition,
) (*blkid.DeviceInfo, string) {
	member, memberState := findMDMemberByUUIDMap(mdDevice.MDMembers, deviceByName, entry.PartitionUUID)
	if member != nil {
		return member, memberState
	}
	for memberName, paired := range unidentifiedMemberEntries(volumeCR, mdDevice, deviceByName) {
		if paired.PartitionUUID == entry.PartitionUUID {
			found := deviceByName[memberName]

			return &found, mdDevice.MDMembers[memberName]
		}
	}

	return nil, ""
}

// IsMDMemberPartition reports whether a member of the volume's running md array
// on this node, failed or not, can be matched to the entry
// (findMDMemberForEntry). A member whose block device is gone cannot. false when
// no md array of the volume runs here or the device scan fails.
func IsMDMemberPartition(ctx context.Context, volumeCR *meshstorv1.MeshStorVolume, entry meshstorv1.MeshStorVolumePartition) bool {
	mdDevice, err := FindMDDeviceByVolumeID(ctx, volumeCR.Name)
	if err != nil {
		return false
	}
	member, _ := findMDMemberForEntry(volumeCR, *mdDevice, buildMemberUUIDMap(ctx), entry)

	return member != nil
}

// entryForMember returns the CR entry a kernel member belongs to: the entry
// carrying the member's PartitionUUID, or — for an unidentified local member
// — the entry paired with it (unidentifiedMemberEntries). ok=false when
// neither resolves.
func entryForMember(volumeCR *meshstorv1.MeshStorVolume, mdDevice blkid.DeviceInfo, deviceByName map[string]blkid.DeviceInfo, member blkid.DeviceInfo) (meshstorv1.MeshStorVolumePartition, bool) {
	if member.PartitionUUID != "" {
		for _, entry := range volumeCR.Status.Partitions {
			if entry.PartitionUUID == member.PartitionUUID {
				return entry, true
			}
		}

		return meshstorv1.MeshStorVolumePartition{}, false
	}
	entry, found := unidentifiedMemberEntries(volumeCR, mdDevice, deviceByName)[member.Name]

	return entry, found
}

// entryUUIDForMember returns the PartitionUUID a state transition for member
// must name: the member's own when it reads, else its entry's
// (entryForMember), so the transition lands on the entry instead of being a
// silent no-op on a blank UUID. "" when the member has no entry to name.
func entryUUIDForMember(volumeCR *meshstorv1.MeshStorVolume, mdDevice blkid.DeviceInfo, deviceByName map[string]blkid.DeviceInfo, member blkid.DeviceInfo) string {
	if member.PartitionUUID != "" {
		return member.PartitionUUID
	}
	entry, found := entryForMember(volumeCR, mdDevice, deviceByName, member)
	if !found {
		return ""
	}

	return entry.PartitionUUID
}
