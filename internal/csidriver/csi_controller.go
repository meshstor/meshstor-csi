// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package csidriver

import (
	"context"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/mdraid"
	"github.com/meshstor/meshstor-csi/internal/nodeinfo"
	"github.com/meshstor/meshstor-csi/internal/volume"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/pkg/csilog"
)

type controllerServer struct {
	csi.UnimplementedControllerServer

	k8sClient *k8s.Client
}

var _ csi.ControllerServer = &controllerServer{}

// ControllerGetCapabilities get controller capabilities.
func (d *controllerServer) ControllerGetCapabilities(ctx context.Context, req *csi.ControllerGetCapabilitiesRequest) (*csi.ControllerGetCapabilitiesResponse, error) {
	// capabilities are static for this CSI.
	controllerCaps := []csi.ControllerServiceCapability_RPC_Type{
		csi.ControllerServiceCapability_RPC_CREATE_DELETE_VOLUME,
		csi.ControllerServiceCapability_RPC_LIST_VOLUMES,
		csi.ControllerServiceCapability_RPC_GET_VOLUME,
		csi.ControllerServiceCapability_RPC_EXPAND_VOLUME,
	}

	caps := make([]*csi.ControllerServiceCapability, 0, len(controllerCaps))
	for _, cap := range controllerCaps {
		csc := &csi.ControllerServiceCapability{
			Type: &csi.ControllerServiceCapability_Rpc{
				Rpc: &csi.ControllerServiceCapability_RPC{
					Type: cap,
				},
			},
		}
		caps = append(caps, csc)
	}

	return &csi.ControllerGetCapabilitiesResponse{Capabilities: caps}, nil
}

