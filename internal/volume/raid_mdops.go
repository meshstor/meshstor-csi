// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/internal/mdraid"
	"github.com/meshstor/meshstor-csi/internal/nvmeof"
	"github.com/meshstor/meshstor-csi/internal/volumeid"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/pkg/csilog"
	"github.com/meshstor/meshstor-csi/pkg/goparted"
)

// mdNameMutex serializes MD device-name allocation across the concurrent
// NodeStage / NodePublish-self-heal / reconciler paths. The name returned by
// mdraid.CalculateNextDeviceName is not reserved until mdadm registers the
// array in /sys/block, so allocation and the mdadm create/assemble that
// consumes it must run as one critical section — otherwise two volumes can
// receive the same name and collide on /dev/{md,ms}N.
//
//nolint:gochecknoglobals // process-wide lock for the shared md-name namespace
var mdNameMutex sync.Mutex

func CreateMDDevice(
	ctx context.Context,
	volumeID string,
	replicaCount int,
	stripeWidth int,
	subsystem string,
	bitmap string,
	localPartitions []blkid.DeviceInfo,
	connectedPartitions []blkid.DeviceInfo,
) (string, error) {
	chosenSubsystem, err := mdraid.ResolveSubsystem(subsystem, bitmap)
	if err != nil {
		return "", err
	}

	mdDeviceUUID := volumeid.GetMDDeviceUUID(volumeID)
	if mdDeviceUUID == "" {
		return "", ErrGetMDUUIDFailed
	}

	allPartitionPaths := InterleaveMDPartitions(ctx, volumeID, replicaCount, stripeWidth, localPartitions, connectedPartitions)
	if len(allPartitionPaths) == 0 {
		return "", ErrNoPartitionsFound
	}

	// Hold mdNameMutex across allocate+create so a concurrent allocation cannot
	// pick the same name before mdadm has registered this array in /sys/block.
	// Released before the slower WaitForMDDevice: by the time mdadm --create
	// returns, /sys/block/<name> exists, so the next allocation already sees it.
	mdNameMutex.Lock()
	mdDeviceName := mdraid.CalculateNextDeviceName(chosenSubsystem)
	err = mdraid.Create(ctx, mdDeviceName, mdDeviceUUID, replicaCount, stripeWidth, chosenSubsystem, bitmap, allPartitionPaths)
	mdNameMutex.Unlock()
	if err != nil {
		return "", err
	}

	err = goparted.WaitForMDDevice(ctx, mdDeviceName)
	if err != nil {
		return "", err
	}
	csilog.LogInfoS(ctx, "created MD device")

	return mdDeviceName, nil
}

