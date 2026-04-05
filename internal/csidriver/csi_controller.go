// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package csidriver

import (
	"context"
	"os"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/volume"
	"github.com/meshstor/meshstor-csi/internal/volumeid"
	"github.com/meshstor/meshstor-csi/internal/volumelock"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/pkg/csilog"
)

type controllerServer struct {
	csi.UnimplementedControllerServer

	k8sClient  *k8s.Client
	volumeLock *volumelock.Map
}

var _ csi.ControllerServer = &controllerServer{}

// ControllerGetCapabilities get controller capabilities.
func (d *controllerServer) ControllerGetCapabilities(ctx context.Context, req *csi.ControllerGetCapabilitiesRequest) (*csi.ControllerGetCapabilitiesResponse, error) {
	// capabilities are static for this CSI.
	controllerCaps := []csi.ControllerServiceCapability_RPC_Type{
		csi.ControllerServiceCapability_RPC_CREATE_DELETE_VOLUME,
		csi.ControllerServiceCapability_RPC_GET_CAPACITY,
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
//nolint:funlen // it is long, but still readable
func (d *controllerServer) CreateVolume(ctx context.Context, req *csi.CreateVolumeRequest) (*csi.CreateVolumeResponse, error) {
	if req.GetName() == "" {
		csilog.LogErrorS(ctx, nil, "Volume Name cannot be empty")
		return nil, status.Error(codes.InvalidArgument, "Volume Name cannot be empty")
	}

	if req.GetVolumeCapabilities() == nil {
		csilog.LogErrorS(ctx, nil, "Volume Capabilities cannot be empty")
		return nil, status.Error(codes.InvalidArgument, "Volume Capabilities cannot be empty")
	}

	numberOfCopies, err := k8s.ParseVolumeContextValue(req.GetParameters(), k8s.NumberOfCopiesContextKey)
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to parse number of copies")
		return nil, status.Errorf(codes.InvalidArgument, "Failed to parse number of copies: %v", err)
	}

	drivesPerCopy, err := k8s.ParseVolumeContextValue(req.GetParameters(), k8s.DrivesPerCopyContextKey)
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to parse drives per copy")
		return nil, status.Errorf(codes.InvalidArgument, "Failed to parse drives per copy: %v", err)
	}

	memberMissingTimeout, err := k8s.ParseVolumeContextValue(req.GetParameters(), k8s.MemberMissingTimeoutContextKey)
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to parse member missing timeout")
		return nil, status.Errorf(codes.InvalidArgument, "Failed to parse member missing timeout: %v", err)
	}

	capacityRange := req.GetCapacityRange()
	if capacityRange == nil {
		csilog.LogErrorS(ctx, nil, "CapacityRange cannot be empty")
		return nil, status.Error(codes.InvalidArgument, "CapacityRange cannot be empty")
	}

	// Align per-partition size up to 1 MiB, then derive total capacity.
	// When drivesPerCopy > 1 the volume is striped across multiple drives,
	// so each partition holds requiredBytes/drivesPerCopy (aligned to MiB).
	requiredBytes := capacityRange.GetRequiredBytes()
	limitBytes := capacityRange.GetLimitBytes()
	alignedPartitionSize := k8s.AlignToMiB(requiredBytes / int64(drivesPerCopy))
	alignedCapacityBytes := alignedPartitionSize * int64(drivesPerCopy)
	if requiredBytes <= 0 || limitBytes < 0 || alignedCapacityBytes < 0 || (limitBytes > 0 && alignedCapacityBytes > limitBytes) {
		csilog.LogErrorS(ctx, nil, "Invalid CapacityRange: required_bytes (%d), limit_bytes (%d), aligned_capacity_bytes (%d)", requiredBytes, limitBytes, alignedCapacityBytes)
		return nil, status.Errorf(codes.OutOfRange, "Invalid CapacityRange: required_bytes (%d), limit_bytes (%d), aligned_capacity_bytes (%d)", requiredBytes, limitBytes, alignedCapacityBytes)
	}

	// Check if volume CR already exists.
	volumeCR, wrappedErr := d.k8sClient.GetVolume(ctx, req.GetName())
	if wrappedErr != nil && status.Code(wrappedErr) != codes.NotFound { //nolint:gocritic // prefer else-if here
		csilog.LogErrorS(ctx, wrappedErr, "failed to get volume CR")
		return nil, wrappedErr
	} else if status.Code(wrappedErr) == codes.NotFound {
		// Pre-flight: verify enough nodes have drives with sufficient free space per partition
		err = d.k8sClient.CheckCapacity(ctx, "", numberOfCopies, drivesPerCopy, alignedPartitionSize)
		if err != nil {
			csilog.LogErrorS(ctx, err, "not enough space to create volume")
			return nil, err
		}

		err := d.k8sClient.CreateVolume(ctx, req.GetName(), alignedCapacityBytes, numberOfCopies, drivesPerCopy, memberMissingTimeout)
		if err != nil {
			csilog.LogErrorS(ctx, err, "failed to create volume CR")
			return nil, status.Errorf(codes.Unavailable, "Failed to create volume CR: %v", err)
		}
	} else if volumeCR.Spec.CapacityBytes != alignedCapacityBytes {
		csilog.LogErrorS(ctx, nil, "Volume with the same name exists but with different capacity")
		return nil, status.Errorf(codes.AlreadyExists, "Volume with the same name exists but with different capacity")
	}

	return &csi.CreateVolumeResponse{Volume: &csi.Volume{
		VolumeId:      req.GetName(),
		CapacityBytes: alignedCapacityBytes,
		VolumeContext: req.GetParameters(),
	}}, nil
}

