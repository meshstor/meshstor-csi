// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume

import (
	"context"
	"maps"
	"slices"
	"time"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/mdraid"
	"github.com/meshstor/meshstor-csi/internal/nodeinfo"
	"github.com/meshstor/meshstor-csi/internal/nvmeof"
	"github.com/meshstor/meshstor-csi/internal/volumeid"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/pkg/csilog"
	"github.com/meshstor/meshstor-csi/pkg/goparted"
)

// ProcessPartitionReplacement drives the idempotent partition replacement
// state machine. Each call advances at most one step. Returns nil when no
// action was taken or after a successful step. The caller (Probe) invokes
// this on every health check; repeated calls drive the replacement to
// completion.
//
//nolint:cyclop // the state machine has many branches but each is simple
func ProcessPartitionReplacement(
	ctx context.Context,
	k8sClient *k8s.Client,
	volumeCR *meshstorv1.MeshStorVolume,
	mdDevice blkid.DeviceInfo,
	localNodeID string,
	nodes map[string]nodeinfo.NodeInfo,
) error {
	// Build a UUID lookup for MD members once
	deviceByName := buildMemberUUIDMap(ctx)

	// Check for in-progress replacement
	replacing := findReplacingPartition(volumeCR.Status.Partitions)

	// Recover from missed CR update only when no partition is already in
	// StateReplacing. During an active replacement the kernel state
	// (want_replacement, faulty+excess) would match the recovery conditions
	// and block the completion path by returning early every Probe.
	if replacing == nil {
		recovered, err := recoverMissedCRUpdate(ctx, k8sClient, volumeCR, mdDevice, deviceByName, localNodeID)
		if recovered || err != nil {
			return err
		}
	}
	if replacing != nil {
		// Cancel replacement if the member is healthy and no longer needs
		// removal. This handles ReplicaCount increasing (former excess
		// member is now needed) or a node being un-cordoned after drain.
		cancelled, err := cancelReplacementIfObsolete(ctx, k8sClient, volumeCR, mdDevice, deviceByName, replacing)
		if cancelled || err != nil {
			return err
		}

		if volumeCR.Spec.ReplicaCount == 1 { //nolint:mnd // replicaCount 1 takes the fail+remove path, 2+ take --replace
			return completeFailRemove(ctx, k8sClient, volumeCR, mdDevice, deviceByName, localNodeID, replacing)
		}

		return completeReplaceMember(ctx, k8sClient, volumeCR, mdDevice, deviceByName, localNodeID, replacing)
	}

	// No replacement in progress — during expansion, an expansion pair takes
	// priority (node-paired selection). Only while none exists do the heal
	// starters below run: expansion finishes only once the array holds
	// exactly its members at target, so a heal held back until then would
	// never start. The test is the pair itself, not "expansion did nothing":
	// a pair that waits (rc=1, its new member not yet seen in the column)
	// must hold the heals, or fail+remove could pick the new member.
	if volumeCR.Status.Phase == k8s.PhaseExpanding {
		old, _ := findExpansionReplacementPair(ctx, volumeCR, mdDevice, deviceByName, localNodeID)
		if old != nil {
			return initiateExpansionReplacement(ctx, k8sClient, volumeCR, mdDevice, deviceByName, localNodeID)
		}
	}

	// No replacement in progress — join a fresh copy first, so one that
	// waited out another rebuild is used, not retired. At replicaCount 1 the
	// join only pins a local copy into its column's free slot, on the Probe
	// after the copy turns fresh; left to the orphan revival below, a Created
	// copy would wait out memberMissingTimeout.
	joined, err := initiateReplaceMember(ctx, k8sClient, volumeCR, mdDevice, deviceByName, localNodeID, nodes)
	if joined || err != nil {
		return err
	}

	// Retire CR-only orphans after the join, so that retire never sees a
	// snapshot the join just changed: it would still read a just-joined copy
	// as a stale non-member. It only fires when AreDeviceMembersSynced is true
	// and the candidate has no kernel representation, and it collects the
	// copies the join refuses. When it acts, return immediately so the Probe
	// advances only one step.
	acted, err := initiateRetireOrphan(ctx, k8sClient, volumeCR, mdDevice, deviceByName, localNodeID)
	if err != nil || acted {
		return err
	}

	// No replacement in progress — at replicaCount=1, check if we should start one
	if volumeCR.Spec.ReplicaCount == 1 { //nolint:mnd // replicaCount 1 takes the fail+remove path, 2+ take --replace
		return initiateFailRemove(ctx, k8sClient, volumeCR, mdDevice, deviceByName, localNodeID, nodes)
	}

	return nil
}

// findReplacingPartition returns the first partition in StateReplacing, or nil.
func findReplacingPartition(partitions []meshstorv1.MeshStorVolumePartition) *meshstorv1.MeshStorVolumePartition {
	for i := range partitions {
		if partitions[i].State == k8s.StateReplacing {
			return &partitions[i]
		}
	}

	return nil
}

// cancelReplacementIfObsolete reverts a StateReplacing partition back to its
// kernel-observed state when the conditions that triggered the replacement no
// longer hold. This can happen when ReplicaCount is increased (the former
// excess member is now needed), a node is un-cordoned after drain was
// initiated, or — on the replicaCount=1 fail+remove path — the member became
// the last in_sync copy of its mirror column. Returns (true, nil) when
// cancellation occurred.
func cancelReplacementIfObsolete(
	ctx context.Context,
	k8sClient *k8s.Client,
	volumeCR *meshstorv1.MeshStorVolume,
	mdDevice blkid.DeviceInfo,
	deviceByName map[string]blkid.DeviceInfo,
	replacing *meshstorv1.MeshStorVolumePartition,
) (bool, error) {
	partition, memberState := findMDMemberForEntry(volumeCR, mdDevice, deviceByName, *replacing)
	if partition == nil {
		return false, nil // member already removed, let completion handle it
	}

	if mdraid.IsMemberFaulty(memberState) || mdraid.IsMemberBeingReplaced(mdDevice, partition.Name) {
		return false, nil // kernel-side operation in progress, don't cancel
	}

	// The fail+remove path (replicaCount=1) chose this member because its
	// column was over-provisioned. If its same-column sibling has since failed
	// or left, the member is now the column's last in_sync copy: it is no
	// longer excess (whatever the array-wide member count says), completion
	// could never --fail it (mdadm refuses), and leaving it Replacing wedges
	// the volume — completion erroring every Probe, the phase stuck, no other
	// candidate ever picked. Cancel; a later Probe picks a candidate from a
	// column that still is over-provisioned. A column that cannot be
	// determined is treated the same way, fail closed.
	if volumeCR.Spec.ReplicaCount == 1 { //nolint:mnd // replicaCount 1 takes the fail+remove path, 2+ take --replace
		siblings, known := inSyncSiblingsInColumn(mdDevice, deviceByName, *partition)
		if !known || siblings == 0 {
			csilog.LogInfoS(ctx, "cancelling replacement, member is the last in_sync copy of its mirror column",
				"partition", nvmeof.NiceMeshstorPartitionName(*replacing), "inSyncSiblings", siblings, "columnKnown", known)

			return true, k8sClient.RequestVolumePartitionStateUpdate(ctx, volumeCR, replacing.PartitionUUID, k8s.StateSynced)
		}
	}

	if mdraid.HasExcessMembers(mdDevice, volumeCR.Spec.ReplicaCount, volumeCR.Spec.StripeWidth) {
		return false, nil // still excess members, replacement still needed
	}

	csilog.LogInfoS(ctx, "cancelling obsolete replacement, member is healthy and no longer excess",
		"partition", nvmeof.NiceMeshstorPartitionName(*replacing))

	return true, k8sClient.RequestVolumePartitionStateUpdate(ctx, volumeCR, replacing.PartitionUUID, k8s.StateSynced)
}

