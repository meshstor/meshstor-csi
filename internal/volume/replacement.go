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
	uuidByDevice := buildMemberUUIDMap(ctx, mdDevice.MDMembers)

	// Check for in-progress replacement
	replacing := findReplacingPartition(volumeCR.Status.Partitions)
	if replacing != nil {
		if volumeCR.Spec.NumberOfCopies == 1 { //nolint:mnd // numberOfCopies 1 takes the fail+remove path, 2+ take --replace
			return completeFailRemove(ctx, k8sClient, volumeCR, mdDevice, uuidByDevice, replacing)
		}

		return completeReplaceMember(ctx, k8sClient, volumeCR, mdDevice, uuidByDevice, replacing)
	}

	// No replacement in progress — check if we should start one
	if volumeCR.Spec.NumberOfCopies == 1 { //nolint:mnd // numberOfCopies 1 takes the fail+remove path, 2+ take --replace
		return initiateFailRemove(ctx, k8sClient, volumeCR, mdDevice, localNodeID, nodes)
	}

	return initiateReplaceMember(ctx, k8sClient, volumeCR, mdDevice, uuidByDevice, localNodeID, nodes)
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

// buildMemberUUIDMap creates a map from device name to partition UUID for all
// MD members. Calls devicecache.GetDevices once and matches by member name.
func buildMemberUUIDMap(ctx context.Context, mdMembers map[string]string) map[string]string {
	devices, err := devicecache.GetDevices(ctx)
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to get devices for member UUID map")
		return make(map[string]string)
	}

	deviceByName := make(map[string]string, len(devices))
	for _, d := range devices {
		deviceByName[d.Name] = d.PartitionUUID
	}

	result := make(map[string]string, len(mdMembers))
	for memberName := range mdMembers {
		uuid, found := deviceByName[memberName]
		if !found {
			csilog.LogWarningS(ctx, "MD member not found in device cache, cannot map UUID", "memberName", memberName)
			continue
		}
		result[memberName] = uuid
	}

	return result
}

// findMDMemberByUUIDMap looks up an MD member device name and state given a
// partition UUID. Uses a pre-built UUID map to avoid repeated device lookups.
func findMDMemberByUUIDMap(mdMembers map[string]string, uuidByDevice map[string]string, partitionUUID string) (string, string) {
	for memberName, memberState := range mdMembers {
		if uuidByDevice[memberName] == partitionUUID {
			return memberName, memberState
		}
	}

	return "", ""
}

// initiateReplaceMember starts a --replace operation for numberOfCopies >= 2.
// Finds a spare member and a replacement candidate, then calls mdadm --replace.
func initiateReplaceMember(
	ctx context.Context,
	k8sClient *k8s.Client,
	volumeCR *meshstorv1.MeshStorVolume,
	mdDevice blkid.DeviceInfo,
	uuidByDevice map[string]string,
	localNodeID string,
	nodes map[string]nodeinfo.NodeInfo,
) error {
	spare := mdraid.FindIdleSpareMember(mdDevice.MDMembers)
	if spare == "" {
		return nil // no spare available, skip
	}
	spareUUID, found := uuidByDevice[spare]
	if !found {
		csilog.LogErrorS(ctx, nil, "spare member not found in device cache, cannot map UUID", "memberName", spare)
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
		"newPartition", nvmeof.NicePartitionName(blkid.DeviceInfo{PartitionUUID: spareUUID}, localNodeID),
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
	uuidByDevice map[string]string,
	replacing *meshstorv1.MeshStorVolumePartition,
) error {
	memberName, memberState := findMDMemberByUUIDMap(mdDevice.MDMembers, uuidByDevice, replacing.PartitionUUID)
	if memberName == "" {
		// Member already removed from the array (e.g. by a previous Probe
		// that succeeded at --remove but failed to update the CR).
		csilog.LogInfoS(ctx, "replacing member not found in MD array, transitioning to Deleting",
			"partition", nvmeof.NiceMeshstorPartitionName(*replacing))

		return k8sClient.RequestVolumePartitionStateUpdate(ctx, volumeCR, replacing.PartitionUUID, k8s.StateDeleting)
	}

	if !mdraid.IsMemberFaulty(memberState) {
		return nil // replacement sync still in progress, wait
	}

	err := mdraid.RemoveMember(ctx, mdDevice.Name, memberName)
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
	uuidByDevice map[string]string,
	replacing *meshstorv1.MeshStorVolumePartition,
) error {
	memberName, memberState := findMDMemberByUUIDMap(mdDevice.MDMembers, uuidByDevice, replacing.PartitionUUID)
	if memberName == "" {
		csilog.LogInfoS(ctx, "replacing member not found in MD array, transitioning to Deleting",
			"partition", nvmeof.NiceMeshstorPartitionName(*replacing))

		return k8sClient.RequestVolumePartitionStateUpdate(ctx, volumeCR, replacing.PartitionUUID, k8s.StateDeleting)
	}

	// Skip --fail if the member is already faulty (e.g. previous Probe failed
	// the member but the subsequent --remove did not succeed).
	if !mdraid.IsMemberFaulty(memberState) {
		err := mdraid.FailMember(ctx, mdDevice.Name, memberName)
		if err != nil {
			csilog.LogErrorS(ctx, err, "failed to fail member",
				"mdDeviceName", mdDevice.Name, "partition", nvmeof.NiceMeshstorPartitionName(*replacing))

			return nil // non-fatal: retry on next Probe
		}
	}

	err := mdraid.RemoveMember(ctx, mdDevice.Name, memberName)
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to remove failed member",
			"mdDeviceName", mdDevice.Name, "partition", nvmeof.NiceMeshstorPartitionName(*replacing))

		return nil // non-fatal: retry on next Probe
	}
	csilog.LogInfoS(ctx, "failed and removed excess member",
		"mdDeviceName", mdDevice.Name, "partition", nvmeof.NiceMeshstorPartitionName(*replacing))

	return k8sClient.RequestVolumePartitionStateUpdate(ctx, volumeCR, replacing.PartitionUUID, k8s.StateDeleting)
}
