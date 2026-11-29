// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package reconciler

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/network"
	"github.com/meshstor/meshstor-csi/internal/nodeinfo"
	"github.com/meshstor/meshstor-csi/internal/nvmeof"
	"github.com/meshstor/meshstor-csi/internal/volume"
	"github.com/meshstor/meshstor-csi/internal/volumeid"
	"github.com/meshstor/meshstor-csi/internal/volumelock"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/pkg/csilog"
	"github.com/meshstor/meshstor-csi/pkg/goparted"
)

//nolint:funlen // orchestrator function, each step is a single call
func ReconcileNode(ctx context.Context, k8sClient *k8s.Client, nodeID string, volumeLock *volumelock.Map, authenticationSecret types.NamespacedName) {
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

	// Before the steps that can make a tick run long, so an array assembled
	// since the last tick does not rebuild at md's defaults meanwhile.
	ApplyRebuildThrottle(ctx, nodes[nodeID])

	keys, err := k8sClient.GetNVMeoFAuthenticationKeys(ctx, authenticationSecret)
	if err != nil {
		csilog.LogErrorS(ctx, err, "NVMe-oF authentication keys unavailable, skipping new exports and connects this tick")
		keys = nvmeof.AuthenticationKeys{}
	}

	partitionsForExporting := CollectPartitionsForExporting(ctx, k8sClient, nodeID, volumeLock, volumeCRs, nodes)

	err = volume.ExportPartitions(ctx, partitionsForExporting, nodes[nodeID], volumeCRs, volumeLock, keys)
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to export partitions")
	}

	// Before the zeroing resumes, so a copy the owner stopped counting is given up, not zeroed again.
	ExpireStaleCreatingPartitions(ctx, k8sClient, nodeID, volumeCRs)

	// After the exporter pass, so the partitions it just created get their workers this tick.
	syncLocalZeroing(ctx, k8sClient, nodeID, volumeLock, volumeCRs)

	ExpandRemotePartitions(ctx, k8sClient, nodeID, volumeLock, volumeCRs, nodes)

	ProcessDeletingPartitions(ctx, k8sClient, nodeID, volumeLock, volumeCRs)

	// Must follow the carve in CollectPartitionsForExporting, so a request this node can fill this tick is filled, not removed.
	RemoveExpiredRequestedPartitions(ctx, k8sClient, nodeID, volumeCRs)

	ProcessPartitionReplacements(ctx, k8sClient, nodeID, volumeLock, volumeCRs, nodes)

	RequestMissingPartitions(ctx, k8sClient, nodeID, volumeLock, volumeCRs, nodes)

	// Re-read volumeCRs to reflect state transitions applied during this tick
	// (StateReplacing→StateDeleting in ProcessPartitionReplacements, StateMissing→StateDeleting
	// and new StateRequested entries in RequestMissingPartitions, expired StateRequested
	// entries removed in RemoveExpiredRequestedPartitions, CR creations in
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

	err = volume.AddImportedPartitions(ctx, k8sClient, volumeLock, unlockedVolumeCRs, nodeID, nodes, keys)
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

		// A pass that could not look at the volume's partitions knows nothing
		// against an export that already serves the owner: removing it would
		// take a copy away from the owner's running md array.
		localPartitions, obtained := ensureLocalPartitions(volCtx, volumeCR, nodeID, volumeLock, nodes)
		if !obtained {
			partitionsForExporting = append(partitionsForExporting, collectExportedPartitions(volCtx, volumeCR, nodeID, exportableUUIDs)...)

			continue
		}
		if len(localPartitions) == 0 {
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
			partitionsForExporting = append(partitionsForExporting, collectExportedPartitions(volCtx, volumeCR, nodeID, exportableUUIDs)...)

			continue
		}

		nsidMap := matchPartitionNSIDs(volumeCR.Status.Partitions, nodeID, localPartitions)
		for _, localPartition := range localPartitions {
			if !exportableUUIDs[localPartition.PartitionUUID] {
				continue
			}
			if isUnexportableCreating(localPartition, volumeCR.Status.Partitions) {
				csilog.LogInfoS(volCtx, "not exporting partition: its media is zeroing",
					"partition", nvmeof.NicePartitionName(localPartition, nodeID))

				continue
			}
			// A holder is a local md array, such as a former owner's still serving its
			// pod: an export would put the partition in two md arrays at once. nvmet
			// registers no holder, so a served partition passes.
			if len(localPartition.Holders) > 0 {
				csilog.LogWarningS(volCtx, "not exporting partition: a local device holds it",
					"partition", nvmeof.NicePartitionName(localPartition, nodeID), "holders", localPartition.Holders)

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

// isUnexportableCreating reports whether partition must stay unexported
// because its media reads CREATING (not zeroed yet) while its CR slot is
// still new: absent, Requested, Creating, or Created (a Created slot can be
// recorded before the media read CREATING). The kernel NVMe-oF target
// (nvmet) does not open the partition exclusively, so the zeroing worker's
// claim does not keep a remote reader off it; this check does. Any later slot
// state may be a live member (one an older driver took while CREATING) and
// keeps its export: unexporting it would cut redundancy, and a Replacing
// source unexported mid-sync can fail its column. The zeroing worker zeroes
// only a partition whose slot is still new (volume.IsPartitionStillNew, the
// same rule), so a partition being zeroed is never exported.
func isUnexportableCreating(partition blkid.DeviceInfo, crPartitions []meshstorv1.MeshStorVolumePartition) bool {
	return partition.IsCreating() && volume.IsPartitionStillNew(crPartitions, partition.PartitionUUID)
}

// collectExportedPartitions returns the volume's partitions this node already
// exports to the volume's owner, read from the CR and the nvmet tree without a
// device scan: an enabled namespace in the owner's subsystem whose CR entry is
// exportable. An export to a former owner is not among them.
func collectExportedPartitions(ctx context.Context, volumeCR *meshstorv1.MeshStorVolume, nodeID string, exportableUUIDs map[string]bool) []nvmeof.Partition {
	exportedPartitions := make([]nvmeof.Partition, 0)
	for _, partition := range volumeCR.Status.Partitions {
		if partition.NodeID != nodeID || !exportableUUIDs[partition.PartitionUUID] {
			continue
		}
		for _, transport := range []string{network.TransportTCP, network.TransportRDMA} {
			exportedPartition := nvmeof.Partition{
				RemoteNodeID:      volumeCR.Status.NodeName,
				PartitionUUID:     partition.PartitionUUID,
				NVMEoFNamespaceID: partition.NVMEoFNamespaceID,
				NVMEoFTransport:   transport,
			}
			namespacePath := nvmeof.PartitionNamespacePath(exportedPartition, nodeID)
			devicePath, err := nvmeof.ReadConfigValue(filepath.Join(namespacePath, "device_path"))
			if err != nil || filepath.Base(devicePath) != partition.PartitionUUID {
				continue
			}
			enabled, err := nvmeof.ReadConfigValue(filepath.Join(namespacePath, "enable"))
			if err != nil || enabled != "1" {
				continue
			}
			exportedPartitions = append(exportedPartitions, exportedPartition)
		}
	}
	if len(exportedPartitions) > 0 {
		csilog.LogInfoS(ctx, "keeping the exports that already serve the owner", "count", len(exportedPartitions))
	}

	return exportedPartitions
}

// ensureLocalPartitions finds existing local partitions for a volume, creating
// them if needed. It reports false when they could not be looked up or
// created; with true, an empty result means the scan shows none here.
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
) ([]blkid.DeviceInfo, bool) {
	volCtx := csilog.ContextEnrichPVC(ctx, volumeCR.Name)
	localPartitions, err := volumeid.FindPartitionsByVolumeID(volCtx, volumeCR.Name)
	if err != nil {
		csilog.LogErrorS(volCtx, err, "failed to find partitions by volume ID")

		return nil, false
	}
	// Everything below picks by YY or adopts by absence of an entry; a
	// quarantined partition beside its column's new copy must reach none of it.
	localPartitions = volume.WithoutQuarantined(localPartitions, volumeCR, nodeID)

	if volume.HasAllLocalPartitions(volumeCR, localPartitions) {
		return localPartitions, true
	}

	err = volumeLock.Lock(volumeCR.Name)
	if err != nil {
		return nil, false
	}

	updated, createErr := volume.CreateLocalPartitions(volCtx, volumeCR, nodes[nodeID], localPartitions)
	volumeLock.Unlock(volumeCR.Name)
	if createErr != nil {
		csilog.LogErrorS(volCtx, createErr, "local partition creation failed")

		return nil, false
	}
	// CreateLocalPartitions returns nil on soft-fail (no drives with capacity); fall back to
	// whatever was on disk so an existing exporter member still gets exported.
	if updated == nil {
		return localPartitions, true
	}

	return updated, true
}

// transitionRequestedToCreated updates partition states from Requested to
// Creating or Created, by the partition's media type (k8s.LocalPartitionState):
// a partition still being zeroed is recorded with its UUID, so the delete path
// finds it, but in a state nothing exports or mounts. The zeroing worker and
// syncLocalZeroing promote it to Created once it reads ready.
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
		state := k8s.LocalPartitionState(localPartition)
		updatedVolumeCR, err := k8sClient.UpdateVolumeLocalPartition(
			volCtx,
			volumeCR,
			nodeID,
			localPartition.PartitionUUID,
			state,
			int64(localPartition.Size), //nolint:gosec // size is always positive
		)
		if err != nil {
			csilog.LogErrorS(volCtx, err, "failed to update local partition status", "partition", nvmeof.NicePartitionName(localPartition, nodeID))
			continue
		}
		csilog.LogInfoS(volCtx, "updated local partition status", "status", state)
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

// syncLocalZeroing drives zeroing of this node's local partitions of every
// volume not being deleted, whether this node owns the volume or exports to
// its owner. A partition that reads CREATING gets a worker through
// EnsureZeroing, which resumes zeroing after a container restart too: the
// worker registry is empty then, and the media marker is the truth. A
// partition that positively reads ready while this node's slot of it is
// still Creating is promoted to Created: a crash between a flip and its
// promote leaves exactly that, and only a Created slot is taken into the
// owner's running array by the join step. Only such a slot is promoted,
// since each promote reads the volume CR from the API server. The volume
// lock is held across each EnsureZeroing call and nowhere else: every caller
// of EnsureZeroing holds it, which makes the worker registry check and
// registration one step. A partition of a volume locked elsewhere is skipped
// this tick and retried on the next. The scan and the promote run without
// the lock, because a CSI call on a volume the tick holds fails on the
// try-lock: EnsureZeroing reads the drive again, and the promote only writes
// the CR slot, as the worker's own promote does. So a volume with nothing to
// zero is never locked by this pass.
func syncLocalZeroing(ctx context.Context, k8sClient *k8s.Client, nodeID string, volumeLock *volumelock.Map, volumeCRs []meshstorv1.MeshStorVolume) {
	for index := range volumeCRs {
		volumeCR := &volumeCRs[index]
		if volumeCR.Status.Phase == k8s.PhaseDeleting {
			continue
		}
		volCtx := csilog.ContextEnrichPVC(ctx, volumeCR.Name)
		localPartitions, err := volumeid.FindPartitionsByVolumeID(volCtx, volumeCR.Name)
		if err != nil {
			csilog.LogErrorS(volCtx, err, "failed to find partitions by volume ID; not zeroing or promoting this tick")

			continue
		}
		for _, partition := range localPartitions {
			logFields := []any{"partition", nvmeof.NicePartitionName(partition, nodeID), "device", partition.Name}
			if partition.IsCreating() {
				err = volumeLock.Lock(volumeCR.Name)
				if err != nil {
					continue
				}
				err = volume.EnsureZeroing(volCtx, k8sClient, volumeCR.Name, nodeID, partition)
				volumeLock.Unlock(volumeCR.Name)
				if errors.Is(err, volume.ErrZeroingRefused) {
					// Retried next tick; a refusal on a view the worker's flip just made stale is harmless.
					csilog.LogWarningS(volCtx, "partition not zeroed this tick", append(logFields, "error", err)...)

					continue
				}
				if err != nil {
					csilog.LogErrorS(volCtx, err, "failed to zero partition", logFields...)
				}

				continue
			}
			if !partition.IsZeroed() || !volume.HasCreatingPartition(volumeCR, nodeID, partition.PartitionUUID) {
				continue
			}
			err = volume.PromoteZeroedPartition(volCtx, k8sClient, volumeCR.Name, nodeID, partition)
			if err != nil {
				csilog.LogErrorS(volCtx, err, "failed to promote zeroed partition", logFields...)
			}
		}
	}
}

// staleCopyGiveUpDelay is how long past memberRequestedTimeout a node keeps a
// copy whose zeroing stopped making progress. The owner stops counting the
// copy at the timeout and asks another node, leaving out every node that
// holds an entry of the volume. The stale entry must still be there when it
// does: once it is erased, the owner sees a plain deficit and may rank this
// node first and ask it again. The minute covers the owner's reconcile
// interval plus a slow tick.
const staleCopyGiveUpDelay = time.Minute

// ExpireStaleCreatingPartitions gives up this node's copies whose zeroing
// stopped making progress. A Creating entry of another node's live volume
// that its worker has not stamped for memberRequestedTimeout plus
// staleCopyGiveUpDelay is marked Deleting: the delete pass removes the
// partition and a worker still holding it stops. The owner stopped counting
// the copy a minute earlier (k8s.IsStaleCreating) and has asked another node
// meanwhile, if it had one. A stamp or a promotion inside that minute keeps
// the copy; the volume may then hold one copy more than it needs until the
// owner retires the one its array does not take. It runs before the zeroing
// resumes, so a copy given up while this node's driver was down is not zeroed
// again and counted a second time; a driver back inside the minute resumes
// the zero. The entry is judged on a fresh read, because the tick's snapshot
// may predate a stamp. A stamp that lands between that read and the mark is
// lost with its zeroing; the copy is then carved and zeroed anew, here or
// elsewhere.
func ExpireStaleCreatingPartitions(ctx context.Context, k8sClient *k8s.Client, nodeID string, volumeCRs []meshstorv1.MeshStorVolume) {
	for index := range volumeCRs {
		volumeCR := &volumeCRs[index]
		if !k8s.IsAnotherNodesLiveVolume(volumeCR, nodeID) {
			continue
		}
		cutoff := time.Now().Add(-k8s.GetMemberRequestedTimeout(volumeCR) - staleCopyGiveUpDelay)
		isOwnStaleCopy := func(partition meshstorv1.MeshStorVolumePartition) bool {
			return partition.NodeID == nodeID && k8s.IsStaleCreating(partition, cutoff)
		}
		if !slices.ContainsFunc(volumeCR.Status.Partitions, isOwnStaleCopy) {
			continue
		}

		volCtx := csilog.ContextEnrichPVC(ctx, volumeCR.Name)
		latest, err := k8sClient.GetVolume(volCtx, volumeCR.Name)
		if err != nil {
			csilog.LogErrorS(volCtx, err, "failed to re-read the volume before giving up a copy whose zeroing stalled")

			continue
		}
		if !k8s.IsAnotherNodesLiveVolume(latest, nodeID) {
			continue
		}
		for _, partition := range latest.Status.Partitions {
			if !isOwnStaleCopy(partition) {
				continue
			}
			err = k8sClient.RequestVolumePartitionStateUpdate(volCtx, latest, partition.PartitionUUID, k8s.StateDeleting)
			if err != nil {
				csilog.LogErrorS(volCtx, err, "failed to give up a copy whose zeroing stalled", "partition", nvmeof.NiceMeshstorPartitionName(partition))

				continue
			}
			csilog.LogWarningS(volCtx, "zeroing made no progress within memberRequestedTimeout, giving the copy up",
				"partition", nvmeof.NiceMeshstorPartitionName(partition), "stampedAt", partition.UpdatedAt.Time, "staleBefore", cutoff)
		}
	}
}

// ExpandRemotePartitions iterates over remote volumes in PhaseExpanding and
// creates expansion partitions on the local node for undersized partitions.
// Runs only for volumes where this node is a provider (NodeName != localNode)
// and holds a staying entry: a node that holds no member of the volume (only
// inert Requested entries, or only members on their way out) must not stage
// a copy, since no expansion pair can use it and the resize would wait
// behind the surplus spare.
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
		if !slices.ContainsFunc(volumeCR.Status.Partitions, func(partition meshstorv1.MeshStorVolumePartition) bool {
			return k8s.IsStayingPartition(partition, nodeID)
		}) {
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

// garbageCollectEmptyDeletingCR deletes a CR wedged in Phase=Deleting with no
// partition entries on any node (e.g. provisioned but never staged). Such a CR
// never reaches the partition-driven cleanup in ProcessDeletingPartitions, so
// without this its CR — and the PV whose DeleteVolume RPC polls for the CR to
// vanish — would linger forever. This is the only GC path for that case.
//
// Safe: an empty partition list means no kernel partition was ever recorded for
// this volume, so nothing on disk is orphaned, and CleanupLocalVolumeCR
// re-reads the CR and deletes it only while it is still empty. The global
// emptiness check (not the per-node erasableUpdatedAt) leaves volumes whose
// partitions live on other nodes to those nodes' reconcilers. No record exists
// while the partition list is empty: the reap and the expired-request removal
// never write an empty list, the move refuses the last entry, and every apply
// body carries an entry.
func garbageCollectEmptyDeletingCR(ctx context.Context, k8sClient *k8s.Client, nodeID string, volumeLock *volumelock.Map, volumeCR *meshstorv1.MeshStorVolume) {
	if volumeCR.Status.Phase != k8s.PhaseDeleting || len(volumeCR.Status.Partitions) != 0 {
		return
	}

	err := volumeLock.Lock(volumeCR.Name)
	if err != nil {
		return
	}
	defer volumeLock.Unlock(volumeCR.Name)

	_, err = volume.CleanupLocalVolumeCR(ctx, k8sClient, volumeCR.Name, nodeID, volumeCR, nil)
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to garbage-collect empty Deleting volume CR")
	}
}

// ProcessDeletingPartitions erases this node's Deleting partitions, each past the split-brain hold, and
// reaps their entries. Under DeleteVolume it also erases this node's quarantined partitions, whose records
// the reap removes with the entries.
//
//nolint:gocognit,gocyclo,funlen // single-volume cleanup orchestration; splitting hurts readability
func ProcessDeletingPartitions(ctx context.Context, k8sClient *k8s.Client, nodeID string, volumeLock *volumelock.Map, volumeCRs []meshstorv1.MeshStorVolume) {
	for index := range volumeCRs {
		volumeCR := &volumeCRs[index]
		volCtx := csilog.ContextEnrichPVC(ctx, volumeCR.Name)
		deletingUpdatedAt := make(map[string]time.Time)
		var newestDeletingAt time.Time
		for _, partition := range volumeCR.Status.Partitions {
			if partition.State != k8s.StateDeleting {
				continue
			}
			var updatedAt time.Time
			if partition.UpdatedAt != nil {
				updatedAt = partition.UpdatedAt.Time
			}
			if updatedAt.After(newestDeletingAt) {
				newestDeletingAt = updatedAt
			}
			if partition.NodeID == nodeID {
				deletingUpdatedAt[partition.PartitionUUID] = updatedAt
			}
		}
		// A record runs through the same per-UUID rules as a Deleting entry, aged by the volume's newest
		// Deleting stamp: DeleteVolume's, as an entry Deleting before it keeps its older stamp.
		erasableUpdatedAt := maps.Clone(deletingUpdatedAt)
		for _, record := range volumeCR.Status.QuarantinedPartitions {
			if volumeCR.Status.Phase != k8s.PhaseDeleting || record.NodeID != nodeID {
				continue
			}
			_, isEntry := erasableUpdatedAt[record.PartitionUUID]
			if isEntry {
				continue
			}
			erasableUpdatedAt[record.PartitionUUID] = newestDeletingAt
		}
		if len(erasableUpdatedAt) == 0 {
			garbageCollectEmptyDeletingCR(volCtx, k8sClient, nodeID, volumeLock, volumeCR)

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

		// Same scan FindPartitionsByVolumeID just read (a cache hit under the
		// per-volume lock): decide once per volume whether a miss in
		// partitionByUUID can be trusted to mean "gone from the kernel".
		devices, err := devicecache.GetDevices(volCtx)
		if err != nil {
			volumeLock.Unlock(volumeCR.Name)

			continue
		}
		unidentifiedLocalPartition := hasUnidentifiedLocalPartition(devices)
		memberMissingTimeout := k8s.GetMemberMissingTimeout(volumeCR)

		removedPartitions := make([]blkid.DeviceInfo, 0, len(erasableUpdatedAt))
		for uuid, updatedAt := range erasableUpdatedAt {
			partition, present := partitionByUUID[uuid]
			if !present && unidentifiedLocalPartition {
				// The miss proves nothing: a local partition went unidentified
				// this scan and may be this very one, still on disk. Erasing
				// the CR entry would leak it — nothing automatic reclaims a
				// partition without a CR entry — so hold the entry until a scan
				// reads every local partition, for as long as a Missing member
				// is held. Past that, the hold would keep DeleteVolume and the
				// volume's repair waiting on a drive that may never read again:
				// the entry is erased, and a partition it leaves behind is
				// meshstor-cleanup's. An entry with no timestamp has no age.
				if updatedAt.IsZero() || time.Since(updatedAt) < memberMissingTimeout {
					csilog.LogWarningS(volCtx,
						"skipping CR-only cleanup: a local partition's identity is unreadable this scan and may be this entry's",
						"partitionUUID", uuid,
					)

					continue
				}
				csilog.LogWarningS(volCtx,
					"CR-only cleanup past the member-missing timeout: a local partition's identity is still unreadable and may be this entry's, left on disk for meshstor-cleanup",
					"partitionUUID", uuid, "deletingSince", updatedAt,
				)
			}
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
			if volume.HoldSplitBrainCopy(volCtx, k8sClient, volumeCR.Name, nodeID, &partition) {
				continue
			}
			err = volume.RemoveLocalPartition(volCtx, &partition, nodeID, volumeCR)
			if err != nil {
				if parentDiskGPTGone(ctx, k8sClient, nodeID, partition.ParentName, err) {
					// The parent disk's GPT is gone, so the on-disk partition
					// cannot exist: reap the CR entry to unblock DeleteVolume
					// instead of retrying ErrDiskNotGPT forever.
					devicecache.Invalidate(volCtx)
					csilog.LogWarningS(volCtx, "reaping partition entry: parent disk GPT absent and node-device CR gone", "partition", nvmeof.NicePartitionName(partition, nodeID))
					removedPartitions = append(removedPartitions, partition)

					continue
				}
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

// RemoveExpiredRequestedPartitions removes this node's requests on volumes
// another node owns once that owner no longer counts them (k8s.IsExpiredRequest:
// still Requested, no PartitionUUID, stamped at least memberRequestedTimeout ago).
// Left in the CR, such an entry keeps this node out of the owner's selection
// for good, and a NodeStage of the volume can wait out its full connection
// timeout for it.
//
// The node that holds the entries removes them, right after its own carve
// attempt, so a request it can fill this tick is filled, not removed. The
// removal never touches the disk. If this node carved a partition for one of
// these requests but did not record it, that partition is left with no CR
// entry: it was never exported or an array member and holds no data, so the
// cost is capacity, until meshstor-cleanup reclaims it or a later request to
// this node adopts it. A NodeStage on this node claims the volume before it
// carves, and RemoveVolumeExpiredRequests refuses a volume this node owns on
// a fresh read, so the step needs no volume lock.
//
// Even a clock running ahead of the owner's can remove only a request this
// node did not carve this tick. With clocks in step the owner asks again at
// most once per timeout. A holder clock ahead of the owner's shortens that
// cycle by its lead, down to once per tick when the lead reaches the timeout;
// that costs API writes and log lines, not data.
func RemoveExpiredRequestedPartitions(ctx context.Context, k8sClient *k8s.Client, nodeID string, volumeCRs []meshstorv1.MeshStorVolume) {
	for index := range volumeCRs {
		volumeCR := &volumeCRs[index]
		volCtx := csilog.ContextEnrichPVC(ctx, volumeCR.Name)
		if !k8s.IsAnotherNodesLiveVolume(volumeCR, nodeID) {
			continue
		}
		cutoff := time.Now().Add(-k8s.GetMemberRequestedTimeout(volumeCR))
		if !slices.ContainsFunc(volumeCR.Status.Partitions, func(partition meshstorv1.MeshStorVolumePartition) bool {
			return k8s.IsExpiredRequest(partition, nodeID, cutoff)
		}) {
			continue
		}

		removed, err := k8sClient.RemoveVolumeExpiredRequests(volCtx, volumeCR.Name, nodeID, cutoff)
		if err != nil {
			csilog.LogErrorS(volCtx, err, "failed to remove expired partition requests")

			continue
		}
		if removed > 0 {
			csilog.LogInfoS(volCtx, "removed expired partition requests", "count", removed, "requestedBefore", cutoff)
		}
	}
}

func hasUnidentifiedLocalPartition(devices []blkid.DeviceInfo) bool {
	return slices.ContainsFunc(devices, func(device blkid.DeviceInfo) bool {
		return device.DeviceType == blkid.TypePartition && device.DeviceTransport != blkid.TransportNVMEoF && device.MediaUnreadable
	})
}

// parentDiskGPTGone reports whether a Deleting partition's parent disk has
// genuinely lost its GPT, so the partition entry can be reaped from the volume
// CR. It requires two independent signals to agree: removeErr is ErrDiskNotGPT
// (returned by RemovePartition only after its holder check passes, so nothing
// live uses the partition) AND the disk's MeshStorNodeDevice CR is absent —
// UpdateDeviceStats prunes that CR for any disk whose GPT the device scan
// cannot read, making absence the settled, non-transient confirmation. It also
// prunes it for a disk that refuses writes, whose GPT the scan does not read;
// while the disk refuses writes no write can be midway through the table, so a
// non-GPT read there is not a torn one either. It fails closed: a non-GPT
// error, a failed list, or a still-present CR (a transient torn read) returns
// false so the caller keeps retrying.
func parentDiskGPTGone(ctx context.Context, k8sClient *k8s.Client, nodeID, parentName string, removeErr error) bool {
	if !errors.Is(removeErr, goparted.ErrDiskNotGPT) {
		return false
	}
	nodeDevices, err := k8sClient.ListNodeDevices(ctx)
	if err != nil {
		return false
	}
	_, present := nodeDevices[nodeID+"-"+parentName]

	return !present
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

// deletingDrainWait is how long the owner holds a replacement request back
// for a Deleting partition that its node has yet to remove. A removal takes a
// tick or two. One still pending after this long is not finishing on its own
// (the partition has a holder, or its drive refuses writes), and the volume
// must not stay a copy short for as long as that lasts. The entry stays in
// the CR until its node removes the partition, which keeps that node out of
// the selection for the new copy.
const deletingDrainWait = 3 * time.Minute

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

//nolint:cyclop,funlen,gocognit,gocyclo // state machine with clear linear steps
func requestMissingPartitionsForVolume(
	ctx context.Context,
	k8sClient *k8s.Client,
	volumeCR *meshstorv1.MeshStorVolume,
	localNodeID string,
	nodes map[string]nodeinfo.NodeInfo,
) error {
	volCtx := csilog.ContextEnrichPVC(ctx, volumeCR.Name)
	timeout := k8s.GetMemberMissingTimeout(volumeCR)
	requestedTimeout := k8s.GetMemberRequestedTimeout(volumeCR)
	now := time.Now()

	// Step 1: Expire timed-out Missing partitions to StateDeleting — unless
	// volume.ExpiredMissingState holds them (no serving array on the owner, or
	// the member is back in it) or marks them StateWantReplacement (the member
	// is in the array but unidentifiable, so the data is copied off it before it
	// is retired). Each transition is applied immediately via intent-owner SSA
	// so ownership of the (nodeID, nvmeofNamespaceID) State is stolen from
	// observed.
	for i := range volumeCR.Status.Partitions {
		partition := &volumeCR.Status.Partitions[i]
		if partition.State != k8s.StateMissing {
			continue
		}
		if partition.UpdatedAt == nil || now.Sub(partition.UpdatedAt.Time) < timeout {
			continue
		}
		expiredState := volume.ExpiredMissingState(volCtx, volumeCR, *partition)
		if expiredState == k8s.StateMissing {
			csilog.LogWarningS(volCtx, "missing partition timed out but cannot be shown absent; holding it",
				"partition", nvmeof.NiceMeshstorPartitionName(*partition))

			continue
		}
		csilog.LogInfoS(volCtx, "missing partition timed out, marking it",
			"partition", nvmeof.NiceMeshstorPartitionName(*partition), "state", expiredState)
		partition.State = expiredState
		partition.UpdatedAt = &metav1.Time{Time: now}
		err := k8sClient.ApplyVolumeIntentPartition(volCtx, volumeCR.Name, *partition)
		if err != nil {
			return err
		}
	}

	// Step 2: Count active partitions (not Deleting, not Replacing, not
	// WantReplacement: a member marked for eviction is a copy on its way out,
	// and a member the expiry above marked has nothing else of its node
	// Deleting — the mark itself must open the deficit its replacement fills)
	activePerNode := make(map[string]map[int]string, 0)
	requestsPerNode := make(map[string]int, 0)
	var expiredRequestNodes []string
	hasReplacing := false
	for _, partition := range volumeCR.Status.Partitions {
		if partition.State == k8s.StateDeleting || partition.State == k8s.StateWantReplacement {
			continue
		}
		if partition.State == k8s.StateReplacing {
			hasReplacing = true
			continue
		}
		// A copy still being zeroed on another node counts only while that
		// node keeps stamping it. One it stopped stamping is not arriving: it
		// opens the deficit like an expired request, and its node gives the
		// partition up (ExpireStaleCreatingPartitions).
		if partition.NodeID != localNodeID && k8s.IsStaleCreating(partition, now.Add(-requestedTimeout)) {
			if !slices.Contains(expiredRequestNodes, partition.NodeID) {
				expiredRequestNodes = append(expiredRequestNodes, partition.NodeID)
			}

			continue
		}
		if partition.State == k8s.StateRequested {
			credited := partition.NodeID != localNodeID && partition.UpdatedAt != nil &&
				now.Sub(partition.UpdatedAt.Time) < requestedTimeout
			if credited {
				requestsPerNode[partition.NodeID]++
				if activePerNode[partition.NodeID] == nil {
					activePerNode[partition.NodeID] = make(map[int]string) // visit it in Step 3 so the credit applies
				}
			}
			if !credited && partition.NodeID != localNodeID && !slices.Contains(expiredRequestNodes, partition.NodeID) {
				expiredRequestNodes = append(expiredRequestNodes, partition.NodeID)
			}
		}

		// An entry without a parsable UUID holds no member to count. A
		// Requested one is counted above instead, as a credit toward its
		// node's copy, but only for another node and only while younger than
		// memberRequestedTimeout: the owner's own requests can be filled only
		// by a future NodeStage, and a node that never carves must not be
		// waited on forever. Any other such entry is broken and ignored.
		yy, yyOK := volumeid.PartitionUUIDSeq(partition.PartitionUUID)
		if !yyOK {
			continue
		}
		if activePerNode[partition.NodeID] == nil {
			activePerNode[partition.NodeID] = make(map[int]string)
		}
		activePerNode[partition.NodeID][yy] = partition.State
	}

	// Step 3: Compute deficit
	nodesWithFullCopy := 0
	deficitNode := make(map[string]bool, 0)
	for nodeID := range activePerNode {
		missing := 0
		// YY (PartitionUUIDSeq) is 1-based: a complete copy holds one member for
		// every column yy in [1, stripeWidth]. A node is a full copy only
		// when it covers all of them.
		for yy := 1; yy <= volumeCR.Spec.StripeWidth; yy++ {
			_, found := activePerNode[nodeID][yy]
			if !found {
				missing++
			}
		}

		missing -= requestsPerNode[nodeID]
		if missing <= 0 {
			nodesWithFullCopy++
			continue
		}

		deficitNode[nodeID] = true

		if nodeID == localNodeID {
			csilog.LogErrorS(volCtx, nil, "local node lacks a full copy; please evict the pod to another node")
		}
	}
	deficit := volumeCR.Spec.ReplicaCount - nodesWithFullCopy
	if deficit <= 0 {
		return markDoomedCopySurvivors(volCtx, k8sClient, volumeCR, deficitNode)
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
	// so proceed with the append. The wait ends after deletingDrainWait: an
	// entry Deleting for longer, or with no timestamp to age it by, is not
	// waited for either.
	for _, partition := range volumeCR.Status.Partitions {
		if partition.State != k8s.StateDeleting {
			continue
		}
		nodeInfoEntry, present := nodes[partition.NodeID]
		if !present {
			continue
		}
		if !nodeInfoEntry.CanCleanupDeletions() {
			continue
		}
		if partition.UpdatedAt == nil || now.Sub(partition.UpdatedAt.Time) >= deletingDrainWait {
			csilog.LogWarningS(volCtx, "not waiting for a Deleting partition any longer: its node has not removed it",
				"partition", nvmeof.NiceMeshstorPartitionName(partition), "deletingSince", partition.UpdatedAt)

			continue
		}

		return nil
	}

	// Steps 5-7: Select nodes and append StateRequested entries
	return selectAndRequestPartitions(volCtx, k8sClient, volumeCR, localNodeID, nodes, deficit, deficitNode, expiredRequestNodes, now)
}

//nolint:funlen,revive // argument-limit: steps 5-7 need the whole Step 1-3 state
func selectAndRequestPartitions(
	volCtx context.Context,
	k8sClient *k8s.Client,
	volumeCR *meshstorv1.MeshStorVolume,
	localNodeID string,
	nodes map[string]nodeinfo.NodeInfo,
	deficit int,
	deficitNode map[string]bool,
	expiredRequestNodes []string,
	now time.Time,
) error {
	// Step 5: Score and select nodes, excluding every node that already holds a
	// member of this volume (mirror anti-affinity). This covers pre-mount entries
	// too (empty/undecodable UUID), so an in-flight node is never re-selected.
	excludedNodes := make(map[string]bool, len(volumeCR.Status.Partitions))
	for _, p := range volumeCR.Status.Partitions {
		excludedNodes[p.NodeID] = true
	}

	partitionSize, err := k8s.GetPartitionCapacityBytes(volumeCR)
	if err != nil {
		return err
	}

	nodeScores := nodeinfo.ScoreNodes(volCtx, nodes, localNodeID, partitionSize, volumeCR.Spec.StripeWidth, volumeCR.Spec.SectorSize)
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
	// Full copy per node: a fresh node always gets one member of every column
	// (a complete, column-key-aligned copy), never a partial subset, so a
	// single survivor node can rebuild a degraded array (HA invariant). Open one
	// fresh node per missing copy (deficit).
	requestedNodes := 0
	for _, selectedNode := range rankedNodeIDs {
		if requestedNodes >= deficit {
			break
		}
		for driveIndex := range volumeCR.Spec.StripeWidth {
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
		}
		requestedNodes++
	}
	csilog.LogInfoS(volCtx, "requested missing partition copies",
		"deficit", deficit, "copies", requestedNodes, "expiredRequests", expiredRequestNodes)
	// The target finds its volumes by node label, so without this it sees the request only after the owner's next stats poll.
	// This is a label write on the CR metadata, not a partition-entry write.
	if requestedNodes > 0 {
		err := k8sClient.UpdateVolumeNodeLabels(volCtx, volumeCR)
		if err != nil {
			csilog.LogWarningS(volCtx, "failed to relabel volume after requesting partitions; the kubelet stats poll will relabel it", "error", err)
		}
	}

	return markDoomedCopySurvivors(volCtx, k8sClient, volumeCR, deficitNode)
}

// markDoomedCopySurvivors marks the data-bearing members of every deficit node
// WantReplacement. It is called after a request is written and at deficit <= 0.
func markDoomedCopySurvivors(volCtx context.Context, k8sClient *k8s.Client, volumeCR *meshstorv1.MeshStorVolume, deficitNode map[string]bool) error {
	// Mark the surviving members of doomed copies for eviction, after the fresh
	// replacement copies are provisioned or counted. Only data-bearing members
	// ({Syncing, Synced, Faulty}) of a deficit node are markable: a pre-mount or
	// empty-UUID entry has no kernel member to evict, and a Spare must not be
	// steered (it is not a real copy). Both remote and local survivors are
	// marked: a doomed-local copy cannot be healed in place, so its survivor is
	// relocated onto the fresh remote copy (the operator is asked to reschedule
	// the pod, see the deficit log above), and the WantReplacement pre-pass now
	// matches local members too. Marking is intent only; the kernel keeps the
	// old member until its replacement is in-sync, so redundancy never drops.
	// It also runs once a replacement copy is counted, because the tick that
	// requested the copy may not have been able to mark.
	markable := []string{k8s.StateSyncing, k8s.StateSynced, k8s.StateFaulty}
	for _, partition := range volumeCR.Status.Partitions {
		if !deficitNode[partition.NodeID] {
			continue
		}
		if partition.PartitionUUID == "" {
			continue
		}
		if !slices.Contains(markable, partition.State) {
			continue
		}
		err := k8sClient.RequestVolumePartitionStateUpdate(volCtx, volumeCR, partition.PartitionUUID, k8s.StateWantReplacement)
		if err != nil {
			return err
		}
	}

	return nil
}
