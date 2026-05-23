// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package reconciler

import (
	"context"
	"fmt"
	"slices"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/network"
	"github.com/meshstor/meshstor-csi/internal/nodeinfo"
	"github.com/meshstor/meshstor-csi/internal/nvmeof"
	"github.com/meshstor/meshstor-csi/internal/volume"
	"github.com/meshstor/meshstor-csi/internal/volumeid"
	"github.com/meshstor/meshstor-csi/internal/volumelock"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/pkg/csilog"
)

//nolint:funlen // orchestrator function, each step is a single call
func ReconcileNode(ctx context.Context, k8sClient *k8s.Client, nodeID string, volumeLock *volumelock.Map) {
	startTime := time.Now()
	csilog.LogInfoS(ctx, "Reconcile: call started")
	defer func() {
		csilog.LogInfoS(ctx, "Reconcile: call finished", "duration", fmt.Sprintf("%.3fs", time.Since(startTime).Seconds()))
	}()

	volumeCRs, err := k8sClient.ListVolumesByNodeID(ctx, nodeID)
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to get volume CRs")
		return
	}

	err = volume.StopMDDevices(ctx, nodeID, k8sClient, volumeLock)
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to stop MD devices")
	}

	nodes, err := nodeinfo.ListNodes(ctx, k8sClient, nodeID)
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to get nodes info")
		return
	}

	partitionsForExporting := CollectPartitionsForExporting(ctx, k8sClient, nodeID, volumeLock, volumeCRs, nodes)

	err = volume.ExportPartitions(ctx, partitionsForExporting, nodes[nodeID], volumeCRs)
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to export partitions")
	}

	ExpandRemotePartitions(ctx, k8sClient, nodeID, volumeLock, volumeCRs, nodes)

	ProcessDeletingPartitions(ctx, k8sClient, nodeID, volumeLock, volumeCRs)

	ProcessPartitionReplacements(ctx, k8sClient, nodeID, volumeLock, volumeCRs, nodes)

	RequestMissingPartitions(ctx, k8sClient, nodeID, volumeLock, volumeCRs, nodes)

	// Re-read volumeCRs to reflect state transitions applied during this tick
	// (StateReplacing→StateDeleting in ProcessPartitionReplacements, StateMissing→StateDeleting
	// and new StateRequested entries in RequestMissingPartitions, CR creations in
	// CollectPartitionsForExporting). Without this, ConnectRemotePartitions filters against
	// a stale snapshot and classifies a just-removed member as "non-empty remote partition".
	volumeCRs, err = k8sClient.ListVolumesByNodeID(ctx, nodeID)
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to refresh volume CRs after reconcile mutations")
		return
	}

	// Filter out volumes that are currently locked by NodeStageVolume
	// to avoid concurrent NVMe-oF connect/disconnect operations on the same subsystem.
	unlockedVolumeCRs := make([]meshstorv1.MeshStorVolume, 0, len(volumeCRs))
	for _, volumeCR := range volumeCRs {
		if volumeLock.IsLocked(volumeCR.Name) {
			continue
		}
		unlockedVolumeCRs = append(unlockedVolumeCRs, volumeCR)
	}

	err = volume.AddImportedPartitions(ctx, unlockedVolumeCRs, nodeID, nodes)
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to add imported partitions")
	}

	localNode := nodes[nodeID]
	lockedSuffixes := volumeid.LockedSuffixSet(volumeLock.LockedIDs())
	selectedDevices, err := localNode.GetSelectedBlockDevicesWithStatus(ctx, volumeCRs, 0, lockedSuffixes)
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to get selected block devices with status")
	} else {
		err = k8sClient.UpdateDeviceStats(ctx, localNode.NodeID, selectedDevices)
		if err != nil {
			csilog.LogErrorS(ctx, err, "failed to update node device stats")
		}
	}
}

