// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"time"

	"github.com/samber/lo"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/apimachinery/pkg/types"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/mdraid"
	"github.com/meshstor/meshstor-csi/internal/nodeinfo"
	"github.com/meshstor/meshstor-csi/internal/nvmeof"
	"github.com/meshstor/meshstor-csi/internal/volumeid"
	"github.com/meshstor/meshstor-csi/internal/volumelock"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/pkg/csilog"
)

// FindFaultyOrSlowestPartition picks the member of the allowed mirror columns
// to replace or remove. spareName names the fresh copy a `--replace` seats in
// the member's slot; the fail+remove path names none. Priority order:
//  1. Faulty kernel member (any node).
//  2. With a spare named: the member of a node holding two members of its
//     column or lacking a column (partialNodeMember), so a move ends with a
//     whole copy on every node.
//  3. Member, local or remote, whose CR partition is in StateWantReplacement
//     (the reconciler's mark: a doomed copy's survivor, or an owner member
//     whose identity no longer reads). Deterministic tiebreak: NodeID asc,
//     PartitionUUID asc.
//  4. Remote partition on a preferred-drain-source node (cordoned or
//     unhealthy).
//  5. Remote partition whose controller does not answer; else the one
//     placement ranks last: TCP before RDMA, then the slowest network path.
//     None while a node to choose from is not measured yet.
//
// With a spare named, only a member holding a slot in an allowed column is
// ranked, since the spare takes that slot: an idle spare, a member md has
// unseated and one whose scan row names another column are never picked, and
// mdadm refuses a member without a slot as "not active". A spare or member
// that cannot be placed on a node is an error, so the caller tries again
// later. Without a spare a member is placed by MirrorColumn, so fail+remove
// still removes an unseated faulty member.
//
//nolint:funlen,gocognit,gocyclo // five-tier candidate selection; each tier adds a per-column guard
func FindFaultyOrSlowestPartition(
	ctx context.Context,
	localNodeID string,
	mdDevice blkid.DeviceInfo,
	nodes map[string]nodeinfo.NodeInfo,
	volumeCR *meshstorv1.MeshStorVolume,
	spareName string,
	allowedYY map[int]bool,
) (*blkid.DeviceInfo, error) {
	devices, err := devicecache.GetDevices(ctx)
	if err != nil {
		return nil, err
	}

	var partialNode *blkid.DeviceInfo
	if spareName != "" {
		if mdDevice.MDCopies == 0 {
			return nil, ErrGeometryUnreadable
		}
		deviceByName := make(map[string]blkid.DeviceInfo, len(devices))
		for _, device := range devices {
			deviceByName[device.Name] = device
		}
		spare, found := deviceByName[spareName]
		if !found {
			return nil, fmt.Errorf("%w: spare %s is missing from the device scan", ErrMemberUnplaceable, spareName)
		}
		partialNode, err = partialNodeMember(mdDevice, deviceByName, localNodeID, memberOwnerNode(spare, localNodeID), allowedYY)
		if err != nil {
			return nil, err
		}
		positioned := make([]blkid.DeviceInfo, 0, len(devices))
		for _, device := range devices {
			slot, held := mdDevice.MDMemberSlots[device.Name]
			if held && allowedYY[slot/mdDevice.MDCopies+1] {
				positioned = append(positioned, device)
			}
		}
		devices = positioned
	}

	// Priority 1: faulty kernel member wins outright.
	for _, device := range devices {
		if spareName != "" && spareName == device.Name {
			continue
		}
		if !slices.Contains(device.Holders, mdDevice.Name) {
			continue
		}
		yy, _, yyOK := volumeid.MirrorColumn(device)
		if !yyOK || !allowedYY[yy] {
			continue
		}
		if mdraid.IsMemberFaulty(device.MDState) {
			d := device

			return &d, nil
		}
	}

	// Priority 2: the member of a node that doubles a column or lacks one.
	if partialNode != nil {
		return partialNode, nil
	}

	// Priority 3: WantReplacement pre-pass — pair MD members with their CR
	// entries (entryForMember); local and remote members alike.
	wantCandidate := findWantReplacementCandidate(devices, mdDevice, volumeCR, allowedYY)
	if wantCandidate != nil {
		return wantCandidate, nil
	}

	// Priority 4: drain-source partitions
	for _, device := range devices {
		if spareName != "" && spareName == device.Name {
			continue
		}

		if !slices.Contains(device.Holders, mdDevice.Name) {
			continue
		}

		// Only consider remote NVMe-oF partitions
		if !volumeid.IsMeshstorRemotePartition(device) {
			continue
		}
		yy, _, yyOK := volumeid.MirrorColumn(device)
		if !yyOK || !allowedYY[yy] {
			continue
		}

		sourceNodeID := nvmeof.ParseRemoteNodeIDFromNQN(device.NVMEoFQualifiedName)
		if node, found := nodes[sourceNodeID]; found && node.PreferredDrainSource() {
			d := device

			return &d, nil
		}
	}

	// Priority 5: slowest network path. The time of one command is mostly
	// process start, so it only shows that the controller answers.
	var slowestPartition *blkid.DeviceInfo
	var slowestNode nodeinfo.NodeInfo
	candidateNodeIDs := make(map[string]bool)
	unmeasuredNodeID := ""
	for _, device := range devices {
		if spareName != "" && spareName == device.Name {
			continue
		}

		if !slices.Contains(device.Holders, mdDevice.Name) {
			continue
		}

		// Only consider remote NVMe-oF partitions
		if !volumeid.IsMeshstorRemotePartition(device) {
			continue
		}
		yy, _, yyOK := volumeid.MirrorColumn(device)
		if !yyOK || !allowedYY[yy] {
			continue
		}

		_, err := nvmeof.MeasureControllerLatency(ctx, device.Name)
		if err != nil {
			csilog.LogErrorS(ctx, err, "failed to measure latency, treating as slowest", "partition", nvmeof.NicePartitionName(device, localNodeID))
			d := device

			return &d, nil
		}

		nodeID := nvmeof.ParseRemoteNodeIDFromNQN(device.NVMEoFQualifiedName)
		node := nodes[nodeID]
		candidateNodeIDs[nodeID] = true
		if node.NetworkLatency == 0 && node.CanHostNewPartitions() {
			unmeasuredNodeID = nodeID
		}
		if node.NetworkLatency <= 0 { // unknown, or its connects fail
			node.NetworkLatency = math.MaxInt64
		}
		isSlower := node.NetworkLatency > slowestNode.NetworkLatency
		if node.IsRDMAReachable != slowestNode.IsRDMAReachable {
			isSlower = slowestNode.IsRDMAReachable
		}
		if slowestPartition == nil || isSlower {
			d := device
			slowestPartition, slowestNode = &d, node
		}
	}

	// A reachable node is measured within one or two reconcile passes, also when its
	// connects fail, so this wait ends. The volume keeps all its partitions meanwhile.
	if unmeasuredNodeID != "" && len(candidateNodeIDs) > 1 {
		csilog.LogInfoS(ctx, "not choosing the slowest partition yet: a node's network latency is not known", "node", unmeasuredNodeID)

		return nil, nil //nolint:nilnil // no candidate this pass
	}

	return slowestPartition, nil
}

