// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume

import (
	"context"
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

	// No replacement in progress — during expansion, use node-paired selection
	if volumeCR.Status.Phase == k8s.PhaseExpanding {
		return initiateExpansionReplacement(ctx, k8sClient, volumeCR, mdDevice, deviceByName, localNodeID)
	}

	// Try retiring CR-only orphans before kernel-mutating paths. This step is
	// safe to run first because it only fires when AreDeviceMembersSynced is
	// true and the candidate has no kernel representation, so it cannot race
	// with the mdadm-driven flows below. When it acts, return immediately so
	// the Probe advances only one step.
	acted, err := initiateRetireOrphan(ctx, k8sClient, volumeCR, mdDevice, deviceByName, localNodeID)
	if err != nil || acted {
		return err
	}

	// No replacement in progress — check if we should start one
	if volumeCR.Spec.ReplicaCount == 1 { //nolint:mnd // replicaCount 1 takes the fail+remove path, 2+ take --replace
		return initiateFailRemove(ctx, k8sClient, volumeCR, mdDevice, deviceByName, localNodeID, nodes)
	}

	return initiateReplaceMember(ctx, k8sClient, volumeCR, mdDevice, deviceByName, localNodeID, nodes)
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
	old, spare := findExpansionReplacementPair(volumeCR, mdDevice, deviceByName)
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

	// mdadm --replace old --with spare
	err := mdraid.ReplaceMember(ctx, mdDevice.Name, oldDevice.Name, spare)
	if err != nil {
		csilog.LogErrorS(ctx, err, "expansion: failed to initiate member replacement",
			"oldMember", oldDevice.Name, "newMember", spare)

		return nil // non-fatal: retry on next Probe
	}

	spareDevice := deviceByName[spare]
	csilog.LogInfoS(ctx, "initiated expansion partition replacement",
		"oldPartition", nvmeof.NiceMeshstorPartitionName(*old),
		"newPartition", nvmeof.NicePartitionName(spareDevice, localNodeID),
	)

	return k8sClient.RequestVolumePartitionStateUpdate(ctx, volumeCR, old.PartitionUUID, k8s.StateReplacing)
}

// findExpansionReplacementPair finds an undersized MD member and a matching
// expansion spare from the SAME node. Node-pairing is critical: without it,
// mdadm --replace could pair node-a's old member with node-b's spare,
// breaking fault isolation by placing both replicas on the same node.
// Returns (oldPartition, spareMemberName) or (nil, "") if no pair is ready.
func findExpansionReplacementPair(
	volumeCR *meshstorv1.MeshStorVolume,
	mdDevice blkid.DeviceInfo,
	deviceByName map[string]blkid.DeviceInfo,
) (*meshstorv1.MeshStorVolumePartition, string) {
	targetSize, err := k8s.GetPartitionCapacityBytes(volumeCR)
	if err != nil {
		return nil, ""
	}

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
		// slot index YY — either idle spare (replicaCount >= 2) or in_sync member
		// that meets target size (replicaCount == 1, after rebuild).
		wantYY, ok := volumeid.PartitionUUIDSeq(partition.PartitionUUID)
		if !ok {
			continue
		}
		spare := findExpansionMemberFromNode(mdDevice, deviceByName, partitionByUUID, partition.NodeID, targetSize, volumeCR.Spec.ReplicaCount, wantYY)
		if spare == "" {
			continue // matching-YY expansion partition not in MD yet for this node
		}

		return partition, spare
	}

	return nil, ""
}

