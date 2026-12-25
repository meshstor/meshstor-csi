// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/samber/lo"
	"k8s.io/apimachinery/pkg/types"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/network"
	"github.com/meshstor/meshstor-csi/internal/nodeinfo"
	"github.com/meshstor/meshstor-csi/internal/nvmeof"
	"github.com/meshstor/meshstor-csi/internal/volumeid"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/pkg/csilog"
)

//nolint:gochecknoglobals // tunable from tests; see transport_test.go
var (
	// PartitionConnectionTimeout is NodeStageVolume's wait: room for a remote
	// partition to be zeroed and exported after an owner change.
	PartitionConnectionTimeout = 90 * time.Second
	// selfHealConnectionTimeout is the NodePublishVolume self-heal's wait: it
	// only waits for the namespaces of nodes that already export to this one.
	// The last namespace of an import read at most 8 s after nvme connect
	// returned (kernel 7.0, 1024 namespaces next to 30 imports of 68), and the
	// wait lists it within about 18 s.
	selfHealConnectionTimeout       = 30 * time.Second
	partitionConnectionPollInterval = 1 * time.Second
	staleDisconnectSettleTime       = 1 * time.Second
)

// K8sVolumeGetter is the subset of k8s.Client needed by WaitForPartitionsConnected:
// the volume CR it polls and the authentication Secret every connect reads.
type K8sVolumeGetter interface {
	GetVolume(ctx context.Context, name string) (*meshstorv1.MeshStorVolume, error)
	GetNVMeoFAuthenticationKeys(ctx context.Context, secretName types.NamespacedName) (nvmeof.AuthenticationKeys, error)
}

//nolint:funlen // it is long, but still readable
func ConnectRemotePartitions(
	ctx context.Context,
	volumeCRs []meshstorv1.MeshStorVolume,
	localNodeID string,
	nodes map[string]nodeinfo.NodeInfo,
	keys nvmeof.AuthenticationKeys,
) ([]blkid.DeviceInfo, []blkid.DeviceInfo, error) {
	err := ImportPartitions(ctx, volumeCRs, localNodeID, nodes, keys)
	if err != nil {
		return []blkid.DeviceInfo{}, []blkid.DeviceInfo{}, err
	}

	crPartitionsByNamespaceID := make(map[uint32][]meshstorv1.MeshStorVolumePartition, 0)
	for _, volumeCR := range volumeCRs {
		if volumeCR.Status.NodeName != localNodeID {
			continue
		}
		for _, remotePartition := range volumeCR.Status.Partitions {
			if !slices.Contains(k8s.MountablePartitionStates, remotePartition.State) {
				continue
			}
			crPartitionsByNamespaceID[remotePartition.NVMEoFNamespaceID] = append(crPartitionsByNamespaceID[remotePartition.NVMEoFNamespaceID], remotePartition)
		}
	}

	mountedPartitions, err := devicecache.GetDevices(ctx)
	if err != nil {
		return []blkid.DeviceInfo{}, []blkid.DeviceInfo{}, err
	}
	emptyPartitions := make([]blkid.DeviceInfo, 0, len(mountedPartitions))
	nonEmptyPartitions := make([]blkid.DeviceInfo, 0, len(mountedPartitions))
	for _, mountedPartition := range mountedPartitions {
		if !volumeid.IsMeshstorRemotePartition(mountedPartition) {
			continue
		}
		crPartitions, found := crPartitionsByNamespaceID[mountedPartition.NVMEoFNamespaceID]
		if !found {
			continue
		}
		if len(mountedPartition.Holders) > 0 {
			continue
		}
		remoteNodeID := nvmeof.ParseRemoteNodeIDFromNQN(mountedPartition.NVMEoFQualifiedName)
		if remoteNodeID == "" {
			continue
		}

		found = slices.ContainsFunc(crPartitions, func(partition meshstorv1.MeshStorVolumePartition) bool {
			return partition.NodeID == remoteNodeID && partition.PartitionUUID == mountedPartition.PartitionUUID
		})
		if !found {
			continue
		}

		_, err = nvmeof.MeasureControllerLatency(ctx, mountedPartition.Name)
		if err != nil {
			csilog.LogErrorS(ctx, err, "failed to measure controller latency", "partition", mountedPartition.Name)
			continue
		}

		superblock, err := mountedPartition.ExamineMDSuperblock(ctx)
		if err != nil {
			csilog.LogErrorS(ctx, err, "failed to examine NVMEoF partition MD superblock", "partition", mountedPartition.Name)
			continue
		}
		switch {
		case superblock.Events == blkid.EventsUnknown: // a foreign superblock: neither assembled nor overwritten as a spare
			csilog.LogErrorS(ctx, nil, "NVMEoF partition has no readable events counter; skipping", "partition", mountedPartition.Name)
		case superblock.Events > 0 && superblock.GetSuperblockSlot() >= 0:
			nonEmptyPartitions = append(nonEmptyPartitions, mountedPartition)
		default: // blank, or a spare-role superblock that holds no data
			emptyPartitions = append(emptyPartitions, mountedPartition)
		}
	}

	return emptyPartitions, nonEmptyPartitions, nil
}