//nolint:funlen // it is long, but still readable
func CollectPartitionsForExporting(
	ctx context.Context,
	k8sClient *k8s.Client,
	nodeID string,
	volumeLock *volumelock.Map,
	volumeCRs []meshstorv1.MeshStorVolume,
	nodes map[string]nodeinfo.NodeInfo,
) []nvmeof.Partition {
	partitionsForExporting := make([]nvmeof.Partition, 0)
	for index := range volumeCRs {
		volumeCR := &volumeCRs[index]
		volCtx := csilog.ContextEnrichPVC(ctx, volumeCR.Name)
		if volumeCR.Status.NodeName == nodeID || volumeCR.Status.NodeName == "" {
			continue
		}

		exportableUUIDs := collectExportableUUIDs(volumeCR.Status.Partitions, nodeID)
		// "continue" only when there are no exportable partitions at all.
		// don't do "len(exportableUUIDs) == 0" because some partitions may don't have assigned UUID yet
		if exportableUUIDs == nil {
			continue
		}

		localPartitions := ensureLocalPartitions(volCtx, volumeCR, nodeID, volumeLock, nodes)
		if localPartitions == nil {
			continue
		}

		transitionRequestedToCreated(volCtx, k8sClient, volumeCR, nodeID, localPartitions)

		localNode := nodes[nodeID]
		remoteNode := nodes[volumeCR.Status.NodeName]
		transport, localAddress, remoteAddress, found := network.GetTransportAndAddresses(
			localNode.RDMAAddresses, remoteNode.RDMAAddresses,
			localNode.TCPAddresses, remoteNode.TCPAddresses,
		)
		if !found {
			csilog.LogErrorS(
				volCtx, nil, "failed to find addresses which have connectivity",
				"localNodeID", nodeID,
				"remoteNodeID", volumeCR.Status.NodeName,
				"localNodeRDMAAddresses", localNode.RDMAAddresses,
				"remoteNodeRDMAAddresses", remoteNode.RDMAAddresses,
				"localNodeTCPAddresses", localNode.TCPAddresses,
				"remoteNodeTCPAddresses", remoteNode.TCPAddresses,
			)

			continue
		}

		nsidMap := matchPartitionNSIDs(volumeCR.Status.Partitions, nodeID, localPartitions)
		for _, localPartition := range localPartitions {
			if !exportableUUIDs[localPartition.PartitionUUID] {
				continue
			}
			nsid := nsidMap[localPartition.PartitionUUID]
			if nsid == 0 {
				csilog.LogErrorS(volCtx, nil, "no NSID found for partition, skipping export", "partition", nvmeof.NicePartitionName(localPartition, nodeID))

				continue
			}
			partitionsForExporting = append(partitionsForExporting, nvmeof.Partition{
				RemoteNodeID:      volumeCR.Status.NodeName,
				PartitionUUID:     localPartition.PartitionUUID,
				NVMEoFNamespaceID: nsid,
				RemoteAddress:     remoteAddress,
				LocalAddress:      localAddress,
				NVMEoFTransport:   transport,
			})
		}
	}

	return partitionsForExporting
}

// collectExportableUUIDs returns a set of partition UUIDs on nodeID that are in
// an exportable state (Requested or any mountable state). Partitions without a
// UUID yet (Requested with empty UUID) contribute to the set being non-empty
// (the caller uses len > 0 as a gate) but are not added to the map.
func collectExportableUUIDs(partitions []meshstorv1.MeshStorVolumePartition, nodeID string) map[string]bool {
	result := make(map[string]bool)
	hasExportable := false
	for _, partition := range partitions {
		if partition.NodeID != nodeID {
			continue
		}
		if partition.State != k8s.StateRequested && !slices.Contains(k8s.MountablePartitionStates, partition.State) {
			continue
		}
		hasExportable = true
		if partition.PartitionUUID != "" {
			result[partition.PartitionUUID] = true
		}
	}
	if !hasExportable {
		return nil // we report nil when there are no exportable partitions at all
	}

	return result // we report empty map when there are exportable partitions which don't have UUIDs assigned yet
}