// recoverMissedCRUpdate checks if the kernel has a replacement in progress (or
// completed) but no partition is in StateReplacing. This handles the case where
// a previous Probe performed an mdadm operation but the subsequent
// RequestVolumePartitionStateUpdate failed. Returns (true, nil) when a recovery
// step was taken, (false, nil) when no recovery is needed.
func recoverMissedCRUpdate(
	ctx context.Context,
	k8sClient *k8s.Client,
	volumeCR *meshstorv1.MeshStorVolume,
	mdDevice blkid.DeviceInfo,
	deviceByName map[string]blkid.DeviceInfo,
	localNodeID string,
) (bool, error) {
	for memberName, memberState := range mdDevice.MDMembers {
		partition, found := deviceByName[memberName]
		if !found {
			// Underlying block device is gone (NVMe-oF disconnect leaves the
			// MD slot in sysfs but removes the namespace). Neither recovery
			// branch below can apply to a slot with no live device, so skip
			// silently — the broken-MD path in ProcessMDDevice cleans this up.
			continue
		}
		// A member whose identity is unreadable is marked through its entry
		// (by slot); one with no entry to name cannot be recovered this tick.
		entryUUID := entryUUIDForMember(volumeCR, mdDevice, deviceByName, partition)
		if entryUUID == "" {
			continue
		}

		// Phase 1: replacement still syncing — old member has want_replacement flag
		if mdraid.IsMemberBeingReplaced(mdDevice, memberName) {
			csilog.LogInfoS(ctx, "recovering missed replacement CR update",
				"partition", nvmeof.NicePartitionName(partition, localNodeID))
			if volumeCR.Status.Phase != k8s.PhaseExpanding {
				volumeCR.Status.Phase = k8s.PhaseReplacing
			}

			return true, k8sClient.RequestVolumePartitionStateUpdate(ctx, volumeCR, entryUUID, k8s.StateReplacing)
		}

		// Phase 2: replacement completed — old member is faulty, want_replacement cleared.
		// Distinguished from genuine disk failure by: excess members + array synced.
		if mdraid.IsMemberFaulty(memberState) &&
			mdraid.HasExcessMembers(mdDevice, volumeCR.Spec.ReplicaCount, volumeCR.Spec.StripeWidth) &&
			mdraid.AreDeviceMembersSynced(mdDevice, volumeCR.Spec.ReplicaCount, volumeCR.Spec.StripeWidth) {
			csilog.LogInfoS(ctx, "recovering missed replacement CR update",
				"partition", nvmeof.NicePartitionName(partition, localNodeID))
			if volumeCR.Status.Phase != k8s.PhaseExpanding {
				volumeCR.Status.Phase = k8s.PhaseReplacing
			}

			return true, k8sClient.RequestVolumePartitionStateUpdate(ctx, volumeCR, entryUUID, k8s.StateReplacing)
		}
	}

	return false, nil
}

// buildMemberUUIDMap creates a map from device name to partition UUID for all
// MD members. Calls devicecache.GetDevices once and matches by member name.
func buildMemberUUIDMap(ctx context.Context) map[string]blkid.DeviceInfo {
	devices, err := devicecache.GetDevices(ctx)
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to get devices for member UUID map")
		return make(map[string]blkid.DeviceInfo)
	}

	deviceByName := make(map[string]blkid.DeviceInfo, len(devices))
	for _, d := range devices {
		deviceByName[d.Name] = d
	}

	return deviceByName
}

// findMDMemberByUUIDMap looks up an MD member device name and state given a
// partition UUID. Uses a pre-built UUID map to avoid repeated device lookups.
// A blank UUID never matches: a member whose identity could not be read this
// tick carries a blank PartitionUUID (DeviceInfo.MediaUnreadable), and a blank
// query must not "find" an arbitrary such member.
func findMDMemberByUUIDMap(mdMembers map[string]string, deviceByName map[string]blkid.DeviceInfo, partitionUUID string) (*blkid.DeviceInfo, string) {
	if partitionUUID == "" {
		return nil, ""
	}
	for memberName, memberState := range mdMembers {
		device, found := deviceByName[memberName]
		if !found || device.PartitionUUID != partitionUUID {
			continue
		}

		return &device, memberState
	}

	return nil, ""
}

// inSyncSiblingsInColumn returns how many surviving members other than the
// candidate itself the candidate's mirror column holds — the copies that would
// remain if the candidate were failed. It answers "may this member be --failed
// without leaving its column empty": mdadm refuses such a --fail outright
// (is_remove_safe), and one that reached the kernel would make raid1/raid10 set
// MD_BROKEN — the member is not even marked faulty, but md rejects every write
// to the array from then on. The candidate's column is its physical Column,
// falling back to its UUID-encoded YY when it is unpositioned
// (volumeid.MirrorColumn); ok=false when neither yields a column, and callers
// must then fail closed. Siblings are matched by NAME (the candidate never
// counts itself, whatever its own flags say), placed by their physical Column,
// and count only when the ARRAY's own member state carries in_sync — the same
// survivor rule presentColumnsCount applies on the assemble side: a rebuilding
// spare has no complete copy, and a member whose block device is not in the scan
// (Column stays unset, matching no valid column) cannot be leaned on.
func inSyncSiblingsInColumn(mdDevice blkid.DeviceInfo, deviceByName map[string]blkid.DeviceInfo, candidate blkid.DeviceInfo) (int, bool) {
	column, _, ok := volumeid.MirrorColumn(candidate)
	if !ok {
		return 0, false
	}
	siblings := 0
	for memberName, memberState := range mdDevice.MDMembers {
		if memberName == candidate.Name {
			continue
		}
		member, found := deviceByName[memberName]
		if !found || member.Column != column {
			continue
		}
		if !mdraid.HasMemberStateFlag(memberState, mdraid.MemberStateInSync) {
			continue
		}
		siblings++
	}

	return siblings, true
}

// unidentifiedMDMembers returns the kernel members of mdMembers whose
// PartitionUUID is blank this tick, sorted for stable logging. A local
// partition loses its PartitionUUID when its identity cannot be read off the
// media (DeviceInfo.MediaUnreadable); a remote NVMe-oF member keeps its sysfs
// nguid whatever its media says, so in practice only local partitions are
// listed. While any such member exists a UUID join that misses is
// inconclusive: the blank member may be the one looked for.
func unidentifiedMDMembers(mdMembers map[string]string, deviceByName map[string]blkid.DeviceInfo) []string {
	var unidentified []string
	for memberName := range mdMembers {
		device, found := deviceByName[memberName]
		if found && device.PartitionUUID == "" {
			unidentified = append(unidentified, memberName)
		}
	}
	slices.Sort(unidentified)

	return unidentified
}

// holdCompletionForUnidentifiedHostMember reports whether the completion of a
// StateReplacing entry whose UUID join missed must wait for a readable scan
// instead of concluding the member has left the array. It applies only to an
// entry whose partition lives on this node (replacing.NodeID == localNodeID):
// such a partition is a local kernel member, so if any local member is
// unidentified this tick the missed join proves nothing and the entry must not
// be moved to Deleting — the CR transition is irreversible and the member may
// still be a live in-array holder. An entry on a remote node is identified by
// its nguid and can never hide behind an unreadable local member, so it is
// never held: holding it would wedge the volume behind hasReplacing (see
// RequestMissingPartitions) for as long as an unrelated local member stays
// unreadable. Logs the hold, like the sibling assemble/heal gate.
func holdCompletionForUnidentifiedHostMember(
	ctx context.Context,
	mdDevice blkid.DeviceInfo,
	deviceByName map[string]blkid.DeviceInfo,
	localNodeID string,
	replacing *meshstorv1.MeshStorVolumePartition,
) bool {
	if replacing.NodeID != localNodeID {
		return false
	}
	unidentified := unidentifiedMDMembers(mdDevice.MDMembers, deviceByName)
	if len(unidentified) == 0 {
		return false
	}
	csilog.LogWarningS(ctx, "holding replacement completion: a local MD member's identity is unreadable this tick, cannot tell whether the replacing member left the array",
		"partition", nvmeof.NiceMeshstorPartitionName(*replacing), "unidentifiedMembers", unidentified)

	return true
}

// isPartitionInArray reports whether the given partition UUID is currently a
// member of the MD device. Empty UUIDs return false. Used to detect
// "CR-only" orphan partitions whose entry exists in volumeCR.Status.Partitions
// but has no corresponding kernel member — these are safe to retire via a
// pure CR transition because no kernel state can race with the change.
func isPartitionInArray(mdMembers map[string]string, deviceByName map[string]blkid.DeviceInfo, partitionUUID string) bool {
	if partitionUUID == "" {
		return false
	}
	for memberName := range mdMembers {
		device, found := deviceByName[memberName]
		if !found {
			continue
		}
		if device.PartitionUUID == partitionUUID {
			return true
		}
	}

	return false
}

// overProvisionedColumns returns the set of mirror columns that have more than
// replicaCount in-array members. Each member is placed by volumeid.MirrorColumn:
// a positioned member by its PHYSICAL column, an unpositioned spare by its
// intended UUID-YY. Members whose column resolves neither way are ignored — they
// cannot be safely classified, so they never make a column look over-provisioned.
func overProvisionedColumns(
	mdDevice blkid.DeviceInfo,
	deviceByName map[string]blkid.DeviceInfo,
	replicaCount int,
) map[int]bool {
	counts := make(map[int]int)
	for memberName := range mdDevice.MDMembers {
		device, found := deviceByName[memberName]
		if !found {
			continue
		}
		yy, _, ok := volumeid.MirrorColumn(device)
		if !ok {
			continue
		}
		counts[yy]++
	}

	over := make(map[int]bool)
	for yy, count := range counts {
		if count > replicaCount {
			over[yy] = true
		}
	}

	return over
}

// memberOwnerNode returns the node that owns an MD member: the source node named
// in a meshstor import's NVMe-oF qualified name, otherwise localNodeID. A meshstor
// import whose qualified name does not name its source node has an UNKNOWN owner,
// reported as "" — callers must fail closed on it rather than guess a node.
func memberOwnerNode(device blkid.DeviceInfo, localNodeID string) string {
	if !volumeid.IsMeshstorRemotePartition(device) {
		return localNodeID
	}

	return nvmeof.ParseRemoteNodeIDFromNQN(device.NVMEoFQualifiedName)
}