// WaitForPartitionsConnected polls until every remote member on a Ready node
// is connected via NVMe-oF, or timeout elapses. On a new array (no
// Spec.FormattedAt) it also waits for a member that is still zeroing: a remote
// Creating slot its node still stamps, like a Requested one, and a local
// partition of localPartitions whose zeroing worker is still registered; a
// slot the node stopped stamping (k8s.IsStaleCreating) is not coming and is
// left out. On a new array whose local copy is zeroed it also returns once the
// only members missing are remote copies still requested or zeroing that have
// had PartitionConnectionTimeout from the later of that moment and their
// request, the time the create gate
// (PendingZeroingMembers) holds the create for them. The wait is advisory:
// AssembleMDDevice's gate judges freshness, and the create gate refuses on a
// local partition still CREATING when read again after the wait, and on a
// remote copy on its way that the wait's own deadline cut short of that time.
// Returns whatever was last observed at timeout; only initial CR fetch /
// Connect errors propagate. Every poll reads the authentication keys afresh,
// so a Secret rotated mid-wait is never connected with a stale key; a poll
// without readable keys connects nothing, and so does the final attempt,
// which then returns no CR.
//
//nolint:funlen,gocognit // one poll loop whose stop rules read in order; long, but still readable
func WaitForPartitionsConnected(
	ctx context.Context,
	k8sClient K8sVolumeGetter,
	volumeID string,
	localNodeID string,
	nodes map[string]nodeinfo.NodeInfo,
	authenticationSecret types.NamespacedName,
	localPartitions []blkid.DeviceInfo,
	timeout time.Duration,
) ([]blkid.DeviceInfo, []blkid.DeviceInfo, *meshstorv1.MeshStorVolume) {
	csilog.LogInfoS(ctx, "waiting for partitions to connect or finish zeroing")
	deadline := time.Now().Add(timeout)
	// The latest request among the copies waited for. It is kept across the
	// polls: the node that carves a requested copy stamps the slot anew.
	var requestedAt time.Time
	// Whether the last poll found every remote partition connected and waited
	// only for this node's partitions to be zeroed.
	waitedForLocalZeroing := false

	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			csilog.LogWarningS(ctx, "context cancelled during partition connection wait")
			return nil, nil, nil
		}

		time.Sleep(partitionConnectionPollInterval)

		volumeCR, err := k8sClient.GetVolume(ctx, volumeID)
		if err != nil {
			csilog.LogWarningS(ctx, "failed to re-fetch volume CR during partition connection wait", "error", err)
			continue
		}

		keys, err := k8sClient.GetNVMeoFAuthenticationKeys(ctx, authenticationSecret)
		if err != nil {
			csilog.LogWarningS(ctx, "NVMe-oF authentication keys unavailable during partition connection wait", "error", err)
			continue
		}

		devicecache.Invalidate(ctx)
		emptyPartitions, nonEmptyPartitions, err := ConnectRemotePartitions(ctx, []meshstorv1.MeshStorVolume{*volumeCR}, localNodeID, nodes, keys)
		if err != nil {
			csilog.LogWarningS(ctx, "failed to connect remote partitions during wait", "error", err)
			return nil, nil, nil
		}

		// Every remote member that can connect must be connected: one on a node
		// that is not Ready cannot, and a Replacing leftover must not stall
		// every stage; a copy either of them holds alone is the gate's business.
		// A member of a new array still zeroing connects once its node has
		// zeroed and exported it, so a zero that ends within the wait joins
		// this Stage; one its node stopped stamping is not arriving.
		// A member counts as connected only by its own partition: a listed
		// Replacing leftover or partition of a node that is not Ready never
		// stands in for one still missing.
		awaitsZeroing := volumeCR.Spec.FormattedAt.IsZero()
		now := time.Now()
		connectedUUIDs := make(map[string]bool, len(emptyPartitions)+len(nonEmptyPartitions))
		for _, partition := range slices.Concat(emptyPartitions, nonEmptyPartitions) {
			connectedUUIDs[partition.PartitionUUID] = true
		}
		missingCount := 0
		missingMountableCount := 0
		for _, partition := range volumeCR.Status.Partitions {
			if !isComingRemotePartition(partition, volumeCR, localNodeID, nodes, now) {
				continue
			}
			if isPartitionRequestedAfter(partition, requestedAt) {
				requestedAt = partition.UpdatedAt.Time
			}
			if connectedUUIDs[partition.PartitionUUID] {
				continue
			}
			missingCount++
			if slices.Contains(k8s.MountablePartitionStates, partition.State) {
				missingMountableCount++
			}
		}
		if missingCount > 0 {
			waitedForLocalZeroing = false
			// A new array gives a remote copy still requested or zeroing the
			// timeout from the later of this node's copy being zeroed and its
			// request, as the create gate does: past both the gate no longer
			// holds the create for it, so this poll was the last attempt. A
			// mountable copy still to connect keeps the wait going to its
			// deadline: its node exports it within a reconcile pass. So does a
			// node without a zeroed copy to count from.
			zeroedAt := localCopyZeroedAt(volumeCR, localPartitions, localNodeID, now)
			remoteTimeIsUp := !zeroedAt.IsZero() && now.Sub(zeroedAt) >= PartitionConnectionTimeout && now.Sub(requestedAt) >= PartitionConnectionTimeout
			if awaitsZeroing && missingMountableCount == 0 && remoteTimeIsUp {
				csilog.LogWarningS(ctx, "remote partitions still not zeroed a timeout after the local ones, proceeding with available partitions")

				return emptyPartitions, nonEmptyPartitions, volumeCR
			}

			continue
		}
		// A local partition of a new array is a member to come while its
		// worker is registered, zeroing or queued for its drive; it reads
		// ready once the worker is done, so the caller reads it again after
		// the wait.
		zeroingLocally := slices.ContainsFunc(localPartitions, func(partition blkid.DeviceInfo) bool {
			_, _, running := ZeroingProgress(partition.PartitionUUID)

			return running
		})
		if awaitsZeroing && zeroingLocally {
			waitedForLocalZeroing = true

			continue
		}

		return emptyPartitions, nonEmptyPartitions, volumeCR
	}

	// Timeout reached - attempt one final connection with whatever partitions are available
	timeoutMessage := "timed out waiting for remote partitions, proceeding with available partitions"
	if waitedForLocalZeroing {
		timeoutMessage = "timed out waiting for local partitions to finish zeroing"
	}
	csilog.LogWarningS(ctx, timeoutMessage)
	volumeCR, err := k8sClient.GetVolume(ctx, volumeID)
	if err != nil {
		csilog.LogWarningS(ctx, "failed to re-fetch volume CR after timeout", "error", err)
		return nil, nil, nil
	}
	keys, err := k8sClient.GetNVMeoFAuthenticationKeys(ctx, authenticationSecret)
	if err != nil {
		csilog.LogWarningS(ctx, "NVMe-oF authentication keys unavailable during partition connection wait", "error", err)
		return nil, nil, nil
	}
	devicecache.Invalidate(ctx)
	emptyPartitions, nonEmptyPartitions, err := ConnectRemotePartitions(ctx, []meshstorv1.MeshStorVolume{*volumeCR}, localNodeID, nodes, keys)
	if err != nil {
		csilog.LogWarningS(ctx, "failed to connect remote partitions after timeout", "error", err)
		return nil, nil, nil
	}

	return emptyPartitions, nonEmptyPartitions, volumeCR
}