// CreateVolume creates a volume.
//
//nolint:funlen,gocognit,gocyclo // a flat run of parse-and-refuse steps; long, but still readable
func (d *controllerServer) CreateVolume(ctx context.Context, req *csi.CreateVolumeRequest) (*csi.CreateVolumeResponse, error) {
	if req.GetName() == "" {
		csilog.LogErrorS(ctx, nil, "Volume Name cannot be empty")
		return nil, status.Error(codes.InvalidArgument, "Volume Name cannot be empty")
	}

	if req.GetVolumeCapabilities() == nil {
		csilog.LogErrorS(ctx, nil, "Volume Capabilities cannot be empty")
		return nil, status.Error(codes.InvalidArgument, "Volume Capabilities cannot be empty")
	}

	// Refuse here what NodeStage would refuse (another fsType, block, a
	// multi-node mode): otherwise the PVC binds and its pod never mounts.
	for _, volumeCapability := range req.GetVolumeCapabilities() {
		wrappedErr := ValidateVolumeCapability(volumeCapability)
		if wrappedErr != nil {
			csilog.LogErrorS(ctx, wrappedErr, "failed to validate volume capability")
			return nil, wrappedErr
		}
	}

	replicaCount, err := k8s.ParseVolumeContextValue(req.GetParameters(), k8s.ReplicaCountContextKey)
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to parse number of replicas")
		return nil, status.Errorf(codes.InvalidArgument, "Failed to parse number of replicas: %v", err)
	}

	stripeWidth, err := k8s.ParseVolumeContextValue(req.GetParameters(), k8s.StripeWidthContextKey)
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to parse drives per stripe")
		return nil, status.Errorf(codes.InvalidArgument, "Failed to parse drives per stripe: %v", err)
	}

	memberMissingTimeout, err := k8s.ParseVolumeContextValue(req.GetParameters(), k8s.MemberMissingTimeoutContextKey)
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to parse member missing timeout")
		return nil, status.Errorf(codes.InvalidArgument, "Failed to parse member missing timeout: %v", err)
	}

	memberRequestedTimeout, err := k8s.ParseVolumeContextValue(req.GetParameters(), k8s.MemberRequestedTimeoutContextKey)
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to parse member requested timeout")
		return nil, status.Errorf(codes.InvalidArgument, "Failed to parse member requested timeout: %v", err)
	}

	ownerNotReadyTimeout, err := k8s.ParseVolumeContextValue(req.GetParameters(), k8s.OwnerNotReadyTimeoutContextKey)
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to parse owner not ready timeout")
		return nil, status.Errorf(codes.InvalidArgument, "Failed to parse owner not ready timeout: %v", err)
	}

	subsystem, err := k8s.ParseVolumeContextString(req.GetParameters(), k8s.SubsystemContextKey)
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to parse subsystem")
		return nil, status.Errorf(codes.InvalidArgument, "Failed to parse subsystem: %v", err)
	}

	bitmap, err := k8s.ParseVolumeContextString(req.GetParameters(), k8s.BitmapContextKey)
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to parse bitmap")
		return nil, status.Errorf(codes.InvalidArgument, "Failed to parse bitmap: %v", err)
	}
	if bitmap == mdraid.BitmapLockless {
		csilog.LogWarningS(ctx, "bitmap=lockless is not recommended: the stability of the lockless bitmap (llbitmap) is not yet proven in real production environments; use bitmap=internal")
	}

	sectorSize, err := k8s.ParseSectorSize(req.GetParameters())
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to parse sector size")
		return nil, status.Errorf(codes.InvalidArgument, "Failed to parse sector size: %v", err)
	}

	stableWrites, err := k8s.ParseStableWrites(req.GetParameters())
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to parse stable writes")
		return nil, status.Errorf(codes.InvalidArgument, "Failed to parse stable writes: %v", err)
	}

	capacityRange := req.GetCapacityRange()
	if capacityRange == nil {
		csilog.LogErrorS(ctx, nil, "CapacityRange cannot be empty")
		return nil, status.Error(codes.InvalidArgument, "CapacityRange cannot be empty")
	}

	// The size of the volume: the request, or MinimalVolumeSize when the
	// request is smaller, divided over the stripeWidth columns. The partition
	// of a column is rounded up to a whole MiB, so the volume is never
	// smaller than either. Example: 100 MiB at stripeWidth 3 becomes 512 MiB,
	// then 3 partitions of 171 MiB, 513 MiB in all.
	// The check below still sees the request itself: a size of zero or less
	// is refused, and so is a limit below the rounded size.
	requiredBytes := capacityRange.GetRequiredBytes()
	limitBytes := capacityRange.GetLimitBytes()
	alignedPartitionSize := k8s.AlignToMiB((max(requiredBytes, MinimalVolumeSize) + int64(stripeWidth) - 1) / int64(stripeWidth))
	alignedCapacityBytes := alignedPartitionSize * int64(stripeWidth)
	if requiredBytes <= 0 || limitBytes < 0 || alignedCapacityBytes < 0 || (limitBytes > 0 && alignedCapacityBytes > limitBytes) {
		csilog.LogErrorS(ctx, nil, "Invalid CapacityRange: required_bytes (%d), limit_bytes (%d), aligned_capacity_bytes (%d)", requiredBytes, limitBytes, alignedCapacityBytes)
		return nil, status.Errorf(codes.OutOfRange, "Invalid CapacityRange: required_bytes (%d), limit_bytes (%d), aligned_capacity_bytes (%d)", requiredBytes, limitBytes, alignedCapacityBytes)
	}

	// Check if volume CR already exists.
	volumeCR, wrappedErr := d.k8sClient.GetVolume(ctx, req.GetName())
	if wrappedErr != nil && status.Code(wrappedErr) != codes.NotFound { //nolint:gocritic,nestif // prefer else-if here
		csilog.LogErrorS(ctx, wrappedErr, "failed to get volume CR")
		return nil, wrappedErr
	} else if status.Code(wrappedErr) == codes.NotFound {
		// The scheduler records the pod's node on a WaitForFirstConsumer
		// claim before provisioning. With no claim metadata or no selected
		// node the owner stays unknown.
		ownerNodeID := ""
		claimName := req.GetParameters()[k8s.ClaimNameContextKey]
		claimNamespace := req.GetParameters()[k8s.ClaimNamespaceContextKey]
		if claimName != "" && claimNamespace != "" {
			claim, err := d.k8sClient.GetPVC(ctx, claimNamespace, claimName)
			if err != nil {
				csilog.LogErrorS(ctx, err, "failed to get claim %s/%s", claimNamespace, claimName)
				return nil, status.Errorf(codes.Unavailable, "Failed to get claim %s/%s: %v", claimNamespace, claimName, err)
			}
			ownerNodeID = claim.GetAnnotations()[k8s.SelectedNodeAnnotationKey]
		}

		// Pre-flight: verify enough nodes have drives with sufficient free space
		// per partition, the remote copies beyond the relocation reserve
		err = nodeinfo.CheckCapacity(ctx, d.k8sClient, replicaCount, stripeWidth, alignedCapacityBytes, sectorSize, true, ownerNodeID)
		if err != nil {
			csilog.LogErrorS(ctx, err, "not enough space to create volume")
			return nil, err
		}

		err := d.k8sClient.CreateVolume(ctx, req.GetName(), alignedCapacityBytes, replicaCount, stripeWidth,
			memberMissingTimeout, memberRequestedTimeout, ownerNotReadyTimeout, subsystem, bitmap, sectorSize, stableWrites)
		if err != nil {
			csilog.LogErrorS(ctx, err, "failed to create volume CR")
			return nil, status.Errorf(codes.Unavailable, "Failed to create volume CR: %v", err)
		}
	} else if volumeCR.Spec.Capacity.Value() != alignedCapacityBytes {
		csilog.LogErrorS(ctx, nil, "Volume with the same name exists but with different capacity")
		return nil, status.Errorf(codes.AlreadyExists, "Volume with the same name exists but with different capacity")
	} else if !blkid.SectorSizeMatches(volumeCR.Spec.SectorSize, sectorSize) {
		// Immutable: an existing volume's sector size cannot change. A legacy
		// CR with SectorSize==0 (unconstrained) matches any request and is left
		// as-is — there is no upgrade path to a fixed size (LBS can't change
		// once data exists).
		csilog.LogErrorS(ctx, nil, "Volume with the same name exists but with different sector size")
		return nil, status.Errorf(codes.AlreadyExists, "Volume with the same name exists but with different sector size")
	}

	return &csi.CreateVolumeResponse{Volume: &csi.Volume{
		VolumeId:      req.GetName(),
		CapacityBytes: alignedCapacityBytes,
		VolumeContext: req.GetParameters(),
	}}, nil
}