// nodeHoldsMemberInColumn reports whether nodeID already holds a live in-array
// member whose PHYSICAL mirror column is wantYY. It reads live kernel state (MD
// members + geometry) rather than CR entries, so a member whose GPT UUID diverged
// from its CR UUID is still detected. Mirror anti-affinity: a column must never
// have two copies on the same node.
//
// spareName and candidateName are the --replace pairing under evaluation — the
// spare that will enter the column and the candidate that will leave it — and are
// exempt; a revive passes "" for both, its orphan not being a kernel member.
//
// Fails closed on what it cannot resolve: a member of nodeID whose column is
// unknown this tick (unpositioned AND identity unreadable) may belong to any
// column and counts as holding wantYY; when the owner is unknown on either side —
// a member whose memberOwnerNode is "", or nodeID "" for a spare whose own
// qualified name does not name its node — the two cannot be proven to be on
// different nodes, so the member counts. The caller merely defers to a Probe that
// can place them. Callers that need every member resolvable (the revive path) run
// downstream of initiateRetireOrphan's Guard 2, which backstops the !found skip.
func nodeHoldsMemberInColumn(
	mdDevice blkid.DeviceInfo,
	deviceByName map[string]blkid.DeviceInfo,
	localNodeID string,
	nodeID string,
	wantYY int,
	spareName string,
	candidateName string,
) bool {
	for memberName := range mdDevice.MDMembers {
		if memberName == spareName || memberName == candidateName {
			continue
		}
		device, found := deviceByName[memberName]
		if !found {
			continue
		}
		ownerNode := memberOwnerNode(device, localNodeID)
		if ownerNode != "" && nodeID != "" && ownerNode != nodeID {
			continue
		}
		col, _, ok := volumeid.MirrorColumn(device)
		if !ok {
			return true // unknown column: may be wantYY, never place a copy beside it
		}
		if col == wantYY {
			return true
		}
	}

	return false
}

// initiateExpansionReplacement starts an expansion replacement using node-paired
// candidate selection. For replicaCount >= 2, uses mdadm --replace. For
// replicaCount == 1, waits for sync then marks the old partition StateReplacing.
func initiateExpansionReplacement(
	ctx context.Context,
	k8sClient *k8s.Client,
	volumeCR *meshstorv1.MeshStorVolume,
	mdDevice blkid.DeviceInfo,
	deviceByName map[string]blkid.DeviceInfo,
	localNodeID string,
) error {
	old, spare := findExpansionReplacementPair(ctx, volumeCR, mdDevice, deviceByName, localNodeID)
	if old == nil {
		return nil // no expansion pair ready, fall through
	}
	oldDevice, oldState := findMDMemberByUUIDMap(mdDevice.MDMembers, deviceByName, old.PartitionUUID)
	if oldDevice == nil {
		return nil
	}

	if volumeCR.Spec.ReplicaCount == 1 { //nolint:mnd // replicaCount 1 takes the fail+remove path, 2+ take --replace
		// fail+remove path: wait for sync, then mark old as replacing
		if !mdraid.AreDeviceMembersSynced(mdDevice, volumeCR.Spec.ReplicaCount, volumeCR.Spec.StripeWidth) {
			return nil // rebuild still in progress, wait
		}
		// The mark hands the member to completeFailRemove's --fail, so it must
		// leave its column another in_sync copy (the expansion member, once the
		// array's own view places it there); see initiateFailRemove.
		if !mdraid.IsMemberFaulty(oldState) {
			siblings, known := inSyncSiblingsInColumn(mdDevice, deviceByName, *oldDevice)
			if !known || siblings == 0 {
				csilog.LogInfoS(ctx, "expansion: not marking undersized member yet, its mirror column shows no other in_sync copy",
					"partition", nvmeof.NiceMeshstorPartitionName(*old), "inSyncSiblings", siblings, "columnKnown", known)

				return nil // wait for the expansion member to be seen positioned in the column
			}
		}

		csilog.LogInfoS(ctx, "expansion: marking undersized member for fail+remove",
			"partition", nvmeof.NiceMeshstorPartitionName(*old))

		return k8sClient.RequestVolumePartitionStateUpdate(ctx, volumeCR, old.PartitionUUID, k8s.StateReplacing)
	}

	// mdadm --replace old --with spare writes onto whatever the names resolve to now.
	spareDevice := deviceByName[spare]
	devicecache.Invalidate(ctx)
	liveByName, err := deviceInfoByName(ctx)
	if err != nil {
		csilog.LogErrorS(ctx, err, "expansion: failed to re-read the devices before --replace")

		return nil // non-fatal: retry on next Probe
	}
	if liveByName[spare].PartitionUUID != spareDevice.PartitionUUID || liveByName[oldDevice.Name].PartitionUUID != oldDevice.PartitionUUID {
		csilog.LogWarningS(ctx, "expansion: partition identity is unreadable or changed since it was selected; not replacing",
			"oldMember", oldDevice.Name, "newMember", spare)

		return nil
	}
	err = mdraid.ReplaceMember(ctx, mdDevice.Name, oldDevice.Name, spare)
	if err != nil {
		csilog.LogErrorS(ctx, err, "expansion: failed to initiate member replacement",
			"oldMember", oldDevice.Name, "newMember", spare)

		return nil // non-fatal: retry on next Probe
	}

	csilog.LogInfoS(ctx, "initiated expansion partition replacement",
		"oldPartition", nvmeof.NiceMeshstorPartitionName(*old),
		"newPartition", nvmeof.NicePartitionName(spareDevice, localNodeID),
	)

	return k8sClient.RequestVolumePartitionStateUpdate(ctx, volumeCR, old.PartitionUUID, k8s.StateReplacing)
}

// findExpansionReplacementPair finds an undersized MD member and a matching
// fresh expansion partition from the SAME node. Node-pairing is critical: without it,
// mdadm --replace could pair node-a's old member with node-b's spare,
// breaking fault isolation by placing both replicas on the same node.
// Returns (oldPartition, spareMemberName) or (nil, "") if no pair is ready.
func findExpansionReplacementPair(
	ctx context.Context,
	volumeCR *meshstorv1.MeshStorVolume,
	mdDevice blkid.DeviceInfo,
	deviceByName map[string]blkid.DeviceInfo,
	localNodeID string,
) (*meshstorv1.MeshStorVolumePartition, string) {
	targetSize, err := k8s.GetPartitionCapacityBytes(volumeCR)
	if err != nil {
		return nil, ""
	}

	mdDeviceUUID := volumeid.GetMDDeviceUUID(volumeCR.Name)

	// Build partition lookup by UUID
	partitionByUUID := make(map[string]*meshstorv1.MeshStorVolumePartition, len(volumeCR.Status.Partitions))
	for i := range volumeCR.Status.Partitions {
		p := &volumeCR.Status.Partitions[i]
		if p.PartitionUUID != "" {
			partitionByUUID[p.PartitionUUID] = p
		}
	}

	for memberName, memberState := range mdDevice.MDMembers {
		if mdraid.HasMemberStateFlag(memberState, mdraid.MemberStateIdleSpare) {
			continue // skip spares, we're looking for active members
		}
		device, found := deviceByName[memberName]
		if !found {
			continue
		}

		partition := partitionByUUID[device.PartitionUUID]
		if partition == nil {
			continue
		}

		if partition.Size.Value() > 0 && uint64(partition.Size.Value()) >= targetSize { //nolint:gosec // negative Size treated as undersized
			continue // not undersized
		}

		// Find expansion partition from the SAME node with the SAME per-node
		// slot index YY — either a joinable fresh non-member (replicaCount >= 2) or
		// an in_sync member that meets target size (replicaCount == 1, after rebuild).
		wantYY, ok := volumeid.PartitionUUIDSeq(partition.PartitionUUID)
		if !ok {
			continue
		}
		spare := findExpansionMemberFromNode(ctx, mdDevice, deviceByName, partitionByUUID, localNodeID, mdDeviceUUID, partition.NodeID, targetSize, volumeCR.Spec.ReplicaCount, wantYY)
		if spare == "" {
			continue // matching-YY expansion partition not in MD yet for this node
		}

		return partition, spare
	}

	return nil, ""
}