// InterleaveMDPartitions orders partitions for `mdadm --create` so that RAID10
// mirror group k holds exactly the YY=k+1 partition of every node. Members are
// grouped by the stripe slot YY decoded from their PartitionUUID (NOT by NSID):
// for layout n{effectiveReplicaCount}, consecutive effectiveReplicaCount devices
// form one mirror group. Local partitions are placed first in each group for
// lower read latency. Members are kept when they belong to volumeID as either a
// local meshstor partition or a remote NVMe-oF import (FindPartitionsByVolumeID is
// local-only and must NOT be used here — a remote-only node has only imports); a
// member whose UUID does not decode to a valid YY is skipped (fail-closed); a
// stripe slot with more than effectiveReplicaCount members, or a member whose
// decoded YY falls outside [1, stripeWidth], returns nil (fail-closed) rather than
// silently dropping a member.
//
// Only `mdadm --create` consumes this ordering (sole caller CreateMDDevice) on a
// brand-new all-blank array, where the ordering *defines* the mirror layout.
// --assemble/--add/--replace use superblock roles and never call this.
func InterleaveMDPartitions(
	ctx context.Context,
	volumeID string,
	replicaCount int,
	stripeWidth int,
	localPartitions []blkid.DeviceInfo,
	connectedPartitions []blkid.DeviceInfo,
) []string {
	effectiveReplicaCount := max(replicaCount, 2) //nolint:mnd // match DetermineRAIDLevel: at least 2 replicas for resync support

	// Group every member by its YY stripe slot, keeping only members that belong
	// to this volume: a local meshstor GPT partition (IsMeshstorPartition) OR a
	// remote member imported over NVMe-oF (IsMeshstorRemotePartition), whose UUID
	// carries the volume's suffix. Unlike FindPartitionsByVolumeID — which is
	// local-only and excludes remotes — --create must admit remote imports: a
	// workload pinned to a node holding no local partition has ONLY remote members,
	// and they surface as whole namespaces (DeviceType=disk, not part), so a
	// TypePartition-gated filter would reject every member and create nothing. MD
	// superblocks do not exist yet at --create, so the on-disk partition identity —
	// not the MD UUID — decides membership. localPartitions lead connectedPartitions
	// in the iteration and entries are appended, so each local sorts ahead of its
	// remote mirrors within its group (lower read latency).
	volumeIDSuffix := volumeid.GetVolumeIDSuffix(volumeID, 18, 40) //nolint:mnd // "pvc-" (4) + 8 hex + "-" (1) + 4 random hex + "-" (1) = 18 bytes to skip
	byYY := make(map[int][]string, stripeWidth)
	for _, partition := range slices.Concat(localPartitions, connectedPartitions) {
		isMeshstorMember := volumeid.IsMeshstorPartition(partition) || volumeid.IsMeshstorRemotePartition(partition)
		if !isMeshstorMember || !strings.HasSuffix(partition.PartitionUUID, volumeIDSuffix) {
			csilog.LogErrorS(ctx, nil, "partition does not belong to volume, skipping", "partition", partition.Name, "partitionUUID", partition.PartitionUUID)

			continue
		}
		yy, ok := volumeid.PartitionUUIDSeq(partition.PartitionUUID)
		if !ok {
			csilog.LogErrorS(ctx, nil, "undecodable YY, skipping partition", "partition", partition.Name, "partitionUUID", partition.PartitionUUID)

			continue
		}
		byYY[yy] = append(byYY[yy], filepath.Join("/dev", partition.Name))
	}

	if len(byYY) == 0 {
		return nil
	}

	// Any member decoding to a YY outside [1, stripeWidth] would be invisible to
	// the YY=1..stripeWidth emit loop and silently dropped from --create. Fail
	// closed (the SK invariant never assigns such a YY, so a hit means corruption).
	for yy := range byYY {
		if yy < 1 || yy > stripeWidth {
			csilog.LogErrorS(ctx, nil, "stripe slot out of range; refusing to create",
				"yy", yy, "stripeWidth", stripeWidth)

			return nil
		}
	}

	// Emit mirror groups in stripe order YY=1..stripeWidth, padded to
	// effectiveReplicaCount with "missing". An over-populated slot fails closed.
	allPaths := make([]string, 0, effectiveReplicaCount*stripeWidth)
	for yy := 1; yy <= stripeWidth; yy++ {
		group := byYY[yy]
		if len(group) > effectiveReplicaCount {
			csilog.LogErrorS(ctx, nil, "stripe slot over-populated; refusing to create",
				"yy", yy, "members", len(group), "want", effectiveReplicaCount)

			return nil
		}
		missingCount := effectiveReplicaCount - len(group)
		for range missingCount {
			group = append(group, "missing")
		}
		allPaths = append(allPaths, group...)
	}

	return allPaths
}