// DeleteVolume deletes the CR directly when it carries no partitions (a volume
// provisioned but never staged, or whose partitions per-node reconcilers have
// already removed), returning success in one call. Otherwise it marks every
// partition as Deleting and returns Unavailable until per-node reconcilers
// remove the partitions and the CR; the next call observes NotFound and returns
// success. Idempotent for already-missing CRs.
func (d *controllerServer) DeleteVolume(ctx context.Context, req *csi.DeleteVolumeRequest) (*csi.DeleteVolumeResponse, error) {
	if req.GetVolumeId() == "" {
		csilog.LogErrorS(ctx, nil, "Volume id not provided")
		return nil, status.Error(codes.InvalidArgument, "Volume id not provided")
	}

	volumeCR, wrappedErr := d.k8sClient.GetVolume(ctx, req.GetVolumeId())
	if status.Code(wrappedErr) == codes.NotFound {
		return &csi.DeleteVolumeResponse{}, nil
	}
	if wrappedErr != nil {
		csilog.LogErrorS(ctx, wrappedErr, "failed to get volume CR")
		return nil, wrappedErr
	}

	// An empty partition list means no kernel partition was ever recorded for
	// this volume, so nothing on disk is orphaned: delete the CR directly.
	// Such a CR is never reached by the partition-driven reconciler cleanup, so
	// without this the CR — and the DeleteVolume RPC polling for it to vanish —
	// would linger forever. No record exists while the list is empty: the reap and the
	// expired-request removal never write an empty list, the move refuses the last
	// entry, and every apply body carries an entry.
	if len(volumeCR.Status.Partitions) == 0 {
		err := d.k8sClient.DeleteVolume(ctx, req.GetVolumeId())
		if err != nil {
			csilog.LogErrorS(ctx, err, "failed to delete empty volume CR")
			return nil, status.Errorf(codes.Unavailable, "Failed to delete empty volume CR: %v", err)
		}

		return &csi.DeleteVolumeResponse{}, nil
	}

	// Mark all remaining partitions as Deleting so per-node reconcilers pick
	// them up for cleanup, then signal the caller to retry until the CR vanishes.
	cascadeErr := d.k8sClient.RequestVolumeAllPartitionsDeletion(ctx, volumeCR)
	if cascadeErr != nil {
		csilog.LogErrorS(ctx, cascadeErr, "failed to mark all partitions as deleting")
		return nil, status.Errorf(codes.Unavailable, "Failed to mark partitions as deleting: %v", cascadeErr)
	}

	// Refresh the node labels so per-node reconcilers can discover the volume by
	// its node label and pick up the now-Deleting partitions for cleanup. If the
	// reconciler has already finished and removed the CR (it raced ahead of this
	// refresh; in controller-only sanity the cascade removes it synchronously),
	// the refresh observes NotFound: the CR is gone, so the volume is deleted --
	// report success rather than a spurious Unavailable.
	labelErr := d.k8sClient.UpdateVolumeNodeLabels(ctx, volumeCR)
	if status.Code(labelErr) == codes.NotFound {
		return &csi.DeleteVolumeResponse{}, nil
	}
	if labelErr != nil {
		csilog.LogErrorS(ctx, labelErr, "failed to update volume node labels")
		return nil, status.Errorf(codes.Unavailable, "Failed to update volume node labels: %v", labelErr)
	}

	return nil, status.Errorf(codes.Unavailable, "Not all partitions were deleted for volume %s", req.GetVolumeId())
}

