// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package csidriver

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/samber/lo"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/mdraid"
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

type nodeServer struct {
	csi.UnimplementedNodeServer

	k8sClient  *k8s.Client
	nodeID     string
	volumeLock volumelock.Map

	// authenticationSecret names the Secret holding the NVMe-oF DH-HMAC-CHAP keys.
	authenticationSecret types.NamespacedName
}

var _ csi.NodeServer = &nodeServer{}

//nolint:gochecknoglobals
var (
	ownerReleaseTimeout      = 30 * time.Second
	ownerReleasePollInterval = 1 * time.Second
)

const selfHealConnectionTimeout = 30 * time.Second

const mdArrayFrozenEventReason = "MDArrayFrozen"

// lastLoggedVolumeCondition deduplicates the "volume condition" log line emitted by NodeGetVolumeStats:
// a new line is printed only when the condition message changes for a given volume.
var lastLoggedVolumeCondition sync.Map //nolint:gochecknoglobals // per-process dedup cache for log suppression

// NodeGetCapabilities get the node capabilities.
func (n *nodeServer) NodeGetCapabilities(ctx context.Context, req *csi.NodeGetCapabilitiesRequest) (*csi.NodeGetCapabilitiesResponse, error) {
	// capabilities are static for this CSI.
	nodeCaps := []csi.NodeServiceCapability_RPC_Type{
		csi.NodeServiceCapability_RPC_STAGE_UNSTAGE_VOLUME,
		csi.NodeServiceCapability_RPC_GET_VOLUME_STATS,
		csi.NodeServiceCapability_RPC_VOLUME_CONDITION,
		csi.NodeServiceCapability_RPC_EXPAND_VOLUME,
	}

	caps := make([]*csi.NodeServiceCapability, 0, len(nodeCaps))
	for _, cap := range nodeCaps {
		csc := &csi.NodeServiceCapability{
			Type: &csi.NodeServiceCapability_Rpc{
				Rpc: &csi.NodeServiceCapability_RPC{
					Type: cap,
				},
			},
		}
		caps = append(caps, csc)
	}

	return &csi.NodeGetCapabilitiesResponse{Capabilities: caps}, nil
}