// isComingRemotePartition reports whether NodeStage waits for partition to
// connect before it builds the array: an awaited remote partition
// (isAwaitedRemotePartition) that is Requested, mountable or, on a new array,
// still zeroing on a node that stamps it; one its node stopped stamping
// (k8s.IsStaleCreating) is not arriving. The connection wait and the create
// gate share it, so the gate never refuses for a member the wait passes over.
func isComingRemotePartition(
	partition meshstorv1.MeshStorVolumePartition,
	volumeCR *meshstorv1.MeshStorVolume,
	localNodeID string,
	nodes map[string]nodeinfo.NodeInfo,
	now time.Time,
) bool {
	if !isAwaitedRemotePartition(partition, localNodeID, nodes) {
		return false
	}
	staleBefore := now.Add(-k8s.GetMemberRequestedTimeout(volumeCR))
	stillZeroing := volumeCR.Spec.FormattedAt.IsZero() && partition.State == k8s.StateCreating && !k8s.IsStaleCreating(partition, staleBefore)

	return partition.State == k8s.StateRequested || stillZeroing || slices.Contains(k8s.MountablePartitionStates, partition.State)
}

// isAwaitedRemotePartition reports whether NodeStage waits on partition
// before it builds the array: a partition of another node that is Ready,
// unless it is a Replacing leftover, which must not stall every stage, or a
// Deleting or Unknown partition, which is not a member to come.
func isAwaitedRemotePartition(partition meshstorv1.MeshStorVolumePartition, localNodeID string, nodes map[string]nodeinfo.NodeInfo) bool {
	skippedStates := []string{k8s.StateReplacing, k8s.StateDeleting, k8s.StateUnknown}

	return partition.NodeID != localNodeID && nodes[partition.NodeID].Ready && !slices.Contains(skippedStates, partition.State)
}