// ControllerPublishVolume publish a volume.
func (d *controllerServer) ControllerPublishVolume(ctx context.Context, req *csi.ControllerPublishVolumeRequest) (*csi.ControllerPublishVolumeResponse, error) {
	return nil, status.Error(codes.Unimplemented, "ControllerPublishVolume not supported")
}

// ControllerUnpublishVolume unpublish a volume.
func (d *controllerServer) ControllerUnpublishVolume(ctx context.Context, req *csi.ControllerUnpublishVolumeRequest) (*csi.ControllerUnpublishVolumeResponse, error) {
	return nil, status.Error(codes.Unimplemented, "ControllerUnpublishVolume not supported")
}

// ValidateVolumeCapabilities validate volume capabilities.
func (d *controllerServer) ValidateVolumeCapabilities(ctx context.Context, req *csi.ValidateVolumeCapabilitiesRequest) (*csi.ValidateVolumeCapabilitiesResponse, error) {
	if req.GetVolumeId() == "" {
		csilog.LogErrorS(ctx, nil, "Volume id not provided")
		return nil, status.Error(codes.InvalidArgument, "Volume id not provided")
	}

	caps := req.GetVolumeCapabilities()
	if len(caps) == 0 {
		csilog.LogErrorS(ctx, nil, "volume capabilities is empty")
		return nil, status.Error(codes.InvalidArgument, "volume capabilities is empty")
	}
	// An unsupported capability is an answer, not an error: the CSI spec has the
	// plugin leave confirmed unset and say why.
	for _, cap := range caps {
		wrappedErr := ValidateVolumeCapability(cap)
		if wrappedErr != nil {
			csilog.LogInfoS(ctx, "volume capability not supported", "reason", status.Convert(wrappedErr).Message())
			return &csi.ValidateVolumeCapabilitiesResponse{Message: status.Convert(wrappedErr).Message()}, nil
		}
	}

	_, wrappedErr := d.k8sClient.GetVolume(ctx, req.GetVolumeId())
	if wrappedErr != nil {
		csilog.LogErrorS(ctx, wrappedErr, "failed to get volume CR")
		return nil, wrappedErr
	}

	return &csi.ValidateVolumeCapabilitiesResponse{
		Confirmed: &csi.ValidateVolumeCapabilitiesResponse_Confirmed{
			VolumeContext:      req.GetVolumeContext(),
			VolumeCapabilities: caps,
			Parameters:         req.GetParameters(),
		},
	}, nil
}

