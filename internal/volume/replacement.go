// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume

import (
	"context"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/mdraid"
	"github.com/meshstor/meshstor-csi/internal/nodeinfo"
	"github.com/meshstor/meshstor-csi/internal/nvmeof"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/pkg/csilog"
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
		// removal. This handles NumberOfCopies increasing (former excess
		// member is now needed) or a node being un-cordoned after drain.
		cancelled, err := cancelReplacementIfObsolete(ctx, k8sClient, volumeCR, mdDevice, deviceByName, replacing)
		if cancelled || err != nil {
			return err
		}

		if volumeCR.Spec.NumberOfCopies == 1 { //nolint:mnd // numberOfCopies 1 takes the fail+remove path, 2+ take --replace
			return completeFailRemove(ctx, k8sClient, volumeCR, mdDevice, deviceByName, replacing)
		}

		return completeReplaceMember(ctx, k8sClient, volumeCR, mdDevice, deviceByName, replacing)
	}

	// No replacement in progress — during expansion, use node-paired selection
	if volumeCR.Status.Phase == k8s.PhaseExpanding {
		return initiateExpansionReplacement(ctx, k8sClient, volumeCR, mdDevice, deviceByName, localNodeID)
	}

	// No replacement in progress — check if we should start one
	if volumeCR.Spec.NumberOfCopies == 1 { //nolint:mnd // numberOfCopies 1 takes the fail+remove path, 2+ take --replace
		return initiateFailRemove(ctx, k8sClient, volumeCR, mdDevice, localNodeID, nodes)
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
// longer hold. This can happen when NumberOfCopies is increased (the former
// excess member is now needed) or a node is un-cordoned after drain was
// initiated. Returns (true, nil) when cancellation occurred.
func cancelReplacementIfObsolete(
	ctx context.Context,
	k8sClient *k8s.Client,
	volumeCR *meshstorv1.MeshStorVolume,
	mdDevice blkid.DeviceInfo,
	deviceByName map[string]blkid.DeviceInfo,
	replacing *meshstorv1.MeshStorVolumePartition,
) (bool, error) {
	partition, memberState := findMDMemberByUUIDMap(mdDevice.MDMembers, deviceByName, replacing.PartitionUUID)
	if partition == nil {
		return false, nil // member already removed, let completion handle it
	}

	if mdraid.IsMemberFaulty(memberState) || mdraid.IsMemberBeingReplaced(memberState) {
		return false, nil // kernel-side operation in progress, don't cancel
	}

	if mdraid.HasExcessMembers(mdDevice, volumeCR.Spec.NumberOfCopies, volumeCR.Spec.DrivesPerCopy) {
		return false, nil // still excess members, replacement still needed
	}

	csilog.LogInfoS(ctx, "cancelling obsolete replacement, member is healthy and no longer excess",
		"mdDeviceName", mdDevice.Name, "partition", nvmeof.NiceMeshstorPartitionName(*replacing))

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
			csilog.LogErrorS(ctx, nil, "member not found in device cache", "memberName", memberName)
			continue
		}

		// Phase 1: replacement still syncing — old member has want_replacement flag
		if mdraid.IsMemberBeingReplaced(memberState) {
			csilog.LogInfoS(ctx, "recovering missed replacement CR update",
				"mdDeviceName", mdDevice.Name, "partition", nvmeof.NicePartitionName(partition, localNodeID))
			volumeCR.Status.Phase = k8s.PhaseReplacing

			return true, k8sClient.RequestVolumePartitionStateUpdate(ctx, volumeCR, partition.PartitionUUID, k8s.StateReplacing)
		}

		// Phase 2: replacement completed — old member is faulty, want_replacement cleared.
		// Distinguished from genuine disk failure by: excess members + array synced.
		if mdraid.IsMemberFaulty(memberState) &&
			mdraid.HasExcessMembers(mdDevice, volumeCR.Spec.NumberOfCopies, volumeCR.Spec.DrivesPerCopy) &&
			mdraid.AreDeviceMembersSynced(mdDevice, volumeCR.Spec.NumberOfCopies, volumeCR.Spec.DrivesPerCopy) {
			csilog.LogInfoS(ctx, "recovering missed replacement CR update",
				"mdDeviceName", mdDevice.Name, "partition", nvmeof.NicePartitionName(partition, localNodeID))
			volumeCR.Status.Phase = k8s.PhaseReplacing

			return true, k8sClient.RequestVolumePartitionStateUpdate(ctx, volumeCR, partition.PartitionUUID, k8s.StateReplacing)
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
func findMDMemberByUUIDMap(mdMembers map[string]string, deviceByName map[string]blkid.DeviceInfo, partitionUUID string) (*blkid.DeviceInfo, string) {
	for memberName, memberState := range mdMembers {
		device, found := deviceByName[memberName]
		if !found || device.PartitionUUID != partitionUUID {
			continue
		}

		return &device, memberState
	}

	return nil, ""
}

// initiateExpansionReplacement starts an expansion replacement using node-paired
// candidate selection. For numberOfCopies >= 2, uses mdadm --replace. For
// numberOfCopies == 1, waits for sync then marks the old partition StateReplacing.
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

	if volumeCR.Spec.NumberOfCopies == 1 { //nolint:mnd // numberOfCopies 1 takes the fail+remove path, 2+ take --replace
		// fail+remove path: wait for sync, then mark old as replacing
		if !mdraid.AreDeviceMembersSynced(mdDevice, volumeCR.Spec.NumberOfCopies, volumeCR.Spec.DrivesPerCopy) {
			return nil // rebuild still in progress, wait
		}

		csilog.LogInfoS(ctx, "expansion: marking undersized member for fail+remove",
			"mdDeviceName", mdDevice.Name, "partition", nvmeof.NiceMeshstorPartitionName(*old))
		volumeCR.Status.Phase = k8s.PhaseReplacing

		return k8sClient.RequestVolumePartitionStateUpdate(ctx, volumeCR, old.PartitionUUID, k8s.StateReplacing)
	}

	// mdadm --replace old --with spare
	oldDevice, _ := findMDMemberByUUIDMap(mdDevice.MDMembers, deviceByName, old.PartitionUUID)
	if oldDevice == nil {
		return nil
	}

	err := mdraid.ReplaceMember(ctx, mdDevice.Name, oldDevice.Name, spare)
	if err != nil {
		csilog.LogErrorS(ctx, err, "expansion: failed to initiate member replacement",
			"mdDeviceName", mdDevice.Name, "oldMember", oldDevice.Name, "newMember", spare)

		return nil // non-fatal: retry on next Probe
	}

	spareDevice := deviceByName[spare]
	csilog.LogInfoS(ctx, "expansion: partition replacement initiated",
		"mdDeviceName", mdDevice.Name,
		"oldPartition", nvmeof.NiceMeshstorPartitionName(*old),
		"newPartition", nvmeof.NicePartitionName(spareDevice, localNodeID),
	)
	volumeCR.Status.Phase = k8s.PhaseReplacing

	return k8sClient.RequestVolumePartitionStateUpdate(ctx, volumeCR, old.PartitionUUID, k8s.StateReplacing)
}

// findExpansionReplacementPair finds an undersized MD member and a matching
// expansion spare from the SAME node. Node-pairing is critical: without it,
// mdadm --replace could pair node-a's old member with node-b's spare,
// breaking fault isolation by placing both copies on the same node.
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

		if partition.SizeBytes > 0 && uint64(partition.SizeBytes) >= targetSize { //nolint:gosec // negative SizeBytes treated as undersized
			continue // not undersized
		}

		// Find expansion partition from the SAME node — either idle spare (numberOfCopies >= 2)
		// or in_sync member that meets target size (numberOfCopies == 1, after rebuild)
		spare := findExpansionMemberFromNode(mdDevice, deviceByName, partitionByUUID, partition.NodeID, targetSize, volumeCR.Spec.NumberOfCopies)
		if spare == "" {
			continue // expansion partition not in MD yet for this node
		}

		return partition, spare
	}

	return nil, ""
}

