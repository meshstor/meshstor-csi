/*
Copyright 2025 Mykola Marzhan.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package csi

import (
	"context"
	"os"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

type controllerServer struct {
	csi.UnimplementedControllerServer

	driver *Driver
}

var _ csi.ControllerServer = &controllerServer{}

func newControllerServer(driver *Driver) controllerServer {
	return controllerServer{
		driver: driver,
	}
}

// ControllerGetCapabilities get controller capabilities.
func (d *controllerServer) ControllerGetCapabilities(ctx context.Context, req *csi.ControllerGetCapabilitiesRequest) (*csi.ControllerGetCapabilitiesResponse, error) {
	// capabilities are static for this CSI.
	controllerCaps := []csi.ControllerServiceCapability_RPC_Type{
		csi.ControllerServiceCapability_RPC_CREATE_DELETE_VOLUME,
		csi.ControllerServiceCapability_RPC_GET_CAPACITY,
		csi.ControllerServiceCapability_RPC_LIST_VOLUMES,
		csi.ControllerServiceCapability_RPC_GET_VOLUME,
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
func (d *controllerServer) CreateVolume(ctx context.Context, req *csi.CreateVolumeRequest) (*csi.CreateVolumeResponse, error) {
	if req.GetName() == "" {
		return nil, status.Error(codes.InvalidArgument, "Volume Name cannot be empty")
	}

	if req.GetVolumeCapabilities() == nil {
		return nil, status.Error(codes.InvalidArgument, "Volume Capabilities cannot be empty")
	}

	numberOfCopies, err := parseVolumeContextValue(req.GetParameters(), numberOfCopiesContextKey)
	if err != nil {
		return nil, err
	}

	drivesPerCopy, err := parseVolumeContextValue(req.GetParameters(), drivesPerCopyContextKey)
	if err != nil {
		return nil, err
	}

	capacityRange := req.GetCapacityRange()
	if capacityRange == nil {
		return nil, status.Error(codes.InvalidArgument, "CapacityRange cannot be empty")
	}

	// align size up to 1 MiB
	requiredBytes := capacityRange.GetRequiredBytes()
	limitBytes := capacityRange.GetLimitBytes()
	const MiB int64 = 1024 * 1024 //nolint:revive //skip uppercase check
	alignedCapacityBytes := ((requiredBytes + MiB - 1) / MiB) * MiB
	if requiredBytes <= 0 || limitBytes < 0 || alignedCapacityBytes < 0 || (limitBytes > 0 && alignedCapacityBytes > limitBytes) {
		return nil, status.Errorf(codes.OutOfRange, "Invalid CapacityRange: required_bytes (%d), limit_bytes (%d), aligned_capacity_bytes (%d)", requiredBytes, limitBytes, alignedCapacityBytes)
	}

	// Create volume CR if needed.
	volumeCR, err := getVolumeCR(ctx, d.driver.k8sClient, req.GetName())
	if err != nil && status.Code(err) != codes.NotFound { //nolint:gocritic // prefer else-if here
		return nil, err
	} else if status.Code(err) == codes.NotFound {
		err = createVolumeCR(ctx, d.driver.k8sClient, req.GetName(), alignedCapacityBytes, numberOfCopies, drivesPerCopy)
		if err != nil {
			return nil, err
		}
	} else if volumeCR.Spec.CapacityBytes != alignedCapacityBytes {
		return nil, status.Errorf(codes.AlreadyExists, "Volume with the same name exists but with different capacity")
	}

	return &csi.CreateVolumeResponse{Volume: &csi.Volume{
		VolumeId:      req.GetName(),
		CapacityBytes: alignedCapacityBytes,
		VolumeContext: req.GetParameters(),
	}}, nil
}

// DeleteVolume deletes a volume.
func (d *controllerServer) DeleteVolume(ctx context.Context, req *csi.DeleteVolumeRequest) (*csi.DeleteVolumeResponse, error) {
	if req.GetVolumeId() == "" {
		return nil, status.Error(codes.InvalidArgument, "Volume id not provided")
	}

	// get volume CR
	volumeCR, volumeErr := getVolumeCR(ctx, d.driver.k8sClient, req.GetVolumeId())
	if volumeErr != nil && status.Code(volumeErr) != codes.NotFound {
		return nil, volumeErr
	}
	if volumeErr != nil && status.Code(volumeErr) == codes.NotFound {
		logErrorS(ctx, nil, "MeshStorVolume CR is not found", "volumeID", req.GetVolumeId())
	}

	// get node ID
	nodeID := os.Getenv("NODE_NAME")
	if nodeID == "" {
		// if NODE_NAME is not set, we most likely are in sanity test environment
		// and we should remove local partition
		logErrorS(ctx, nil, "NODE_NAME environment variable not set")
	}

	// lock volume and remove local partition
	err := d.driver.lockVolume(req.GetVolumeId())
	if err != nil {
		return nil, status.Errorf(codes.Internal, "Failed to lock volume: %v", err)
	}
	localPartition, err := removeLocalPartition(ctx, req.GetVolumeId(), nodeID, volumeCR)
	d.driver.unlockVolume(req.GetVolumeId())
	if err != nil {
		return nil, status.Errorf(codes.Internal, "Failed to remove local partition: %v", err)
	}

	// cleanup volume CR
	deleted, err := cleanupLocalVolumeCR(ctx, d.driver.k8sClient, req.GetVolumeId(), nodeID, volumeCR, localPartition)
	if err != nil {
		return nil, err
	}
	if !deleted {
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
		return nil, status.Error(codes.InvalidArgument, "Volume id not provided")
	}

	caps := req.GetVolumeCapabilities()
	if len(caps) == 0 {
		return nil, status.Error(codes.InvalidArgument, "volume capabilities is empty")
	}
	for _, cap := range caps {
		err := d.driver.ValidateVolumeCapability(cap)
		if err != nil {
			return &csi.ValidateVolumeCapabilitiesResponse{
				Message: err.Error(),
			}, status.Error(codes.InvalidArgument, err.Error())
		}
	}

	_, err := getVolumeCR(ctx, d.driver.k8sClient, req.GetVolumeId())
	if err != nil {
		return nil, err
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
	volumeList, err := listVolumeCRs(ctx, d.driver.k8sClient)
	if err != nil {
		return nil, err
	}

	startIndex, err := getStartIndexFromStartingToken(volumeList, req.GetStartingToken())
	if err != nil {
		return nil, err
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
				VolumeCondition:  getVolumeConditionFromVolumeCR(ctx, &volumeList[index]),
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
		err := d.driver.ValidateVolumeCapability(volumeCapability)
		if err != nil {
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}
	}

	numberOfCopies, err := parseVolumeContextValue(req.GetParameters(), numberOfCopiesContextKey)
	if err != nil {
		return nil, err
	}

	drivesPerCopy, err := parseVolumeContextValue(req.GetParameters(), drivesPerCopyContextKey)
	if err != nil {
		return nil, err
	}

	availableBytes, maximumVolumeSize, err := getAvailableCapacityBytesFromNodeDevices(ctx, d.driver.k8sClient, numberOfCopies, drivesPerCopy)
	if err != nil {
		return nil, err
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
	return nil, status.Error(codes.Unimplemented, "ControllerExpandVolume not supported")
}

// ControllerGetVolume get a volume.
func (d *controllerServer) ControllerGetVolume(ctx context.Context, req *csi.ControllerGetVolumeRequest) (*csi.ControllerGetVolumeResponse, error) {
	if req.GetVolumeId() == "" {
		return nil, status.Error(codes.InvalidArgument, "Volume id not provided")
	}

	volumeCR, err := getVolumeCR(ctx, d.driver.k8sClient, req.GetVolumeId())
	if err != nil {
		return nil, err
	}

	return &csi.ControllerGetVolumeResponse{
		Volume: &csi.Volume{
			VolumeId:      volumeCR.Name,
			CapacityBytes: volumeCR.Spec.CapacityBytes,
		},
		Status: &csi.ControllerGetVolumeResponse_VolumeStatus{
			PublishedNodeIds: []string{volumeCR.Status.NodeName},
			VolumeCondition:  getVolumeConditionFromVolumeCR(ctx, volumeCR),
		},
	}, nil
}

// ControllerModifyVolume modify a volume.
func (d *controllerServer) ControllerModifyVolume(ctx context.Context, req *csi.ControllerModifyVolumeRequest) (*csi.ControllerModifyVolumeResponse, error) {
	return nil, status.Error(codes.Unimplemented, "ControllerModifyVolume not supported")
}