// ListVolumes list volumes.
func (d *controllerServer) ListVolumes(ctx context.Context, req *csi.ListVolumesRequest) (*csi.ListVolumesResponse, error) {
	volumeList, err := d.k8sClient.ListVolumes(ctx)
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to list volume CRs")
		return nil, status.Errorf(codes.Unavailable, "Failed to list volume CRs: %v", err)
	}

	startIndex, wrappedErr := k8s.GetStartIndexFromStartingToken(volumeList, req.GetStartingToken())
	if wrappedErr != nil {
		csilog.LogErrorS(ctx, wrappedErr, "failed to get start index from starting token")
		return nil, wrappedErr
	}

	entries := []*csi.ListVolumesResponse_Entry{}
	nextToken := ""
	count := 0
	maxEntries := int(req.GetMaxEntries())

	for index := startIndex; index < len(volumeList); index++ {
		if maxEntries > 0 && count >= maxEntries {
			nextToken = volumeList[index-1].Name
			break
		}

		entries = append(entries, &csi.ListVolumesResponse_Entry{
			Volume: &csi.Volume{
				VolumeId:      volumeList[index].Name,
				CapacityBytes: volumeList[index].Spec.Capacity.Value(),
			},
			Status: &csi.ListVolumesResponse_VolumeStatus{
				PublishedNodeIds: []string{volumeList[index].Status.NodeName},
				VolumeCondition:  volume.GetVolumeConditionFromVolumeCR(ctx, &volumeList[index]),
			},
		})
		count++
	}

	// Determine next token if we have more items to return
	if maxEntries > 0 && startIndex+count < len(volumeList) {
		if len(entries) > 0 {
			nextToken = entries[len(entries)-1].GetVolume().GetVolumeId()
		}
	}

	return &csi.ListVolumesResponse{
		Entries:   entries,
		NextToken: nextToken,
	}, nil
}

// CreateSnapshot create a snapshot.
func (d *controllerServer) CreateSnapshot(ctx context.Context, req *csi.CreateSnapshotRequest) (*csi.CreateSnapshotResponse, error) {
	return nil, status.Error(codes.Unimplemented, "CreateSnapshot not supported")
}

// DeleteSnapshot delete a snapshot.
func (d *controllerServer) DeleteSnapshot(ctx context.Context, req *csi.DeleteSnapshotRequest) (*csi.DeleteSnapshotResponse, error) {
	return nil, status.Error(codes.Unimplemented, "DeleteSnapshot not supported")
}

// ListSnapshots list snapshots.
func (d *controllerServer) ListSnapshots(ctx context.Context, req *csi.ListSnapshotsRequest) (*csi.ListSnapshotsResponse, error) {
	return nil, status.Error(codes.Unimplemented, "ListSnapshots not supported")
}

// minPartitionGrowthBytes is the smallest step a resize grows each partition
// by. mdadm reserves up to 129 MiB at the start of each member (its data
// offset), and an older partition within that of the new size passes the size
// check yet is refused by mdadm.
const minPartitionGrowthBytes int64 = 256 << 20