// ensureLocalPartitions finds existing local partitions for a volume, creating
// them if needed. Returns nil when partitions cannot be obtained.
//
// A short-of-stripeWidth result is NOT a failure: a consumer mid-teardown legitimately has
// fewer partitions on disk while the replacement state machine drains the remaining members,
// and CreateLocalPartitions (correctly) refuses to backfill when the CR has no
// StateRequested-with-empty-UUID slot for this node. The caller filters by exportableUUIDs
// and is happy to export a partial set; bailing here would unexport the survivor and break
// the new owner's mdadm --fail (ENOENT on the just-disconnected device node).
func ensureLocalPartitions(
	ctx context.Context,
	volumeCR *meshstorv1.MeshStorVolume,
	nodeID string,
	volumeLock *volumelock.Map,
	nodes map[string]nodeinfo.NodeInfo,
) []blkid.DeviceInfo {
	volCtx := csilog.ContextEnrichPVC(ctx, volumeCR.Name)
	localPartitions, err := volumeid.FindPartitionsByVolumeID(volCtx, volumeCR.Name)
	if err != nil {
		csilog.LogErrorS(volCtx, err, "failed to find partitions by volume ID")

		return nil
	}

	if volume.HasAllLocalPartitions(volumeCR, localPartitions) {
		return localPartitions
	}

	err = volumeLock.Lock(volumeCR.Name)
	if err != nil {
		return nil
	}

	updated, createErr := volume.CreateLocalPartitions(volCtx, volumeCR, nodes[nodeID], localPartitions)
	volumeLock.Unlock(volumeCR.Name)
	if createErr != nil {
		csilog.LogErrorS(volCtx, createErr, "local partition creation failed")

		return nil
	}
	// CreateLocalPartitions returns nil on soft-fail (no drives with capacity); fall back to
	// whatever was on disk so an existing exporter member still gets exported.
	if updated == nil {
		return localPartitions
	}

	return updated
}

// transitionRequestedToCreated updates partition states from Requested to Created.
// Provider host performs this transition; consumer hosts handle all other state transitions.
// Requested partitions always have an empty PartitionUUID. UpdateVolumeLocalPartition
// matches each local partition to an empty-UUID Requested slot and fills in the real UUID.
func transitionRequestedToCreated(
	ctx context.Context,
	k8sClient *k8s.Client,
	volumeCR *meshstorv1.MeshStorVolume,
	nodeID string,
	localPartitions []blkid.DeviceInfo,
) {
	volCtx := csilog.ContextEnrichPVC(ctx, volumeCR.Name)
	hasRequested := false
	nonRequestedUUIDs := make(map[string]bool)
	for _, p := range volumeCR.Status.Partitions {
		if p.NodeID == nodeID {
			if p.State == k8s.StateRequested {
				hasRequested = true
			} else {
				nonRequestedUUIDs[p.PartitionUUID] = true
			}
		}
	}
	if !hasRequested {
		return
	}

	for _, localPartition := range localPartitions {
		if nonRequestedUUIDs[localPartition.PartitionUUID] {
			continue
		}
		updatedVolumeCR, err := k8sClient.UpdateVolumeLocalPartition(
			volCtx,
			volumeCR,
			nodeID,
			localPartition.PartitionUUID,
			k8s.StateCreated,
			int64(localPartition.Size), //nolint:gosec // size is always positive
		)
		if err != nil {
			csilog.LogErrorS(volCtx, err, "failed to update local partition status", "partition", nvmeof.NicePartitionName(localPartition, nodeID))
			continue
		}
		csilog.LogInfoS(volCtx, "updated local partition status", "status", k8s.StateCreated)
		*volumeCR = *updatedVolumeCR
	}
}

// matchPartitionNSIDs maps each local partition UUID to its NVMEoFNamespaceID from the CR status.
// First pass: exact match by partitionUUID. Second pass: assigns unmatched local partitions to
// Requested entries (empty UUID) in order, tracking used indices to avoid reuse.
func matchPartitionNSIDs(crPartitions []meshstorv1.MeshStorVolumePartition, nodeID string, localPartitions []blkid.DeviceInfo) map[string]uint32 {
	result := make(map[string]uint32, len(localPartitions))

	// First pass: exact match by partitionUUID
	for _, localPartition := range localPartitions {
		for _, p := range crPartitions {
			if p.NodeID == nodeID && p.PartitionUUID == localPartition.PartitionUUID {
				result[localPartition.PartitionUUID] = p.NVMEoFNamespaceID

				break
			}
		}
	}

	// Second pass: assign unmatched local partitions to Requested entries in order
	usedIndices := make(map[int]bool)
	for _, localPartition := range localPartitions {
		if _, ok := result[localPartition.PartitionUUID]; ok {
			continue
		}
		for idx, p := range crPartitions {
			if p.NodeID == nodeID && p.PartitionUUID == "" && !usedIndices[idx] {
				result[localPartition.PartitionUUID] = p.NVMEoFNamespaceID
				usedIndices[idx] = true

				break
			}
		}
	}

	return result
}

