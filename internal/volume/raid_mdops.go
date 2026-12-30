// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/internal/k8s"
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
// grouped by the column YY decoded from their PartitionUUID (NOT by NSID):
// for layout n{effectiveReplicaCount}, consecutive effectiveReplicaCount devices
// form one mirror group. Local partitions are placed first in each group for
// lower read latency. Members are kept when they belong to volumeID as either a
// local meshstor partition or a remote NVMe-oF import (FindPartitionsByVolumeID is
// local-only and must NOT be used here — a remote-only node has only imports); a
// member whose UUID does not decode to a valid YY is skipped (fail-closed); a
// column with more than effectiveReplicaCount members, or a member whose
// decoded YY falls outside [1, stripeWidth], returns nil (fail-closed) rather than
// silently dropping a member. A column with no member returns nil as well:
// mdadm writes the array's superblock to the members it is given and then
// cannot start an array that misses a whole mirror, so the create waits until
// every column has a member.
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

	// Group every member by its YY column, keeping only members that belong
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
	// closed (the column-key invariant never assigns such a YY, so a hit means corruption).
	for yy := range byYY {
		if yy < 1 || yy > stripeWidth {
			csilog.LogErrorS(ctx, nil, "column out of range; refusing to create",
				"yy", yy, "stripeWidth", stripeWidth)

			return nil
		}
	}

	// Emit mirror groups in column order YY=1..stripeWidth, padded to
	// effectiveReplicaCount with "missing". An empty or over-populated column
	// fails closed.
	allPaths := make([]string, 0, effectiveReplicaCount*stripeWidth)
	for yy := 1; yy <= stripeWidth; yy++ {
		group := byYY[yy]
		if len(group) == 0 {
			csilog.LogWarningS(ctx, "column has no member; refusing to create", "yy", yy)

			return nil
		}
		if len(group) > effectiveReplicaCount {
			csilog.LogErrorS(ctx, nil, "column over-populated; refusing to create",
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

// AddPartitionsToMDDevice adds fresh (blank) local and remote partitions to a
// running array, each on its own and judged on a scan taken here. The meshstor
// md fork seats an unpinned spare into the lowest free slot of ANY mirror
// column, and at replicaCount=1 every column keeps a free slot, so an unpinned
// add could put a column-2 partition into column 1: two copies of one column
// on one node, none of the other, while the CR read a complete copy. Each
// partition is therefore pinned (`--add --slot N`) into a free slot of the
// column its partition UUID names, only while that column keeps an in_sync
// member to rebuild from, and one per column at a time: a column that still
// syncs a member (a rebuild or a replacement copy), or that took a pin or a
// re-add earlier in the call, takes no fresh partition until a later call.
// Nothing is added unpinned, so no idle spare is left for md to seat
// column-blind: a full column is left alone, and the
// partition stays a non-member for the join step (initiateReplaceMember),
// which from replicaCount 2 takes it only through `--replace OLD --with NEW`
// and at replicaCount 1 pins it once fail+remove has retired the column's old
// copy. A partition that
// turns out to hold this array's data (a re-stage's stale local) is
// `--re-add`ed to its saved slot when that slot is free and inside its column,
// whatever else the column syncs, so the bitmap completes it; `--re-add` fails
// closed where `--add` would fall through to a fresh add. Any other slot is a
// full rebuild, and the kernel would seat a re-add whose slot is taken in the
// lowest free slot of the whole array, so such a partition is pinned into a
// free slot of its own column like a fresh one, unless the running array may
// be behind it or its node already holds a copy of that column (two copies of
// one mirror on one node). From replicaCount 2 a fresh partition beside its
// own node's copy stays out as well: a resize stages the bigger partition next
// to the member it will replace, and the slot another node's loss frees is for
// a node without a copy. At replicaCount 1 the resize adds it beside its
// member on purpose, and fail+remove then retires the undersized one. A copy
// cut short leaves a recovery offset in the superblock, and mdadm re-adds a
// member inside an --add --slot when it can, so md would resume it at that
// offset and never copy what lies below: such a partition is wiped before its
// pin. A cut first rebuild (feature bit 0x80 clear) has no saved slot in md
// either, so a --re-add would land in the lowest free slot of the whole array:
// it is never re-added, but wiped and pinned like a fresh partition. Anything
// refused is left for a later call or the revive.
//
//nolint:gocognit,gocyclo,funlen,maintidx // one refusal per branch
func AddPartitionsToMDDevice(
	ctx context.Context,
	localNodeID string,
	mdDeviceUUID string,
	mdDeviceName string,
	replicaCount int,
	localPartitions []blkid.DeviceInfo,
	partitions []blkid.DeviceInfo,
) error {
	allPartitions := addablePartitions(ctx, localNodeID, mdDeviceUUID, localPartitions, partitions)
	if len(allPartitions) == 0 {
		return nil
	}
	devicecache.Invalidate(ctx)
	deviceByName, err := deviceInfoByName(ctx)
	if err != nil {
		return err
	}
	mdDevice, found := deviceByName[mdDeviceName]
	if !found || !volumeid.IsMDUUIDMatch(mdDevice.MDUUID, mdDeviceUUID) {
		return fmt.Errorf("%w: %s is not the running array of MD UUID %s", ErrMDDeviceNotFound, mdDeviceName, mdDeviceUUID)
	}
	// A broken array keeps its in_sync flags while serving no writes, and a
	// column with no in_sync member has no source: a rebuild into either
	// copies nothing. An unreadable geometry maps no column to its slots.
	if !mdraid.IsMDDeviceOperational(mdDevice) {
		csilog.LogErrorS(ctx, nil, "array is not operational; not adding partitions", "mdDevice", mdDeviceName)

		return nil
	}
	stripeWidth := mdDevice.MDRaidDisks / mdDevice.MDCopies
	survivors := presentColumnsCount(mdDevice, deviceByName, stripeWidth)
	syncing := syncingColumns(mdDevice)
	busy := make(map[int]bool, mdDevice.MDRaidDisks)
	for _, slot := range mdDevice.MDMemberSlots {
		busy[slot] = true
	}
	for idx := range allPartitions {
		partition := &allPartitions[idx] // no struct copy; the filter's media reading rides along
		niceName := nvmeof.NicePartitionName(*partition, localNodeID)
		partitionPath := filepath.Join("/dev", partition.Name)
		// mdadm's add writes a superblock onto whatever the name resolves to now.
		live, seen := deviceByName[partition.Name]
		if !seen || live.PartitionUUID == "" || live.PartitionUUID != partition.PartitionUUID {
			csilog.LogWarningS(ctx, "partition identity is unreadable or changed since it was selected; not adding", "partition", niceName)

			continue
		}
		yy, decoded := volumeid.PartitionUUIDSeq(partition.PartitionUUID)
		if !decoded || yy > stripeWidth {
			csilog.LogErrorS(ctx, nil, "partition UUID names no mirror column of this array; not adding", "partition", niceName, "stripeWidth", stripeWidth)

			continue
		}
		superblock, _ := partition.ExamineMDSuperblock(ctx) // an error reads as EventsUnknown
		if superblock.Events == blkid.EventsUnknown {
			csilog.LogWarningS(ctx, "MD superblock unreadable; not adding", "partition", niceName)

			continue
		}
		// A spare- or faulty-role superblock holds no data and is added fresh,
		// and so is a cut first rebuild once it is wiped below.
		savedSlot := superblock.GetSuperblockSlot()
		stale := !superblock.IsEmpty() && savedSlot >= 0 && !superblock.IsCutFirstRebuild()
		if stale && isSavedSlotFreeInColumn(superblock, mdDevice, yy, busy) {
			err = mdraid.AddMember(ctx, mdDeviceName, partitionPath, true, -1)
			if err != nil {
				csilog.LogWarningS(ctx, "re-add of stale partition refused; the revive reclaims it", "partition", niceName, "err", err.Error())

				continue
			}
			busy[savedSlot] = true
			syncing[yy] = true
			csilog.LogInfoS(ctx, "re-added stale partition to MD device", "partition", niceName, "mdDevice", mdDeviceName, "slot", savedSlot)

			continue
		}
		// Any other slot rebuilds over the stale copy in full (a cut copy is
		// wiped first), so it is pinned below like a fresh partition, unless the
		// running array may be behind it: after a stale start it may hold the
		// newest data.
		if stale {
			behind, behindErr := runningArrayIsBehind(ctx, partition, mdDevice)
			if behindErr != nil || behind {
				csilog.LogWarningS(ctx, "stale partition's saved slot is taken or outside its column, and the running array may be behind it; the revive reclaims it",
					"partition", niceName, "savedSlot", savedSlot, "column", yy)

				continue
			}
			// Pinned beside a copy on its own node, that node would hold two copies of one mirror.
			if nodeHoldsMemberInColumn(mdDevice, deviceByName, localNodeID, memberOwnerNode(live, localNodeID), yy, "", "") {
				csilog.LogWarningS(ctx, "stale partition's saved slot is taken or outside its column, and its node already holds a copy of that column; not adding",
					"partition", niceName, "savedSlot", savedSlot, "column", yy)

				continue
			}
		}
		if survivors[yy] == 0 {
			csilog.LogWarningS(ctx, "no in_sync member in the partition's mirror column to rebuild from; not adding", "partition", niceName, "column", yy)

			continue
		}
		// One syncing member per mirror column at a time. The --re-add above is
		// not held by it, but counts for the fresh pins after it.
		if syncing[yy] {
			csilog.LogInfoS(ctx, "partition's mirror column already syncs a member; not adding this call", "partition", niceName, "column", yy)

			continue
		}
		slot := columnFreeSlot(mdDevice, yy, busy)
		if slot < 0 {
			csilog.LogInfoS(ctx, "partition's mirror column has no free slot; not adding this call", "partition", niceName, "column", yy)

			continue
		}
		// From replicaCount 2 a column's copies sit on different nodes, so the
		// free slot is for a node without one: a partition beside its own node's
		// copy stays out, for the --replace that pairs the two.
		if replicaCount >= 2 && //nolint:mnd // from replicaCount 2 each column has a second copy
			nodeHoldsMemberInColumn(mdDevice, deviceByName, localNodeID, memberOwnerNode(live, localNodeID), yy, "", "") {
			csilog.LogInfoS(ctx, "partition's node already holds a copy of its mirror column; not adding", "partition", niceName, "column", yy)

			continue
		}
		// mdadm refuses a partition smaller than the array's members, and
		// NodeStage fails when this call does: such a partition, carved
		// before the array grew, is left out, so NodeStage goes on with the
		// array degraded. A size that did not read (0) leaves it to mdadm.
		if live.Size > 0 && live.Size*uint64(stripeWidth) < mdDevice.Size { //nolint:gosec // stripeWidth >= yy >= 1 here
			csilog.LogWarningS(ctx, "not joining: the fresh copy is smaller than the array's members",
				"partition", niceName, "column", yy, "partitionSize", live.Size, "mdDevice", mdDeviceName, "mdDeviceSize", mdDevice.Size, "stripeWidth", stripeWidth)

			continue
		}
		// mdadm pins only into an idle or recovering md array: a resync, run
		// after an unclean stop or owed by a re-add above for the chunks it
		// merged, holds every pin, while the re-add itself goes ahead.
		syncAction := blkid.GetMDDeviceAction(mdDeviceName)
		if syncAction != "" && syncAction != mdraid.MDActionIdle && syncAction != mdraid.MDActionRecover {
			csilog.LogInfoS(ctx, "array is syncing; not pinning partitions into it this call", "partition", niceName, "mdDevice", mdDeviceName, "syncAction", syncAction)

			continue
		}
		busy[slot] = true
		// mdadm re-adds a member inside an --add --slot when it can, and md then
		// resumes a cut copy at its old offset, past what it never copied.
		wipeFirst := superblock.IsCutFirstRebuild() || superblock.IsCutCatchUp()
		if wipeFirst {
			err = wipeReturningPartition(ctx, localNodeID, mdDeviceName, mdDeviceUUID, partition, yy)
			if err != nil {
				csilog.LogWarningS(ctx, "partition with a cut copy is not wiped; not adding", "partition", niceName, "column", yy, "err", err.Error())

				continue
			}
		}
		err = mdraid.AddMember(ctx, mdDeviceName, partitionPath, false, slot)
		if err != nil && wipeFirst {
			csilog.LogWarningS(ctx, "pin of a wiped partition refused; it joins as a fresh copy on a later call", "partition", niceName, "slot", slot, "err", err.Error())

			continue
		}
		if err != nil && stale {
			csilog.LogWarningS(ctx, "pin of stale partition into its column refused; the revive reclaims it", "partition", niceName, "slot", slot, "err", err.Error())

			continue
		}
		if err != nil {
			return err
		}
		syncing[yy] = true
		csilog.LogInfoS(ctx, "added partition to MD device", "partition", niceName, "mdDevice", mdDeviceName, "slot", slot)
	}

	return nil
}

// ReAddPartitionsToMDDevice returns reconnected remote members that carry the
// array's data to the running array. A member is never seated while its own
// node already holds a copy of the column its partition UUID names (two copies
// of one mirror on one node). A member whose saved slot is free and inside
// that column goes back there with `mdadm --re-add`, which the kernel
// completes from the write-intent bitmap or refuses. Any other slot is a full
// rebuild (raid10_add_disk sets fullsync), and --re-add cannot choose it:
// mdadm checks only that the member's descriptor number is free, and the
// kernel seats the member in the lowest free slot of the whole array, which
// may lie in another mirror column. Such a member is therefore pinned with
// `mdadm --add --slot` into a free slot of its own column while that column
// keeps an in_sync member to rebuild from and syncs no other member (a column
// rebuilds one copy at a time; the `--re-add` is not held by that); the caller
// has already kept back a member the running array is behind, so
// the rebuild discards only a stale copy. A member mdadm refuses, or whose
// column has no free slot, no in_sync member or a member still syncing, stays
// out: it is tried again on later calls and retired once the array is fully
// synced. A member whose copy was cut short records a recovery offset that md
// resumes at when mdadm re-adds it inside an --add --slot, so it is wiped
// before its pin; one whose first rebuild was cut (feature bit 0x80 clear) has
// no saved slot in md, so it is never re-added but wiped and pinned.
//
//nolint:gocognit,gocyclo,funlen // one refusal per branch
func ReAddPartitionsToMDDevice(ctx context.Context, localNodeID string, mdDeviceUUID string, mdDeviceName string, partitions []blkid.DeviceInfo) error {
	members := addablePartitions(ctx, localNodeID, mdDeviceUUID, nil, partitions)
	if len(members) == 0 {
		return nil
	}
	devicecache.Invalidate(ctx)
	deviceByName, err := deviceInfoByName(ctx)
	if err != nil {
		return err
	}
	mdDevice, found := deviceByName[mdDeviceName]
	if !found || !volumeid.IsMDUUIDMatch(mdDevice.MDUUID, mdDeviceUUID) {
		return fmt.Errorf("%w: %s is not the running array of MD UUID %s", ErrMDDeviceNotFound, mdDeviceName, mdDeviceUUID)
	}
	// A broken array keeps its in_sync flags while serving no writes, and a
	// column with no in_sync member has no source: a pin or a re-add would
	// rewrite the member's superblock for a rebuild that copies nothing. An
	// unreadable geometry maps no column to its slots.
	if !mdraid.IsMDDeviceOperational(mdDevice) {
		csilog.LogErrorS(ctx, nil, "array is not operational; not re-adding partitions", "mdDevice", mdDeviceName)

		return nil
	}
	stripeWidth := mdDevice.MDRaidDisks / mdDevice.MDCopies
	survivors := presentColumnsCount(mdDevice, deviceByName, stripeWidth)
	syncing := syncingColumns(mdDevice)
	busy := make(map[int]bool, mdDevice.MDRaidDisks)
	for _, slot := range mdDevice.MDMemberSlots {
		busy[slot] = true
	}
	for idx := range members {
		member := &members[idx]
		niceName := nvmeof.NicePartitionName(*member, localNodeID)
		partitionPath := filepath.Join("/dev", member.Name)
		// mdadm's re-add writes onto whatever the name resolves to now.
		live, seen := deviceByName[member.Name]
		if !seen || live.PartitionUUID == "" || live.PartitionUUID != member.PartitionUUID {
			csilog.LogWarningS(ctx, "partition identity is unreadable or changed since it was selected; not re-adding", "partition", niceName)

			continue
		}
		yy, decoded := volumeid.PartitionUUIDSeq(live.PartitionUUID)
		if !decoded || yy > stripeWidth {
			csilog.LogErrorS(ctx, nil, "partition UUID names no mirror column of this array; not re-adding", "partition", niceName, "stripeWidth", stripeWidth)

			continue
		}
		superblock, _ := member.ExamineMDSuperblock(ctx) // an error reads as EventsUnknown
		if superblock.Events == blkid.EventsUnknown {
			csilog.LogWarningS(ctx, "MD superblock unreadable; not re-adding", "partition", niceName)

			continue
		}
		// Seated beside a copy on its own node, that node would hold two copies of one mirror.
		if nodeHoldsMemberInColumn(mdDevice, deviceByName, localNodeID, memberOwnerNode(live, localNodeID), yy, "", "") {
			csilog.LogWarningS(ctx, "reconnected member's node already holds a copy of its column; not re-adding", "partition", niceName, "column", yy)

			continue
		}
		savedSlot := superblock.GetSuperblockSlot()
		if !superblock.IsCutFirstRebuild() && isSavedSlotFreeInColumn(superblock, mdDevice, yy, busy) {
			err = mdraid.AddMember(ctx, mdDeviceName, partitionPath, true, -1)
			if err != nil {
				csilog.LogWarningS(ctx, "re-add of reconnected member refused; retrying on a later call", "partition", niceName, "slot", savedSlot, "err", err.Error())

				continue
			}
			busy[savedSlot] = true
			syncing[yy] = true
			csilog.LogInfoS(ctx, "re-added reconnected member to MD device", "partition", niceName, "mdDevice", mdDeviceName, "slot", savedSlot)

			continue
		}
		slot := columnFreeSlot(mdDevice, yy, busy)
		if slot < 0 || survivors[yy] == 0 {
			csilog.LogWarningS(ctx, "reconnected member's saved slot is taken or outside its column, and its column has no free slot or no in_sync member; not re-adding",
				"partition", niceName, "savedSlot", savedSlot, "column", yy)

			continue
		}
		// One syncing member per mirror column at a time; the --re-add above is
		// not held by it.
		if syncing[yy] {
			csilog.LogInfoS(ctx, "reconnected member's mirror column already syncs a member; not pinning it this call", "partition", niceName, "savedSlot", savedSlot, "column", yy)

			continue
		}
		// mdadm re-adds a member inside an --add --slot when it can, and md then
		// resumes a cut copy at its old offset, past what it never copied.
		if superblock.IsCutFirstRebuild() || superblock.IsCutCatchUp() {
			err = wipeReturningPartition(ctx, localNodeID, mdDeviceName, mdDeviceUUID, member, yy)
			if err != nil {
				csilog.LogWarningS(ctx, "reconnected member with a cut copy is not wiped; retrying on a later call", "partition", niceName, "column", yy, "err", err.Error())

				continue
			}
		}
		err = mdraid.AddMember(ctx, mdDeviceName, partitionPath, false, slot)
		if err != nil {
			csilog.LogWarningS(ctx, "pin of reconnected member into its column refused; retrying on a later call", "partition", niceName, "slot", slot, "err", err.Error())

			continue
		}
		busy[slot] = true
		syncing[yy] = true
		csilog.LogInfoS(ctx, "pinned reconnected member into a free slot of its column for a full rebuild",
			"partition", niceName, "mdDevice", mdDeviceName, "slot", slot, "savedSlot", savedSlot)
	}

	return nil
}

// addablePartitions drops the partitions that must not reach mdadm: a foreign
// MD superblock, a live holder (already a member) and an interrupted
// relocation's abandoned replacement.
func addablePartitions(ctx context.Context, localNodeID string, mdDeviceUUID string, localPartitions []blkid.DeviceInfo, partitions []blkid.DeviceInfo) []blkid.DeviceInfo {
	accepted := make([]blkid.DeviceInfo, 0, len(partitions)+len(localPartitions))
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
			// reclaims once the array is fully synced: it zeroes the partition, then pins
			// it into a free slot or leaves it to the join.
			csilog.LogWarningS(ctx, "skipping re-add of incomplete replacement local partition; revival reclaims it",
				"partition", nvmeof.NicePartitionName(localPartition, localNodeID))
		default:
			accepted = append(accepted, localPartition)
		}
	}
	for _, partition := range partitions {
		holders := blkid.GetDeviceHolders(partition.Name, false)
		switch {
		case partition.MDUUID != "" && !volumeid.IsMDUUIDMatch(partition.MDUUID, mdDeviceUUID):
			csilog.LogErrorS(ctx, nil, "MDUUID mismatch, skipping partition", "partitionMDUUID", partition.MDUUID, "mdDeviceUUID", mdDeviceUUID)
		case len(holders) > 0:
			csilog.LogErrorS(ctx, nil, "partition has holders, skipping", "partition", nvmeof.NicePartitionName(partition, localNodeID), "holders", holders)
		case partition.IsIncompleteReplacement(ctx):
			csilog.LogWarningS(ctx, "skipping re-add of incomplete replacement partition", "partition", nvmeof.NicePartitionName(partition, localNodeID))
		default:
			accepted = append(accepted, partition)
		}
	}

	return accepted
}

// columnFreeSlot returns the lowest slot of the 1-based mirror column yy that
// is not busy, or -1 when the column has none.
func columnFreeSlot(mdDevice blkid.DeviceInfo, yy int, busy map[int]bool) int {
	end := min(yy*mdDevice.MDCopies, mdDevice.MDRaidDisks)
	for slot := (yy - 1) * mdDevice.MDCopies; slot < end; slot++ {
		if !busy[slot] {
			return slot
		}
	}

	return -1
}

// isSavedSlotFreeInColumn reports whether superblock's saved slot is not busy
// and lies inside the 1-based mirror column yy: the only slot a --re-add may
// take, since the kernel seats a member whose saved slot is taken wherever it
// finds room.
func isSavedSlotFreeInColumn(superblock blkid.MDSuperblock, mdDevice blkid.DeviceInfo, yy int, busy map[int]bool) bool {
	savedSlot := superblock.GetSuperblockSlot()

	return savedSlot >= 0 && !busy[savedSlot] && superblock.GetSuperblockColumn(mdDevice.MDRaidDisks, mdDevice.MDCopies) == yy
}

// syncingColumns returns the 1-based mirror columns in which a positioned
// member still syncs: the kernel marks a member that is neither in_sync nor
// faulty "spare", and one holding a slot is rebuilding into it or copying as
// a replacement. Each column takes one such member at a time. Reads only the
// array's own sysfs view; an idle spare holds no slot and names no column.
func syncingColumns(mdDevice blkid.DeviceInfo) map[int]bool {
	columns := make(map[int]bool, len(mdDevice.MDMemberSlots))
	for memberName, slot := range mdDevice.MDMemberSlots {
		if slot < 0 || slot >= mdDevice.MDRaidDisks || !mdraid.HasMemberStateFlag(mdDevice.MDMembers[memberName], mdraid.MemberStateSpare) {
			continue
		}
		columns[slot/mdDevice.MDCopies+1] = true
	}

	return columns
}

// addFreshSpareSerialized adds at most ONE fresh (empty-superblock) spare to an
// MD device per call, targeting the lowest missing raid slot whose column has
// a spare (its YY) and a survivor. It is Probe-iterative: the
// reconciler calls it once per tick, so the array heals one slot at a time.
//
// Data-safety (MD data path): the add is gated on the target column still
// holding a surviving member (presentColumnsCount). A fresh `mdadm --add` lets
// the kernel rebuild the new member from its mirror; with no survivor in that
// column there is no rebuild source, so seating a blank spare would mirror zeroed
// data. When the column is empty we add NOTHING and let a later Probe retry. The
// chosen spare's own on-disk YY must match the target column, so `--add` can
// never seat a spare into the wrong column.
//
// Slot occupancy comes from the array's own sysfs (DeviceInfo.MDMemberSlots)
// while survivor counting comes from the device scan
// (presentColumnsCount): a member whose block device is not enumerable this scan
// must still keep its kernel slot busy, but must never count as a rebuild source.
//
// While a resync, check or repair is running the function does nothing this
// tick and lets a later Probe retry. A recovery holds only its own column: a
// missing slot whose column still syncs a member is skipped, and a slot of
// another column is filled beside the running recovery.
//
// From replicaCount 2 a spare whose own node already holds a copy of the target
// column is skipped (nodeHoldsMemberInColumn): a resize stages such a spare
// beside the member it will replace, and the slot another node's loss freed is
// for a node without a copy. At replicaCount 1 the resize adds it there on purpose.
//
// A refusal does not end the call while another fresh spare of the column is
// ready: mdadm can refuse a partition the size check lets through. The other
// fresh spares are tried for the same slot only, and the first error is
// returned if none was added. The array view was read before this tick's
// re-adds, so a later slot of the column may now sit beside a recovering
// member.
//
//nolint:funlen,gocognit // one pass over the free slots and the fresh spares of each slot's column
func addFreshSpareSerialized(
	ctx context.Context,
	localNodeID string,
	mdDevice blkid.DeviceInfo,
	freshSpares []blkid.DeviceInfo,
	replicaCount int,
	stripeWidth int,
) error {
	// Role count and copies come from the array's cached DeviceInfo (kernel layout
	// read at scan time), so geometry and member state are one coherent snapshot.
	// MDCopies==0 means the layout was unreadable/reshaping/legacy at scan — fail
	// closed and let a later Probe retry.
	if mdDevice.MDCopies == 0 {
		return nil
	}

	// The spares were picked from an earlier scan: read a fresh one, so each
	// name mdadm writes onto is checked against what it resolves to now.
	devicecache.Invalidate(ctx)
	deviceByName, err := deviceInfoByName(ctx)
	if err != nil {
		return err
	}
	// The array's name too: a stopped array's name is free at once, and the next
	// one assembled on the node takes it.
	if !volumeid.IsMDUUIDMatch(deviceByName[mdDevice.Name].MDUUID, mdDevice.MDUUID) {
		return fmt.Errorf("%w: %s is not the running array of MD UUID %s", ErrMDDeviceNotFound, mdDevice.Name, mdDevice.MDUUID)
	}

	// Count surviving members per column so we can confirm the target column still
	// holds a rebuild source before seating a fresh spare into it.
	presentColumns := presentColumnsCount(mdDevice, deviceByName, stripeWidth)

	// mdadm pins only into a frozen array: wait out a resync, check or repair;
	// a recovery is paused around the pin and resumes covering the new member.
	if mdraid.IsDeviceSyncInProgress(mdDevice) && mdDevice.MDAction != mdraid.MDActionRecover {
		return nil
	}
	syncing := syncingColumns(mdDevice)

	busy := make(map[int]bool, len(mdDevice.MDMemberSlots))
	for _, slot := range mdDevice.MDMemberSlots {
		busy[slot] = true
	}
	// A missing slot is skipped, not waited on, when its column has no fresh
	// spare or no survivor: with two copies away at once the one replacement
	// copy holds a single spare per column, and stopping at such a slot would
	// leave every later column without its copy.
	var firstErr error
	for freeSlot := range mdDevice.MDRaidDisks {
		if busy[freeSlot] {
			continue
		}
		wantYY := freeSlot/mdDevice.MDCopies + 1
		// No surviving member in the target column means no rebuild source: a
		// fresh `--add` would seat zeroed data with nothing to mirror from. A
		// column that still syncs a member takes one at a time.
		if presentColumns[wantYY] == 0 || syncing[wantYY] {
			continue
		}
		for _, spare := range freshSpares {
			yy, decoded := volumeid.PartitionUUIDSeq(spare.PartitionUUID)
			if !decoded || yy != wantYY {
				continue
			}
			// From replicaCount 2 a column's copies sit on different nodes, so
			// the free slot is for a node without one: a spare beside its own
			// node's copy stays out, for the --replace that pairs the two.
			if replicaCount >= 2 && //nolint:mnd // from replicaCount 2 each column has a second copy
				nodeHoldsMemberInColumn(mdDevice, deviceByName, localNodeID, memberOwnerNode(spare, localNodeID), wantYY, "", "") {
				csilog.LogInfoS(ctx, "fresh spare's node already holds a copy of its mirror column; not adding it",
					"partition", nvmeof.NicePartitionName(spare, localNodeID), "slot", freeSlot, "yy", wantYY)

				continue
			}
			// mdadm refuses a partition smaller than the array's members on
			// any slot, so one carved before the array grew is left out and
			// the next fresh spare of the column is offered. A size that did
			// not read (0) leaves the judgment to mdadm.
			if spare.Size > 0 && spare.Size*uint64(stripeWidth) < mdDevice.Size { //nolint:gosec // stripeWidth >= wantYY >= 1 here
				csilog.LogWarningS(ctx, "not joining: the fresh copy is smaller than the array's members",
					"partition", nvmeof.NicePartitionName(spare, localNodeID), "column", wantYY, "partitionSize", spare.Size,
					"mdDevice", mdDevice.Name, "mdDeviceSize", mdDevice.Size, "stripeWidth", stripeWidth)

				continue
			}
			// mdadm's add writes a superblock onto whatever the name resolves to now.
			live, seen := deviceByName[spare.Name]
			if !seen || live.PartitionUUID == "" || live.PartitionUUID != spare.PartitionUUID {
				csilog.LogWarningS(ctx, "partition identity is unreadable or changed since it was selected; not adding",
					"partition", nvmeof.NicePartitionName(spare, localNodeID), "slot", freeSlot)

				continue
			}
			err = mdraid.AddMember(ctx, mdDevice.Name, filepath.Join("/dev", spare.Name), false, freeSlot)
			if err != nil {
				csilog.LogWarningS(ctx, "fresh spare refused; trying the next fresh spare for this slot",
					"partition", nvmeof.NicePartitionName(spare, localNodeID), "slot", freeSlot, "yy", wantYY, "err", err.Error())
				if firstErr == nil {
					firstErr = err
				}

				continue
			}
			csilog.LogInfoS(ctx, "added fresh spare to MD device for missing role",
				"partition", nvmeof.NicePartitionName(spare, localNodeID), "slot", freeSlot, "yy", wantYY, "mdDevice", mdDevice.Name)

			return nil
		}
		if firstErr != nil {
			return firstErr
		}
	}

	// No missing slot has a fresh spare of its column and a survivor yet.
	// Leave it for a later Probe.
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

// presentColumnsCount counts SURVIVING members per mirror column, keyed by
// DeviceInfo.Column. A member counts only when it is present in the device map,
// carries a valid Column in [1, stripeWidth], AND its MD member state has the
// InSync flag — an in-sync member is a complete rebuild source. A still-syncing
// member (kernel spare flag) is not, and must not authorize seating a fresh spare.
// addFreshSpareSerialized uses the per-column count to confirm the target column
// still holds a survivor before seating a spare into it.
func presentColumnsCount(mdDevice blkid.DeviceInfo, deviceByName map[string]blkid.DeviceInfo, stripeWidth int) map[int]int {
	counts := make(map[int]int, len(mdDevice.MDMembers))
	for memberName, memberState := range mdDevice.MDMembers {
		partition, found := deviceByName[memberName]
		if !found {
			continue
		}
		if partition.Column < 1 || partition.Column > stripeWidth {
			continue
		}
		if !mdraid.HasMemberStateFlag(memberState, mdraid.MemberStateInSync) {
			continue
		}
		counts[partition.Column]++
	}

	return counts
}

// LowestMissingSlot returns the lowest raid slot in [0, raidDisks) not occupied by
// a positioned member, or -1 if every slot is present. The Linux md kernel fills
// the lowest missing slot first on a single --add, so this predicts where the next
// added spare will land. Occupancy is the array's own view
// (DeviceInfo.MDMemberSlots, read from the md sysfs dir together with MDMembers),
// NOT the per-device scan: a member whose block device is not enumerable this
// scan (NVMe-oF namespace deleted after ctrl-loss-tmo, hidden, dangling
// dev-*/block link) still holds its slot in the kernel until it is kicked, and
// treating it as free would pin the add onto an occupied slot. mdadm's --slot
// pre-check skips such a member, so it does not refuse the collision: the kernel
// then seats the blank spare as the occupant's replacement (occupant flagged
// WantReplacement by the write error that killed it) or fails -EEXIST and leaves
// an unpinned idle spare that md later seats wherever it likes. Slots are an
// occupancy set — an in-progress replacement shares its primary's slot — and
// raidDisks is the array's kernel role count (cached DeviceInfo.MDRaidDisks), not
// a CR reconstruction.
func LowestMissingSlot(mdDevice blkid.DeviceInfo, raidDisks int) int {
	busy := make(map[int]bool, len(mdDevice.MDMemberSlots))
	for _, slot := range mdDevice.MDMemberSlots {
		if slot < 0 || slot >= raidDisks {
			continue
		}
		busy[slot] = true
	}
	for slot := range raidDisks {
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
//
// A non-operational md array is stopped only after the owner node wrote the
// demotion of its failed partitions (the stop destroys the evidence); a node
// that is not the owner stops it without a write.
func StopMDDevicesForVolume(ctx context.Context, k8sClient *k8s.Client, localNodeID string, volumeID string) error {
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
		// The verdict and the demotion read the one scan the caller holds.
		if !mdraid.IsMDDeviceOperational(device) {
			err = k8sClient.DemoteNotInSyncPartitions(ctx, volumeID, localNodeID, device.Name)
			if err != nil && !errors.Is(err, k8s.ErrNotVolumeOwner) {
				return fmt.Errorf("%w: %w", ErrDemotionFailed, err)
			}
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

// StopStaleMDDevicesForVolume stops every md array of the volume on a node
// that does not own it, before the node claims it: such an md array was
// assembled under an earlier ownership, and the volume may have been written
// elsewhere since. Its staging mount is dropped and no rank is written. While
// any other mount (a pod) uses one, nothing is stopped.
func StopStaleMDDevicesForVolume(ctx context.Context, k8sClient *k8s.Client, localNodeID string, volumeID string, stagingTargetPath string) error {
	mdDeviceUUID := volumeid.GetMDDeviceUUID(volumeID)
	if mdDeviceUUID == "" {
		return ErrGetMDUUIDFailed
	}
	devices, err := devicecache.GetDevices(ctx)
	if err != nil {
		return err
	}
	hasMDDevice := false
	for _, device := range devices {
		if !device.IsMDDevice() || !volumeid.IsMDUUIDMatch(device.MDUUID, mdDeviceUUID) {
			continue
		}
		hasMDDevice = true
		var mountPaths []string
		mountPaths, err = MountPathsForDevice(device.Name)
		if err != nil {
			return err
		}
		for _, mountPath := range mountPaths {
			if filepath.Clean(mountPath) != filepath.Clean(stagingTargetPath) {
				return fmt.Errorf("%w: %s is mounted at %s; if that pod does not go away by itself, delete it", ErrStaleMDDeviceServesPod, device.Name, mountPath)
			}
		}
	}
	// Nothing to stop: the stop's cache drop would only make the caller's
	// next device lookup scan again.
	if !hasMDDevice {
		return nil
	}

	return StopMDDevicesForVolume(ctx, k8sClient, localNodeID, volumeID)
}

// StopUnservedMDDevicesForVolume stops every md array of the volume that
// serves no pod. One that is not operational is unmounted and stopped after
// the owner node wrote its demotion; a node that is not the owner stops it
// without a write. An operational one is stopped when it has no mount, and
// left running when it has one: it may serve a pod.
func StopUnservedMDDevicesForVolume(ctx context.Context, k8sClient *k8s.Client, localNodeID string, volumeID string) error {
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
		// The verdict and the demotion read the one scan the caller holds.
		//nolint:nestif // one branch per verdict
		if mdraid.IsMDDeviceOperational(device) {
			var mountPaths []string
			mountPaths, err = MountPathsForDevice(device.Name)
			if err != nil {
				return err
			}
			if len(mountPaths) > 0 {
				continue
			}
		} else {
			err = k8sClient.DemoteNotInSyncPartitions(ctx, volumeID, localNodeID, device.Name)
			if err != nil && !errors.Is(err, k8s.ErrNotVolumeOwner) {
				return fmt.Errorf("%w: %w", ErrDemotionFailed, err)
			}
			err = UnmountMDDevice(ctx, device.Name)
			if err != nil {
				csilog.LogErrorS(ctx, err, "failed to unmount MD device", "mdDeviceName", device.Name)
				return err
			}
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

//nolint:funlen,gocognit,gocyclo,maintidx // one fail-closed sequence: owner, re-verify, gate, assemble, bump, replacement marks
func AssembleMDDevice(
	ctx context.Context,
	k8sClient *k8s.Client,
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
	mdDeviceUUID := volumeid.GetMDDeviceUUID(volumeID)
	if mdDeviceUUID == "" {
		return "", ErrGetMDUUIDFailed
	}

	volumeCR, err := k8sClient.GetVolume(ctx, volumeID)
	if err != nil {
		return "", err
	}
	if volumeCR.Status.NodeName != localNodeID {
		return "", fmt.Errorf("%w: owner is %q, this node is %q", k8s.ErrNotVolumeOwner, volumeCR.Status.NodeName, localNodeID)
	}
	formatted := !volumeCR.Spec.FormattedAt.IsZero()

	devices, err := devicecache.GetDevices(ctx)
	if err != nil {
		return "", err
	}
	for _, device := range devices {
		if !device.IsMDDevice() || !volumeid.IsMDUUIDMatch(device.MDUUID, mdDeviceUUID) || !mdraid.IsMDDeviceOperational(device) {
			continue
		}
		mountPath, mountErr := IsMountedDevice(device.Name)
		if mountErr != nil {
			return "", mountErr
		}
		if mountPath == "" {
			continue // nobody serves from it: stopped below and re-judged by the gate
		}
		csilog.LogInfoS(ctx, "mounted MD device already serving the volume; returning it unchanged", "mdDeviceName", device.Name, "mountPath", mountPath)
		if formatted {
			err = k8sClient.BumpObservedGenerations(ctx, volumeID, localNodeID, device.Name, true)
			if err != nil {
				csilog.LogErrorS(ctx, err, "generation bump failed; leaving the possibly mounted array running", "mdDeviceName", device.Name)

				return "", err
			}
		}

		return device.Name, nil
	}
	// `mdadm --assemble` to a fresh /dev/{md,ms}N fails with "Found some drive
	// for an array that is already active" while a dead array claims a member.
	err = StopMDDevicesForVolume(ctx, k8sClient, localNodeID, volumeID)
	if err != nil {
		return "", err
	}

	eligible := slices.Concat(localPartitions, nonEmptyPartitions)
	// The stopped md array may have started a rebuild after the caller's scan
	// memoized the superblocks: the gate and the loop judge a fresh reading.
	for idx := range eligible {
		_, _ = eligible[idx].RereadMDSuperblock(ctx) // a failed read is read again and judged below
	}
	if formatted {
		eligible, err = evaluateFreshnessGate(ctx, volumeCR, eligible)
		if err != nil {
			return "", err
		}
	}

	assembled := make([]blkid.DeviceInfo, 0, len(eligible))
	superblocks := make([]blkid.MDSuperblock, 0, len(eligible))
	for idx := range eligible {
		partition := &eligible[idx] // by pointer: the gate memoized its reading on the element
		if partition.MDUUID != "" && !volumeid.IsMDUUIDMatch(partition.MDUUID, mdDeviceUUID) {
			csilog.LogErrorS(ctx, nil, "MDUUID mismatch, skipping partition", "partitionMDUUID", partition.MDUUID, "mdDeviceUUID", mdDeviceUUID)
			continue
		}
		superblock, examineErr := partition.ExamineMDSuperblock(ctx)
		if examineErr != nil {
			return "", fmt.Errorf("%w: %w", ErrExamineMDSuperblockFailed, examineErr)
		}
		if superblock.Events == blkid.EventsUnknown {
			csilog.LogWarningS(ctx, "member has no readable events counter; not assembling from it", "partition", nvmeof.NicePartitionName(*partition, localNodeID))
		}
		// A spare-role member holds no data; assembled, the kernel would seat it column-blind.
		if superblock.Events <= 0 || superblock.GetSuperblockSlot() < 0 {
			continue
		}
		if superblock.IsIncompleteReplacement() {
			csilog.LogWarningS(ctx, "skipping assembly of incomplete replacement partition; the kernel would resume the relocation",
				"partition", nvmeof.NicePartitionName(*partition, localNodeID))

			continue
		}
		// A partition md was still rebuilding is no copy, yet a raid10 resync
		// takes it as the source in the lower slot and overwrites the complete
		// one. The add after the assembly wipes or re-adds it.
		if superblock.RecoveryOffset {
			csilog.LogWarningS(ctx, "skipping assembly of a partition whose rebuild did not finish; it returns through the add",
				"partition", nvmeof.NicePartitionName(*partition, localNodeID), "events", superblock.Events)

			continue
		}
		// md with a bad-block log fails single blocks of a member and keeps it
		// in sync; the driver's members carry none.
		if superblock.BadBlockLog {
			return "", fmt.Errorf("%w: %s", ErrBadBlockLog, nvmeof.NicePartitionName(*partition, localNodeID))
		}
		assembled = append(assembled, *partition)
		superblocks = append(superblocks, superblock)
	}
	if len(assembled) == 0 {
		return "", fmt.Errorf("%w: no partitions to assemble", volumeid.ErrInvalidVolumeID)
	}
	// md does not start a raid10 whose columns stopped two or more events apart,
	// though the last partition of the older column holds all its writes. Such a
	// start gets --force, from partitions proven to hold them, or stays refused.
	force, notForced := false, "the volume is not a formatted raid10"
	if formatted && volumeCR.Spec.StripeWidth > 1 {
		assembled, force, notForced = assemblyPartitions(ctx, volumeCR, assembled, superblocks)
	}
	allPartitionPaths := make([]string, 0, len(assembled))
	allPartitionUUIDs := make([]string, 0, len(assembled))
	for idx := range assembled {
		allPartitionPaths = append(allPartitionPaths, filepath.Join("/dev", assembled[idx].Name))
		allPartitionUUIDs = append(allPartitionUUIDs, nvmeof.NicePartitionName(assembled[idx], localNodeID))
	}
	if force {
		csilog.LogWarningS(ctx, "a column stopped two or more events before the newest superblock; starting the md array with --force", "partitions", allPartitionUUIDs)
	}
	// Hold mdNameMutex across allocate+assemble for the same reason as
	// CreateMDDevice: the allocated name is not reserved until mdadm registers
	// the array in /sys/block.
	mdNameMutex.Lock()
	mdDeviceName := mdraid.CalculateNextDeviceName(chosenSubsystem)
	err = mdraid.Assemble(ctx, mdDeviceName, allPartitionPaths, force)
	mdNameMutex.Unlock()
	if err != nil {
		if !force {
			csilog.LogWarningS(ctx, "the md array did not start, and --force was not tried", "partitions", allPartitionUUIDs, "reason", notForced)
		}

		return "", err
	}
	csilog.LogInfoS(ctx, "assembled MD device", "partitions", allPartitionUUIDs, "forced", force)

	err = k8sClient.BumpObservedGenerations(ctx, volumeID, localNodeID, mdDeviceName, true)
	if err != nil {
		csilog.LogErrorS(ctx, err, "generation bump failed; stopping the freshly assembled array", "mdDeviceName", mdDeviceName)
		stopErr := mdraid.Stop(ctx, mdDeviceName)
		if stopErr != nil {
			csilog.LogErrorS(ctx, stopErr, "failed to stop MD device after the bump failure", "mdDeviceName", mdDeviceName)
		}

		return "", fmt.Errorf("assembly recorded no freshness bump: %w", err)
	}

	// The bump marks Missing every mounted partition the md array does not hold, but not
	// one marked for replacement: mark it here, before a fresh partition can be seated
	// into its slot and vouch for it at a later start.
	latest, err := k8sClient.GetVolume(ctx, volumeID)
	var mdDevice blkid.DeviceInfo
	var deviceByName map[string]blkid.DeviceInfo
	for index := 0; err == nil && index < len(latest.Status.Partitions); index++ {
		entry := latest.Status.Partitions[index]
		if entry.State != k8s.StateWantReplacement && entry.State != k8s.StateReplacing {
			continue
		}
		if deviceByName == nil {
			devicecache.Invalidate(ctx)
			devices, err = devicecache.GetDevices(ctx)
			if err != nil {
				break
			}
			mdIndex := slices.IndexFunc(devices, func(device blkid.DeviceInfo) bool { return device.Name == mdDeviceName })
			if mdIndex < 0 {
				err = fmt.Errorf("%w: %s is not in the device scan", ErrMDDeviceNotFound, mdDeviceName)

				break
			}
			mdDevice = devices[mdIndex]
			deviceByName = make(map[string]blkid.DeviceInfo, len(devices))
			for _, device := range devices {
				deviceByName[device.Name] = device
			}
		}
		member, _ := findMDMemberForEntry(latest, mdDevice, deviceByName, entry)
		if member != nil {
			continue
		}
		unidentified := unidentifiedMDMembers(mdDevice.MDMembers, deviceByName)
		if entry.NodeID == localNodeID && len(unidentified) > 0 {
			csilog.LogWarningS(ctx, "keeping the replacement mark: a local member's identity is unreadable, it may be this partition",
				"partition", nvmeof.NiceMeshstorPartitionName(entry), "unidentifiedMembers", unidentified)

			continue
		}
		csilog.LogWarningS(ctx, "the md array started without a partition marked for replacement; marking it Missing",
			"partition", nvmeof.NiceMeshstorPartitionName(entry), "state", entry.State)
		err = k8sClient.RequestVolumePartitionStateUpdate(ctx, latest, entry.PartitionUUID, k8s.StateMissing)
	}
	if err != nil {
		csilog.LogErrorS(ctx, err, "could not mark a partition marked for replacement Missing; stopping the freshly assembled array", "mdDeviceName", mdDeviceName)
		stopErr := mdraid.Stop(ctx, mdDeviceName)
		if stopErr != nil {
			csilog.LogErrorS(ctx, stopErr, "failed to stop MD device after the mark failure", "mdDeviceName", mdDeviceName)
		}

		return "", fmt.Errorf("assembly could not mark a partition marked for replacement Missing: %w", err)
	}

	return mdDeviceName, nil
}