//nolint:revive // empty is not control flag
func AddPartitionsToMDDevice(ctx context.Context, localNodeID string, mdDeviceUUID string, mdDeviceName string, empty bool, localPartitions []blkid.DeviceInfo, partitions []blkid.DeviceInfo) error {
	allPartitionPaths := make([]string, 0, len(partitions)+len(localPartitions))
	allPartitionUUIDs := make([]string, 0, len(partitions)+len(localPartitions))
	for _, localPartition := range localPartitions {
		// Read LIVE holders, not the snapshot field: NodeStageVolume captures the
		// localPartitions snapshot before AssembleMDDevice, so its Holders is stale
		// (empty) by the time we get here even though the assemble already made the
		// partition a busy member. Re-adding it with `mdadm --add` would fail with
		// "Resource busy" (the re-stage wedge).
		holders := blkid.GetDeviceHolders(localPartition.Name, false)
		switch {
		case localPartition.MDUUID != "" && !volumeid.IsMDUUIDMatch(localPartition.MDUUID, mdDeviceUUID):
			csilog.LogErrorS(ctx, nil, "MDUUID mismatch, skipping local partition", "partitionMDUUID", localPartition.MDUUID, "mdDeviceUUID", mdDeviceUUID)
		case len(holders) > 0:
			csilog.LogErrorS(ctx, nil, "local partition has holders, skipping", "partition", nvmeof.NicePartitionName(localPartition, localNodeID), "holders", holders)
		case localPartition.IsIncompleteReplacement(ctx):
			// Refuse to re-add an interrupted relocation's abandoned replacement on the
			// local node. `mdadm --add` would re-seat it as a floating spare,replacement
			// leftover; it holds only a subset of an in_sync source's data, so leaving it
			// out cannot reduce redundancy. It stays a CR orphan that reviveHostLocalOrphan
			// reclaims (zeroes + re-adds as a clean spare) once the array is fully synced.
			csilog.LogWarningS(ctx, "skipping re-add of incomplete replacement local partition; revival reclaims it",
				"partition", nvmeof.NicePartitionName(localPartition, localNodeID))
		default:
			allPartitionPaths = append(allPartitionPaths, filepath.Join("/dev", localPartition.Name))
			allPartitionUUIDs = append(allPartitionUUIDs, nvmeof.NicePartitionName(localPartition, localNodeID))
		}
	}
	for _, partition := range partitions {
		holders := blkid.GetDeviceHolders(partition.Name, false)
		switch {
		case partition.MDUUID != "" && !volumeid.IsMDUUIDMatch(partition.MDUUID, mdDeviceUUID):
			csilog.LogErrorS(ctx, nil, "MDUUID mismatch, skipping partition", "partitionMDUUID", partition.MDUUID, "mdDeviceUUID", mdDeviceUUID)
		case len(holders) > 0:
			csilog.LogErrorS(ctx, nil, "remote partition has holders, skipping", "partition", nvmeof.NicePartitionName(partition, localNodeID), "holders", holders)
		case partition.IsIncompleteReplacement(ctx):
			csilog.LogWarningS(ctx, "skipping re-add of incomplete replacement partition", "partition", nvmeof.NicePartitionName(partition, localNodeID))
		default:
			allPartitionPaths = append(allPartitionPaths, filepath.Join("/dev", partition.Name))
			allPartitionUUIDs = append(allPartitionUUIDs, nvmeof.NicePartitionName(partition, localNodeID))
		}
	}
	if len(allPartitionPaths) == 0 {
		return nil
	}

	reAdd := !empty
	err := mdraid.AddMembers(ctx, mdDeviceName, allPartitionPaths, reAdd)
	if err != nil {
		return err
	}
	csilog.LogInfoS(ctx, "added partitions to MD device", "partitions", allPartitionUUIDs)

	return nil
}

// addFreshSpareSerialized adds at most ONE fresh (empty-superblock) spare to an
// MD device per call, targeting the lowest missing raid slot and choosing the
// spare whose YY matches that slot's stripe column. It is Probe-iterative: the
// reconciler calls it once per tick, so the array heals one slot at a time.
//
// Data-safety (MD data path): the add is gated on the target stripe column still
// holding a surviving member (presentSlotsByStripe). A fresh `mdadm --add` lets
// the kernel rebuild the new member from its mirror; with no survivor in that
// column there is no rebuild source, so seating a blank spare would mirror zeroed
// data. When the column is empty we add NOTHING and let a later Probe retry. The
// chosen spare's own on-disk YY must match the target column, so `--add` can
// never seat a spare into the wrong stripe.
//
// While a rebuild/recovery is running (IsDeviceSyncInProgress) the function does
// nothing this tick and lets the next Probe retry once the array is idle.
func addFreshSpareSerialized(
	ctx context.Context,
	localNodeID string,
	mdDevice blkid.DeviceInfo,
	freshSpares []blkid.DeviceInfo,
	replicaCount int,
	stripeWidth int,
) error {
	effectiveReplicaCount := max(replicaCount, 2) //nolint:mnd // match DetermineRAIDLevel: at least 2 replicas for resync support

	deviceByName, err := deviceInfoByName(ctx)
	if err != nil {
		return err
	}

	// Group occupied slots by stripe column so we can confirm the target column
	// still holds a surviving member before seating a fresh spare into it.
	presentSlots := presentSlotsByStripe(mdDevice, deviceByName, effectiveReplicaCount, stripeWidth)

	// A rebuild in progress: do nothing this tick; next Probe retries when idle.
	if mdraid.IsDeviceSyncInProgress(mdDevice) {
		return nil
	}

	// effectiveReplicaCount*stripeWidth role-space at replicaCount=1 conceptually
	// includes a relocation-placeholder role (effectiveReplicaCount bumps 1→2), but
	// it is never reached here: IntegrateEmptyPartitions routes only NOT-full arrays
	// (a genuine raid role missing) into this helper, and sends full arrays to the
	// batch --replace staging path. The caller's routing is what bounds the role-space.
	freeSlot := LowestMissingSlot(mdDevice, deviceByName, effectiveReplicaCount, stripeWidth)
	if freeSlot == -1 {
		// All slots occupied — nothing to add.
		return nil
	}
	wantYY := freeSlot/effectiveReplicaCount + 1
	// No surviving member in the target column means no rebuild source: a fresh
	// `--add` would seat zeroed data with nothing to mirror from. Skip and let a
	// later Probe retry once the column has a survivor.
	if len(presentSlots[wantYY]) == 0 {
		return nil
	}

	for _, spare := range freshSpares {
		yy, decoded := volumeid.PartitionUUIDSeq(spare.PartitionUUID)
		if !decoded || yy != wantYY {
			continue
		}
		err = mdraid.AddMember(ctx, mdDevice.Name, filepath.Join("/dev", spare.Name), false, freeSlot)
		if err != nil {
			return err
		}
		csilog.LogInfoS(ctx, "added fresh spare to MD device for missing role",
			"partition", nvmeof.NicePartitionName(spare, localNodeID), "slot", freeSlot, "yy", wantYY, "mdDevice", mdDevice.Name)

		return nil
	}

	// No fresh spare for the wanted YY yet — its column is not provisioned this
	// tick. Leave it for a later Probe.
	return nil
}