// isPartitionRequestedAfter reports whether partition was requested after
// moment. Its request time is the stamp of the slot while it reads Requested:
// the node that carves the partition stamps the slot anew.
func isPartitionRequestedAfter(partition meshstorv1.MeshStorVolumePartition, moment time.Time) bool {
	return partition.State == k8s.StateRequested && partition.UpdatedAt != nil && partition.UpdatedAt.After(moment)
}

// LogConnectedPartitions emits the empty/non-empty partition log lines for
// the connected-partition slices returned by ConnectRemotePartitions.
// Centralized so every call site (WaitForPartitionsConnected and
// AddImportedPartitions) produces identical output.
func LogConnectedPartitions(ctx context.Context, emptyPartitions, nonEmptyPartitions []blkid.DeviceInfo, localNodeID string) {
	emptyNames := lo.Map(emptyPartitions, func(p blkid.DeviceInfo, _ int) string { return nvmeof.NicePartitionName(p, localNodeID) })
	if len(emptyNames) > 0 {
		csilog.LogInfoS(ctx, "empty remote partitions", "partitions", emptyNames)
	}
	nonEmptyNames := lo.Map(nonEmptyPartitions, func(p blkid.DeviceInfo, _ int) string { return nvmeof.NicePartitionName(p, localNodeID) })
	if len(nonEmptyNames) > 0 {
		csilog.LogInfoS(ctx, "non-empty remote partitions", "partitions", nonEmptyNames)
	}
}