// partialNodeMember returns the member of an allowed mirror column whose node
// holds another member of that column or lacks a column, spareNode aside: a
// doubled column first, its member whose UUID names another column or does
// not read first of the pair, then lowest node, then lowest name; nil when
// every such node holds one member of each column or the array has a single
// column. Full copy per node and mirror anti-affinity: evicting it first means
// a move ends with a whole copy on every node instead of half a copy on two,
// or a column on one node. A member's column is its slot's. Every live
// positioned member must be placed on a node, so one missing from deviceByName
// or without a node is an error.
func partialNodeMember(mdDevice blkid.DeviceInfo, deviceByName map[string]blkid.DeviceInfo, localNodeID string, spareNode string, allowedYY map[int]bool) (*blkid.DeviceInfo, error) {
	stripeWidth := mdDevice.MDRaidDisks / mdDevice.MDCopies
	if stripeWidth < 2 { //nolint:mnd // a single column has no partial copy
		return nil, nil //nolint:nilnil // no partial copy to evict
	}
	columnMembers := make(map[string]map[int]int) // node → column → members
	memberNode := make(map[string]string)
	for memberName, slot := range mdDevice.MDMemberSlots {
		if mdraid.IsMemberFaulty(mdDevice.MDMembers[memberName]) {
			continue
		}
		member, found := deviceByName[memberName]
		if !found {
			return nil, fmt.Errorf("%w: %s is missing from the device scan", ErrMemberUnplaceable, memberName)
		}
		node := memberOwnerNode(member, localNodeID)
		if node == "" {
			return nil, fmt.Errorf("%w: %s has no node", ErrMemberUnplaceable, nvmeof.NicePartitionName(member, localNodeID))
		}
		if columnMembers[node] == nil {
			columnMembers[node] = make(map[int]int)
		}
		columnMembers[node][slot/mdDevice.MDCopies+1]++
		memberNode[memberName] = node
	}
	// Rank 0: a doubled column's member whose UUID names another column or
	// does not read; 1: any other doubled member; 2: a node lacking a column.
	var best *blkid.DeviceInfo
	bestRank := 0
	for _, memberName := range slices.Sorted(maps.Keys(memberNode)) {
		node := memberNode[memberName]
		column := mdDevice.MDMemberSlots[memberName]/mdDevice.MDCopies + 1
		doubled := columnMembers[node][column] > 1
		if !allowedYY[column] || node == spareNode || (!doubled && len(columnMembers[node]) >= stripeWidth) {
			continue
		}
		member := deviceByName[memberName]
		rank := 2
		if doubled {
			rank = 1
			nameColumn, decoded := volumeid.PartitionUUIDSeq(member.PartitionUUID)
			if !decoded || nameColumn != column {
				rank = 0
			}
		}
		if best == nil || rank < bestRank || (rank == bestRank && node < memberNode[best.Name]) {
			best, bestRank = &member, rank
		}
	}

	return best, nil
}