// NodeStageVolume is called by the CO when a workload
// that wants to use the specified volume is placed (scheduled) on a node.
//
//nolint:funlen,gocognit,gocyclo,maintidx // yes, it is complex, we need to simplify it
func (n *nodeServer) NodeStageVolume(ctx context.Context, req *csi.NodeStageVolumeRequest) (*csi.NodeStageVolumeResponse, error) {
	wrappedErr := n.validateNodeStageVolumeRequest(req)
	if wrappedErr != nil {
		csilog.LogErrorS(ctx, wrappedErr, "failed to validate node stage volume request")
		return nil, wrappedErr
	}

	volumeCR, wrappedErr := n.waitForOwnerRelease(ctx, req.GetVolumeId())
	if wrappedErr != nil {
		return nil, wrappedErr
	}

	wrappedErr = n.volumeLock.Lock(req.GetVolumeId())
	if wrappedErr != nil {
		csilog.LogErrorS(ctx, wrappedErr, "failed to lock volume")
		return nil, wrappedErr
	}
	defer n.volumeLock.Unlock(req.GetVolumeId())

	// Eagerly claim ownership so remote-node reconcilers re-export to this node's NQN on their next Probe tick.
	// An md array this node still runs was assembled under an earlier ownership: it is stopped before the
	// claim, so the early exit below only ever finds one assembled while this node owns the volume.
	if volumeCR.Status.NodeName != n.nodeID {
		err := volume.StopStaleMDDevicesForVolume(ctx, n.k8sClient, n.nodeID, req.GetVolumeId(), req.GetStagingTargetPath())
		if err != nil {
			csilog.LogErrorS(ctx, err, "failed to stop an MD device assembled under an earlier ownership")
			return nil, status.Errorf(codes.Unavailable, "Volume cannot be mounted yet: %v", err)
		}
		err = n.k8sClient.UpdateVolumeNodeName(ctx, volumeCR.Name, n.nodeID)
		if err != nil {
			csilog.LogErrorS(ctx, err, "failed to claim volume node name")
			return nil, status.Errorf(codes.Unavailable, "Failed to claim volume node name: %v", err)
		}
		volumeCR.Status.NodeName = n.nodeID
	}

	// Idempotent early-exit (CSI v1.x §5.1.6): if the MD device for this
	// volume is already assembled, has an in_sync member in every mirror
	// column, and is mounted at staging_target_path, return OK without
	// re-running the pipeline.
	//
	// The lookup returns only such an md array, which is load-bearing: under
	// all-remotes-disconnect scenarios the MD can still be assembled and mounted
	// at staging while every member is faulty. Without it, a kubelet-driven Stage retry
	// (or a probe-eviction-induced pod cycle) would short-circuit here and
	// hand the new pod a fundamentally-broken FS. Falling through to the
	// pipeline lets AssembleMDDevice teardown+rebuild the array via the
	// reconnected remote partitions.
	//
	// FindMDDeviceByVolumeID errors are expected when the device is not yet
	// assembled — treat them as a signal to fall through, not as a hard
	// failure.
	mdDevice, findErr := volume.FindMDDeviceByVolumeID(ctx, req.GetVolumeId())
	if findErr == nil && mdDevice != nil {
		mountPaths, mountErr := volume.MountPathsForDevice(mdDevice.Name)
		if mountErr != nil {
			csilog.LogErrorS(ctx, mountErr, "failed to check MD device mount state", "mdDeviceName", mdDevice.Name)
			return nil, status.Errorf(codes.Unavailable, "Failed to check MD device mount state: %v", mountErr)
		}
		stagingTargetPath := filepath.Clean(req.GetStagingTargetPath())
		if slices.ContainsFunc(mountPaths, func(mountPath string) bool { return filepath.Clean(mountPath) == stagingTargetPath }) {
			csilog.LogInfoS(ctx, "volume already staged at staging target path", "mdDeviceName", mdDevice.Name)
			return &csi.NodeStageVolumeResponse{}, nil
		}
	}

	// The connection wait skips a remote partition an md array holds, so a
	// leftover md array that serves no pod is stopped first.
	err := volume.StopUnservedMDDevicesForVolume(ctx, n.k8sClient, n.nodeID, req.GetVolumeId())
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to stop an MD device that serves no pod")
		return nil, status.Errorf(codes.Unavailable, "Failed to stop an MD device that serves no pod: %v", err)
	}

	nodes, err := nodeinfo.ListNodes(ctx, n.k8sClient, n.nodeID)
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to get nodes info")
		return nil, status.Errorf(codes.Unavailable, "Failed to get nodes info: %v", err)
	}

	// find local partitions (a node can host multiple partitions per volume when StripeWidth > 1)
	localPartitions, err := volumeid.FindPartitionsByVolumeID(ctx, req.GetVolumeId())
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to find partitions by volume ID")
		return nil, status.Errorf(codes.Unavailable, "Failed to find partitions by volume ID: %v", err)
	}
	// Drop kernel partitions whose CR entry is StateDeleting. These are
	// stale survivors from a prior placement on this node — the volume
	// relocated, the new owner failed+removed the partition from MD and
	// flipped its CR state to Deleting, but our reconciler's 10s probe
	// has not yet run the physical-removal pass. Assembling MD with a
	// stale partition would expose pre-relocation data to the next pod.
	localPartitions, staleLocalPartitions := volume.FilterFreshLocalPartitions(ctx, localPartitions, volumeCR, n.nodeID)
	// A StateDeleting partition is still physically present on this node. If we
	// proceeded, CreateLocalPartitions + RequestVolumePartitions would record a
	// fresh local partition under the same (nodeID, nvmeofNamespaceID) CR
	// list-map key (NSID is the transport channel that doubles as the CR
	// list-map key — assigned from the pool by column position at request
	// time, before the UUID exists, so a fresh partition for the same slot is
	// assigned the same NSID; the column key itself is YY-from-UUID, not the
	// NSID), clobbering the stale entry's StateDeleting record and orphaning
	// its kernel partition on disk. Bail with a retryable error: the deferred
	// Unlock releases the volume lock so the reconciler's physical-removal pass
	// can run, and the kubelet-driven retry then proceeds cleanly.
	if len(staleLocalPartitions) > 0 {
		csilog.LogWarningS(ctx, "deferring NodeStage until reconciler removes stale local partition(s)")
		return nil, status.Errorf(codes.Unavailable, "Stale local partition(s) pending reconciler removal; retry")
	}
	// Start or resume the zeroing of any CREATING local partition; the
	// connection wait below waits for it.
	localPartitions = volume.ZeroLocalPartitions(ctx, n.k8sClient, req.GetVolumeId(), n.nodeID, localPartitions)
	// This node's own partitions leave the export set only on its next Probe
	// tick, unordered against the assemble below; a previous owner that still
	// has one open over NVMe-oF would write into a member of this node's array.
	err = volume.UnexportLocalPartitions(ctx, localPartitions, n.nodeID)
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to unexport local partitions before assembly")
		return nil, status.Errorf(codes.Unavailable, "Failed to unexport local partitions before assembly: %v", err)
	}
	isLocalPartitionsMDEventsCounterEmpty, err := volume.IsLocalPartitionsMDEventsCounterEmpty(ctx, volumeCR, localPartitions)
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to check partition MD events counter")
		return nil, status.Errorf(codes.Unavailable, "Failed to check partition MD events counter: %v", err)
	}

	// Connect remote partitions, polling for slow remote re-exports on the
	// re-stage path. The wait returns whatever is connected at
	// volume.PartitionConnectionTimeout (90s), so a genuinely stuck remote falls
	// through to the existing degraded-assemble path. It returns no CR when the
	// context ends, a connect fails, or the final attempt cannot fetch the CR
	// or read the authentication keys, and NodeStage then answers Unavailable;
	// the wait's own warning names the cause.
	_, remoteCRPartitions := k8s.GetPartitionsFromVolumeCR(volumeCR.Status.Partitions, n.nodeID)
	var emptyPartitions []blkid.DeviceInfo
	var nonEmptyPartitions []blkid.DeviceInfo
	//nolint:nestif // sequential happy-path: wait → nil-check → optional wipe
	if len(remoteCRPartitions) > 0 {
		emptyPartitions, nonEmptyPartitions, volumeCR = volume.WaitForPartitionsConnected(ctx, n.k8sClient, req.GetVolumeId(), n.nodeID, nodes, n.authenticationSecret,
			localPartitions, volume.PartitionConnectionTimeout)
		if volumeCR == nil {
			csilog.LogErrorS(ctx, nil, "failed to get volume CR after waiting for requested partitions")
			return nil, status.Errorf(codes.Unavailable, "Failed to get volume CR after waiting for requested partitions")
		}

		if volumeCR.Spec.FormattedAt.IsZero() && len(nonEmptyPartitions) > 0 {
			for _, partition := range nonEmptyPartitions {
				if partition.MDUUID != "" && !volumeid.IsMDUUIDMatch(partition.MDUUID, volumeid.GetMDDeviceUUID(req.GetVolumeId())) {
					csilog.LogErrorS(ctx, nil, "non-empty remote partitions found, but PV was not formatted, retrying for metadata convergence")
					return nil, status.Errorf(codes.Unavailable, "Non-empty remote partitions found, but PV was not formatted, retrying for metadata convergence")
				}
			}
		}

		volume.LogConnectedPartitions(ctx, emptyPartitions, nonEmptyPartitions, n.nodeID)
	}

	// if PV was formatted, but no ex-raid-members found, we are in trouble
	if !volumeCR.Spec.FormattedAt.IsZero() && len(nonEmptyPartitions) == 0 && (!volume.HasAllLocalPartitions(volumeCR, localPartitions) || isLocalPartitionsMDEventsCounterEmpty) {
		csilog.LogErrorS(ctx, nil, "no connected remote partitions or non-empty local partition found")

		return nil, status.Errorf(codes.Unavailable, "No connected remote partitions or non-empty local partition found")
	}

	// assemble MD device if there are ex-raid-members to assemble
	var mdDeviceName string
	if len(nonEmptyPartitions) > 0 || (volume.HasAllLocalPartitions(volumeCR, localPartitions) && !isLocalPartitionsMDEventsCounterEmpty) {
		mdDeviceName, err = volume.AssembleMDDevice(
			ctx,
			n.k8sClient,
			n.nodeID,
			req.GetVolumeId(),
			k8s.EffectiveSubsystem(volumeCR),
			k8s.EffectiveBitmap(volumeCR),
			volume.WithoutCreating(localPartitions),
			nonEmptyPartitions,
		)
		if err != nil {
			csilog.LogErrorS(ctx, err, "failed to assemble MD device")
			return nil, status.Errorf(codes.Unavailable, "Failed to assemble MD device: %v", err)
		}
		volumeCR, err = n.k8sClient.GetVolume(ctx, req.GetVolumeId())
		if err != nil {
			csilog.LogErrorS(ctx, err, "failed to read volume CR after assembling MD device")
			return nil, status.Errorf(codes.Unavailable, "Failed to read volume CR after assembling MD device: %v", err)
		}
	}

	// A local partition outside the md array just assembled may hold writes the md array
	// lacks, and the add would rebuild over them. The retry's scan leaves a quarantined one
	// out and carves its column's new copy. A partition still zeroing holds none.
	if mdDeviceName != "" {
		for _, partition := range volume.WithoutCreating(localPartitions) {
			if volume.HoldSplitBrainCopy(ctx, n.k8sClient, req.GetVolumeId(), n.nodeID, &partition) {
				csilog.LogWarningS(ctx, "deferring NodeStage: a local partition may hold writes the md array lacks", "deviceName", partition.Name)
				return nil, status.Errorf(codes.Unavailable, "Local partition %s may hold writes the md array lacks, retry", partition.Name)
			}
		}
	}

	// If local partitions count does not match stripeWidth, we need to create them locally in cases:
	// - If it is a brand new PV;
	// - If there are remote partitions with data.
	// We should not create a local partition if PV was formatted and we have not connected any remote partitions with data
	if !volume.HasAllLocalPartitions(volumeCR, localPartitions) {
		// we are in trouble here if we have formatted PV, but no ex-raid-members found
		if !volumeCR.Spec.FormattedAt.IsZero() && mdDeviceName == "" {
			csilog.LogErrorS(ctx, nil, "no connected block devices and local partition found, retry")
			return nil, status.Errorf(codes.Unavailable, "No connected block devices and local partition found, retry")
		}

		// create local partitions if PV never was formatted or if there are remote partitions with data
		localPartitions, err = volume.CreateLocalPartitions(ctx, volumeCR, nodes[n.nodeID], localPartitions)
		if err != nil {
			csilog.LogErrorS(ctx, err, "failed to create local partitions")
			return nil, status.Errorf(codes.Unavailable, "Failed to create local partitions: %v", err)
		}
		localPartitions = volume.ZeroLocalPartitions(ctx, n.k8sClient, req.GetVolumeId(), n.nodeID, localPartitions)
	}

	// Without a full set of local partitions, the driver cannot evict an unmanaged pod after a network connection loss.
	// A pod with any controller (a Deployment, a Job, an operator) can be rescheduled by it, so it is safe to proceed.
	if !volume.HasAllLocalPartitions(volumeCR, localPartitions) {
		podManaged, err := n.k8sClient.IsPodManagedByVolumeID(ctx, req.GetVolumeId(), n.nodeID)
		if err != nil {
			csilog.LogErrorS(ctx, err, "failed to check pod ownerReferences")
			return nil, status.Errorf(codes.Unavailable, "Failed to check pod ownerReferences: %v", err)
		}
		if !podManaged {
			csilog.LogErrorS(
				ctx, nil,
				"no local partition created, and the pod has no managing controller; "+
					"the driver cannot evict such a pod in case of network connection loss, "+
					"pvc cannot be scheduled till the node has sufficient disk space, "+
					"or the pod runs under a controller such as a StatefulSet, Deployment, DaemonSet or Job",
			)

			return nil, status.Errorf(
				codes.Unavailable,
				"No local partition created, and the pod has no managing controller; "+
					"the driver cannot evict such a pod in case of network connection loss, "+
					"pvc cannot be scheduled till the node has sufficient disk space, "+
					"or the pod runs under a controller such as a StatefulSet, Deployment, DaemonSet or Job",
			)
		}
	}

	// request remote block devices
	replicaCount, err := k8s.ParseVolumeContextValue(req.GetVolumeContext(), k8s.ReplicaCountContextKey)
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to parse number of replicas")
		return nil, status.Errorf(codes.InvalidArgument, "Failed to parse number of replicas: %v", err)
	}
	stripeWidth, err := k8s.ParseVolumeContextValue(req.GetVolumeContext(), k8s.StripeWidthContextKey)
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to parse drives per stripe")
		return nil, status.Errorf(codes.InvalidArgument, "Failed to parse drives per stripe: %v", err)
	}

	partitionSize, err := k8s.GetPartitionCapacityBytes(volumeCR)
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to get partition capacity bytes")
		return nil, status.Errorf(codes.InvalidArgument, "Failed to get partition capacity bytes: %v", err)
	}

	// Score and rank remote nodes: prefer nodes with enough stripeWidth,
	// enough space, RDMA connectivity, and no slower network path than the others.
	nodeScores := nodeinfo.ScoreNodes(ctx, nodes, n.nodeID, partitionSize, stripeWidth, volumeCR.Spec.SectorSize)
	rankedNodeIDs := nodeinfo.RankedNodeIDs(nodeScores)
	csilog.LogInfoS(ctx, "ranked remote nodes for partition placement", "rankedNodeIDs", rankedNodeIDs)

	requestedPartitionCount, err := n.k8sClient.RequestVolumePartitions(ctx, volumeCR, n.nodeID, rankedNodeIDs, localPartitions, replicaCount, stripeWidth)
	// A restage with no free node mounts the md array it assembled; the bumps
	// refuse one where a column lacks an in_sync member. The reconciler asks
	// for a group once a node frees up.
	if errors.Is(err, k8s.ErrNotEnoughNodesToRequestPartitions) && !volumeCR.Spec.FormattedAt.IsZero() && mdDeviceName != "" {
		csilog.LogWarningS(ctx, "no node is free for a new group; staging the md array, which serves every column", "error", err.Error())
		err = nil
	}
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to request volume CR partitions")
		return nil, status.Errorf(codes.Unavailable, "Failed to request volume CR partitions: %v", err)
	}

	// Wait for newly requested remote partitions to be created and connected,
	// and, when the wait above did not run, for what the create waits for: a
	// local partition still zeroing or a remote copy on its way, Requested or
	// still zeroing. Neither is mountable, so a retry would otherwise skip
	// both waits and refuse at once instead of waiting. When the wait above
	// ran, it waited for them too. Nothing is connected when it did not run.
	if requestedPartitionCount > 0 || (len(remoteCRPartitions) == 0 && volume.PendingZeroingMembers(volumeCR, localPartitions, nil, n.nodeID, nodes, time.Now()) > 0) {
		//nolint:ineffassign,staticcheck,wastedassign // even though emptyPartitions is not used, we need to assign it to avoid losing nonEmptyPartitions during future refactoring
		emptyPartitions, nonEmptyPartitions, volumeCR = volume.WaitForPartitionsConnected(ctx, n.k8sClient, req.GetVolumeId(), n.nodeID, nodes, n.authenticationSecret,
			localPartitions, volume.PartitionConnectionTimeout)
		if volumeCR == nil {
			csilog.LogErrorS(ctx, nil, "failed to get volume CR after waiting for requested partitions")
			return nil, status.Errorf(codes.Unavailable, "Failed to get volume CR after waiting for requested partitions")
		}

		volume.LogConnectedPartitions(ctx, emptyPartitions, nonEmptyPartitions, n.nodeID)
	}

	// A local zero that ended during a connection wait is ready now, and its
	// entry was read before the wait.
	localPartitions = volume.RefreshLocalPartitions(ctx, localPartitions)

	// add empty partitions to MD device
	//nolint:nestif // sequential gates before the create: nothing ready, then a member still zeroing
	if mdDeviceName == "" {
		if len(emptyPartitions) == 0 && !volume.HasAllLocalPartitions(volumeCR, localPartitions) {
			csilog.LogWarningS(ctx, "no partitions ready, skipping MD device creation")
			return nil, status.Errorf(codes.Unavailable, "No partitions ready, skipping MD device creation")
		}

		// A new array starts on this node's copy, so a local partition still
		// zeroing holds the create. A remote copy on its way holds it until
		// the wait's timeout after this node's copy was zeroed, or after its
		// request when that came later, so equal drives start with every
		// copy and none is rebuilt over the network.
		// One not connected by then is left out: the array starts degraded,
		// and the copy joins it once it is zeroed and exported. The create
		// still refuses while a column has no member at all, as on a node
		// that holds no local copy.
		pendingCount := volume.PendingZeroingMembers(volumeCR, localPartitions, slices.Concat(emptyPartitions, nonEmptyPartitions), n.nodeID, nodes, time.Now())
		if pendingCount > 0 {
			return nil, status.Errorf(codes.Unavailable, "waiting for %d partitions to finish zeroing or connect", pendingCount)
		}

		mdDeviceName, err = volume.CreateMDDevice(
			ctx,
			req.GetVolumeId(),
			replicaCount,
			stripeWidth,
			k8s.EffectiveSubsystem(volumeCR),
			k8s.EffectiveBitmap(volumeCR),
			volume.WithoutCreating(localPartitions),
			emptyPartitions,
		)
		if err != nil {
			csilog.LogErrorS(ctx, err, "failed to create MD device")
			return nil, status.Errorf(codes.Unavailable, "Failed to create MD device: %v", err)
		}
	} else {
		mdDeviceUUID := volumeid.GetMDDeviceUUID(req.GetVolumeId())
		err = volume.AddPartitionsToMDDevice(ctx, n.nodeID, mdDeviceUUID, mdDeviceName, replicaCount, volume.WithoutCreating(localPartitions), emptyPartitions)
		if err != nil {
			csilog.LogErrorS(ctx, err, "failed to add partitions to MD device")
			return nil, status.Errorf(codes.Unavailable, "Failed to add partitions to MD device: %v", err)
		}
		// The add pins nothing while the md array resyncs: a local partition left
		// out for a copy md cut short is wiped, so that the join step pins it.
		volume.WipeCutCopies(ctx, n.k8sClient, volumeCR, n.nodeID, mdDeviceName, mdDeviceUUID, volume.WithoutCreating(localPartitions))
	}

	if volumeCR.Spec.FormattedAt.IsZero() {
		fsUUID := volumeid.GetFilesystemUUID(req.GetVolumeId())
		formatted, err := goparted.FormatXFS(ctx, mdDeviceName, fsUUID, stripeWidth)
		if err != nil {
			csilog.LogErrorS(ctx, err, "failed to format MD device")
			return nil, status.Errorf(codes.Unavailable, "Failed to format MD device: %v", err)
		}
		if formatted {
			csilog.LogInfoS(ctx, "formatted MD device")
		} else {
			csilog.LogWarningS(ctx, "MD device already carries the volume's filesystem but spec.formattedAt is unset; not reformatting it",
				"mdDeviceName", mdDeviceName, "fsUUID", fsUUID)
		}
	}

	// A new array is ranked before formattedAt arms the freshness gate. On a
	// formatted one, a copy just added has no recorded slot until the next
	// stats poll; if its identity turns unreadable before that, the expiry
	// pairs it by slot with the entry of the copy it replaces and marks that
	// entry WantReplacement for good. Recorded now, the new entry shares the
	// slot and the pairing stays ambiguous.
	devicecache.Invalidate(ctx)
	err = n.k8sClient.BumpObservedGenerations(ctx, req.GetVolumeId(), n.nodeID, mdDeviceName, true)
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to rank the array", "mdDeviceName", mdDeviceName)
		return nil, status.Errorf(codes.Unavailable, "Failed to rank the array: %v", err)
	}

	if volumeCR.Spec.FormattedAt.IsZero() {
		err = n.k8sClient.UpdateVolumeFormattedAt(ctx, volumeCR)
		if err != nil {
			csilog.LogErrorS(ctx, err, "failed to update volume CR formatted at")
			return nil, status.Errorf(codes.Unavailable, "Failed to update volume CR formatted at: %v", err)
		}
		csilog.LogInfoS(ctx, "updated CR with formatted at")
	}

	// Mount the assembled MD's filesystem at staging_target_path. This is
	// the canonical CSI Stage step — once-per-volume-per-node FS readiness.
	// NodePublishVolume bind-mounts from here to the per-pod target_path, so
	// readonly stays false at Stage (per-pod readonly is applied at Publish).
	err = os.MkdirAll(req.GetStagingTargetPath(), 0o750) //nolint:mnd // expected directory permission
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to create staging target path")
		return nil, status.Errorf(codes.Internal, "Failed to create staging target path: %v", err)
	}

	mountFlags := req.GetVolumeCapability().GetMount().GetMountFlags()
	fsType := req.GetVolumeCapability().GetMount().GetFsType()
	err = volume.MountMDDevice(ctx, mdDeviceName, req.GetStagingTargetPath(), fsType, false, mountFlags, volumeCR.Spec.StableWrites)
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to mount MD device at staging target path")
		return nil, err
	}

	return &csi.NodeStageVolumeResponse{}, nil
}