// findExpansionMemberFromNode returns the device name of an expansion member
// that belongs to the given node and meets the target size. At replicaCount >= 2
// it takes a fresh non-member (isJoinableFreshPartition: no holder, a blank or
// spare-role superblock), which --replace --with joins to the full column; a
// member or a data-bearing partition is never returned. At replicaCount = 1 it
// takes an in_sync member (post-rebuild, where the spare promotes to in_sync).
//
//nolint:revive // argument-limit: the join check needs the array, the node pairing and the geometry
func findExpansionMemberFromNode(
	ctx context.Context,
	mdDevice blkid.DeviceInfo,
	deviceByName map[string]blkid.DeviceInfo,
	partitionByUUID map[string]*meshstorv1.MeshStorVolumePartition,
	localNodeID string,
	mdDeviceUUID string,
	nodeID string,
	targetSize uint64,
	replicaCount int,
	wantYY int,
) string {
	// First pass (replicaCount >= 2): a joinable fresh non-member. Sorted names
	// make the pick the same on every Probe.
	if replicaCount >= 2 { //nolint:mnd // from replicaCount 2 each column has a second copy
		for _, name := range slices.Sorted(maps.Keys(deviceByName)) {
			_, member := mdDevice.MDMembers[name]
			if member {
				continue
			}
			if matchExpansionMember(name, deviceByName, partitionByUUID, nodeID, targetSize, wantYY) == "" {
				continue
			}
			if isJoinableFreshPartition(ctx, localNodeID, mdDeviceUUID, mdDevice, deviceByName[name]) {
				return name
			}
		}
	}

	// Second pass: look for in_sync member (post-rebuild, replicaCount=1
	// where mdadm auto-promotes the spare into the missing slot)
	if replicaCount == 1 { //nolint:mnd // replicaCount 1 takes the fail+remove path, 2+ take --replace
		for memberName, memberState := range mdDevice.MDMembers {
			if !mdraid.HasMemberStateFlag(memberState, mdraid.MemberStateInSync) {
				continue
			}
			if mdraid.HasMemberStateFlag(memberState, mdraid.MemberStateIdleSpare) {
				continue // an idle spare holds no copy of the column
			}

			if name := matchExpansionMember(memberName, deviceByName, partitionByUUID, nodeID, targetSize, wantYY); name != "" {
				return name
			}
		}
	}

	return ""
}

// matchExpansionMember checks if a given MD member is an expansion partition
// from the specified node, with per-node slot index wantYY, that meets the
// target size.
func matchExpansionMember(
	memberName string,
	deviceByName map[string]blkid.DeviceInfo,
	partitionByUUID map[string]*meshstorv1.MeshStorVolumePartition,
	nodeID string,
	targetSize uint64,
	wantYY int,
) string {
	device, found := deviceByName[memberName]
	if !found {
		return ""
	}
	seq, ok := volumeid.PartitionUUIDSeq(device.PartitionUUID)
	if !ok || seq != wantYY {
		return ""
	}

	partition := partitionByUUID[device.PartitionUUID]
	if partition == nil || partition.NodeID != nodeID {
		return ""
	}

	if partition.Size.Value() > 0 && uint64(partition.Size.Value()) >= targetSize { //nolint:gosec // negative Size treated as undersized
		return memberName
	}

	return ""
}

// initiateReplaceMember is the join step: it takes at most one fresh
// non-member copy into the array per Probe. A full mirror column takes it
// only through `mdadm --replace OLD --with NEW`, which the fork mdadm runs
// inside one freeze (mark OLD, add NEW, pin NEW into OLD's slot), so the
// column keeps its redundancy during the copy and no idle spare is left for
// md to seat column-blind. A local copy whose column has a free slot is offered
// to the pinned add instead, which from replicaCount 2 keeps it out beside the
// local node's own copy of the column; a remote one is left to
// IntegrateEmptyPartitions. At replicaCount 1 only the pinned add runs, and
// the join refuses a copy beside its own node's member itself, since there the
// add seats one on purpose: a full column at replicaCount 1 is a relocation or
// resize in flight, which fail+remove settles.
//
// NEW is the device its CR entry (Created, Missing or Spare) names on the
// entry's node, judged by isJoinableFreshPartition. OLD is the member of
// NEW's own column that FindFaultyOrSlowestPartition picks for NEW. A column
// that still syncs a member or positions a faulty one, a NEW smaller than the
// array's members, a NEW whose node already holds the column, a NEW for a full
// column whose node lacks a column of the volume (k8s.FullCopyNodes; a pin
// into a free slot is not held to it) and an OLD with no entry to mark are
// skipped.
//
// It reports true only when the array changed: a --replace started, or a pin
// left the partition held by the array. A failed mdadm call is logged and
// retried on the next Probe.
//
//nolint:funlen,gocognit,gocyclo,maintidx // one refusal per join rule, each logged in place
func initiateReplaceMember(
	ctx context.Context,
	k8sClient *k8s.Client,
	volumeCR *meshstorv1.MeshStorVolume,
	mdDevice blkid.DeviceInfo,
	deviceByName map[string]blkid.DeviceInfo,
	localNodeID string,
	nodes map[string]nodeinfo.NodeInfo,
) (bool, error) {
	// mdadm pins only into a frozen array: like the add, the join waits out a
	// resync, check or repair, which runs over every column, and goes on
	// during a recovery, which mdadm pauses around the pin or the --replace
	// and which resumes covering the new copy. A recovery is a column
	// rebuilding a member, and each column takes one at a time: a copy whose
	// column still syncs a member waits below, the other columns join
	// meanwhile. initiateFailRemove gates on AreDeviceMembersSynced instead.
	if mdraid.IsDeviceSyncInProgress(mdDevice) && mdDevice.MDAction != mdraid.MDActionRecover {
		return false, nil
	}
	// An unreadable geometry maps no column to its slots: never pick a slot or an OLD from it.
	if mdDevice.MDCopies == 0 || mdDevice.MDRaidDisks == 0 {
		csilog.LogWarningS(ctx, "array geometry unreadable; not joining fresh copies this Probe", "mdDevice", mdDevice.Name)

		return false, nil
	}
	stripeWidth := mdDevice.MDRaidDisks / mdDevice.MDCopies
	busy := make(map[int]bool, mdDevice.MDRaidDisks)
	for _, slot := range mdDevice.MDMemberSlots {
		busy[slot] = true
	}
	syncing := syncingColumns(mdDevice)
	mdDeviceUUID := volumeid.GetMDDeviceUUID(volumeCR.Name)
	singleCopy := volumeCR.Spec.ReplicaCount == 1 //nolint:mnd // replicaCount 1 takes the fail+remove path, 2+ take --replace
	fullCopyNodes := k8s.FullCopyNodes(volumeCR, localNodeID, time.Now())

	deviceNames := slices.Sorted(maps.Keys(deviceByName))
	for _, entry := range volumeCR.Status.Partitions {
		// A copy that never joined, or whose membership was removed; every other
		// state is not usable (Deleting, Requested) or names a member.
		if entry.State != k8s.StateCreated && entry.State != k8s.StateMissing && entry.State != k8s.StateIdleSpare {
			continue
		}
		if entry.PartitionUUID == "" {
			continue
		}
		var device blkid.DeviceInfo
		for _, deviceName := range deviceNames {
			candidate := deviceByName[deviceName]
			if candidate.PartitionUUID == entry.PartitionUUID && memberOwnerNode(candidate, localNodeID) == entry.NodeID {
				device = candidate

				break
			}
		}
		if device.Name == "" || !isJoinableFreshPartition(ctx, localNodeID, mdDeviceUUID, mdDevice, device) {
			continue
		}
		niceName := nvmeof.NicePartitionName(device, localNodeID)
		yy, decoded := volumeid.PartitionUUIDSeq(entry.PartitionUUID)
		if !decoded || yy > stripeWidth {
			csilog.LogErrorS(ctx, nil, "fresh copy's UUID names no mirror column of this array; not joining it", "partition", niceName, "stripeWidth", stripeWidth)

			continue
		}
		// mdadm refuses a NEW whose size less its data offset is under the
		// array's member size, on the pinned add and on --replace alike, and
		// --replace finds out only after it has frozen the array and marked
		// OLD. The array holds stripeWidth columns, none bigger than a member,
		// so a copy smaller than the array's size over stripeWidth is refused
		// whatever its data offset. It is left out: the next fresh copy is
		// offered in its place, and initiateRetireOrphan retires a stale
		// remote one. Both sizes are bytes read from sysfs; one that did not
		// read (0) leaves the judgment to mdadm.
		if device.Size > 0 && device.Size*uint64(stripeWidth) < mdDevice.Size { //nolint:gosec // stripeWidth >= yy >= 1 here
			csilog.LogWarningS(ctx, "not joining: the fresh copy is smaller than the array's members",
				"partition", niceName, "column", yy, "partitionSize", device.Size, "mdDevice", mdDevice.Name, "mdDeviceSize", mdDevice.Size, "stripeWidth", stripeWidth)

			continue
		}
		owner := entry.NodeID

		// One syncing member per mirror column at a time: no pin (the add
		// refuses it too) and no --replace into a column that still syncs one.
		if syncing[yy] {
			csilog.LogInfoS(ctx, "not joining: the mirror column already syncs a member", "partition", niceName, "column", yy)

			continue
		}

		// A column with room belongs to the pinned path. IntegrateEmptyPartitions
		// pins a remote copy; nothing else pins a local one after NodeStage.
		if columnFreeSlot(mdDevice, yy, busy) >= 0 {
			if owner != localNodeID {
				continue
			}
			// From replicaCount 2 the add leaves a copy beside its own node's
			// copy of the column out; at replicaCount 1 it seats one there on
			// purpose, for the resize, so the resize's bigger partition and any
			// second local copy of a column are refused here. The check skips a
			// member the scan did not resolve; the add then finds no in_sync
			// source in that column and refuses the pin.
			if singleCopy && nodeHoldsMemberInColumn(mdDevice, deviceByName, localNodeID, localNodeID, yy, "", "") {
				csilog.LogInfoS(ctx, "not pinning the local fresh copy: this node already holds a copy of its column", "partition", niceName, "column", yy)

				continue
			}
			err := AddPartitionsToMDDevice(ctx, localNodeID, mdDeviceUUID, mdDevice.Name, volumeCR.Spec.ReplicaCount, []blkid.DeviceInfo{device}, nil)
			if err != nil {
				csilog.LogErrorS(ctx, err, "failed to pin a local fresh copy into its mirror column", "partition", niceName, "column", yy)

				return false, nil // non-fatal: retry on next Probe
			}
			// AddPartitionsToMDDevice also returns nil when it skips the partition.
			if slices.Contains(blkid.GetDeviceHolders(device.Name, false), mdDevice.Name) {
				return true, nil
			}
			csilog.LogInfoS(ctx, "local fresh copy was not pinned this Probe", "partition", niceName, "column", yy)

			continue
		}
		// A full column at replicaCount 1 holds the two copies of a relocation
		// or resize in flight, and fail+remove retires the old one. No
		// --replace may start there: a Replacing entry at replicaCount 1 is
		// completed by fail+remove, which would fail OLD while NEW's copy is
		// still syncing.
		if singleCopy {
			csilog.LogInfoS(ctx, "not joining: the column is full, and replicaCount 1 fills it through fail+remove, not --replace", "partition", niceName, "column", yy)

			continue
		}
		// Full copy per node: a fresh copy from a node lacking a column
		// (k8s.FullCopyNodes) leaves that node holding part of the volume, and
		// the member its --replace evicts can belong to a node holding every
		// column, which then holds part of it too. It waits until its node's
		// other columns are on their way.
		if !fullCopyNodes[owner] {
			csilog.LogInfoS(ctx, "not joining: the fresh copy's node lacks a column of this volume, and a --replace would leave two nodes holding part of it each",
				"partition", niceName, "node", owner, "column", yy)

			continue
		}

		// A faulty member still positioned in the column frees its slot soon,
		// and the pinned path then takes NEW. The partial-node pick below never
		// sees faulty members, so this must come first.
		faultyInColumn := false
		for memberName, slot := range mdDevice.MDMemberSlots {
			if slot >= (yy-1)*mdDevice.MDCopies && slot < yy*mdDevice.MDCopies && mdraid.IsMemberFaulty(mdDevice.MDMembers[memberName]) {
				faultyInColumn = true

				break
			}
		}
		if faultyInColumn {
			csilog.LogInfoS(ctx, "not joining: the mirror column still holds a faulty member, whose slot the pinned path takes", "partition", niceName, "column", yy)

			continue
		}

		candidate, err := FindFaultyOrSlowestPartition(ctx, localNodeID, mdDevice, nodes, volumeCR, device.Name, map[int]bool{yy: true})
		if err != nil {
			csilog.LogErrorS(ctx, err, "failed to find replacement candidate")

			return false, nil // non-fatal: retry on next Probe
		}
		if candidate == nil {
			continue // this column has nothing to replace; try the next fresh copy
		}
		if nodeHoldsMemberInColumn(mdDevice, deviceByName, localNodeID, owner, yy, device.Name, candidate.Name) {
			csilog.LogInfoS(ctx, "skipping --replace: the fresh copy's node already holds a copy of this column",
				"partition", niceName, "partitionNode", owner,
				"candidate", nvmeof.NicePartitionName(*candidate, localNodeID), "yy", yy)

			continue
		}
		// A candidate whose identity is unreadable is marked through its entry
		// (by slot); never start a --replace whose Replacing mark cannot land.
		candidateUUID := entryUUIDForMember(volumeCR, mdDevice, deviceByName, *candidate)
		if candidateUUID == "" {
			csilog.LogWarningS(ctx, "skipping --replace: the candidate has no CR entry to mark", "candidate", nvmeof.NicePartitionName(*candidate, localNodeID))

			continue
		}
		// --replace --with writes a superblock onto whatever NEW's name resolves
		// to now and marks whatever OLD's name resolves to. An unidentified OLD
		// is matched by its entry's slot, not by name.
		devicecache.Invalidate(ctx)
		liveByName, err := deviceInfoByName(ctx)
		if err != nil {
			csilog.LogErrorS(ctx, err, "failed to re-read the devices before --replace")

			return false, nil // non-fatal: retry on next Probe
		}
		if liveByName[device.Name].PartitionUUID != entry.PartitionUUID ||
			(candidate.PartitionUUID != "" && liveByName[candidate.Name].PartitionUUID != candidate.PartitionUUID) {
			csilog.LogWarningS(ctx, "partition identity is unreadable or changed since it was selected; not replacing",
				"partition", niceName, "candidate", nvmeof.NicePartitionName(*candidate, localNodeID))

			continue
		}

		err = mdraid.ReplaceMember(ctx, mdDevice.Name, candidate.Name, device.Name)
		if err != nil {
			csilog.LogErrorS(ctx, err, "failed to initiate member replacement",
				"oldMember", candidate.Name, "newMember", device.Name)

			return false, nil // non-fatal: retry on next Probe
		}
		csilog.LogInfoS(ctx, "partition replacement initiated",
			"oldPartition", nvmeof.NicePartitionName(*candidate, localNodeID),
			"newPartition", niceName,
		)

		if volumeCR.Status.Phase != k8s.PhaseExpanding {
			volumeCR.Status.Phase = k8s.PhaseReplacing
		}

		return true, k8sClient.RequestVolumePartitionStateUpdate(ctx, volumeCR, candidateUUID, k8s.StateReplacing)
	}

	return false, nil
}