// findWantReplacementCandidate returns the kernel member whose CR entry is in
// StateWantReplacement, or nil if none. Both local and remote members are
// eligible: a doomed-local copy is relocated onto a fresh remote copy by
// marking its survivor WantReplacement, so this pre-pass must be able to
// select that local member (the latency and drain tiers remain remote-only).
// A member is paired with its entry by entryForMember against
// the array in the same scan, so a local member whose identity is unreadable
// this tick is still found through its entry's recorded slot. Tiebreak:
// NodeID asc, then PartitionUUID asc.
func findWantReplacementCandidate(
	devices []blkid.DeviceInfo,
	mdDevice blkid.DeviceInfo,
	volumeCR *meshstorv1.MeshStorVolume,
	allowedYY map[int]bool,
) *blkid.DeviceInfo {
	if volumeCR == nil {
		return nil
	}

	deviceByName := make(map[string]blkid.DeviceInfo, len(devices))
	for _, device := range devices {
		deviceByName[device.Name] = device
	}
	var best *blkid.DeviceInfo
	var bestPartition meshstorv1.MeshStorVolumePartition
	for _, device := range devices {
		if !slices.Contains(device.Holders, mdDevice.Name) {
			continue
		}
		want, ok := entryForMember(volumeCR, mdDevice, deviceByName, device)
		if !ok || want.State != k8s.StateWantReplacement {
			continue
		}
		yy, _, yyOK := volumeid.MirrorColumn(device)
		if !yyOK || !allowedYY[yy] {
			continue
		}

		if best == nil || isBetterWantCandidate(want, bestPartition) {
			d := device
			best = &d
			bestPartition = want
		}
	}

	return best
}

// isBetterWantCandidate orders WantReplacement candidates: lower NodeID
// wins, then lower PartitionUUID. Pure ordering function — no kernel state
// involved.
func isBetterWantCandidate(candidate, current meshstorv1.MeshStorVolumePartition) bool {
	if candidate.NodeID != current.NodeID {
		return candidate.NodeID < current.NodeID
	}

	return candidate.PartitionUUID < current.PartitionUUID
}