// ExpandRemotePartitions iterates over remote volumes in PhaseExpanding and
// creates expansion partitions on the local node for undersized partitions.
// Runs only for volumes where this node is a provider (NodeName != localNode)
// and has partitions.
func ExpandRemotePartitions(
	ctx context.Context,
	k8sClient *k8s.Client,
	nodeID string,
	volumeLock *volumelock.Map,
	volumeCRs []meshstorv1.MeshStorVolume,
	nodes map[string]nodeinfo.NodeInfo,
) {
	for index := range volumeCRs {
		volumeCR := &volumeCRs[index]
		volCtx := csilog.ContextEnrichPVC(ctx, volumeCR.Name)
		if volumeCR.Status.NodeName == nodeID || volumeCR.Status.NodeName == "" {
			continue
		}
		if volumeCR.Status.Phase != k8s.PhaseExpanding {
			continue
		}

		err := volumeLock.Lock(volumeCR.Name)
		if err != nil {
			continue
		}

		expandErr := volume.ExpandRemotePartitions(volCtx, k8sClient, volumeCR, nodes[nodeID], nodes[volumeCR.Status.NodeName])
		volumeLock.Unlock(volumeCR.Name)

		if expandErr != nil {
			csilog.LogErrorS(volCtx, expandErr, "failed to expand remote volume")
		}
	}
}

// crOnlyDeleteSettleDelay is the minimum age of a StateDeleting CR entry
// before ProcessDeletingPartitions is allowed to erase it without a
// corresponding kernel-partition removal. The probe-driven reconciler ticks
// every ~10s, so 30s = three consecutive scans that all failed to see the
// kernel partition. This buys time for sysfs to settle after a sibling
// partition was just created (the BLKRRPART/udev cycle inside
// goparted.CreatePartition can transiently drop a sibling partition node
// from /sys/class/block). Without the gate, a single bad scan would erase
// the CR entry and orphan the kernel partition for good — the
// 1c1d-pod-recycle race exposed by the e2e suite.
const crOnlyDeleteSettleDelay = 30 * time.Second

//nolint:gocognit,funlen // single-volume cleanup orchestration; splitting hurts readability
func ProcessDeletingPartitions(ctx context.Context, k8sClient *k8s.Client, nodeID string, volumeLock *volumelock.Map, volumeCRs []meshstorv1.MeshStorVolume) {
	for index := range volumeCRs {
		volumeCR := &volumeCRs[index]
		volCtx := csilog.ContextEnrichPVC(ctx, volumeCR.Name)
		deletingUpdatedAt := make(map[string]time.Time)
		for _, partition := range volumeCR.Status.Partitions {
			if partition.NodeID == nodeID && partition.State == k8s.StateDeleting {
				var updatedAt time.Time
				if partition.UpdatedAt != nil {
					updatedAt = partition.UpdatedAt.Time
				}
				deletingUpdatedAt[partition.PartitionUUID] = updatedAt
			}
		}
		if len(deletingUpdatedAt) == 0 {
			continue
		}

		err := volumeLock.Lock(volumeCR.Name)
		if err != nil {
			continue
		}

		localPartitions, err := volumeid.FindPartitionsByVolumeID(volCtx, volumeCR.Name)
		if err != nil {
			volumeLock.Unlock(volumeCR.Name)

			continue
		}

		partitionByUUID := make(map[string]blkid.DeviceInfo, len(localPartitions))
		for _, partition := range localPartitions {
			partitionByUUID[partition.PartitionUUID] = partition
		}

		removedPartitions := make([]blkid.DeviceInfo, 0, len(deletingUpdatedAt))
		for uuid, updatedAt := range deletingUpdatedAt {
			partition, present := partitionByUUID[uuid]
			if !present {
				// Kernel partition absent. Avoid CR-only cleanup while the
				// Deleting transition is still fresh: the kernel may have
				// transiently dropped the partition node during a GPT
				// reprobe triggered by a sibling partition creation, and
				// the next reconciler tick will resolve it correctly.
				// Erasing the CR entry now would orphan the still-present
				// kernel partition (see [[crOnlyDeleteSettleDelay]]).
				if time.Since(updatedAt) < crOnlyDeleteSettleDelay {
					csilog.LogWarningS(volCtx,
						"skipping CR-only cleanup for fresh Deleting entry; awaiting kernel partition reappearance",
						"partitionUUID", uuid,
						"ageSeconds", int(time.Since(updatedAt).Seconds()),
					)

					continue
				}
				removedPartitions = append(removedPartitions, blkid.DeviceInfo{PartitionUUID: uuid})

				continue
			}
			err = volume.RemoveLocalPartition(volCtx, &partition, nodeID, volumeCR)
			if err != nil {
				csilog.LogErrorS(volCtx, err, "failed to remove local partition", "partition", nvmeof.NicePartitionName(partition, nodeID))

				continue
			}
			removedPartitions = append(removedPartitions, partition)
		}
		volumeLock.Unlock(volumeCR.Name)

		_, err = volume.CleanupLocalVolumeCR(volCtx, k8sClient, volumeCR.Name, nodeID, volumeCR, removedPartitions)
		if err != nil {
			csilog.LogErrorS(volCtx, err, "failed to cleanup local volume")
			continue
		}
	}
}