// isJoinableFreshPartition reports whether device may enter mdDevice as a
// fresh copy: it is not a member, addablePartitions accepts it (no foreign MD
// UUID, no live holder, not an interrupted replacement), and its superblock
// reads as blank or as a spare or faulty role, which holds no data. This is
// the freshness rule of AddPartitionsToMDDevice. An unreadable superblock
// never qualifies: the partition may hold this array's data. Nor does a
// partition whose media reads CREATING, whatever its entry says: it is not
// zeroed yet, and a type read that failed when the entry was recorded can
// leave it with a Created one.
func isJoinableFreshPartition(ctx context.Context, localNodeID string, mdDeviceUUID string, mdDevice blkid.DeviceInfo, device blkid.DeviceInfo) bool {
	_, member := mdDevice.MDMembers[device.Name]
	if member || device.IsCreating() {
		return false
	}
	addable := addablePartitions(ctx, localNodeID, mdDeviceUUID, nil, []blkid.DeviceInfo{device})
	if len(addable) == 0 {
		return false
	}
	superblock, _ := addable[0].ExamineMDSuperblock(ctx) // an error reads as EventsUnknown
	if superblock.Events == blkid.EventsUnknown {
		return false
	}

	return superblock.IsEmpty() || superblock.GetSuperblockSlot() < 0
}