// StopMDDevices walks the local node's MD devices and runs ProcessMDDevice
// against each one that may be MeshStor's: a running array whose UUID is the
// meshstor signature, and an inactive array unless every UUID read from it is
// foreign. The volume index is built from ALL meshstor volumes (not just the
// per-node label-filtered set) so ProcessMDDevice can locate the volume name
// -- and thus the volumeLock key -- even for an in-flight assembly that has not yet
// reached RequestVolumePartitions / UpdateVolumeNodeLabels. Filtering by
// the per-node label is unsafe here: csi_node.go's NodeStageVolume calls
// AssembleMDDevice (which materialises /dev/{md,ms}N with our MDUUID) several
// hundred milliseconds before it calls RequestVolumePartitions (which
// writes the per-node label). A Probe firing in that window would
// otherwise see crAssociated=false, skip the volumeLock acquisition, and
// race-stop the freshly-assembled MD out from under NodeStageVolume.
func StopMDDevices(ctx context.Context, nodeID string, k8sClient *k8s.Client, volumeLock *volumelock.Map) error {
	allVolumeCRs, err := k8sClient.ListVolumes(ctx)
	if err != nil {
		return err
	}
	mdVolumeCR := make(map[string]meshstorv1.MeshStorVolume, len(allVolumeCRs))
	for _, vCR := range allVolumeCRs {
		mdVolumeCR[volumeid.GetMDDeviceUUID(vCR.GetName())] = vCR
	}

	devices, err := devicecache.GetDevices(ctx)
	if err != nil {
		return err
	}
	deviceByName := make(map[string]blkid.DeviceInfo, len(devices))
	for _, device := range devices {
		deviceByName[device.Name] = device
	}

	for _, device := range devices {
		if !device.IsMDDevice() {
			continue
		}
		if device.MDState != "inactive" && !volumeid.IsMeshstorMDUUID(device.MDUUID) {
			continue
		}
		// An inactive array is another program's (an imsm container, or a
		// foreign array inside its create or assembly) when a UUID read
		// from it is readable and none is MeshStor's. Its own UUID often
		// reads empty: the kernel fills it in only when the array starts,
		// and the fallback, mdadm's map file, belongs to this container and
		// lists only arrays its own mdadm handled. The members' superblock
		// UUIDs come from the media. An array with no readable UUID (a
		// MeshStor create before its superblocks are written) goes on.
		memberUUIDs := lo.MapToSlice(device.MDMembers, func(memberName string, _ string) string { return deviceByName[memberName].MDUUID })
		readUUIDs := lo.Compact(append(memberUUIDs, device.MDUUID))
		if device.MDState == "inactive" && len(readUUIDs) > 0 && !lo.SomeBy(readUUIDs, volumeid.IsMeshstorMDUUID) {
			continue
		}
		ProcessMDDevice(ctx, k8sClient, volumeLock, nodeID, device, mdVolumeCR, deviceByName)
	}

	return nil
}