// deviceInfoByName returns a name→DeviceInfo map built from the cached device
// list, used to look up each MD member's on-disk PartitionUUID.
func deviceInfoByName(ctx context.Context) (map[string]blkid.DeviceInfo, error) {
	devices, err := devicecache.GetDevices(ctx)
	if err != nil {
		return nil, err
	}
	byName := make(map[string]blkid.DeviceInfo, len(devices))
	for _, device := range devices {
		byName[device.Name] = device
	}

	return byName, nil
}

// presentSlotsByStripe groups in-sync in-array member's occupied raid slot by its
// stripe column (YY = slot/effectiveReplicaCount + 1), reading each member's
// kernel-assigned slot from the cached blkid DeviceInfo. Members absent from the
// device map or carrying an out-of-range slot are skipped. addFreshSpareSerialized
// uses it to confirm the target column still holds a surviving member — a rebuild
// source — before seating a fresh spare into that column.
func presentSlotsByStripe(mdDevice blkid.DeviceInfo, deviceByName map[string]blkid.DeviceInfo, effectiveReplicaCount int, stripeWidth int) map[int][]int {
	presentSlots := make(map[int][]int, len(mdDevice.MDMembers))
	for memberName, memberState := range mdDevice.MDMembers {
		partition, found := deviceByName[memberName]
		if !found {
			continue
		}
		if partition.Slot < 0 || partition.Slot >= effectiveReplicaCount*stripeWidth {
			continue
		}
		if !mdraid.HasMemberStateFlag(memberState, mdraid.MemberStateInSync) {
			continue
		}
		stripe := partition.Slot/effectiveReplicaCount + 1
		presentSlots[stripe] = append(presentSlots[stripe], partition.Slot)
	}

	return presentSlots
}

// LowestMissingSlot returns the lowest raid slot in [0, effectiveReplicaCount*stripeWidth)
// not currently occupied by an in-array member, or -1 if every slot is present.
// The Linux md kernel fills the lowest missing slot first on a single --add, so
// this predicts where the next added spare will land.
func LowestMissingSlot(mdDevice blkid.DeviceInfo, deviceByName map[string]blkid.DeviceInfo, effectiveReplicaCount int, stripeWidth int) int {
	busy := make(map[int]bool)
	for memberName := range mdDevice.MDMembers {
		partition, found := deviceByName[memberName]
		if !found || partition.Slot < 0 || partition.Slot >= effectiveReplicaCount*stripeWidth {
			continue
		}
		busy[partition.Slot] = true
	}
	for slot := range effectiveReplicaCount * stripeWidth {
		if !busy[slot] {
			return slot
		}
	}

	return -1
}