// NodeUnstageVolume tears down the per-node assembly of a volume.
//
// Per CSI v1.x §5.1.10 it MUST be idempotent: a retried call after a
// successful unstage returns OK without side effects. This implementation
// identifies the volume by req.VolumeId directly, not by reverse-lookup
// against Status.NodeName: a retry after an attempt that already cleared
// NodeName would find no volume and fall into the missing-CR branch.
//
// Order of operations regardless of CR presence: unmount staging → bump the
// generation ranks (best-effort) → stop MD. A non-operational MD is demoted
// before its stop; a failed demotion answers Unavailable and keeps the owner.
// Then:
//   - CR present: clear Status.NodeName LAST. Cleared first, a retry that
//     looked the volume up by NodeName would take the missing-CR branch,
//     which removes partitions.
//   - CR missing: the controller was offline when its DeleteVolume reconciled.
//     There is no other event coming for this volume, so the node falls back
//     to local cleanup — RemovePartition on every local partition for this
//     volumeID. The reconciler works from CR entries, so once the CR is gone
//     nothing in it reclaims these partitions: dropping this cleanup would
//     leak them permanently. The branch is safe because (1) MD is stopped
//     first so RemovePartition can free GPT entries, and (2) the volume is
//     looked up by GetVolume directly, so this branch only fires when the CR
//     is genuinely gone.
//
//nolint:funlen,gocognit // orchestration with documented branching
func (n *nodeServer) NodeUnstageVolume(ctx context.Context, req *csi.NodeUnstageVolumeRequest) (*csi.NodeUnstageVolumeResponse, error) {
	if req.GetVolumeId() == "" {
		csilog.LogErrorS(ctx, nil, "volume id not provided")
		return nil, status.Error(codes.InvalidArgument, "Volume id not provided")
	}

	if req.GetStagingTargetPath() == "" {
		csilog.LogErrorS(ctx, nil, "staging target path not provided")
		return nil, status.Error(codes.InvalidArgument, "Staging target path not provided")
	}

	wrappedErr := n.volumeLock.Lock(req.GetVolumeId())
	if wrappedErr != nil {
		csilog.LogErrorS(ctx, wrappedErr, "failed to lock volume")
		return nil, wrappedErr
	}
	defer n.volumeLock.Unlock(req.GetVolumeId())

	// Direct lookup by VolumeId. NotFound = "CR is genuinely gone" (controller
	// reconciled DeleteVolume while this node was offline). Any other GetVolume
	// error (Unavailable, InvalidArgument) bubbles up unchanged.
	volumeCR, getErr := n.k8sClient.GetVolume(ctx, req.GetVolumeId())
	crMissing := getErr != nil && status.Code(getErr) == codes.NotFound
	if getErr != nil && !crMissing {
		csilog.LogErrorS(ctx, getErr, "failed to get volume CR")
		return nil, getErr
	}

	// Step 1: unmount staging target path (idempotent — UnmountPath returns
	// nil if nothing is mounted there).
	err := volume.UnmountPath(ctx, req.GetStagingTargetPath())
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to unmount staging target path")
		return nil, status.Errorf(codes.Internal, "Failed to unmount staging target path: %v", err)
	}
	rmErr := os.Remove(req.GetStagingTargetPath())
	if rmErr != nil && !os.IsNotExist(rmErr) {
		// Best-effort: kubelet owns the directory; if remove fails we log and continue.
		csilog.LogWarningS(ctx, fmt.Sprintf("staging target path remove failed (best-effort): %v", rmErr))
	}

	// Step 2: stop MD device for this volume if assembled. Stopping MD before
	// any partition removal is required: while members are in use, GPT
	// partition deletion on the underlying device fails (or worse, corrupts).
	//
	// Defensive against CO ordering violations: if NodePublishVolume left
	// per-pod bind-mounts in place (e.g., a NodeUnpublishVolume failed and the
	// CO retried Unstage out of order), the bind-mounts hold an extra reference
	// on the XFS and mdraid.Stop returns EBUSY. UnmountMDDevice force-unmounts
	// every path backed by /dev/<mdName> in LIFO order — bind-mounts before the
	// (already-unmounted) staging path — so Stop sees no holders.
	mdDevice, findErr := volume.FindMDDeviceByVolumeID(ctx, req.GetVolumeId())
	if findErr == nil && mdDevice != nil {
		unmountErr := volume.UnmountMDDevice(ctx, mdDevice.Name)
		if unmountErr != nil {
			csilog.LogErrorS(ctx, unmountErr, "failed to clear residual mounts before stop", "mdDeviceName", mdDevice.Name)
			return nil, status.Errorf(codes.Internal, "Failed to clear residual mounts before stop: %v", unmountErr)
		}
		devicecache.Invalidate(ctx)
		bumpErr := n.k8sClient.BumpObservedGenerations(ctx, req.GetVolumeId(), n.nodeID, mdDevice.Name, true)
		if bumpErr != nil {
			csilog.LogWarningS(ctx, "skipping the unstage generation bump", "mdDeviceName", mdDevice.Name, "error", bumpErr.Error())
		}
	}
	// StopMDDevicesForVolume also finds the broken md arrays the lookup skips.
	// A failed demotion keeps the md array running and the owner set.
	stopErr := volume.StopMDDevicesForVolume(ctx, n.k8sClient, n.nodeID, req.GetVolumeId())
	if errors.Is(stopErr, volume.ErrDemotionFailed) {
		csilog.LogErrorS(ctx, stopErr, "failed to demote before stopping the MD device")
		return nil, status.Errorf(codes.Unavailable, "Failed to demote before stopping the MD device: %v", stopErr)
	}
	if stopErr != nil {
		csilog.LogErrorS(ctx, stopErr, "failed to stop MD device")
		return nil, status.Errorf(codes.Internal, "Failed to stop MD device: %v", stopErr)
	}

	// Step 3a (CR missing): salvage local partitions. With no CR and no
	// controller-side DeleteVolume coming, the node is the last line of
	// defence. FindPartitionsByVolumeID returns only what's currently on disk;
	// successive retries find nothing once the first pass has removed them,
	// preserving idempotency.
	if crMissing {
		localPartitions, err := volumeid.FindPartitionsByVolumeID(ctx, req.GetVolumeId())
		if err != nil {
			csilog.LogErrorS(ctx, err, "failed to find partitions by volume ID")
			return nil, status.Errorf(codes.Unavailable, "Failed to find partitions by volume ID: %v", err)
		}
		for _, partition := range localPartitions {
			csilog.LogInfoS(ctx, "found orphan local partition", "partition", nvmeof.NicePartitionName(partition, n.nodeID))
			err = goparted.RemovePartition(ctx, &partition)
			if err != nil {
				csilog.LogErrorS(ctx, err, "failed to remove orphan partition")
				return nil, status.Errorf(codes.Unavailable, "Failed to remove orphan partition: %v", err)
			}
			devicecache.Invalidate(ctx)
			csilog.LogInfoS(ctx, "orphan local partition deleted", "partition", nvmeof.NicePartitionName(partition, n.nodeID))
		}

		return &csi.NodeUnstageVolumeResponse{}, nil
	}

	// Step 3b (CR present): clear Status.NodeName LAST, only after teardown
	// succeeded. ClearVolumeNodeName is a compare-and-swap on n.nodeID: a
	// retried call (NodeName already empty) and a concurrent relocation where
	// the new owner already re-claimed NodeName both no-op rather than clobber
	// the claim — see ClearVolumeNodeName. The in-memory guard avoids a needless
	// API round-trip when this node never owned the volume.
	if volumeCR.Status.NodeName == n.nodeID {
		err = n.k8sClient.ClearVolumeNodeName(ctx, volumeCR.Name, n.nodeID)
		if err != nil {
			csilog.LogErrorS(ctx, err, "failed to clear volume CR node name")
			return nil, status.Errorf(codes.Unavailable, "Failed to clear volume CR node name: %v", err)
		}
		csilog.LogInfoS(ctx, "cleared volume CR node name")
	}

	return &csi.NodeUnstageVolumeResponse{}, nil
}