// findExpansionMemberFromNode returns the device name of an expansion member
// in the MD device that belongs to the given node and meets the target size.
// Searches idle spares first (pre-rebuild), then in_sync members (post-rebuild
// for numberOfCopies=1 where the spare promotes to in_sync after rebuild).
func findExpansionMemberFromNode(
	mdDevice blkid.DeviceInfo,
	deviceByName map[string]blkid.DeviceInfo,
	partitionByUUID map[string]*meshstorv1.MeshStorVolumePartition,
	nodeID string,
	targetSize uint64,
	numberOfCopies int,
) string {
	// First pass: look for idle spare (pre-rebuild, numberOfCopies >= 2)
	for memberName, memberState := range mdDevice.MDMembers {
		if !mdraid.HasMemberStateFlag(memberState, mdraid.MemberStateIdleSpare) {
			continue
		}

		if name := matchExpansionMember(memberName, deviceByName, partitionByUUID, nodeID, targetSize); name != "" {
			return name
		}
	}

	// Second pass: look for in_sync member (post-rebuild, numberOfCopies=1
	// where mdadm auto-promotes the spare into the missing slot)
	if numberOfCopies == 1 { //nolint:mnd // numberOfCopies 1 takes the fail+remove path, 2+ take --replace
		for memberName, memberState := range mdDevice.MDMembers {
			if !mdraid.HasMemberStateFlag(memberState, mdraid.MemberStateInSync) {
				continue
			}
			if mdraid.HasMemberStateFlag(memberState, mdraid.MemberStateIdleSpare) {
				continue // already checked above
			}

			if name := matchExpansionMember(memberName, deviceByName, partitionByUUID, nodeID, targetSize); name != "" {
				return name
			}
		}
	}

	return ""
}