// StopMDDevicesForVolume unmounts and stops any MD device whose MDUUID
// matches the volume's deterministic UUID. Used when callers need the
// volume's underlying partitions released (so their `Holders` set in sysfs
// is empty) before re-inspecting holder state — e.g. before
// ConnectRemotePartitions, whose holders filter would otherwise hide
// partitions still claimed by an unhealthy MD.
//
// Also kept as the tear-down step inside AssembleMDDevice: if all members
// went faulty after an NVMe-oF disconnect, the assembled /dev/{md,ms}N still
// exists and still claims the underlying partitions, so the next
// `mdadm --assemble` at a fresh /dev/{md,ms}M would fail with "Found some drive
// for an array that is already active" unless we stop the unhealthy MD
// first.
func StopMDDevicesForVolume(ctx context.Context, volumeID string) error {
	mdDeviceUUID := volumeid.GetMDDeviceUUID(volumeID)
	if mdDeviceUUID == "" {
		return ErrGetMDUUIDFailed
	}
	devices, err := devicecache.GetDevices(ctx)
	if err != nil {
		return err
	}
	for _, device := range devices {
		if !device.IsMDDevice() {
			continue
		}
		if !volumeid.IsMDUUIDMatch(device.MDUUID, mdDeviceUUID) {
			continue
		}
		err = UnmountMDDevice(ctx, device.Name)
		if err != nil {
			csilog.LogErrorS(ctx, err, "failed to unmount MD device", "mdDeviceName", device.Name)
			return err
		}
		err = mdraid.Stop(ctx, device.Name)
		if err != nil {
			return err
		}
		csilog.LogInfoS(ctx, "stopped MD device", "mdDeviceName", device.Name)
	}
	devicecache.Invalidate(ctx)

	return nil
}

func AssembleMDDevice(
	ctx context.Context,
	localNodeID string,
	volumeID string,
	subsystem string,
	bitmap string,
	localPartitions []blkid.DeviceInfo,
	nonEmptyPartitions []blkid.DeviceInfo,
) (string, error) {
	chosenSubsystem, err := mdraid.ResolveSubsystem(subsystem, bitmap)
	if err != nil {
		return "", err
	}

	// Stop any pre-existing MD device claiming our partitions. Required
	// because `mdadm --assemble` to a fresh /dev/{md,ms}M otherwise fails with
	// "Found some drive for an array that is already active". Self-heal
	// callers (FindOrAssembleMDDevice) have already invoked this; the call
	// here is the safety net for the AddImportedPartitions path and any
	// future caller.
	err = StopMDDevicesForVolume(ctx, volumeID)
	if err != nil {
		return "", err
	}
	mdDeviceUUID := volumeid.GetMDDeviceUUID(volumeID)
	if mdDeviceUUID == "" {
		return "", ErrGetMDUUIDFailed
	}

	// add non-empty local partitions to assemble previously formatted MD device
	allPartitionPaths := make([]string, 0, len(localPartitions)+len(nonEmptyPartitions))
	allPartitionUUIDs := make([]string, 0, len(localPartitions)+len(nonEmptyPartitions))
	for _, localPartition := range localPartitions {
		eventsCounter, lpErr := localPartition.GetMDEventsCounter(ctx)
		if lpErr != nil {
			return "", fmt.Errorf("%w: %w", ErrGetMDEventsCounterFailed, lpErr)
		}
		if eventsCounter != blkid.MDEventsCounterEmpty {
			allPartitionPaths = append(allPartitionPaths, filepath.Join("/dev", localPartition.Name))
			allPartitionUUIDs = append(allPartitionUUIDs, nvmeof.NicePartitionName(localPartition, localNodeID))
		}
	}

	// add remote partitions to assemble
	for _, partition := range nonEmptyPartitions {
		if partition.MDUUID != "" && !volumeid.IsMDUUIDMatch(partition.MDUUID, mdDeviceUUID) {
			csilog.LogErrorS(ctx, nil, "MDUUID mismatch, skipping partition", "partitionMDUUID", partition.MDUUID, "mdDeviceUUID", mdDeviceUUID)
			continue
		}
		allPartitionPaths = append(allPartitionPaths, filepath.Join("/dev", partition.Name))
		allPartitionUUIDs = append(allPartitionUUIDs, nvmeof.NicePartitionName(partition, localNodeID))
	}
	if len(allPartitionPaths) == 0 {
		return "", fmt.Errorf("%w: no partitions to assemble", volumeid.ErrInvalidVolumeID)
	}

	// Hold mdNameMutex across allocate+assemble for the same reason as
	// CreateMDDevice: the allocated name is not reserved until mdadm registers
	// the array in /sys/block.
	mdNameMutex.Lock()
	mdDeviceName := mdraid.CalculateNextDeviceName(chosenSubsystem)
	err = mdraid.Assemble(ctx, mdDeviceName, allPartitionPaths)
	mdNameMutex.Unlock()
	if err != nil {
		return "", err
	}
	csilog.LogInfoS(ctx, "assembled MD device", "partitions", allPartitionUUIDs)

	return mdDeviceName, nil
}