// NodePublishVolume bind-mounts staging_target_path to the per-pod target_path.
//
// Per CSI v1.x §5.1.7, multiple target_paths for one volume on the same node
// are permitted under MULTI_NODE_* and SINGLE_NODE_MULTI_WRITER access modes.
// The driver trusts the CO and bind-mounts the staged path to whatever
// target_path it provides. Per-pod readonly is applied here (the bind itself is
// remounted read-only), not at Stage.
//
//nolint:funlen,gocognit,nestif // the self-heal block is one documented sequence; splitting hurts readability
func (n *nodeServer) NodePublishVolume(ctx context.Context, req *csi.NodePublishVolumeRequest) (*csi.NodePublishVolumeResponse, error) {
	wrappedErr := n.validateNodePublishVolumeRequest(req)
	if wrappedErr != nil {
		csilog.LogErrorS(ctx, wrappedErr, "failed to validate node publish volume request")
		return nil, wrappedErr
	}

	if req.GetStagingTargetPath() == "" {
		csilog.LogErrorS(ctx, nil, "staging target path not provided")
		return nil, status.Error(codes.InvalidArgument, "Staging target path not provided")
	}

	// As in NodeStageVolume, a live owner is waited for before the per-volume lock.
	volumeCR, wrappedErr := n.waitForOwnerRelease(ctx, req.GetVolumeId())
	if wrappedErr != nil {
		return nil, wrappedErr
	}

	wrappedErr = n.volumeLock.Lock(req.GetVolumeId())
	if wrappedErr != nil {
		csilog.LogErrorS(ctx, wrappedErr, "failed to lock volume")
		return nil, wrappedErr
	}
	defer n.volumeLock.Unlock(req.GetVolumeId())

	// Idempotency check: if target_path is already bind-mounted from
	// staging_target_path (same underlying device), return OK, unless the
	// request is readonly and that bind is not. On a node that lost the volume
	// the bind may show old data: the owner check below refuses it.
	alreadyPublished, err := volume.IsBindMountedFromSource(req.GetStagingTargetPath(), req.GetTargetPath())
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to check publish idempotency")
		return nil, status.Errorf(codes.Internal, "Failed to check publish state: %v", err)
	}
	if alreadyPublished && volumeCR.Status.NodeName == n.nodeID {
		targetReadonly, readonlyErr := volume.IsReadOnlyMountedTargetPath(req.GetTargetPath())
		if readonlyErr != nil {
			csilog.LogErrorS(ctx, readonlyErr, "failed to check target path read-only state")
			return nil, status.Errorf(codes.Internal, "Failed to check target path read-only state: %v", readonlyErr)
		}
		if targetReadonly || !req.GetReadonly() {
			csilog.LogInfoS(ctx, "volume already published at target path")
			return &csi.NodePublishVolumeResponse{}, nil
		}
		// A bind whose read-only remount never happened (it failed, or the
		// plugin restarted in between) must not reach a readonly pod.
		csilog.LogWarningS(ctx, "readonly publish found a read-write bind at target path, publishing it again")
		err = volume.UnmountPath(ctx, req.GetTargetPath())
		if err != nil {
			csilog.LogErrorS(ctx, err, "failed to unmount read-write bind at target path")
			return nil, status.Errorf(codes.Internal, "Failed to unmount read-write bind at target path: %v", err)
		}
	}

	// kubelet publishes without a new stage while it counts the volume staged, also on a node that lost it since.
	// A staging mount is bound only on the owner; elsewhere its md array is stopped before the claim, and the
	// self-heal below assembles anew.
	connectionTimeout := selfHealConnectionTimeout
	if volumeCR.Status.NodeName != n.nodeID {
		err = volume.StopStaleMDDevicesForVolume(ctx, n.k8sClient, n.nodeID, req.GetVolumeId(), req.GetStagingTargetPath())
		if err != nil {
			csilog.LogErrorS(ctx, err, "failed to stop an MD device assembled under an earlier ownership")
			return nil, status.Errorf(codes.Unavailable, "Volume cannot be mounted yet: %v", err)
		}
		err = n.k8sClient.UpdateVolumeNodeName(ctx, volumeCR.Name, n.nodeID)
		if err != nil {
			csilog.LogErrorS(ctx, err, "failed to claim volume node name")
			return nil, status.Errorf(codes.Unavailable, "Failed to claim volume node name: %v", err)
		}
		// The other nodes hand their partitions over from the previous owner only now.
		connectionTimeout = volume.PartitionConnectionTimeout
	}

	// Self-heal: pre-stage/publish-split, the old NodePublishVolume rebuilt
	// the MD itself via FindOrAssembleMDDevice + MountMDDevice and the volume
	// recovered without kubelet involvement. Kubelet calls NodeStageVolume
	// again only after NodeUnstageVolume, and it unstages only once no pod
	// on the node wants the volume. A Deployment's ReplicaSet creates the
	// new pod as soon as the old one is terminating, so the volume never
	// leaves kubelet's wanted list and the new pod gets NodePublishVolume
	// alone; a StatefulSet's new pod comes only after the old one is gone
	// and is usually staged again. Without this the thin-bind-mount Publish
	// would livelock the recovery flow: every freshly-scheduled pod would
	// inherit a dead MD via the bind-mount.
	//
	// Two trigger conditions, both restoring pre-split semantics:
	//   1. staging is not mounted — probe-driven cleanup tore it down.
	//   2. MD has no active members — staging is mounted but the underlying
	//      array is dead (e.g. all-NVMe-oF-disconnect). Bind-mounting a dead
	//      MD is the regression: the pod can't read or write, so kubelet
	//      thinks Publish succeeded but the workload fails immediately.
	//
	// ReassembleMDDevice stops any md array of the volume first, and with it
	// goes every mount of the device, other pods' bind mounts included. kubelet
	// does not publish those again: such a pod's next container would get an
	// empty directory on the node's own disk. So the repair waits until no other
	// pod stays. From a broken md array the reconcile pass removes the pods that
	// have a controller, and it finds them by their mounts.
	stagingDevice, err := volume.IsMountedTargetPath(req.GetStagingTargetPath())
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to inspect staging target path")
		return nil, status.Errorf(codes.Internal, "Failed to inspect staging target path: %v", err)
	}
	mdDevice, err := volume.FindMDDeviceByVolumeID(ctx, req.GetVolumeId())
	// A lookup that failed is not a dead md array: only "not found" self-heals.
	if err != nil && !errors.Is(err, volume.ErrMDDeviceNotFound) {
		csilog.LogErrorS(ctx, err, "failed to look up the MD device")
		return nil, status.Errorf(codes.Unavailable, "Failed to look up the MD device: %v", err)
	}
	mdHealthy := mdDevice != nil
	if stagingDevice == "" || !mdHealthy {
		stayErr := volume.CheckNoOtherPodStays(ctx, n.k8sClient, n.nodeID, req.GetVolumeId(), req.GetTargetPath())
		if stayErr != nil {
			csilog.LogWarningS(ctx, "not repairing the volume yet", "error", stayErr.Error())
			return nil, status.Errorf(codes.Unavailable, "Volume is not repaired: %v", stayErr)
		}
		csilog.LogInfoS(ctx, "self-healing volume staging", "stagingMounted", stagingDevice != "", "mdHealthy", mdHealthy)
		mdDeviceName, healErr := volume.ReassembleMDDevice(ctx, n.k8sClient, n.nodeID, req.GetVolumeId(), n.authenticationSecret, connectionTimeout)
		if healErr != nil {
			csilog.LogErrorS(ctx, healErr, "failed to re-assemble MD device for self-heal")
			return nil, healErr
		}
		// As NodeStageVolume does after its assembly: this node's partitions the
		// md array started without go back into it, and one whose copy md cut
		// short is wiped for the join step. The revival takes a local partition
		// whose superblock still names a slot only once all partitions are in sync.
		volumeCR, getErr := n.k8sClient.GetVolume(ctx, req.GetVolumeId())
		if getErr != nil {
			csilog.LogErrorS(ctx, getErr, "failed to read volume CR after the self-heal assembly")
			return nil, status.Errorf(codes.Unavailable, "Failed to read volume CR after the self-heal assembly: %v", getErr)
		}
		localPartitions, findErr := volumeid.FindPartitionsByVolumeID(ctx, req.GetVolumeId())
		if findErr != nil {
			csilog.LogErrorS(ctx, findErr, "failed to find partitions by volume ID after the self-heal assembly")
			return nil, status.Errorf(codes.Unavailable, "Failed to find partitions by volume ID: %v", findErr)
		}
		localPartitions, _ = volume.FilterFreshLocalPartitions(ctx, localPartitions, volumeCR, n.nodeID)
		// A partition that may hold writes the md array lacks is quarantined, not added.
		localPartitions = lo.Reject(volume.WithoutCreating(localPartitions), func(partition blkid.DeviceInfo, _ int) bool {
			return volume.HoldSplitBrainCopy(ctx, n.k8sClient, req.GetVolumeId(), n.nodeID, &partition)
		})
		mdDeviceUUID := volumeid.GetMDDeviceUUID(req.GetVolumeId())
		addErr := volume.AddPartitionsToMDDevice(ctx, n.nodeID, mdDeviceUUID, mdDeviceName, volumeCR.Spec.ReplicaCount, localPartitions, nil)
		// The md array serves without what the add did not take, and the join
		// step pins a blank partition later: a retry would only restart it.
		if addErr != nil {
			csilog.LogWarningS(ctx, "self-heal add failed; mounting without the partitions it did not add", "mdDeviceName", mdDeviceName, "error", addErr.Error())
		}
		volume.WipeCutCopies(ctx, n.k8sClient, volumeCR, n.nodeID, mdDeviceName, mdDeviceUUID, localPartitions)
		mkErr := os.MkdirAll(req.GetStagingTargetPath(), 0o750) //nolint:mnd // expected directory permission
		if mkErr != nil {
			csilog.LogErrorS(ctx, mkErr, "failed to create staging target path during self-heal")
			return nil, status.Errorf(codes.Internal, "Failed to create staging target path: %v", mkErr)
		}
		mountFlags := req.GetVolumeCapability().GetMount().GetMountFlags()
		fsType := req.GetVolumeCapability().GetMount().GetFsType()
		mountErr := volume.MountMDDevice(ctx, mdDeviceName, req.GetStagingTargetPath(), fsType, false, mountFlags, volumeCR.Spec.StableWrites)
		if mountErr != nil {
			csilog.LogErrorS(ctx, mountErr, "failed to remount staging target path during self-heal")
			return nil, mountErr
		}
		csilog.LogInfoS(ctx, "self-healed staging target path", "mdDeviceName", mdDeviceName)
	}

	err = os.MkdirAll(req.GetTargetPath(), 0o750) //nolint:mnd // expected directory permission
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to create target path")
		return nil, status.Errorf(codes.Internal, "Failed to create target path: %v", err)
	}

	err = volume.BindMount(ctx, req.GetStagingTargetPath(), req.GetTargetPath(), req.GetReadonly())
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to bind-mount target path")
		return nil, err
	}

	return &csi.NodePublishVolumeResponse{}, nil
}