// matchExpansionMember checks if a given MD member is an expansion partition
// from the specified node that meets the target size.
func matchExpansionMember(
	memberName string,
	deviceByName map[string]blkid.DeviceInfo,
	partitionByUUID map[string]*meshstorv1.MeshStorVolumePartition,
	nodeID string,
	targetSize uint64,
) string {
	device, found := deviceByName[memberName]
	if !found {
		return ""
	}

	partition := partitionByUUID[device.PartitionUUID]
	if partition == nil || partition.NodeID != nodeID {
		return ""
	}

	if partition.SizeBytes > 0 && uint64(partition.SizeBytes) >= targetSize { //nolint:gosec // negative SizeBytes treated as undersized
		return memberName
	}

	return ""
}

// initiateReplaceMember starts a --replace operation for numberOfCopies >= 2.
// Finds a spare member and a replacement candidate, then calls mdadm --replace.
func initiateReplaceMember(
	ctx context.Context,
	k8sClient *k8s.Client,
	volumeCR *meshstorv1.MeshStorVolume,
	mdDevice blkid.DeviceInfo,
	deviceByName map[string]blkid.DeviceInfo,
	localNodeID string,
	nodes map[string]nodeinfo.NodeInfo,
) error {
	spare := mdraid.FindIdleSpareMember(mdDevice.MDMembers)
	if spare == "" {
		return nil // no spare available, skip
	}
	sparePartition, found := deviceByName[spare]
	if !found {
		csilog.LogErrorS(ctx, nil, "spare member not found in device cache", "memberName", spare)
		return nil // non-fatal: retry on next Probe
	}

	candidate, err := FindFaultyOrSlowestPartition(ctx, localNodeID, mdDevice.Name, nodes)
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to find replacement candidate")
		return nil // non-fatal: retry on next Probe
	}
	if candidate == nil {
		return nil // no candidate to replace
	}

	err = mdraid.ReplaceMember(ctx, mdDevice.Name, candidate.Name, spare)
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to initiate member replacement",
			"mdDeviceName", mdDevice.Name, "oldMember", candidate.Name, "newMember", spare)

		return nil // non-fatal: retry on next Probe
	}
	csilog.LogInfoS(ctx, "partition replacement initiated",
		"mdDeviceName", mdDevice.Name,
		"oldPartition", nvmeof.NicePartitionName(*candidate, localNodeID),
		"newPartition", nvmeof.NicePartitionName(sparePartition, localNodeID),
	)

	volumeCR.Status.Phase = k8s.PhaseReplacing

	return k8sClient.RequestVolumePartitionStateUpdate(ctx, volumeCR, candidate.PartitionUUID, k8s.StateReplacing)
}

// completeReplaceMember finishes a --replace operation by removing the old
// member once the kernel marks it faulty (replacement sync completed).
func completeReplaceMember(
	ctx context.Context,
	k8sClient *k8s.Client,
	volumeCR *meshstorv1.MeshStorVolume,
	mdDevice blkid.DeviceInfo,
	deviceByName map[string]blkid.DeviceInfo,
	replacing *meshstorv1.MeshStorVolumePartition,
) error {
	partition, memberState := findMDMemberByUUIDMap(mdDevice.MDMembers, deviceByName, replacing.PartitionUUID)
	if partition == nil {
		// Member already removed from the array (e.g. by a previous Probe
		// that succeeded at --remove but failed to update the CR).
		csilog.LogInfoS(ctx, "replacing member not found in MD array, transitioning to Deleting",
			"partition", nvmeof.NiceMeshstorPartitionName(*replacing))

		return k8sClient.RequestVolumePartitionStateUpdate(ctx, volumeCR, replacing.PartitionUUID, k8s.StateDeleting)
	}

	if !mdraid.IsMemberFaulty(memberState) {
		return nil // replacement sync still in progress, wait
	}

	err := mdraid.RemoveMember(ctx, mdDevice.Name, partition.Name)
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to remove replaced member",
			"mdDeviceName", mdDevice.Name, "partition", nvmeof.NiceMeshstorPartitionName(*replacing))

		return nil // non-fatal: retry on next Probe
	}
	csilog.LogInfoS(ctx, "removed replaced member",
		"mdDeviceName", mdDevice.Name, "partition", nvmeof.NiceMeshstorPartitionName(*replacing))

	return k8sClient.RequestVolumePartitionStateUpdate(ctx, volumeCR, replacing.PartitionUUID, k8s.StateDeleting)
}