//nolint:funlen,gocognit // it is long, but still readable
func ImportPartitions(
	ctx context.Context,
	volumeCRs []meshstorv1.MeshStorVolume,
	localNodeID string,
	nodes map[string]nodeinfo.NodeInfo,
	keys nvmeof.AuthenticationKeys,
) error {
	// Get partitions for importing
	partitionsForImporting := make([]nvmeof.Partition, 0)
	for _, volumeCR := range volumeCRs {
		if volumeCR.Status.NodeName != localNodeID {
			continue
		}
		volCtx := csilog.ContextEnrichPVC(ctx, volumeCR.Name)
		for _, remotePartition := range volumeCR.Status.Partitions {
			if remotePartition.NodeID == localNodeID {
				continue
			}
			if !slices.Contains(k8s.MountablePartitionStates, remotePartition.State) {
				continue
			}
			remoteNode, found := nodes[remotePartition.NodeID]
			if !found {
				// TODO: request new remote partition to be created here
				csilog.LogWarningS(volCtx, "remote node is not found, skipping partition import", "remoteNodeID", remotePartition.NodeID)
				continue
			}
			transport, localAddress, remoteAddress, found := network.GetTransportAndAddresses(
				nodes[localNodeID].RDMAAddresses, remoteNode.RDMAAddresses,
				nodes[localNodeID].TCPAddresses, remoteNode.TCPAddresses,
			)
			if !found {
				csilog.LogErrorS(
					volCtx, nil, "failed to find addresses which have connectivity",
					"localNodeID", localNodeID,
					"remoteNodeID", remotePartition.NodeID,
					"localNodeRDMAAddresses", nodes[localNodeID].RDMAAddresses,
					"remoteNodeRDMAAddresses", nodes[remotePartition.NodeID].RDMAAddresses,
					"localNodeTCPAddresses", nodes[localNodeID].TCPAddresses,
					"remoteNodeTCPAddresses", nodes[remotePartition.NodeID].TCPAddresses,
				)

				continue
			}
			partitionsForImporting = append(partitionsForImporting, nvmeof.Partition{
				RemoteNodeID:      remotePartition.NodeID,
				PartitionUUID:     remotePartition.PartitionUUID,
				NVMEoFNamespaceID: remotePartition.NVMEoFNamespaceID,
				NVMEoFTransport:   transport,
				RemoteAddress:     remoteAddress,
				LocalAddress:      localAddress,
			})
		}
	}

	// List connected subsystems
	connectedSubsystems, err := nvmeof.ListConnectedSubsystems()
	if err != nil {
		return err
	}

	// Get mounted partitions
	mountedPartitions, err := devicecache.GetDevices(ctx)
	if err != nil {
		return err
	}

	// Extract connected node IDs from mounted partitions and connected subsystems
	connectedNodeIDs := make([]string, 0, len(mountedPartitions))
	for _, mountedPartition := range mountedPartitions {
		if !volumeid.IsMeshstorRemotePartition(mountedPartition) {
			continue
		}
		connectedNodeID := nvmeof.ParseRemoteNodeIDFromNQN(mountedPartition.NVMEoFQualifiedName)
		if connectedNodeID == "" {
			continue
		}
		connectedNodeIDs = append(connectedNodeIDs, connectedNodeID)
	}
	for subsystemNQN := range connectedSubsystems {
		connectedNodeID := nvmeof.ParseRemoteNodeIDFromNQN(subsystemNQN)
		if connectedNodeID == "" {
			continue
		}
		if slices.Contains(connectedNodeIDs, connectedNodeID) {
			continue
		}
		connectedNodeIDs = append(connectedNodeIDs, connectedNodeID)
	}

	// Get partitions to connect
	partitionsToConnect := make([]nvmeof.Partition, 0, len(partitionsForImporting))
	partitionsNamesToConnect := make([]string, 0, len(partitionsForImporting))
	for _, partitionForImporting := range partitionsForImporting {
		if slices.Contains(connectedNodeIDs, partitionForImporting.RemoteNodeID) {
			continue
		}
		// A connect without keys cannot authenticate, so a keyless tick attempts
		// no connect (remotes already connected were skipped above); the next
		// tick with keys connects.
		subsystemQualifiedName := nvmeof.SubsystemQualifiedName(partitionForImporting.NVMEoFTransport, partitionForImporting.RemoteNodeID, localNodeID)
		if keys == (nvmeof.AuthenticationKeys{}) && !lo.HasKey(connectedSubsystems, subsystemQualifiedName) {
			continue
		}
		partitionsToConnect = append(partitionsToConnect, partitionForImporting)
		partitionsNamesToConnect = append(partitionsNamesToConnect, nvmeof.NiceNVMEoFPartitionName(partitionForImporting))
	}
	if len(partitionsToConnect) == 0 {
		return nil
	}
	csilog.LogInfoS(ctx, "partitions to connect", "partitionsToConnect", partitionsNamesToConnect)

	// Connect partitions
	devicesChanged := false
	// One connection serves every partition of a node, and a connect to a node that
	// does not answer takes about 3 s, so a node is not tried again after a failure.
	failedNodeIDs := make([]string, 0)
	for _, partitionForImporting := range partitionsToConnect {
		if slices.Contains(failedNodeIDs, partitionForImporting.RemoteNodeID) {
			continue
		}
		subsystemQualifiedName := nvmeof.SubsystemQualifiedName(partitionForImporting.NVMEoFTransport, partitionForImporting.RemoteNodeID, localNodeID)
		deviceName, found := connectedSubsystems[subsystemQualifiedName]
		if found {
			devicesChanged = true
			err = nvmeof.RescanSubsystem(deviceName)
			if err != nil {
				csilog.LogErrorS(ctx, err, "failed to rescan subsystem", "deviceName", deviceName)
				continue
			}
			csilog.LogInfoS(ctx, "rescanned subsystem", "deviceName", deviceName)

			continue
		}
		nvmePort := nvmeof.PortForTransport(partitionForImporting.NVMEoFTransport)
		hostNQN := nvmeof.HostQualifiedName(localNodeID)
		err = nvmeof.Connect(ctx, partitionForImporting.NVMEoFTransport, subsystemQualifiedName, hostNQN, partitionForImporting.RemoteAddress, nvmePort, keys)
		if err != nil {
			if strings.Contains(err.Error(), "already connected") {
				devicesChanged = true
				csilog.LogInfoS(ctx, "node already connected, rescanning subsystems", "nodeID", partitionForImporting.RemoteNodeID)
				rescanErr := rescanSubsystemForNode(ctx, subsystemQualifiedName,
					partitionForImporting.NVMEoFTransport, hostNQN, partitionForImporting.RemoteAddress, nvmePort, keys)
				if rescanErr != nil {
					csilog.LogErrorS(ctx, rescanErr, "failed to rescan already-connected subsystem", "nodeID", partitionForImporting.RemoteNodeID)
				}

				continue
			}
			failedNodeIDs = append(failedNodeIDs, partitionForImporting.RemoteNodeID)
			// Suppress the connect-failure log entirely when the owner is known
			// unhealthy. A cordoned/NotReady/dead owner will legitimately fail to
			// accept imports, and logging a red error every tick drowns out real
			// problems. We still attempt the connect above so recovery is automatic
			// once the owner comes back.
			if nodes[partitionForImporting.RemoteNodeID].ShouldLogImportErrors() {
				csilog.LogErrorS(ctx, err, "failed to connect to node", "nodeID", partitionForImporting.RemoteNodeID)
			}

			continue
		}
		devicesChanged = true
		csilog.LogInfoS(ctx, "connected node", "nodeID", partitionForImporting.RemoteNodeID)
	}
	// A connect, rescan or reconnect can add or remove NVMe-oF block devices the
	// scan taken before it does not show; a connect that failed changed none.
	if devicesChanged {
		devicecache.Invalidate(ctx)
	}

	return nil
}