// DeleteVolume deletes a volume.
//
//nolint:funlen // it is long, but still readable
func (d *controllerServer) DeleteVolume(ctx context.Context, req *csi.DeleteVolumeRequest) (*csi.DeleteVolumeResponse, error) {
	if req.GetVolumeId() == "" {
		csilog.LogErrorS(ctx, nil, "Volume id not provided")
		return nil, status.Error(codes.InvalidArgument, "Volume id not provided")
	}

	// get volume CR
	volumeCR, wrappedErr := d.k8sClient.GetVolume(ctx, req.GetVolumeId())
	if wrappedErr != nil && status.Code(wrappedErr) != codes.NotFound {
		csilog.LogErrorS(ctx, wrappedErr, "failed to get volume CR")
		return nil, wrappedErr
	}
	crFound := status.Code(wrappedErr) != codes.NotFound
	if !crFound {
		csilog.LogErrorS(ctx, nil, "MeshStorVolume CR is not found")
	}

	// get node ID
	nodeID := os.Getenv("NODE_NAME")
	if nodeID == "" {
		// if NODE_NAME is not set, we most likely are in sanity test environment
		// and we should remove local partition
		csilog.LogErrorS(ctx, nil, "NODE_NAME environment variable not set")
	}

	// find local partitions
	localPartitions, err := volumeid.FindPartitionsByVolumeID(ctx, req.GetVolumeId())
	if err != nil {
		return nil, err
	}

	// Only remove local partitions when CR is missing or in sanity test (no node ID),
	// otherwise the reconciler handles removal after remote disconnect.
	cleanupNodeID := nodeID
	var removedPartitions []blkid.DeviceInfo
	shouldRemoveLocally := !crFound || nodeID == ""
	if len(localPartitions) > 0 && shouldRemoveLocally {
		wrappedErr = d.volumeLock.Lock(req.GetVolumeId())
		if wrappedErr != nil {
			csilog.LogErrorS(ctx, wrappedErr, "failed to lock volume")
			return nil, wrappedErr
		}

		for _, localPartition := range localPartitions {
			err := volume.RemoveLocalPartition(ctx, &localPartition, nodeID, volumeCR)
			if err != nil {
				d.volumeLock.Unlock(req.GetVolumeId())
				csilog.LogErrorS(ctx, err, "failed to remove local partition")

				return nil, status.Errorf(codes.Unavailable, "Failed to remove local partition: %v", err)
			}
			removedPartitions = append(removedPartitions, localPartition)
		}
		d.volumeLock.Unlock(req.GetVolumeId())
	} else if len(localPartitions) > 0 {
		// partitions exist but reconciler will handle them; don't clean up CR entries
		cleanupNodeID = ""
	}

	// cleanup volume CR
	deleted, err := volume.CleanupLocalVolumeCR(ctx, d.k8sClient, req.GetVolumeId(), cleanupNodeID, volumeCR, removedPartitions)
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to cleanup local volume CR")
		return nil, status.Errorf(codes.Unavailable, "Failed to cleanup local volume CR: %v", err)
	}
	if !deleted {
		// Mark all remaining partitions as Deleting so remote nodes' reconcilers
		// pick them up for cleanup. Re-fetch the CR since CleanupLocalVolumeCR
		// may have modified it.
		volumeCR, wrappedErr = d.k8sClient.GetVolume(ctx, req.GetVolumeId())
		if wrappedErr != nil {
			csilog.LogErrorS(ctx, wrappedErr, "failed to re-fetch volume CR for deletion cascade")
			return nil, wrappedErr
		}
		cascadeErr := d.k8sClient.RequestVolumeAllPartitionsDeletion(ctx, volumeCR)
		if cascadeErr != nil {
			csilog.LogErrorS(ctx, cascadeErr, "failed to mark all partitions as deleting")
			return nil, status.Errorf(codes.Unavailable, "Failed to mark partitions as deleting: %v", cascadeErr)
		}
		csilog.LogErrorS(ctx, nil, "Not all partitions were deleted for volume")

		return nil, status.Errorf(codes.Unavailable, "Not all partitions were deleted for volume %s", req.GetVolumeId())
	}

	return &csi.DeleteVolumeResponse{}, nil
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
	for _, cap := range caps {
		wrappedErr := ValidateVolumeCapability(cap)
		if wrappedErr != nil {
			csilog.LogErrorS(ctx, wrappedErr, "failed to validate volume capability")
			return nil, wrappedErr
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
				CapacityBytes: volumeList[index].Spec.CapacityBytes,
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

// GetCapacity get capacity.
func (d *controllerServer) GetCapacity(ctx context.Context, req *csi.GetCapacityRequest) (*csi.GetCapacityResponse, error) {
	volumeCapabilities := req.GetVolumeCapabilities()
	for _, volumeCapability := range volumeCapabilities {
		wrappedErr := ValidateVolumeCapability(volumeCapability)
		if wrappedErr != nil {
			csilog.LogErrorS(ctx, wrappedErr, "failed to validate volume capability")
			return nil, wrappedErr
		}
	}

	numberOfCopies, err := k8s.ParseVolumeContextValue(req.GetParameters(), k8s.NumberOfCopiesContextKey)
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to parse number of copies")
		return nil, status.Errorf(codes.InvalidArgument, "Failed to parse number of copies: %v", err)
	}

	drivesPerCopy, err := k8s.ParseVolumeContextValue(req.GetParameters(), k8s.DrivesPerCopyContextKey)
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to parse number of copies")
		return nil, status.Errorf(codes.InvalidArgument, "Failed to parse number of copies: %v", err)
	}

	availableBytes, maximumVolumeSize, err := d.k8sClient.GetDeviceCapacity(ctx, numberOfCopies, drivesPerCopy, MinimalVolumeSize)
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to get capacity from device CRs")
		return nil, status.Errorf(codes.Unavailable, "Failed to get capacity from device CRs: %v", err)
	}

	return &csi.GetCapacityResponse{
		AvailableCapacity: availableBytes,
		MaximumVolumeSize: &wrapperspb.Int64Value{Value: maximumVolumeSize},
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

	if volumeCR.Spec.DrivesPerCopy != 1 {
		csilog.LogErrorS(ctx, nil, "volume expansion is only supported for DrivesPerCopy=1")
		return nil, status.Error(codes.InvalidArgument, "Volume expansion is only supported for DrivesPerCopy=1")
	}

	// Align per-partition size up to 1 MiB, then derive total capacity
	// (same formula as CreateVolume).
	drivesPerCopy := max(volumeCR.Spec.DrivesPerCopy, 1)
	alignedPartitionSize := k8s.AlignToMiB(requiredBytes / int64(drivesPerCopy))
	alignedCapacityBytes := alignedPartitionSize * int64(drivesPerCopy)

	if alignedCapacityBytes < volumeCR.Spec.CapacityBytes {
		csilog.LogErrorS(ctx, nil, "volume shrinking is not supported")
		return nil, status.Error(codes.InvalidArgument, "Volume shrinking is not supported")
	}

	// idempotent: already at or above requested size
	if alignedCapacityBytes <= volumeCR.Spec.CapacityBytes {
		return &csi.ControllerExpandVolumeResponse{
			CapacityBytes:         volumeCR.Spec.CapacityBytes,
			NodeExpansionRequired: true,
		}, nil
	}

	// Pre-flight: verify enough nodes have drives with sufficient free space for the
	// per-partition growth delta. Existing partitions already occupy space on their drives,
	// so we check for the additional bytes needed rather than the full new capacity.
	err := d.k8sClient.CheckCapacity(ctx, volumeCR.Status.NodeName, volumeCR.Spec.NumberOfCopies, drivesPerCopy, alignedPartitionSize)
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
		"newCapacityBytes", alignedCapacityBytes,
	)

	return &csi.ControllerExpandVolumeResponse{
		CapacityBytes:         alignedCapacityBytes,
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
			CapacityBytes: volumeCR.Spec.CapacityBytes,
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