// ProcessPartitionReplacements drives the partition replacement state machine
// for each consumer volume on this node. Skips volumes locked by NodeStageVolume
// to avoid concurrent mdadm operations.
func ProcessPartitionReplacements(
	ctx context.Context,
	k8sClient *k8s.Client,
	nodeID string,
	volumeLock *volumelock.Map,
	volumeCRs []meshstorv1.MeshStorVolume,
	nodes map[string]nodeinfo.NodeInfo,
) {
	for index := range volumeCRs {
		volumeCR := &volumeCRs[index]
		volCtx := csilog.ContextEnrichPVC(ctx, volumeCR.Name)
		if volumeCR.Status.NodeName != nodeID {
			continue
		}

		err := volumeLock.Lock(volumeCR.Name)
		if err != nil {
			continue
		}

		mdDevice, findErr := volume.FindMDDeviceByVolumeID(volCtx, volumeCR.Name)
		if findErr != nil {
			volumeLock.Unlock(volumeCR.Name)

			continue // MD device not assembled yet
		}

		replaceErr := volume.ProcessPartitionReplacement(volCtx, k8sClient, volumeCR, *mdDevice, nodeID, nodes)
		if replaceErr != nil {
			csilog.LogErrorS(volCtx, replaceErr, "failed to process partition replacement")
		}
		volumeLock.Unlock(volumeCR.Name)
	}
}

// RequestMissingPartitions checks consumer volumes for partition deficits
// caused by timed-out Missing partitions or increased ReplicaCount, and
// requests new partitions on healthy nodes to fill the gap.
func RequestMissingPartitions(
	ctx context.Context,
	k8sClient *k8s.Client,
	nodeID string,
	volumeLock *volumelock.Map,
	volumeCRs []meshstorv1.MeshStorVolume,
	nodes map[string]nodeinfo.NodeInfo,
) {
	for index := range volumeCRs {
		volumeCR := &volumeCRs[index]
		volCtx := csilog.ContextEnrichPVC(ctx, volumeCR.Name)
		if volumeCR.Status.NodeName != nodeID {
			continue
		}

		err := volumeLock.Lock(volumeCR.Name)
		if err != nil {
			continue
		}

		err = requestMissingPartitionsForVolume(volCtx, k8sClient, volumeCR, nodeID, nodes)
		if err != nil {
			csilog.LogErrorS(volCtx, err, "failed to request missing partitions")
		}
		volumeLock.Unlock(volumeCR.Name)
	}
}