// rescanSubsystemForNode re-lists connected subsystems and rescans the one
// matching the given subsystem NQN. This handles the case where a subsystem is
// already connected at the kernel level but wasn't detected earlier (e.g. due
// to a race between ListConnectedSubsystems and nvme connect).
// If the subsystem is not found in sysfs despite the kernel reporting "already
// connected", it disconnects the stale controller and reconnects.
func rescanSubsystemForNode(
	ctx context.Context, subsystemNQN string,
	transport, hostNQN, remoteAddress, port string,
	keys nvmeof.AuthenticationKeys,
) error {
	refreshedSubsystems, err := nvmeof.ListConnectedSubsystems()
	if err != nil {
		return err
	}
	deviceName, found := refreshedSubsystems[subsystemNQN]
	if found {
		return nvmeof.RescanSubsystem(deviceName)
	}

	// Stale connection: kernel says "already connected" but subsystem not in sysfs.
	// Disconnect the ghost controller and reconnect.
	csilog.LogWarningS(ctx, "subsystem not found after already-connected error, disconnecting stale connection",
		"subsystemNQN", subsystemNQN)
	disconnectErr := nvmeof.Disconnect(ctx, subsystemNQN)
	if disconnectErr != nil {
		csilog.LogWarningS(ctx, "failed to disconnect stale subsystem, will retry connect on next cycle",
			"subsystemNQN", subsystemNQN, "error", disconnectErr)

		return nil
	}

	// Give the kernel time to fully release the controller after disconnect
	// before attempting to reconnect.
	time.Sleep(staleDisconnectSettleTime)

	return nvmeof.Connect(ctx, transport, subsystemNQN, hostNQN, remoteAddress, port, keys)
}