// findExpansionMemberFromNode returns the device name of an expansion member
// in the MD device that belongs to the given node and meets the target size.
// Searches idle spares first (pre-rebuild), then in_sync members (post-rebuild
// for replicaCount=1 where the spare promotes to in_sync after rebuild).
func findExpansionMemberFromNode(
	mdDevice blkid.DeviceInfo,
	deviceByName map[string]blkid.DeviceInfo,
	partitionByUUID map[string]*meshstorv1.MeshStorVolumePartition,
	nodeID string,
	targetSize uint64,
	replicaCount int,
	wantYY int,
) string {
	// First pass: look for idle spare (pre-rebuild, replicaCount >= 2)
	for memberName, memberState := range mdDevice.MDMembers {
		if !mdraid.HasMemberStateFlag(memberState, mdraid.MemberStateIdleSpare) {
			continue
		}

		if name := matchExpansionMember(memberName, deviceByName, partitionByUUID, nodeID, targetSize, wantYY); name != "" {
			return name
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
				continue // already checked above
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

// initiateReplaceMember starts a --replace operation for replicaCount >= 2.
// Iterates idle spares and, for each, finds a replacement candidate in the
// SAME mirror column — both sides placed by volumeid.MirrorColumn: the idle
// spare is unpositioned, so its intended UUID-YY; the candidate by its physical
// column — and acts on the first matching (spare, candidate) pair via mdadm
// --replace, unless the spare's node already holds another copy of that column.
// A spare for column YY can only evict a member of column YY — never a member of
// another column.
//
//nolint:funlen // one refusal per guard, each logged in place
func initiateReplaceMember(
	ctx context.Context,
	k8sClient *k8s.Client,
	volumeCR *meshstorv1.MeshStorVolume,
	mdDevice blkid.DeviceInfo,
	deviceByName map[string]blkid.DeviceInfo,
	localNodeID string,
	nodes map[string]nodeinfo.NodeInfo,
) error {
	// Never start a member replacement while a sync/recovery is running.
	// A --replace evicts the candidate once the spare finishes; initiating it
	// mid-sync stacks operations on a transient/degraded array (the wedge's
	// want_replacement priming). initiateFailRemove already gates on
	// AreDeviceMembersSynced; this is the weaker, healing-safe gate for the
	// replicaCount>=2 path so a degraded-but-idle array can still heal.
	if mdraid.IsDeviceSyncInProgress(mdDevice) {
		return nil
	}

	// Iterate idle spares: for each, find a candidate in the SAME column (YY).
	// Iterating (not first-only) avoids a livelock when the first spare's column
	// has no replaceable member — service another column's spare instead. Still
	// one --replace per Probe; just the right one.
	for _, spare := range mdraid.FindIdleSpareMembers(mdDevice.MDMembers) {
		sparePartition, found := deviceByName[spare]
		if !found {
			csilog.LogErrorS(ctx, nil, "spare member not found in device cache", "memberName", spare)

			continue
		}
		spareYY, _, ok := volumeid.MirrorColumn(sparePartition)
		if !ok {
			continue // spare's column is unknown (unpositioned, UUID does not decode) — never act on it
		}

		candidate, err := FindFaultyOrSlowestPartition(ctx, localNodeID, mdDevice.Name, nodes, volumeCR, spare, map[int]bool{spareYY: true})
		if err != nil {
			csilog.LogErrorS(ctx, err, "failed to find replacement candidate")

			return nil // non-fatal: retry on next Probe
		}
		if candidate == nil {
			// This spare's column has nothing to replace, or the only candidate is
			// the spare itself (the disappeared-block-device fallback, where
			// FindFaultyOrSlowestPartition cannot see an MD slot whose underlying
			// device vanished and falls back to the slowest remote — possibly the
			// spare). Try the next spare's column; ProcessMDDevice handles a truly
			// stuck array via evict + stop + reassemble.
			continue
		}

		spareOwner := memberOwnerNode(sparePartition, localNodeID)
		if nodeHoldsMemberInColumn(mdDevice, deviceByName, localNodeID, spareOwner, spareYY, spare, candidate.Name) {
			csilog.LogInfoS(ctx, "skipping --replace: the spare's node already holds a copy of this column",
				"spare", nvmeof.NicePartitionName(sparePartition, localNodeID), "spareNode", spareOwner,
				"candidate", nvmeof.NicePartitionName(*candidate, localNodeID), "yy", spareYY)

			continue
		}
		// A candidate whose identity is unreadable is marked through its entry
		// (by slot); never start a --replace whose Replacing mark cannot land.
		candidateUUID := entryUUIDForMember(volumeCR, mdDevice, deviceByName, *candidate)
		if candidateUUID == "" {
			csilog.LogWarningS(ctx, "skipping --replace: the candidate has no CR entry to mark", "candidate", nvmeof.NicePartitionName(*candidate, localNodeID))

			continue
		}

		err = mdraid.ReplaceMember(ctx, mdDevice.Name, candidate.Name, spare)
		if err != nil {
			csilog.LogErrorS(ctx, err, "failed to initiate member replacement",
				"oldMember", candidate.Name, "newMember", spare)

			return nil // non-fatal: retry on next Probe
		}
		csilog.LogInfoS(ctx, "partition replacement initiated",
			"oldPartition", nvmeof.NicePartitionName(*candidate, localNodeID),
			"newPartition", nvmeof.NicePartitionName(sparePartition, localNodeID),
		)

		volumeCR.Status.Phase = k8s.PhaseReplacing

		return k8sClient.RequestVolumePartitionStateUpdate(ctx, volumeCR, candidateUUID, k8s.StateReplacing)
	}

	return nil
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

	candidate, err := FindFaultyOrSlowestPartition(ctx, localNodeID, mdDevice.Name, nodes, volumeCR, "", overProvisioned)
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
// in_sync copy of its mirror column. Deleting is recorded before the --remove:
// the --remove clears the excess this path waits for, so a Deleting write lost
// after it would never be retried.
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
	if !mdraid.HasExcessMembers(mdDevice, volumeCR.Spec.ReplicaCount, volumeCR.Spec.StripeWidth) {
		return nil // no excess members, nothing to do
	}

	if !mdraid.AreDeviceMembersSynced(mdDevice, volumeCR.Spec.ReplicaCount, volumeCR.Spec.StripeWidth) {
		return nil // rebuild still in progress, wait
	}

	partition, memberState := findMDMemberForEntry(volumeCR, mdDevice, deviceByName, *replacing)
	if partition == nil {
		if holdCompletionForUnidentifiedHostMember(ctx, mdDevice, deviceByName, localNodeID, replacing) {
			return nil // a local member's identity is unknown this tick — it may be ours; wait
		}
		csilog.LogInfoS(ctx, "replacing member not found in MD array, transitioning to Deleting",
			"partition", nvmeof.NiceMeshstorPartitionName(*replacing))

		return k8sClient.RequestVolumePartitionStateUpdate(ctx, volumeCR, replacing.PartitionUUID, k8s.StateDeleting)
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
func findRevivableHostOrphan(
	volumeCR *meshstorv1.MeshStorVolume,
	mdDevice blkid.DeviceInfo,
	deviceByName map[string]blkid.DeviceInfo,
	localNodeID string,
) *meshstorv1.MeshStorVolumePartition {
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
// partition's stale superblock, and adds it back as an idle spare. The existing
// initiateReplaceMember then relocates a remote member onto it (mdadm --replace
// keeps the remote until the spare is in_sync), and completeReplaceMember retires
// the evicted remote.
//
// Data safety: the array holds its full in-sync complement (caller's gate), so the
// orphan is surplus and zeroing it cannot lose data; redundancy never drops below
// replicaCount during the subsequent --replace. Safe at any StripeWidth: the
// follow-on relocation (initiateReplaceMember) is strictly same-YY, so a revived
// column-YY spare can only drive a --replace against a column-YY member. A
// partition that still has a holder is never wiped.
//
// Returns (true, err) when it acted (one Probe step), (false, nil) otherwise. A
// missed CR state update self-heals: once the partition is a kernel idle spare,
// NodeGetVolumeStats reconciles its observed state, and initiateReplaceMember
// consumes it regardless of the CR state value.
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

	if !zeroAndAddSpare(ctx, localNodeID, mdDevice.Name, volumeid.GetMDDeviceUUID(volumeCR.Name), *device) {
		return false, nil
	}

	csilog.LogInfoS(ctx, "revived host-local orphan as idle spare for relocation",
		"partition", nvmeof.NicePartitionName(*device, localNodeID))

	return true, k8sClient.RequestVolumePartitionStateUpdate(ctx, volumeCR, orphan.PartitionUUID, k8s.StateIdleSpare)
}

// zeroAndAddSpare wipes a partition's stale superblock and adds it to the MD array
// as a fresh spare, returning true only once the partition is confirmed to be a
// live kernel member. AddPartitionsToMDDevice skips a partition with holders or a
// mismatched MD superblock and still returns nil, so the post-add membership check
// prevents the caller from recording (and logging) a spare that never joined —
// which would otherwise stall the volume and emit a misleading audit log.
func zeroAndAddSpare(ctx context.Context, localNodeID, mdDeviceName, mdDeviceUUID string, device blkid.DeviceInfo) bool {
	err := goparted.ZeroSuperblock(ctx, device.Name, device.ParentName)
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to zero superblock for orphan revival",
			"partition", nvmeof.NicePartitionName(device, localNodeID))

		return false // non-fatal: retry next Probe
	}
	devicecache.Invalidate(ctx)

	err = AddPartitionsToMDDevice(ctx, localNodeID, mdDeviceUUID, mdDeviceName, []blkid.DeviceInfo{device}, nil)
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to add revived orphan as spare",
			"partition", nvmeof.NicePartitionName(device, localNodeID))

		return false // non-fatal: retry next Probe
	}

	// Wait for the kernel to surface the new member before recording the spare.
	// AddPartitionsToMDDevice skips a partition with holders or a mismatched MD
	// superblock and still returns nil; a skipped partition never appears, so
	// WaitForMember times out and we retry on the next Probe rather than record
	// (and log) a spare that never joined.
	err = mdraid.WaitForMember(ctx, mdDeviceName, device.Name)
	if err != nil {
		csilog.LogWarningS(ctx, "revived orphan was not added to the array (skipped); will retry",
			"partition", nvmeof.NicePartitionName(device, localNodeID), "err", err)

		return false // non-fatal: retry next Probe
	}
	devicecache.Invalidate(ctx)

	return true
}

// initiateRetireOrphan reconciles CR-only orphan partitions — entries in
// volumeCR.Status.Partitions with no kernel member — once the array is fully
// synced. It branches by node: a remote orphan is retired (StateDeleting), while
// an orphan on the workload host is revived in place (reviveHostLocalOrphan) to
// re-establish locality after a round-trip migration. Such orphans arise when a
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