// NodeUnpublishVolume removes a single pod's bind-mount of the volume.
// Device-layer teardown (MD stop, NVMe-oF disconnect) belongs to
// NodeUnstageVolume, which the CO calls once the last consumer leaves the
// node. Stopping the device here would tear down the array out from under
// co-tenant pods that still publish the volume on this node.
func (n *nodeServer) NodeUnpublishVolume(ctx context.Context, req *csi.NodeUnpublishVolumeRequest) (*csi.NodeUnpublishVolumeResponse, error) {
	if req.GetVolumeId() == "" {
		csilog.LogErrorS(ctx, nil, "volume id not provided")
		return nil, status.Error(codes.InvalidArgument, "Volume id not provided")
	}

	if req.GetTargetPath() == "" {
		csilog.LogErrorS(ctx, nil, "target path not provided")
		return nil, status.Error(codes.InvalidArgument, "Target path not provided")
	}

	wrappedErr := n.volumeLock.Lock(req.GetVolumeId())
	if wrappedErr != nil {
		csilog.LogErrorS(ctx, wrappedErr, "failed to lock volume")
		return nil, wrappedErr
	}
	defer n.volumeLock.Unlock(req.GetVolumeId())

	err := volume.UnmountPath(ctx, req.GetTargetPath())
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to unmount target path")
		return nil, status.Errorf(codes.Internal, "Failed to unmount target path: %v", err)
	}

	rmErr := os.Remove(req.GetTargetPath())
	if rmErr != nil && !os.IsNotExist(rmErr) {
		csilog.LogErrorS(ctx, rmErr, "failed to remove empty directory")
		return nil, status.Errorf(codes.Internal, "Failed to remove empty directory: %v", rmErr)
	}

	return &csi.NodeUnpublishVolumeResponse{}, nil
}