// completeReplaceMember finishes a --replace operation once the kernel marks
// the old member faulty (replacement sync completed): ranks the survivors
// above it, then removes it. The member's column comes from the entry, not
// the device: the replace unpositions OLD, so a member with a blank UUID has
// no column. Removal waits unless the column keeps at least one other in_sync
// copy (>= 1, not replicaCount: holding for a whole column would wedge a
// column that is merely degraded), so OLD never goes while it is the
// column's last remnant.
func completeReplaceMember(
	ctx context.Context,
	k8sClient *k8s.Client,
	volumeCR *meshstorv1.MeshStorVolume,
	mdDevice blkid.DeviceInfo,
	deviceByName map[string]blkid.DeviceInfo,
	localNodeID string,
	replacing *meshstorv1.MeshStorVolumePartition,
) error {
	partition, memberState := findMDMemberForEntry(volumeCR, mdDevice, deviceByName, *replacing)
	candidate := blkid.DeviceInfo{PartitionUUID: replacing.PartitionUUID, Column: blkid.ColumnNone}
	if replacing.Column != nil {
		candidate.Column = *replacing.Column
	}
	if partition == nil {
		if holdCompletionForUnidentifiedHostMember(ctx, mdDevice, deviceByName, localNodeID, replacing) {
			return nil // a local member's identity is unknown this tick — it may be ours; wait
		}
		siblings, known := inSyncSiblingsInColumn(mdDevice, deviceByName, candidate)
		if !known || siblings < volumeCR.Spec.ReplicaCount {
			csilog.LogWarningS(ctx, "replacing member is missing from a degraded array; releasing it as Missing instead of deleting it",
				"partition", nvmeof.NiceMeshstorPartitionName(*replacing))

			return k8sClient.RequestVolumePartitionStateUpdate(ctx, volumeCR, replacing.PartitionUUID, k8s.StateMissing)
		}
		// Member already removed from the array (e.g. by a previous Probe
		// that succeeded at --remove but failed to update the CR).
		csilog.LogInfoS(ctx, "replacing member not found in MD array, transitioning to Deleting",
			"partition", nvmeof.NiceMeshstorPartitionName(*replacing))

		return k8sClient.RequestVolumePartitionStateUpdate(ctx, volumeCR, replacing.PartitionUUID, k8s.StateDeleting)
	}

	if !mdraid.IsMemberFaulty(memberState) {
		return nil // replacement sync still in progress, wait
	}

	candidate.Name = partition.Name // a faulty OLD may still read in_sync; it is never its own sibling
	siblings, known := inSyncSiblingsInColumn(mdDevice, deviceByName, candidate)
	if !known || siblings < 1 {
		csilog.LogWarningS(ctx, "holding the replaced member: its mirror column has no other in_sync copy",
			"partition", nvmeof.NiceMeshstorPartitionName(*replacing))

		return nil
	}

	bumpErr := k8sClient.BumpObservedGenerations(ctx, volumeCR.Name, localNodeID, mdDevice.Name, false)
	if bumpErr != nil {
		csilog.LogWarningS(ctx, "deferring the replaced member's removal: generation bump failed",
			"partition", nvmeof.NiceMeshstorPartitionName(*replacing), "error", bumpErr.Error())

		return nil // non-fatal: retry on next Probe
	}

	err := mdraid.RemoveMember(ctx, mdDevice.Name, partition.Name)
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to remove replaced member",
			"partition", nvmeof.NiceMeshstorPartitionName(*replacing))

		return nil // non-fatal: retry on next Probe
	}
	csilog.LogInfoS(ctx, "removed replaced member",
		"partition", nvmeof.NiceMeshstorPartitionName(*replacing))

	return k8sClient.RequestVolumePartitionStateUpdate(ctx, volumeCR, replacing.PartitionUUID, k8s.StateDeleting)
}

// initiateFailRemove starts the fail+remove path for replicaCount = 1.
// Waits for all members to sync, then marks an excess remote partition
// StateReplacing — but only from a column that is over-provisioned (more than
// replicaCount members) and only when the column keeps another in_sync copy
// without the candidate, so the last (in_sync) member of a column is never
// removed.
func initiateFailRemove(
	ctx context.Context,
	k8sClient *k8s.Client,
	volumeCR *meshstorv1.MeshStorVolume,
	mdDevice blkid.DeviceInfo,
	deviceByName map[string]blkid.DeviceInfo,
	localNodeID string,
	nodes map[string]nodeinfo.NodeInfo,
) error {
	if !mdraid.HasExcessMembers(mdDevice, volumeCR.Spec.ReplicaCount, volumeCR.Spec.StripeWidth) {
		return nil // no excess members, nothing to do
	}

	if !mdraid.AreDeviceMembersSynced(mdDevice, volumeCR.Spec.ReplicaCount, volumeCR.Spec.StripeWidth) {
		return nil // rebuild still in progress, wait
	}

	// Only remove from a column that has more than replicaCount members. This
	// guarantees the last member of a correctly-provisioned column is never
	// fail-removed (the stripeWidth>1 data-loss path). Keys on the physical
	// column of positioned members (volumeid.MirrorColumn); the last in_sync
	// copy of a column is re-checked once the candidate is chosen and again
	// before the --fail (completeFailRemove).
	overProvisioned := overProvisionedColumns(mdDevice, deviceByName, volumeCR.Spec.ReplicaCount)
	if len(overProvisioned) == 0 {
		return nil // excess total count, but no single column is over-provisioned
	}

	candidate, err := FindFaultyOrSlowestPartition(ctx, localNodeID, mdDevice, nodes, volumeCR, "", overProvisioned)
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to find excess member to remove")
		return nil // non-fatal: retry on next Probe
	}
	if candidate == nil {
		return nil // no removable candidate in an over-provisioned column
	}

	// overProvisionedColumns counts every member of the column, so a column
	// {in_sync copy, rebuilding spare} looks over-provisioned while the in_sync
	// copy is the only complete one. Marking it would only ping-pong: completion
	// may never --fail the last in_sync copy of a column, and
	// cancelReplacementIfObsolete releases such a mark on the next Probe — one
	// CR write per tick, no progress. Mark only a member whose column keeps
	// another in_sync copy without it. A candidate the kernel already holds
	// faulty is removed without a --fail, so the guard does not apply to it.
	if !mdraid.IsMemberFaulty(mdDevice.MDMembers[candidate.Name]) {
		siblings, known := inSyncSiblingsInColumn(mdDevice, deviceByName, *candidate)
		if !known || siblings == 0 {
			csilog.LogInfoS(ctx, "not marking excess member: its mirror column shows no other in_sync copy",
				"partition", nvmeof.NicePartitionName(*candidate, localNodeID), "inSyncSiblings", siblings, "columnKnown", known)

			return nil // wait: the column's other member is still rebuilding, or not placeable this tick
		}
	}

	// A candidate whose identity is unreadable is marked through its entry
	// (by slot); a candidate with no entry to mark is left for a later Probe.
	candidateUUID := entryUUIDForMember(volumeCR, mdDevice, deviceByName, *candidate)
	if candidateUUID == "" {
		csilog.LogWarningS(ctx, "not marking excess member: it has no CR entry to mark", "partition", nvmeof.NicePartitionName(*candidate, localNodeID))

		return nil
	}

	csilog.LogInfoS(ctx, "marking excess member for removal",
		"partition", nvmeof.NicePartitionName(*candidate, localNodeID))

	if volumeCR.Status.Phase != k8s.PhaseReplacing && volumeCR.Status.Phase != k8s.PhaseExpanding {
		err = k8sClient.UpdateVolumePhase(ctx, volumeCR.Name, k8s.PhaseReplacing)
		if err != nil {
			return err
		}
		volumeCR.Status.Phase = k8s.PhaseReplacing
	}

	return k8sClient.RequestVolumePartitionStateUpdate(ctx, volumeCR, candidateUUID, k8s.StateReplacing)
}