// ProcessMDDevice handles a single MD device: removes faulty members, stops
// or evicts pods as needed. Extracted from the loop in StopMDDevices so that
// defer correctly scopes the volume lock to one device iteration.
//
//nolint:funlen,gocognit,gocyclo,maintidx // it is just long, not complex
func ProcessMDDevice(
	ctx context.Context,
	k8sClient *k8s.Client,
	volumeLock *volumelock.Map,
	nodeID string,
	device blkid.DeviceInfo,
	mdVolumeCR map[string]meshstorv1.MeshStorVolume,
	deviceByName map[string]blkid.DeviceInfo,
) {
	mountPath, err := IsMountedDevice(device.Name)
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to check if MD device is mounted", "mdDeviceName", device.Name)
		return
	}

	// Always take the volume lock when we know the volume name, even when
	// the volume is not staged on this node. This serialises Probe-driven
	// cleanup with NodeStageVolume on the same node: if NodeStageVolume
	// just called AssembleMDDevice and is mid-flight (e.g., creating
	// local partitions before RequestVolumePartitions writes the per-node
	// label), the lock is held and we must skip. mdVolumeCR is now
	// indexed over ALL meshstor volumes, so volumeFound is true even
	// before the per-node label is written.
	//
	// crAssociated keeps its original semantic of "the CR says this
	// volume is staged on the local node" -- it gates the keep-MD-running
	// decision below. For volumes we know about but that aren't ours we
	// still take the lock (to avoid racing a foreign-node migration that
	// happens to have just imported partitions here), but the cleanup
	// path proceeds with crAssociated=false.
	volumeCR, volumeFound := mdVolumeCR[device.MDUUID]
	if !volumeFound {
		// A fresh `mdadm --create` array is transiently MDState=inactive with an
		// unreadable MD UUID (sysfs uuid not yet populated), so the lookup above
		// misses and the volume-lock guard below would be skipped -- letting this
		// Probe tear down an array NodeStageVolume is actively creating. Resolve
		// the volume from a member's superblock UUID instead (blkid reads it from
		// the member directly, so it is present even when the array's own UUID is
		// not), so the lock guard runs and we skip the in-flight create. Member
		// names come from MDMembers (the .../md/dev-* dirs), which the kernel
		// creates atomically with a successful rdev bind.
		for memberName := range device.MDMembers {
			member, ok := deviceByName[memberName]
			if !ok || member.MDUUID == "" {
				continue
			}
			volumeCR, volumeFound = mdVolumeCR[member.MDUUID]
			if volumeFound {
				break
			}
		}
	}
	if volumeFound {
		ctx = csilog.ContextEnrichPVC(ctx, volumeCR.Name)
		err = volumeLock.Lock(volumeCR.Name)
		if err != nil {
			return
		}
		defer volumeLock.Unlock(volumeCR.Name)
	}
	crAssociated := volumeFound && volumeCR.Status.NodeName == nodeID

	// IsMDDeviceOperational requires an in_sync member, so a spare-only or
	// all-faulty array (e.g. {spare, missing} after a partial NVMe-oF
	// reconnect) returns false here and falls through to the evict + stop
	// + reassemble path. Skipping the --remove loop in that state is also
	// intentional: mdadm refuses to drop the last "in_sync" slot even after
	// its backing device disappears, so issuing --remove is a slow no-op.
	operational := mdraid.IsMDDeviceOperational(device)

	// md shows broken only in place of clean, and can leave an idle md array in
	// active: a degraded one may hide a break. Asked before the removal, not only
	// when nothing is to be removed: a member that waits for its replacement can
	// stay on that list for long.
	if crAssociated && operational && device.MDState == mdraid.MDArrayStateActive && mdraid.MDStatFromDevice(device, 0).DisksDown > 0 {
		operational = blkid.SettleMDDeviceState(ctx, device.Name) != mdraid.MDArrayStateBroken
	}

	// Faulty members are removed. An idle hot spare is removed too, but
	// only while no sync is in progress: every fresh add is pinned (a full
	// column is joined only by --replace --with) except a single-copy
	// expansion's, made under the volume lock this pass also takes, which
	// md seats in the column's empty second slot. An idle spare outside a
	// sync is therefore a crash leftover, a stale assembly or a single-copy
	// expansion spare added while that slot was taken (the retry adds it
	// again), and holds no data a column needs. During a recovery or resync it
	// may be the queued re-add about to be slotted, and while the array is
	// frozen (IsDeviceSyncInProgress is true for it) it may sit inside a
	// concurrent pin's window, so it is left alone. A live replacement
	// carries the replacement flag and is never collapsed to idle-spare.
	membersToRemove := lo.PickBy(device.MDMembers, func(_ string, memberState string) bool {
		return mdraid.IsMemberFaulty(memberState) ||
			(memberState == mdraid.MemberStateIdleSpare && !mdraid.IsDeviceSyncInProgress(device))
	})

	// The owner's md array that the pass's scan shows alive, with nothing to
	// remove, is left as it is, without the scan below.
	if crAssociated && len(membersToRemove) == 0 && operational {
		return
	}

	// The pass's scan is older than the volume lock taken above: a stage or an
	// unstage may have stopped or assembled the md array since. The verdict is
	// taken from a new scan, which the rank and demotion writes below read too.
	devicecache.Invalidate(ctx)
	freshByName, err := deviceInfoByName(ctx)
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to read the MD device again", "mdDeviceName", device.Name)
		return
	}
	// The name may belong to another md array by now: a stopped md array's
	// name is free at once, and the next one assembled on the node takes it.
	if freshByName[device.Name].MDUUID != device.MDUUID {
		return
	}
	operational = mdraid.IsMDDeviceOperational(freshByName[device.Name])
	// Only the owner repairs its md array. After a takeover the block devices of
	// the new owner's partitions are gone here; while the volume is idle md
	// refuses each removal for about nine seconds, and the pass has thirty.
	//nolint:nestif // it is readable code
	if operational && crAssociated {
		// Build a set of partition UUIDs in ReplacedPartitionStates so we can
		// skip members that the reconciler's RemoveFaultyMembers should handle
		// (it also transitions the CR state to StateDeleting). A member whose
		// identity is unreadable is named through its entry (entryUUIDForMember).
		replacedPartitionUUIDs := getReplacedPartitionUUIDs(volumeCR, crAssociated)
		// The owner ranks the survivors above a faulty member before removing it,
		// so a second fault cannot leave the CR ranking both equally. A failed
		// rank write keeps the member, so the next pass retries.
		rankPending := true
		var rankErr error
		// md keeps a member whose block device is gone in_sync until I/O to it
		// fails, and refuses its removal, so the owner tells md.
		detachedPending := true
		for memberName, memberState := range membersToRemove {
			partition, _ := volumeid.FindPartitionByDeviceName(ctx, memberName)
			if partition != nil && replacedPartitionUUIDs[entryUUIDForMember(&volumeCR, device, deviceByName, *partition)] {
				continue
			}
			niceName := memberName
			if partition != nil {
				niceName = nvmeof.NicePartitionName(*partition, nodeID)
			}
			if rankPending && mdraid.IsMemberFaulty(memberState) {
				rankErr = k8sClient.BumpObservedGenerations(ctx, volumeCR.Name, nodeID, device.Name, true)
				rankPending = false
			}
			if rankErr != nil && mdraid.IsMemberFaulty(memberState) {
				csilog.LogWarningS(ctx, "deferring the faulty member's removal: generation bump failed",
					"mdDeviceName", device.Name, "member", niceName, "error", rankErr.Error())

				continue
			}
			// One call covers every member: mdadm probes each itself, fails only
			// those whose device no longer opens, and refuses a column's last one.
			if detachedPending && memberState == mdraid.MemberStateMissing {
				detachedPending = false
				err = mdraid.FailDetachedMembers(ctx, device.Name)
				if err != nil {
					csilog.LogWarningS(ctx, "mdadm --fail detached failed before removing a missing MD device member",
						"mdDeviceName", device.Name, "member", niceName, "error", err.Error())
				} else {
					csilog.LogInfoS(ctx, "ran mdadm --fail detached before removing a missing MD device member", "mdDeviceName", device.Name, "member", niceName)
				}
			}
			err = mdraid.RemoveMember(ctx, device.Name, memberName)
			if err != nil {
				csilog.LogErrorS(ctx, err, "failed to remove faulty MD device member", "mdDeviceName", device.Name, "member", niceName)
			} else {
				csilog.LogInfoS(ctx, "removed faulty MD device member", "mdDeviceName", device.Name, "member", niceName)
			}
		}
	}

	// stop MD device only if any of the following conditions is true:
	// - MD device is not operational (broken, all-faulty or spare-only stuck state)
	// - Volume CR is not associated with this node anymore
	if operational && crAssociated {
		return
	}

	// The owner records md's failure record in the CR before the stop destroys
	// it. A failed write keeps the md array so the next pass retries.
	if crAssociated {
		demoteErr := k8sClient.DemoteNotInSyncPartitions(ctx, volumeCR.Name, nodeID, device.Name)
		if demoteErr != nil {
			csilog.LogWarningS(ctx, "keeping the md array: lowering its failed partitions failed",
				"mdDeviceName", device.Name, "error", demoteErr.Error())

			return
		}
	}

	// Per-pod bind-mounts are the real "consumers" of the volume after the
	// stage/publish split. Pre-split the MD's mountPath was the per-pod
	// target_path (a single mount per pod), so mountPath != "" was a
	// reliable proxy for "a pod is using this MD". Post-split the MD is
	// always mounted at staging_target_path while staged, so mountPath != ""
	// no longer distinguishes "pod attached" from "staged but pod-less" —
	// it conflates the two.
	//
	// Walk per-pod paths via PodMountPaths (which filters MountPathsForDevice
	// to entries containing /pods/<UID>/) to detect actual consumers. When
	// pods are attached we evict and let kubelet's NodeUnpublish remove
	// their bind-mounts; when none remain we tear down the staging mount
	// and stop the MD so the next NodePublish (post-eviction) is forced to
	// re-stage from the freshly-reconnected partitions instead of inheriting
	// a dead MD.
	podPaths, podPathsErr := PodMountPaths(device.Name)
	if podPathsErr != nil {
		csilog.LogErrorS(ctx, podPathsErr, "failed to enumerate per-pod mount paths", "mdDeviceName", device.Name)
		return
	}
	if len(podPaths) > 0 {
		evictPodsForDevice(ctx, k8sClient, device.Name, volumeCR.Name, nodeID, !operational)

		return
	}

	if mountPath != "" {
		err = UnmountMDDevice(ctx, device.Name)
		if err != nil {
			csilog.LogErrorS(ctx, err, "failed to unmount MD device staging path", "mdDeviceName", device.Name)
			return
		}
	}

	err = mdraid.Stop(ctx, device.Name)
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to stop MD device", "mdDeviceName", device.Name)
	} else {
		csilog.LogInfoS(ctx, "stopped MD device", "mdDeviceName", device.Name, "mdUUID", device.MDUUID)
	}
}