// ControllerExpandVolume expand a volume.
func (d *controllerServer) ControllerExpandVolume(ctx context.Context, req *csi.ControllerExpandVolumeRequest) (*csi.ControllerExpandVolumeResponse, error) {
	if req.GetVolumeId() == "" {
		csilog.LogErrorS(ctx, nil, "Volume id not provided")
		return nil, status.Error(codes.InvalidArgument, "Volume id not provided")
	}

	capacityRange := req.GetCapacityRange()
	if capacityRange == nil || capacityRange.GetRequiredBytes() <= 0 {
		csilog.LogErrorS(ctx, nil, "CapacityRange with positive RequiredBytes is required")
		return nil, status.Error(codes.InvalidArgument, "CapacityRange with positive RequiredBytes is required")
	}

	requiredBytes := capacityRange.GetRequiredBytes()

	volumeCR, wrappedErr := d.k8sClient.GetVolume(ctx, req.GetVolumeId())
	if wrappedErr != nil {
		csilog.LogErrorS(ctx, wrappedErr, "failed to get volume CR")
		return nil, wrappedErr
	}

	// Align per-partition size up to 1 MiB, then derive total capacity. The
	// division rounds up: the answer below claims at least requiredBytes.
	stripeWidth := max(volumeCR.Spec.StripeWidth, 1)
	alignedPartitionSize := k8s.AlignToMiB((requiredBytes + int64(stripeWidth) - 1) / int64(stripeWidth))
	alignedCapacityBytes := alignedPartitionSize * int64(stripeWidth)
	// A size near the int64 limit overflows to a negative one, which the check
	// below would take for a size the volume already has.
	if alignedCapacityBytes < 0 {
		csilog.LogErrorS(ctx, nil, "Invalid CapacityRange: required_bytes (%d), aligned_capacity_bytes (%d)", requiredBytes, alignedCapacityBytes)
		return nil, status.Errorf(codes.OutOfRange, "Invalid CapacityRange: required_bytes (%d), aligned_capacity_bytes (%d)", requiredBytes, alignedCapacityBytes)
	}

	// Every answer is the size asked for, not the size the volume grew to: the
	// external resizer writes the answer to the PV, and a later request at or
	// below the PV makes it resume the earlier request, forever.
	// idempotent: already at or above requested size, which also answers a
	// smaller request: nothing ever shrinks
	if alignedCapacityBytes <= volumeCR.Spec.Capacity.Value() {
		return &csi.ControllerExpandVolumeResponse{
			CapacityBytes:         requiredBytes,
			NodeExpansionRequired: true,
		}, nil
	}
	// A small request grows by the minimum step instead; a retry of it finds
	// the volume already grown and returns above.
	alignedPartitionSize = max(alignedPartitionSize, k8s.PartitionSizeBytes(volumeCR.Spec.Capacity.Value(), stripeWidth)+minPartitionGrowthBytes)
	alignedCapacityBytes = alignedPartitionSize * int64(stripeWidth)

	// Pre-flight: verify enough nodes can host a full new-size partition per the
	// recreation worst case. In-place tail-grow is not guaranteed (no contiguous
	// free space after a partition), in which case expansion recreates the member
	// at full size — so we size the check for the full per-partition capacity, the
	// same check CreateVolume uses, not a growth delta. Each member node carves
	// its own spare, so the relocation reserve for remote copies does not apply.
	//
	// NOTE: this verifies replicaCount qualifying nodes exist, not that THIS
	// volume's specific member nodes have room. Recreation happens on the node
	// already holding the member, so a full member node can still stall NodeExpand
	// retries. Accepted: no worse than the prior owner-only check.
	err := nodeinfo.CheckCapacity(ctx, d.k8sClient, volumeCR.Spec.ReplicaCount, stripeWidth, alignedCapacityBytes, volumeCR.Spec.SectorSize, false, "")
	if err != nil {
		csilog.LogErrorS(ctx, err, "not enough space to expand volume")
		return nil, err
	}

	err = d.k8sClient.UpdateVolumeCapacity(ctx, volumeCR, alignedCapacityBytes)
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to update volume capacity")
		return nil, status.Errorf(codes.Unavailable, "Failed to update volume capacity: %v", err)
	}
	csilog.LogInfoS(ctx, "updated volume capacity for expansion",
		"volumeID", req.GetVolumeId(),
		"requiredBytes", requiredBytes,
		"newCapacityBytes", alignedCapacityBytes,
	)

	return &csi.ControllerExpandVolumeResponse{
		CapacityBytes:         requiredBytes,
		NodeExpansionRequired: true,
	}, nil
}

// ControllerGetVolume get a volume.
func (d *controllerServer) ControllerGetVolume(ctx context.Context, req *csi.ControllerGetVolumeRequest) (*csi.ControllerGetVolumeResponse, error) {
	if req.GetVolumeId() == "" {
		csilog.LogErrorS(ctx, nil, "Volume id not provided")
		return nil, status.Error(codes.InvalidArgument, "Volume id not provided")
	}

	volumeCR, wrappedErr := d.k8sClient.GetVolume(ctx, req.GetVolumeId())
	if wrappedErr != nil {
		csilog.LogErrorS(ctx, wrappedErr, "failed to get volume CR")
		return nil, wrappedErr
	}

	return &csi.ControllerGetVolumeResponse{
		Volume: &csi.Volume{
			VolumeId:      volumeCR.Name,
			CapacityBytes: volumeCR.Spec.Capacity.Value(),
		},
		Status: &csi.ControllerGetVolumeResponse_VolumeStatus{
			PublishedNodeIds: []string{volumeCR.Status.NodeName},
			VolumeCondition:  volume.GetVolumeConditionFromVolumeCR(ctx, volumeCR),
		},
	}, nil
}

// ControllerModifyVolume modify a volume.
func (d *controllerServer) ControllerModifyVolume(ctx context.Context, req *csi.ControllerModifyVolumeRequest) (*csi.ControllerModifyVolumeResponse, error) {
	return nil, status.Error(codes.Unimplemented, "ControllerModifyVolume not supported")
}