// completeFailRemove finishes the fail+remove path by failing the member,
// ranking the survivors above it, transitioning to StateDeleting, and
// removing it from the array. It never --fails a member that is the last
// in_sync copy of its mirror column. Deleting is recorded before the --remove,
// so a lost write is retried while md still lists the member. An entry whose
// member is not found in the array, even after it left and took the excess
// with it, is retired only when the array is shown to run without it.
//
//nolint:funlen // a linear sequence of guards, each a hold or one step
func completeFailRemove(
	ctx context.Context,
	k8sClient *k8s.Client,
	volumeCR *meshstorv1.MeshStorVolume,
	mdDevice blkid.DeviceInfo,
	deviceByName map[string]blkid.DeviceInfo,
	localNodeID string,
	replacing *meshstorv1.MeshStorVolumePartition,
) error {
	if !mdraid.AreDeviceMembersSynced(mdDevice, volumeCR.Spec.ReplicaCount, volumeCR.Spec.StripeWidth) {
		return nil // rebuild still in progress, wait
	}
	excess := mdraid.HasExcessMembers(mdDevice, volumeCR.Spec.ReplicaCount, volumeCR.Spec.StripeWidth)

	partition, memberState := findMDMemberForEntry(volumeCR, mdDevice, deviceByName, *replacing)
	//nolint:nestif // the holds of one decision, in the order they are checked
	if partition == nil {
		if holdCompletionForUnidentifiedHostMember(ctx, mdDevice, deviceByName, localNodeID, replacing) {
			return nil // a local member's identity is unknown this tick — it may be ours; wait
		}
		// The partition is given up only when the array is shown to run without
		// it: no in_sync member may be an unidentified remote one, which could be
		// the entry's own, and the entry's column must hold an in_sync member.
		// Without an excess member it is the only partition outside the array, so
		// the array must also be proven alive: array_state can hide a break.
		candidate := blkid.DeviceInfo{PartitionUUID: replacing.PartitionUUID, Column: blkid.ColumnNone}
		if replacing.Column != nil {
			candidate.Column = *replacing.Column
		}
		siblings, known := inSyncSiblingsInColumn(mdDevice, deviceByName, candidate)
		unidentified := slices.ContainsFunc(slices.Collect(maps.Keys(mdDevice.MDMembers)), func(memberName string) bool {
			member := deviceByName[memberName]

			return mdraid.HasMemberStateFlag(mdDevice.MDMembers[memberName], mdraid.MemberStateInSync) && member.PartitionUUID == "" && !IsUnidentifiedLocalPartition(member)
		})
		if unidentified || !known || siblings == 0 {
			csilog.LogWarningS(ctx, "holding the replaced entry: the array is not shown to run without its partition",
				"partition", nvmeof.NiceMeshstorPartitionName(*replacing), "unidentifiedMember", unidentified, "inSyncSiblings", siblings, "columnKnown", known)

			return nil
		}
		if !excess && !blkid.IsMDDeviceProvenNotBroken(ctx, mdDevice.Name) {
			return nil
		}
		csilog.LogInfoS(ctx, "replacing member not found in MD array, transitioning to Deleting",
			"partition", nvmeof.NiceMeshstorPartitionName(*replacing))

		return k8sClient.RequestVolumePartitionStateUpdate(ctx, volumeCR, replacing.PartitionUUID, k8s.StateDeleting)
	}
	if !excess {
		return nil // no excess members, nothing to do
	}

	// Skip --fail if the member is already faulty (e.g. previous Probe failed
	// the member but the subsequent --remove did not succeed).
	if !mdraid.IsMemberFaulty(memberState) {
		// Never --fail the last in_sync copy of a mirror column: mdadm refuses
		// it, and one that reached the kernel would set MD_BROKEN (writes
		// rejected until the array is stopped). Mostly belt and braces: the
		// caller runs cancelReplacementIfObsolete first on this same snapshot,
		// and it cancels this very condition for every member it does not skip
		// — so this is reached only for a want_replacement member (its
		// --replace will mark it faulty, and the faulty branch removes it) or
		// if that dispatch ever changes. Either way the entry is held
		// Replacing, unfailed and not ranked past.
		siblings, known := inSyncSiblingsInColumn(mdDevice, deviceByName, *partition)
		if !known || siblings == 0 {
			csilog.LogWarningS(ctx, "not failing member: it would leave its mirror column without an in_sync copy",
				"partition", nvmeof.NiceMeshstorPartitionName(*replacing), "inSyncSiblings", siblings, "columnKnown", known)

			return nil
		}
		err := mdraid.FailMember(ctx, mdDevice.Name, partition.Name)
		if err != nil {
			csilog.LogErrorS(ctx, err, "failed to fail member",
				"partition", nvmeof.NiceMeshstorPartitionName(*replacing))

			return nil // non-fatal: retry on next Probe
		}
	}

	bumpErr := k8sClient.BumpObservedGenerations(ctx, volumeCR.Name, localNodeID, mdDevice.Name, false)
	if bumpErr != nil {
		csilog.LogWarningS(ctx, "deferring the failed member's removal: generation bump failed",
			"partition", nvmeof.NiceMeshstorPartitionName(*replacing), "error", bumpErr.Error())

		return nil // non-fatal: retry on next Probe
	}

	err := k8sClient.RequestVolumePartitionStateUpdate(ctx, volumeCR, replacing.PartitionUUID, k8s.StateDeleting)
	if err != nil {
		return err
	}

	err = mdraid.RemoveMember(ctx, mdDevice.Name, partition.Name)
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to remove failed member",
			"partition", nvmeof.NiceMeshstorPartitionName(*replacing))

		return nil // non-fatal: the faulty member is removed on a later Probe
	}
	csilog.LogInfoS(ctx, "failed and removed excess member",
		"partition", nvmeof.NiceMeshstorPartitionName(*replacing))

	return nil
}

func isReclaimableOrphan(partition *meshstorv1.MeshStorVolumePartition, memberMissingTimeout time.Duration) bool {
	if partition.State == k8s.StateMissing || partition.State == k8s.StateFaulty {
		return true
	}
	if partition.State != k8s.StateCreated || partition.UpdatedAt == nil {
		return false
	}

	return time.Since(partition.UpdatedAt.Time) >= memberMissingTimeout
}

// findRevivableHostOrphan returns the first CR-only orphan on the workload host
// eligible for in-place revival: reclaimable per isReclaimableOrphan, not a
// kernel member, and whose column (YY, decoded from the PartitionUUID) has no
// in-array local member. This preserves per-node fault isolation: a column must never have
// two replicas on the same node. Returns nil when none qualifies.
//
// Nothing is revived while the host lacks a column of the volume
// (k8s.FullCopyNodes): the revived partition would --replace a member of a
// node holding every column, leaving two nodes with part of the volume each.
// The orphan's entry stays as it is: a Missing one becomes Deleting once the
// member-missing timeout passes, and its erase runs the split-brain check
// first (HoldSplitBrainCopy).
func findRevivableHostOrphan(
	volumeCR *meshstorv1.MeshStorVolume,
	mdDevice blkid.DeviceInfo,
	deviceByName map[string]blkid.DeviceInfo,
	localNodeID string,
) *meshstorv1.MeshStorVolumePartition {
	if !k8s.FullCopyNodes(volumeCR, localNodeID, time.Now())[localNodeID] {
		return nil
	}
	memberMissingTimeout := k8s.GetMemberMissingTimeout(volumeCR)
	for i := range volumeCR.Status.Partitions {
		partition := &volumeCR.Status.Partitions[i]
		if partition.NodeID != localNodeID {
			continue
		}
		if !isReclaimableOrphan(partition, memberMissingTimeout) {
			continue
		}
		if isPartitionInArray(mdDevice.MDMembers, deviceByName, partition.PartitionUUID) {
			continue
		}
		orphanYY, ok := volumeid.PartitionUUIDSeq(partition.PartitionUUID)
		if !ok {
			continue // undecodable YY — cannot safely re-slot this orphan
		}
		if nodeHoldsMemberInColumn(mdDevice, deviceByName, localNodeID, localNodeID, orphanYY, "", "") {
			continue // fault isolation: column already has a live member on the host
		}

		return partition
	}

	return nil
}

// reviveHostLocalOrphan re-establishes a local replica on the workload host by
// reusing its stale local partition in place. The caller (initiateRetireOrphan)
// guarantees the array is fully synced and every kernel member is resolvable.
//
// It finds a CR-only orphan on the host (reclaimable per isReclaimableOrphan,
// not a kernel member) whose physical partition still exists on disk and whose column
// (YY, decoded from the PartitionUUID) has no in-array local member, zeroes the
// partition's stale superblock, offers it to AddPartitionsToMDDevice and records
// the entry Created. There is no idle spare: the add pins only into a column
// with room; on a full column it adds nothing, and the join step
// (initiateReplaceMember) takes the now-blank partition on a later Probe,
// pinned once the column has room or, from replicaCount 2, by a slot-targeted
// --replace --with, which keeps the old member until the new copy is in_sync.
// From replicaCount 2 an orphan that is already fresh belongs to the join, so
// it is neither zeroed nor written here. At replicaCount 1 the join pins such
// a copy earlier in the Probe, and the revive takes the one it did not seat.
// At any replicaCount a fresh orphan smaller than the array can never join,
// so it is retired (StateDeleting) instead. On a host lacking a column of the
// volume nothing is found (findRevivableHostOrphan), so nothing is zeroed,
// pinned, written or retired.
//
// Data safety: the array holds its full in-sync complement (caller's gate), so the
// orphan is surplus and zeroing it cannot lose data; redundancy never drops below
// replicaCount during the subsequent --replace. A partition that still has a
// holder is never wiped.
//
// Returns (true, err) when the array or the CR changed (one Probe step): the
// partition now holds the array, or the entry moved to Created from another state.
// A write that leaves the state unchanged does not refresh UpdatedAt, so an
// already-Created orphan stays reclaimable; reporting it as acted would repeat the
// zeroing every Probe and block orphan retirement and fail-remove. In that case
// (false, nil) lets the dispatcher go on, and a refused rc=1 pin is retried on
// later Probes without blocking fail-remove.
//
//nolint:funlen // one guarded decision per orphan: find, hold, retire, leave to the join, or zero and pin
func reviveHostLocalOrphan(
	ctx context.Context,
	k8sClient *k8s.Client,
	volumeCR *meshstorv1.MeshStorVolume,
	mdDevice blkid.DeviceInfo,
	deviceByName map[string]blkid.DeviceInfo,
	localNodeID string,
) (bool, error) {
	orphan := findRevivableHostOrphan(volumeCR, mdDevice, deviceByName, localNodeID)
	if orphan == nil {
		return false, nil
	}

	localPartitions, err := volumeid.FindPartitionsByVolumeID(ctx, volumeCR.Name)
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to find local partitions for orphan revival")
		return false, nil // non-fatal: retry next Probe
	}
	localPartitions = WithoutCreating(localPartitions) // a partition still zeroing is no orphan to revive
	var device *blkid.DeviceInfo
	for i := range localPartitions {
		if localPartitions[i].PartitionUUID == orphan.PartitionUUID {
			device = &localPartitions[i]

			break
		}
	}
	if device == nil {
		return false, nil // no on-disk partition — leave to the Missing-timeout path
	}

	// Never wipe a partition that still has a holder. The orphan was removed from
	// the array, so it should be unheld; a lingering holder means it may still be
	// live storage — fail closed rather than risk a destructive wipe.
	if len(device.Holders) > 0 {
		csilog.LogWarningS(ctx, "skipping orphan revival: partition still has holders",
			"partition", nvmeof.NicePartitionName(*device, localNodeID), "holders", device.Holders)

		return false, nil
	}

	mdDeviceUUID := volumeid.GetMDDeviceUUID(volumeCR.Name)
	fresh := isJoinableFreshPartition(ctx, localNodeID, mdDeviceUUID, mdDevice, *device)
	// The kernel and mdadm refuse a member smaller than the array, so a fresh
	// partition carved before the array grew can never join, at any
	// replicaCount: the join and the pin skip it on every Probe and nothing
	// grows it. It holds no data (no array membership, no holder, a blank or
	// spare-role superblock) and the array holds its full in-sync complement,
	// so it is retired; the next NodeStage on this node carves one at the
	// current size. A size that did not read (0) keeps its path.
	stripeWidth := max(volumeCR.Spec.StripeWidth, 1)
	if fresh && device.Size > 0 && device.Size*uint64(stripeWidth) < mdDevice.Size {
		csilog.LogWarningS(ctx, "retiring the local partition: it is smaller than the array's members and can never join",
			"partition", nvmeof.NicePartitionName(*device, localNodeID), "partitionSize", device.Size,
			"mdDevice", mdDevice.Name, "mdDeviceSize", mdDevice.Size, "stripeWidth", stripeWidth)

		return true, k8sClient.RequestVolumePartitionStateUpdate(ctx, volumeCR, orphan.PartitionUUID, k8s.StateDeleting)
	}
	if fresh && volumeCR.Spec.ReplicaCount >= 2 {
		csilog.LogInfoS(ctx, "leaving the orphan to the join step: it is already a fresh partition",
			"partition", nvmeof.NicePartitionName(*device, localNodeID))

		return false, nil
	}

	if !zeroAndPinPartition(ctx, k8sClient, volumeCR.Name, localNodeID, mdDevice.Name, mdDeviceUUID, volumeCR.Spec.ReplicaCount, *device) {
		return false, nil
	}

	pinned := slices.Contains(blkid.GetDeviceHolders(device.Name, false), mdDevice.Name)
	if !pinned && orphan.State == k8s.StateCreated {
		csilog.LogInfoS(ctx, "orphan already Created and not pinned; nothing changed, the join step takes it",
			"partition", nvmeof.NicePartitionName(*device, localNodeID))

		return false, nil
	}

	csilog.LogInfoS(ctx, "revived host-local orphan; the join step relocates onto it",
		"partition", nvmeof.NicePartitionName(*device, localNodeID))

	return true, k8sClient.RequestVolumePartitionStateUpdate(ctx, volumeCR, orphan.PartitionUUID, k8s.StateCreated)
}