func ReassembleMDDevice(ctx context.Context, k8sClient *k8s.Client, nodeID string, volumeID string, authenticationSecret types.NamespacedName, connectionTimeout time.Duration) (string, error) {
	// Step 1: read the authentication keys
	// Fail closed before the stop below: a Secret that is malformed,
	// denied or mid-rotation fails on its own with the API server
	// reachable, and stopping the array only to refuse the reconnect
	// afterwards would leave it down until the keys return.
	_, err := k8sClient.GetNVMeoFAuthenticationKeys(ctx, authenticationSecret)
	if err != nil {
		csilog.LogErrorS(ctx, err, "NVMe-oF authentication keys unavailable")
		return "", status.Errorf(codes.Unavailable, "NVMe-oF authentication keys unavailable: %v", err)
	}

	// Step 2: stop existing MD raid
	// Release any partitions still claimed by an unhealthy MD device with
	// our MDUUID before ConnectRemotePartitions re-inspects holder state.
	// Without this, a partition mid-recovery on the old MD would be
	// silently dropped by the holders filter in ConnectRemotePartitions
	// and the freshly assembled array would come up one member short.
	err = StopMDDevicesForVolume(ctx, k8sClient, nodeID, volumeID)
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to stop existing MD devices")
		return "", status.Errorf(codes.Unavailable, "Failed to stop existing MD devices: %v", err)
	}

	// Step 3: connect remote partitions
	volumeCR, wrappedErr := k8sClient.GetVolume(ctx, volumeID)
	if wrappedErr != nil {
		csilog.LogErrorS(ctx, wrappedErr, "failed to get volume CR")
		return "", wrappedErr
	}

	nodes, err := nodeinfo.ListNodes(ctx, k8sClient, nodeID)
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to get nodes info")
		return "", status.Errorf(codes.Unavailable, "Failed to get nodes info: %v", err)
	}

	localPartitions, err := volumeid.FindPartitionsByVolumeID(ctx, volumeID)
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to find partitions by volume ID")
		return "", status.Errorf(codes.Unavailable, "Failed to find partitions by volume ID: %v", err)
	}

	// As in NodeStageVolume: NodePublishVolume may have claimed the volume from
	// a node that still writes these partitions over NVMe-oF. Done here, not at
	// the claim, so that a repeated call does it too.
	err = UnexportLocalPartitions(ctx, localPartitions, nodeID)
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to unexport local partitions before assembly")
		return "", status.Errorf(codes.Unavailable, "Failed to unexport local partitions before assembly: %v", err)
	}

	// A connected node's namespaces turn into block devices only after nvme
	// connect returns, so one scan can miss a partition holding the last
	// writes: poll as NodeStageVolume does, for connectionTimeout.
	_, nonEmptyPartitions, connectedCR := WaitForPartitionsConnected(ctx, k8sClient, volumeID, nodeID, nodes, authenticationSecret, localPartitions, connectionTimeout)
	if connectedCR == nil {
		csilog.LogErrorS(ctx, nil, "failed to connect remote partitions")
		return "", status.Errorf(codes.Unavailable, "Failed to connect remote partitions")
	}

	// Step 4: assemble MD device
	mdDeviceName, err := AssembleMDDevice(
		ctx,
		k8sClient,
		nodeID,
		volumeID,
		k8s.EffectiveSubsystem(volumeCR),
		k8s.EffectiveBitmap(volumeCR),
		WithoutCreating(localPartitions),
		nonEmptyPartitions,
	)
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to assemble MD device")
		return "", err // the choke point's verdicts stay errors.Is-able for the caller
	}

	return mdDeviceName, nil
}