// NodeGetVolumeStats get the volume stats.
//
//nolint:funlen // still readable
func (n *nodeServer) NodeGetVolumeStats(ctx context.Context, req *csi.NodeGetVolumeStatsRequest) (*csi.NodeGetVolumeStatsResponse, error) {
	if req.GetVolumeId() == "" {
		csilog.LogErrorS(ctx, nil, "volume id not provided")
		return nil, status.Error(codes.InvalidArgument, "Volume id not provided")
	}

	if req.GetVolumePath() == "" {
		csilog.LogErrorS(ctx, nil, "volume path not provided")
		return nil, status.Error(codes.InvalidArgument, "Volume path not provided")
	}

	// Read before the device scan: a rank or state that changes after this read is newer than the scan.
	volumeCR, wrappedErr := n.k8sClient.GetVolume(ctx, req.GetVolumeId())
	if wrappedErr != nil {
		csilog.LogErrorS(ctx, wrappedErr, "failed to get volume CR")
		return nil, wrappedErr
	}

	mdDevice, err := volume.FindMDDeviceByVolumeID(ctx, req.GetVolumeId())
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to find MD device by volume ID")
		return nil, status.Errorf(codes.NotFound, "Failed to find MD device by volume ID: %v", err)
	}

	mounted, wrappedErr := volume.IsMountedDeviceAndPath(mdDevice.Name, req.GetVolumePath())
	if wrappedErr != nil {
		csilog.LogErrorS(ctx, wrappedErr, "failed to check if volume is mounted")
		return nil, wrappedErr
	}
	if !mounted {
		csilog.LogErrorS(ctx, nil, "volume is not mounted")
		return nil, status.Errorf(codes.NotFound, "Volume is not mounted")
	}

	rawMDStat := mdraid.MDStatFromDevice(*mdDevice, blkid.GetMDDeviceSyncedPercent(mdDevice.Name))

	// Correct MDStat values for external reporting: subtract the expected
	// "missing" placeholder slots that exist when replicaCount=1.
	// Internal checks (IsSyncInProgress, AreExpectedMembersSynced) use raw values.
	correctedMDStat := mdraid.CorrectedMDStat(rawMDStat, volumeCR.Spec.ReplicaCount, volumeCR.Spec.StripeWidth)

	wasFrozen := volumeCR.Status.MDState == mdraid.MDActionFrozen
	frozen := correctedMDStat != nil && mdDevice.MDAction == mdraid.MDActionFrozen
	if frozen && !wasFrozen {
		frozen = blkid.GetMDDeviceAction(mdDevice.Name) == mdraid.MDActionFrozen && !n.volumeLock.IsLocked(volumeCR.Name)
	}
	if frozen {
		correctedMDStat.ActivityState = mdraid.MDActionFrozen
	}
	volumeCondition := volume.GetVolumeConditionFromMDStat(ctx, correctedMDStat, volumeCR.Spec.ReplicaCount, volumeCR.Spec.StripeWidth, mdDevice.MDMembers)

	prev, loaded := lastLoggedVolumeCondition.Load(req.GetVolumeId())
	prevMessage, ok := prev.(string)
	if !loaded || !ok || prevMessage != volumeCondition.GetMessage() {
		lastLoggedVolumeCondition.Store(req.GetVolumeId(), volumeCondition.GetMessage())
		csilog.LogInfoS(ctx, "volume condition", "condition", volumeCondition.GetMessage(), "abnormal", volumeCondition.GetAbnormal())
	}

	usage, err := volume.GetVolumeUsage(req.GetVolumePath())
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to get volume usage")
		return nil, status.Errorf(codes.Unavailable, "Failed to get volume usage: %v", err)
	}

	// After a takeover this node may still poll its old md array: only the owner writes the msvol.
	if volumeCR.Status.NodeName != n.nodeID {
		return &csi.NodeGetVolumeStatsResponse{Usage: usage, VolumeCondition: volumeCondition}, nil
	}

	phase := ""
	switch {
	case mdraid.IsSyncInProgress(rawMDStat):
		// Preserve PhaseReplacing and PhaseExpanding during sync so we know
		// a partition replacement or expansion is in progress.
		if volumeCR.Status.Phase != k8s.PhaseReplacing && volumeCR.Status.Phase != k8s.PhaseExpanding {
			phase = k8s.PhaseSyncing
		}
	case mdraid.AreExpectedMembersSynced(rawMDStat, volumeCR.Spec.ReplicaCount, volumeCR.Spec.StripeWidth):
		// Don't transition to Synced during expansion — NodeExpandVolume
		// sets Synced after MD grow + XFS grow are complete.
		if volumeCR.Status.Phase != k8s.PhaseExpanding {
			phase = k8s.PhaseSynced
		}
		correctedMDStat.BlocksSyncedPct = 100
	default:
		// Neither syncing nor fully synced: leave phase empty so
		// UpdateVolumeMDStats preserves the existing Phase.
	}

	err = n.k8sClient.UpdateVolumeMDStats(ctx, volumeCR.Name, correctedMDStat, phase)
	// A change of frozen is reported once the msvol holds it, so each freeze is reported once.
	switch {
	case err != nil:
		csilog.LogWarningS(ctx, fmt.Sprintf("failed to update volume CR with volume stats: %v", err))
	case frozen && !wasFrozen:
		syncActionPath := filepath.Join("/sys/block", mdDevice.Name, blkid.MDSysfsSubdir(mdDevice.Name), "sync_action")
		csilog.LogWarningS(ctx, "md array is frozen: md starts no rebuild and fresh partitions do not join until it is unfrozen", "mdDevice", mdDevice.Name, "syncAction", syncActionPath)
		n.k8sClient.RecordVolumeClaimEvent(ctx, volumeCR.Name, n.nodeID, corev1.EventTypeWarning, mdArrayFrozenEventReason,
			fmt.Sprintf("md array %s on node %s is frozen (%s reads frozen): md starts no rebuild and fresh partitions do not join until it is unfrozen", mdDevice.Name, n.nodeID, syncActionPath))
	case !frozen && wasFrozen:
		csilog.LogInfoS(ctx, "md array is no longer frozen", "mdDevice", mdDevice.Name)
	default:
		// Frozen did not change: nothing to report.
	}

	err = n.k8sClient.UpdateVolumeNodeLabels(ctx, volumeCR)
	if err != nil {
		csilog.LogWarningS(ctx, fmt.Sprintf("failed to update volume CR node labels: %v", err))
	}

	err = n.k8sClient.UpdateVolumePartitionStatesByMDName(ctx, volumeCR, n.nodeID, mdDevice.Name)
	if err != nil {
		csilog.LogWarningS(ctx, fmt.Sprintf("failed to update volume CR partition states by MD name: %v", err))
	} else {
		// Reached only after the states were written, so only on the owner of a serving md array.
		err = volume.ExpireCreatedPartitions(ctx, n.k8sClient, &n.volumeLock, volumeCR, n.nodeID, *mdDevice)
		if err != nil {
			csilog.LogWarningS(ctx, fmt.Sprintf("failed to retire never-joined partitions: %v", err))
		}
	}

	return &csi.NodeGetVolumeStatsResponse{
		Usage:           usage,
		VolumeCondition: volumeCondition,
	}, nil
}