//nolint:cyclop,funlen // state machine with clear linear steps
func requestMissingPartitionsForVolume(
	ctx context.Context,
	k8sClient *k8s.Client,
	volumeCR *meshstorv1.MeshStorVolume,
	nodeID string,
	nodes map[string]nodeinfo.NodeInfo,
) error {
	volCtx := csilog.ContextEnrichPVC(ctx, volumeCR.Name)
	timeout := k8s.GetMemberMissingTimeout(volumeCR)
	now := time.Now()

	// Step 1: Expire timed-out Missing partitions to StateDeleting. Each
	// transition is applied immediately via intent-owner SSA so ownership
	// of the (nodeID, nvmeofNamespaceID) State is stolen from observed.
	for i := range volumeCR.Status.Partitions {
		partition := &volumeCR.Status.Partitions[i]
		if partition.State != k8s.StateMissing {
			continue
		}
		if partition.UpdatedAt == nil || now.Sub(partition.UpdatedAt.Time) < timeout {
			continue
		}
		csilog.LogInfoS(volCtx, "missing partition timed out, marking for deletion",
			"partition", nvmeof.NiceMeshstorPartitionName(*partition))
		partition.State = k8s.StateDeleting
		partition.UpdatedAt = &metav1.Time{Time: now}
		err := k8sClient.ApplyVolumeIntentPartition(volCtx, volumeCR.Name, *partition)
		if err != nil {
			return err
		}
	}

	// Step 2: Count active partitions (not Deleting, not Replacing)
	activeCount := 0
	hasReplacing := false
	for _, p := range volumeCR.Status.Partitions {
		if p.State == k8s.StateDeleting {
			continue
		}
		if p.State == k8s.StateReplacing {
			hasReplacing = true
			continue
		}
		activeCount++
	}

	// Step 3: Compute deficit
	expected := volumeCR.Spec.ReplicaCount * volumeCR.Spec.StripeWidth
	deficit := expected - activeCount
	if deficit <= 0 {
		return nil
	}

	// Step 4: Skip if replacement in progress
	if hasReplacing {
		return nil
	}

	// Step 4b: Wait for owner nodes to drain their StateDeleting queues
	// before appending replacements, so len(Status.Partitions) == expected
	// is maintained during transient disruptions. Escape hatch: if the
	// owner node is absent from the nodes map or its CSI driver is dead
	// (both covered by CanCleanupDeletions), cleanup will not run there,
	// so proceed with the append.
	for _, p := range volumeCR.Status.Partitions {
		if p.State != k8s.StateDeleting {
			continue
		}
		nodeInfoEntry, present := nodes[p.NodeID]
		if !present {
			continue
		}
		if !nodeInfoEntry.CanCleanupDeletions() {
			continue
		}

		return nil
	}

	// Steps 5-7: Select nodes and append StateRequested entries
	return selectAndRequestPartitions(volCtx, k8sClient, volumeCR, nodeID, nodes, deficit, now)
}

//nolint:funlen // state machine steps 5-7 with clear linear structure
func selectAndRequestPartitions(
	ctx context.Context,
	k8sClient *k8s.Client,
	volumeCR *meshstorv1.MeshStorVolume,
	nodeID string,
	nodes map[string]nodeinfo.NodeInfo,
	deficit int,
	now time.Time,
) error {
	volCtx := csilog.ContextEnrichPVC(ctx, volumeCR.Name)
	// Step 5: Score and select nodes, excluding nodes with existing partitions
	excludedNodes := make(map[string]bool)
	for _, p := range volumeCR.Status.Partitions {
		excludedNodes[p.NodeID] = true
	}

	partitionSize, err := k8s.GetPartitionCapacityBytes(volumeCR)
	if err != nil {
		return err
	}

	nodeScores := nodeinfo.ScoreNodes(volCtx, nodes, nodeID, partitionSize, volumeCR.Spec.StripeWidth, volumeCR.Spec.SectorSize)
	rankedNodeIDs := make([]string, 0, len(nodeScores))
	for _, score := range nodeScores {
		if !excludedNodes[score.NodeID] {
			rankedNodeIDs = append(rankedNodeIDs, score.NodeID)
		}
	}

	if len(rankedNodeIDs) == 0 {
		csilog.LogWarningS(volCtx, "no eligible nodes to request missing partitions",
			"deficit", deficit)

		return nil
	}

	// Step 6-7: Append and apply each new StateRequested entry via
	// intent-owner SSA so ownership is scoped to the new list-map keys.
	stripeWidth := volumeCR.Spec.StripeWidth
	requested := 0
	for _, selectedNode := range rankedNodeIDs {
		if requested >= deficit {
			break
		}
		for driveIndex := range stripeWidth {
			if requested >= deficit {
				break
			}
			newPartition := meshstorv1.MeshStorVolumePartition{
				NodeID:            selectedNode,
				NVMEoFNamespaceID: volumeCR.Spec.NVMEoFNamespaceIDs[driveIndex],
				State:             k8s.StateRequested,
				UpdatedAt:         &metav1.Time{Time: now},
			}
			err := k8sClient.ApplyVolumeIntentPartition(volCtx, volumeCR.Name, newPartition)
			if err != nil {
				return err
			}
			volumeCR.Status.Partitions = append(volumeCR.Status.Partitions, newPartition)
			requested++
		}
	}
	csilog.LogInfoS(volCtx, "requested missing partitions",
		"deficit", deficit, "requested", requested)

	return nil
}