// getReplacedPartitionUUIDs returns the set of partition UUIDs in
// ReplacedPartitionStates for the given volume CR. These partitions are being
// phased out and should not be removed from MD by the Probe — the reconciler
// handles their removal and CR state transition.
//
//nolint:revive // yes, crAssociated is a control flag
func getReplacedPartitionUUIDs(volumeCR meshstorv1.MeshStorVolume, crAssociated bool) map[string]bool {
	if !crAssociated {
		return nil
	}
	result := make(map[string]bool)
	for _, partition := range volumeCR.Status.Partitions {
		if slices.Contains(k8s.ReplacedPartitionStates, partition.State) {
			result[partition.PartitionUUID] = true
		}
	}

	return result
}

// PodMountPaths returns the paths where /dev/<mdDeviceName> is bind-mounted at
// per-pod CSI publish targets — i.e., paths that k8s.GetPodUIDFromTargetPath
// can resolve to a pod UID. Excludes the original (e.g., staging-target-path)
// mount, whose path does not carry a pod UID.
//
// ProcessMDDevice evicts these pods and CheckNoOtherPodStays looks for one that
// stays: both find the pod by the /pods/<UID>/ segment each entry carries.
func PodMountPaths(mdDeviceName string) ([]string, error) {
	paths, err := MountPathsForDevice(mdDeviceName)
	if err != nil {
		return nil, err
	}
	var podPaths []string
	for _, path := range paths {
		_, podErr := k8s.GetPodUIDFromTargetPath(path)
		if podErr != nil {
			continue
		}
		podPaths = append(podPaths, path)
	}

	return podPaths, nil
}