// zeroAndPinPartition wipes a partition's stale superblock and offers it to the MD
// array, returning true once both steps have returned nil. The add pins only into
// a column with room; on a full column it adds nothing and returns nil, and the
// join step takes the blank partition on a later Probe. The caller decides from
// the live holders whether the partition actually joined.
func zeroAndPinPartition(ctx context.Context, k8sClient SplitBrainClient, volumeName, localNodeID, mdDeviceName, mdDeviceUUID string, replicaCount int, device blkid.DeviceInfo) bool {
	// The orphan may be the newest copy of its column: the wipe would lose it.
	if HoldSplitBrainCopy(ctx, k8sClient, volumeName, localNodeID, &device) {
		return false
	}
	err := goparted.ZeroSuperblock(ctx, device.Name, device.ParentName)
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to zero superblock for orphan revival",
			"partition", nvmeof.NicePartitionName(device, localNodeID))

		return false // non-fatal: retry next Probe
	}
	devicecache.Invalidate(ctx)

	err = AddPartitionsToMDDevice(ctx, localNodeID, mdDeviceUUID, mdDeviceName, replicaCount, []blkid.DeviceInfo{device}, nil)
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to add revived orphan",
			"partition", nvmeof.NicePartitionName(device, localNodeID))

		return false // non-fatal: retry next Probe
	}
	devicecache.Invalidate(ctx)

	return true
}

// initiateRetireOrphan reconciles CR-only orphan partitions — entries in
// volumeCR.Status.Partitions with no kernel member — once the array is fully
// synced. It branches by node: a remote orphan is retired (StateDeleting), while
// an orphan on the workload host is revived in place (reviveHostLocalOrphan) to
// re-establish locality after a round-trip migration; only a fresh host orphan
// smaller than the array, which can never join, is retired. A host orphan is
// neither revived nor retired while the host lacks a column of the volume
// (findRevivableHostOrphan). Such orphans arise when a
// workload migrates between nodes and the new local partition auto-fills the slot
// of the disconnected previous host, leaving the old CR entry with no kernel
// representation.
//
// Safety: neither branch proceeds while sync is in progress, so a partial-sync
// survivor is never deleted or wiped before its data has been fully replicated to
// a different InSync member. See AreDeviceMembersSynced for the precise condition.
//
// Returns (true, err) when a CR mutation was issued, (false, nil) otherwise. The
// caller short-circuits the rest of the replacement dispatch when acted is true so
// each Probe advances at most one step.

func initiateRetireOrphan(
	ctx context.Context,
	k8sClient *k8s.Client,
	volumeCR *meshstorv1.MeshStorVolume,
	mdDevice blkid.DeviceInfo,
	deviceByName map[string]blkid.DeviceInfo,
	localNodeID string,
) (bool, error) {
	replicaCount := volumeCR.Spec.ReplicaCount
	stripeWidth := max(volumeCR.Spec.StripeWidth, 1)
	if replicaCount <= 0 {
		return false, nil
	}

	// Guard 1: array must be fully synced and idle. The InSync gate
	// inside AreDeviceMembersSynced is the load-bearing data-loss
	// protection — a partially-synced destination is NOT counted there,
	// so retirement is impossible while a member is still rebuilding.
	if !mdraid.AreDeviceMembersSynced(mdDevice, replicaCount, stripeWidth) {
		return false, nil
	}

	// Guard 2: every kernel member must be resolvable in deviceByName.
	// If any lookup fails, the device cache is incomplete (e.g.
	// devicecache.GetDevices errored and buildMemberUUIDMap returned an
	// empty map). Without this check, isPartitionInArray would return
	// false for a real kernel member, and we could misclassify it as an
	// orphan and retire a partition that actually holds data.
	for memberName := range mdDevice.MDMembers {
		if _, ok := deviceByName[memberName]; !ok {
			return false, nil
		}
	}

	// A CR-only orphan on the workload host means the host lost its local
	// replica (round-trip migration: the stale local member went faulty and was
	// removed; the array healed on remote members). Revive it in place to
	// re-establish locality before falling back to retiring remote orphans.
	revived, err := reviveHostLocalOrphan(ctx, k8sClient, volumeCR, mdDevice, deviceByName, localNodeID)
	if err != nil || revived {
		return revived, err
	}

	// Guard 3: pick a remote candidate that is in CR but not in the kernel
	// array and whose state makes it reclaimable (isReclaimableOrphan). Host
	// orphans are handled above by reviveHostLocalOrphan.
	//
	// Prefer Missing first (strongest signal of disconnection);
	// deterministic tiebreak by NodeID then PartitionUUID so concurrent
	// Probes converge.
	memberMissingTimeout := k8s.GetMemberMissingTimeout(volumeCR)
	var candidate *meshstorv1.MeshStorVolumePartition
	for i := range volumeCR.Status.Partitions {
		partition := &volumeCR.Status.Partitions[i]
		if !isReclaimableOrphan(partition, memberMissingTimeout) {
			continue
		}
		if partition.NodeID == localNodeID {
			continue // host orphans are handled by reviveHostLocalOrphan
		}
		if isPartitionInArray(mdDevice.MDMembers, deviceByName, partition.PartitionUUID) {
			continue
		}
		if candidate == nil || isBetterOrphanCandidate(partition, candidate) {
			candidate = partition
		}
	}
	if candidate == nil {
		return false, nil
	}

	csilog.LogInfoS(ctx, "retiring orphan partition (CR-only, not in MD array)",
		"partition", nvmeof.NiceMeshstorPartitionName(*candidate),
		"state", candidate.State,
	)

	return true, k8sClient.RequestVolumePartitionStateUpdate(
		ctx, volumeCR, candidate.PartitionUUID, k8s.StateDeleting)
}

// isBetterOrphanCandidate reports whether candidate should be preferred over
// current as the orphan to retire. Preference order:
//  1. StateMissing wins over any other state.
//  2. Lower NodeID wins.
//  3. Lower PartitionUUID wins.
func isBetterOrphanCandidate(candidate, current *meshstorv1.MeshStorVolumePartition) bool {
	candidateMissing := candidate.State == k8s.StateMissing
	currentMissing := current.State == k8s.StateMissing
	if candidateMissing != currentMissing {
		return candidateMissing
	}
	if candidate.NodeID != current.NodeID {
		return candidate.NodeID < current.NodeID
	}

	return candidate.PartitionUUID < current.PartitionUUID
}