// NodeExpandVolume expand the volume.
//
// Per the CSI spec this RPC is synchronous and idempotent. Each call runs
// through a check-and-progress pipeline: expand local partitions, check if
// all partitions (local and remote) are at target size, grow the MD array and
// XFS filesystem, then rank the partitions still in sync above one that
// dropped meanwhile. If not all partitions are ready, returns an Internal
// error so the CO retries with exponential backoff. An expansion spare still
// being zeroed is a normal wait and returns Unavailable.
//
//nolint:funlen,cyclop,nestif,gocognit // orchestration function with clear sequential steps; step 1 is one guarded block, the zeroing wait one more branch
func (n *nodeServer) NodeExpandVolume(ctx context.Context, req *csi.NodeExpandVolumeRequest) (*csi.NodeExpandVolumeResponse, error) {
	if req.GetVolumeId() == "" {
		csilog.LogErrorS(ctx, nil, "Volume id not provided")
		return nil, status.Error(codes.InvalidArgument, "Volume id not provided")
	}

	if req.GetVolumePath() == "" {
		csilog.LogErrorS(ctx, nil, "Volume path not provided")
		return nil, status.Error(codes.InvalidArgument, "Volume path not provided")
	}

	wrappedErr := n.volumeLock.Lock(req.GetVolumeId())
	if wrappedErr != nil {
		csilog.LogErrorS(ctx, wrappedErr, "failed to lock volume")
		return nil, wrappedErr
	}
	// False while the wait below runs without the lock: another holder may have
	// taken it by then, and Unlock would release theirs.
	lockHeld := true
	defer func() {
		if lockHeld {
			n.volumeLock.Unlock(req.GetVolumeId())
		}
	}()

	volumeCR, wrappedErr := n.k8sClient.GetVolume(ctx, req.GetVolumeId())
	if wrappedErr != nil {
		csilog.LogErrorS(ctx, wrappedErr, "failed to get volume CR")
		return nil, wrappedErr
	}

	// Step 1: Idempotent early return — if not expanding and the array is
	// steady at target, finish (grow and growfs are no-ops once done), set
	// Synced as step 7 does, and return. Another writer can replace
	// PhaseExpanding (NodeStage's request writer, a stats patch built from an
	// earlier read, the controller's split capacity and phase patches) while
	// kubelet still owes the resize: an array not steady at target then means
	// the expansion was lost, so re-assert PhaseExpanding and carry on instead
	// of reporting success.
	if volumeCR.Status.Phase != k8s.PhaseExpanding {
		owedSize, sizeErr := k8s.GetPartitionCapacityBytes(volumeCR)
		if sizeErr != nil {
			return nil, status.Errorf(codes.InvalidArgument, "Failed to get partition capacity bytes: %v", sizeErr)
		}
		ready, readyErr := volume.AllMDMembersExpanded(ctx, volumeCR, owedSize)
		if readyErr != nil {
			return nil, status.Errorf(codes.Internal, "Failed to check MD readiness: %v", readyErr)
		}
		if ready {
			csilog.LogInfoS(ctx, "volume is not in Expanding phase and every member is at target; finishing idempotently",
				"phase", volumeCR.Status.Phase)
			err := volume.FinishExpansion(ctx, volumeCR, owedSize, req.GetVolumePath())
			if err != nil {
				return nil, status.Errorf(codes.Internal, "Failed to finish expansion: %v", err)
			}
			// Ranked before Synced, as in step 6.
			mdDevice, err := volume.FindMDDeviceByVolumeID(ctx, volumeCR.Name)
			if err != nil {
				return nil, status.Errorf(codes.Internal, "Failed to find the md array after the resize: %v", err)
			}
			err = n.k8sClient.BumpObservedGenerations(ctx, volumeCR.Name, n.nodeID, mdDevice.Name, true)
			if err != nil {
				return nil, status.Errorf(codes.Unavailable, "Failed to rank the partitions after the resize: %v", err)
			}
			err = n.k8sClient.UpdateVolumePhase(ctx, volumeCR.Name, k8s.PhaseSynced)
			if err != nil {
				return nil, status.Errorf(codes.Internal, "Failed to update volume phase: %v", err)
			}

			return &csi.NodeExpandVolumeResponse{
				CapacityBytes: volumeCR.Spec.Capacity.Value(),
			}, nil
		}
		csilog.LogWarningS(ctx, "volume is not in Expanding phase but its array is not steady at the expanded size; re-asserting Expanding",
			"phase", volumeCR.Status.Phase)
		err := n.k8sClient.UpdateVolumePhase(ctx, volumeCR.Name, k8s.PhaseExpanding)
		if err != nil {
			return nil, status.Errorf(codes.Unavailable, "Failed to re-assert Expanding: %v", err)
		}
		volumeCR.Status.Phase = k8s.PhaseExpanding
	}

	// Steps 2-4: Expand local partitions (grow in-place, create replacements,
	// initiate mdadm --replace). Errors are transient — CO will retry.
	localNode, err := nodeinfo.GetLocalNode(ctx, n.k8sClient, n.nodeID)
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to get local node")
		return nil, status.Errorf(codes.Internal, "Failed to get local node: %v", err)
	}

	targetSize, err := k8s.GetPartitionCapacityBytes(volumeCR)
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to get partition capacity bytes")
		return nil, status.Errorf(codes.InvalidArgument, "Failed to get partition capacity bytes: %v", err)
	}

	expandErr := volume.ExpandLocalPartitions(ctx, n.k8sClient, volumeCR, localNode, targetSize)
	if errors.Is(expandErr, volume.ErrExpansionSpareCreating) {
		csilog.LogInfoS(ctx, "waiting for the expansion spare to finish zeroing; the CO retries the expand", "reason", expandErr.Error())
		return nil, status.Errorf(codes.Unavailable, "Waiting for the expansion spare to finish zeroing: %v", expandErr)
	}
	if expandErr != nil {
		csilog.LogErrorS(ctx, expandErr, "failed to expand local partitions")
		return nil, status.Errorf(codes.Internal, "Failed to expand local partitions: %v", expandErr)
	}

	// Step 5: Wait for partition replacements to finish syncing at target size.
	// Release the volume lock so the reconciler can make progress during the wait.
	n.volumeLock.Unlock(req.GetVolumeId())
	lockHeld = false
	wrappedErr = volume.WaitForReplacements(ctx, n.k8sClient, req.GetVolumeId(), targetSize)
	if wrappedErr != nil {
		if ctx.Err() != nil {
			csilog.LogInfoS(ctx, "not every md array member has reached the target size yet; the CO retries the expand", "targetSize", targetSize)
		} else {
			csilog.LogErrorS(ctx, wrappedErr, "failed waiting for partition replacements")
		}

		return nil, wrappedErr
	}

	// Step 6: Grow MD array and XFS filesystem, then rank the partitions.
	wrappedErr = n.volumeLock.Lock(req.GetVolumeId())
	if wrappedErr != nil {
		csilog.LogErrorS(ctx, wrappedErr, "failed to re-lock volume after wait")
		return nil, wrappedErr
	}
	lockHeld = true
	err = volume.FinishExpansion(ctx, volumeCR, targetSize, req.GetVolumePath())
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to finish expansion")
		return nil, status.Errorf(codes.Internal, "Failed to finish expansion: %v", err)
	}
	// A partition that dropped during the resize keeps the old size. Unless the
	// others rank above it before the resize counts as done, another node can start
	// the volume from it, and nothing repeats the resize. The grow dropped the
	// device scan, so the lookup and the ranks use one made after xfs_growfs.
	mdDevice, err := volume.FindMDDeviceByVolumeID(ctx, volumeCR.Name)
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to find the md array after the resize")
		return nil, status.Errorf(codes.Internal, "Failed to find the md array after the resize: %v", err)
	}
	err = n.k8sClient.BumpObservedGenerations(ctx, volumeCR.Name, n.nodeID, mdDevice.Name, true)
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to rank the partitions after the resize", "mdDeviceName", mdDevice.Name)
		return nil, status.Errorf(codes.Unavailable, "Failed to rank the partitions after the resize: %v", err)
	}

	// Step 7: Transition phase to Synced.
	err = n.k8sClient.UpdateVolumePhase(ctx, volumeCR.Name, k8s.PhaseSynced)
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to update volume phase to Synced")
		return nil, status.Errorf(codes.Internal, "Failed to update volume phase: %v", err)
	}
	volumeCR.Status.Phase = k8s.PhaseSynced

	csilog.LogInfoS(ctx, "volume expansion complete",
		"capacityBytes", volumeCR.Spec.Capacity.Value())

	return &csi.NodeExpandVolumeResponse{
		CapacityBytes: volumeCR.Spec.Capacity.Value(),
	}, nil
}