// evictPodsForDevice asks Kubernetes to evict every pod that has the given MD
// device bind-mounted at its CSI publish target, and to delete a pod whose
// eviction fails, with mdBroken or once another node took the volume over. After
// the NodeStage/Publish split, the MD device is mounted at the
// staging-target-path and consumer pods have a bind-mount of that staging path;
// only the bind-mount paths carry the /pods/<UID>/ segment that
// EvictPodByTargetPath needs.
func evictPodsForDevice(ctx context.Context, k8sClient *k8s.Client, mdDeviceName string, volumeID string, nodeID string, mdBroken bool) {
	podPaths, err := PodMountPaths(mdDeviceName)
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to enumerate per-pod mount paths", "mdDeviceName", mdDeviceName)
		return
	}
	for _, podPath := range podPaths {
		podNameNamespace, evictErr := k8sClient.EvictPodByTargetPath(ctx, podPath, volumeID, nodeID, mdBroken)
		if evictErr != nil {
			csilog.LogErrorS(ctx, evictErr, "failed to evict pod", "pod", podNameNamespace, "mountPath", podPath)
		}
	}
}

// CheckNoOtherPodStays returns ErrMDDeviceServesPod while a pod other than the
// one published at targetPath stays on an md array of the volume, working or
// not. A pod that is gone, is being deleted or has finished does not count.
func CheckNoOtherPodStays(ctx context.Context, k8sClient *k8s.Client, nodeID string, volumeID string, targetPath string) error {
	mdDeviceUUID := volumeid.GetMDDeviceUUID(volumeID)
	if mdDeviceUUID == "" {
		return ErrGetMDUUIDFailed
	}
	devices, err := devicecache.GetDevices(ctx)
	if err != nil {
		return err
	}
	// A target path that names no pod matches none, so every pod counts.
	publishedPodUID, _ := k8s.GetPodUIDFromTargetPath(targetPath)
	for _, device := range devices {
		if !device.IsMDDevice() || !volumeid.IsMDUUIDMatch(device.MDUUID, mdDeviceUUID) {
			continue
		}
		podPaths, pathsErr := PodMountPaths(device.Name)
		if pathsErr != nil {
			return pathsErr
		}
		for _, podPath := range podPaths {
			podUID, uidErr := k8s.GetPodUIDFromTargetPath(podPath)
			if uidErr != nil {
				return uidErr
			}
			if podUID == publishedPodUID {
				continue
			}
			pod, podErr := k8sClient.GetPodByUID(ctx, podUID, nodeID)
			if errors.Is(podErr, k8s.ErrPodNotFoundOnNode) {
				continue
			}
			if podErr != nil {
				return podErr
			}
			if !k8s.IsPodLeaving(pod) {
				return fmt.Errorf("%w: %s/%s", ErrMDDeviceServesPod, pod.Namespace, pod.Name)
			}
		}
	}

	return nil
}