// initiateFailRemove starts the fail+remove path for numberOfCopies = 1.
// Waits for all members to sync, then marks the old remote partition StateReplacing.
func initiateFailRemove(
	ctx context.Context,
	k8sClient *k8s.Client,
	volumeCR *meshstorv1.MeshStorVolume,
	mdDevice blkid.DeviceInfo,
	localNodeID string,
	nodes map[string]nodeinfo.NodeInfo,
) error {
	if !mdraid.HasExcessMembers(mdDevice, volumeCR.Spec.NumberOfCopies, volumeCR.Spec.DrivesPerCopy) {
		return nil // no excess members, nothing to do
	}

	if !mdraid.AreDeviceMembersSynced(mdDevice, volumeCR.Spec.NumberOfCopies, volumeCR.Spec.DrivesPerCopy) {
		return nil // rebuild still in progress, wait
	}

	candidate, err := FindFaultyOrSlowestPartition(ctx, localNodeID, mdDevice.Name, nodes)
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to find excess member to remove")
		return nil // non-fatal: retry on next Probe
	}
	if candidate == nil {
		return nil // no remote candidate found
	}

	csilog.LogInfoS(ctx, "marking excess member for removal",
		"mdDeviceName", mdDevice.Name, "partition", nvmeof.NicePartitionName(*candidate, localNodeID))

	volumeCR.Status.Phase = k8s.PhaseReplacing

	return k8sClient.RequestVolumePartitionStateUpdate(ctx, volumeCR, candidate.PartitionUUID, k8s.StateReplacing)
}

// completeFailRemove finishes the fail+remove path by failing the member,
// removing it from the array, and transitioning to StateDeleting.
func completeFailRemove(
	ctx context.Context,
	k8sClient *k8s.Client,
	volumeCR *meshstorv1.MeshStorVolume,
	mdDevice blkid.DeviceInfo,
	deviceByName map[string]blkid.DeviceInfo,
	replacing *meshstorv1.MeshStorVolumePartition,
) error {
	if !mdraid.HasExcessMembers(mdDevice, volumeCR.Spec.NumberOfCopies, volumeCR.Spec.DrivesPerCopy) {
		return nil // no excess members, nothing to do
	}

	if !mdraid.AreDeviceMembersSynced(mdDevice, volumeCR.Spec.NumberOfCopies, volumeCR.Spec.DrivesPerCopy) {
		return nil // rebuild still in progress, wait
	}

	partition, memberState := findMDMemberByUUIDMap(mdDevice.MDMembers, deviceByName, replacing.PartitionUUID)
	if partition == nil {
		csilog.LogInfoS(ctx, "replacing member not found in MD array, transitioning to Deleting",
			"partition", nvmeof.NiceMeshstorPartitionName(*replacing))

		return k8sClient.RequestVolumePartitionStateUpdate(ctx, volumeCR, replacing.PartitionUUID, k8s.StateDeleting)
	}

	// Skip --fail if the member is already faulty (e.g. previous Probe failed
	// the member but the subsequent --remove did not succeed).
	if !mdraid.IsMemberFaulty(memberState) {
		err := mdraid.FailMember(ctx, mdDevice.Name, partition.Name)
		if err != nil {
			csilog.LogErrorS(ctx, err, "failed to fail member",
				"mdDeviceName", mdDevice.Name, "partition", nvmeof.NiceMeshstorPartitionName(*replacing))

			return nil // non-fatal: retry on next Probe
		}
	}

	err := mdraid.RemoveMember(ctx, mdDevice.Name, partition.Name)
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to remove failed member",
			"mdDeviceName", mdDevice.Name, "partition", nvmeof.NiceMeshstorPartitionName(*replacing))

		return nil // non-fatal: retry on next Probe
	}
	csilog.LogInfoS(ctx, "failed and removed excess member",
		"mdDeviceName", mdDevice.Name, "partition", nvmeof.NiceMeshstorPartitionName(*replacing))

	return k8sClient.RequestVolumePartitionStateUpdate(ctx, volumeCR, replacing.PartitionUUID, k8s.StateDeleting)
}