// NodeGetInfo get the node info.
//
//nolint:funlen // orchestration function with clear sequential steps
func (n *nodeServer) NodeGetInfo(ctx context.Context, req *csi.NodeGetInfoRequest) (*csi.NodeGetInfoResponse, error) {
	// A local NVMe drive that stops answering keeps a broken md array looking
	// alive until nvme_core gives up on it, about 2 x io_timeout + admin_timeout.
	ioTimeout, adminTimeout, err := nvmeof.NVMeCoreTimeouts()
	switch {
	case err != nil:
		csilog.LogWarningS(ctx, "cannot read the nvme_core timeouts", "error", err.Error())
	case min(ioTimeout, adminTimeout) < nvmeof.MinRecommendedNVMeCoreTimeout || max(ioTimeout, adminTimeout) > nvmeof.MaxRecommendedNVMeCoreTimeout:
		csilog.LogWarningS(ctx, "nvme_core timeouts are outside the recommended 1 to 5 s: above that a local NVMe drive that stops answering "+
			"hides a broken md array for about 2 x io_timeout + admin_timeout seconds, below it a healthy drive that stalls briefly gets reset; "+
			"set nvme_core.io_timeout and nvme_core.admin_timeout on the kernel command line, 5 for consumer drives, down to 1 for server-grade drives",
			"ioTimeout", ioTimeout, "adminTimeout", adminTimeout,
			"recommendedMin", nvmeof.MinRecommendedNVMeCoreTimeout, "recommendedMax", nvmeof.MaxRecommendedNVMeCoreTimeout)
	default:
	}

	initramfsAssembles, err := mdraid.InitramfsAssemblesEveryArray()
	switch {
	case err != nil:
		csilog.LogWarningS(ctx, "cannot tell whether the initramfs assembles md arrays", "error", err.Error())
	case initramfsAssembles:
		csilog.LogErrorS(ctx, nil, "this node booted with rd.auto on and no rd.md.uuid: a dracut initramfs then assembles every md array at boot, MeshStor's included, "+
			"whatever the udev rules say; remove rd.auto from the kernel command line, or list the host's own md arrays with rd.md.uuid, and reboot; "+
			"a host whose initramfs image has an rd.md.uuid built in is safe without it")
	default:
	}

	// The RDMA addresses only feed the annotation hint below, so a failed read
	// must not keep kubelet from registering the driver.
	rdmaAddresses, err := network.GetRDMAAddresses(ctx)
	switch {
	case err != nil:
		csilog.LogWarningS(ctx, "cannot read the RDMA addresses", "error", err.Error())
	case len(rdmaAddresses) == 0:
		csilog.LogInfoS(ctx, "no up RDMA link with a network interface found")
	default:
		node, err := n.k8sClient.GetNode(ctx, n.nodeID)
		if err != nil {
			csilog.LogErrorS(ctx, err, "failed to get node for RDMA annotation check", "node", n.nodeID)
			return nil, status.Errorf(codes.Unavailable, "Failed to get node: %v", err)
		}
		current := node.Annotations[k8s.AddressRDMALabelKey]
		if !k8s.AnnotationMatchesRDMAAddresses(current, rdmaAddresses) {
			csilog.LogInfoS(ctx, "RDMA addresses detected; annotate node to enable NVMe-over-RDMA",
				"node", n.nodeID,
				"annotation", k8s.AddressRDMALabelKey,
				"want", strings.Join(rdmaAddresses, ","),
				"have", current,
			)
		}
	}

	// check selected block devices
	localNode, err := nodeinfo.GetLocalNode(ctx, n.k8sClient, n.nodeID)
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to get local node")
		return nil, status.Errorf(codes.Unavailable, "Failed to get local node: %v", err)
	}

	// check selected block devices
	selectedBlockDevices, err := localNode.GetSelectedDevices(ctx, MinimalVolumeSize)
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to get selected block devices")
		return nil, status.Errorf(codes.Unavailable, "Failed to get selected block devices: %v", err)
	}

	if len(selectedBlockDevices) == 0 {
		csilog.LogWarningS(ctx, "no selected block devices found")
	} else {
		deviceNames := lo.Map(selectedBlockDevices, func(device meshstorv1.MeshStorNodeDevice, _ int) string { return device.Spec.Device })
		csilog.LogInfoS(ctx, "selected block devices", "devices", deviceNames)
		for _, device := range selectedBlockDevices {
			if device.Spec.SectorSize != 4096 { //nolint:mnd // it is 4k logical sector size
				csilog.LogWarningS(ctx, "logical sector size is suboptimal", "device", device.Spec.Device, "logicalSectorSize", device.Spec.SectorSize)
			}
			if !goparted.HasGPT(device.Spec.Device) {
				csilog.LogWarningS(ctx, "disk has no GPT partition table", "device", device.Spec.Device)
			}
		}

		volumeCRs, err := n.k8sClient.ListVolumesByNodeID(ctx, n.nodeID)
		if err != nil {
			csilog.LogErrorS(ctx, err, "failed to list volume CRs for orphan partition log")
			return nil, status.Errorf(codes.Unavailable, "Failed to list volume CRs for orphan partition log: %v", err)
		}
		for _, device := range selectedBlockDevices {
			nodeinfo.LogOrphanPartitions(ctx, n.nodeID, device.Spec.Device, volumeCRs)
		}
	}

	return &csi.NodeGetInfoResponse{NodeId: n.nodeID}, nil
}

func (n *nodeServer) waitForOwnerRelease(ctx context.Context, volumeID string) (*meshstorv1.MeshStorVolume, error) {
	deadline := time.Now().Add(ownerReleaseTimeout)
	waiting := false
	for {
		volumeCR, err := n.k8sClient.GetVolume(ctx, volumeID)
		if err != nil {
			csilog.LogErrorS(ctx, err, "failed to get volume CR")
			return nil, err
		}
		ownerNodeID := volumeCR.Status.NodeName
		if ownerNodeID == "" || ownerNodeID == n.nodeID {
			return volumeCR, nil
		}
		// GetNode returns a zero Node, not an error, for an absent one.
		ownerNode, err := n.k8sClient.GetNode(ctx, ownerNodeID)
		if err != nil {
			csilog.LogErrorS(ctx, err, "failed to get previous owner node", "previousOwner", ownerNodeID)
			return nil, status.Errorf(codes.Unavailable, "Failed to get previous owner node %s: %v", ownerNodeID, err)
		}
		if ownerNode.Name == "" || k8s.IsNodeOutOfService(ownerNode, k8s.GetOwnerNotReadyTimeout(volumeCR)) {
			csilog.LogWarningS(ctx, "previous owner is gone or out of service, claiming the volume without its release", "previousOwner", ownerNodeID)
			return volumeCR, nil
		}
		if time.Now().After(deadline) {
			csilog.LogWarningS(ctx, "deferring NodeStage until the previous owner releases the volume", "previousOwner", ownerNodeID)
			return nil, status.Errorf(codes.Unavailable, "Volume is still owned by %s; retry after it releases", ownerNodeID)
		}
		if !waiting {
			csilog.LogInfoS(ctx, "waiting for the previous owner to release the volume", "previousOwner", ownerNodeID)
			waiting = true
		}
		time.Sleep(ownerReleasePollInterval)
	}
}

func (n *nodeServer) validateNodeStageVolumeRequest(req *csi.NodeStageVolumeRequest) error {
	if req.GetVolumeId() == "" {
		return status.Error(codes.InvalidArgument, "Volume id not provided")
	}

	if req.GetStagingTargetPath() == "" {
		return status.Error(codes.InvalidArgument, "Staging target path not provided")
	}

	if req.GetVolumeCapability() == nil {
		return status.Error(codes.InvalidArgument, "Volume capability not provided")
	}

	return ValidateVolumeCapability(req.GetVolumeCapability())
}

func (n *nodeServer) validateNodePublishVolumeRequest(req *csi.NodePublishVolumeRequest) error {
	if req.GetVolumeId() == "" {
		return status.Error(codes.InvalidArgument, "Volume id not provided")
	}

	if req.GetTargetPath() == "" {
		return status.Error(codes.InvalidArgument, "Target path not provided")
	}

	volumeCapability := req.GetVolumeCapability()
	if volumeCapability == nil {
		return status.Error(codes.InvalidArgument, "Volume capability not provided")
	}

	wrappedErr := ValidateVolumeCapability(volumeCapability)
	if wrappedErr != nil {
		return wrappedErr
	}

	return nil
}
