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
	"path/filepath"
	"slices"

	"github.com/container-storage-interface/spec/lib/go/csi"
	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/klog"

	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/pkg/goparted"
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
//nolint:revive,cyclop // it is just long, not complex
func (d *controllerServer) CreateVolume(ctx context.Context, req *csi.CreateVolumeRequest) (*csi.CreateVolumeResponse, error) {
	if len(req.GetName()) == 0 {
		return nil, status.Error(codes.InvalidArgument, "Volume Name cannot be empty")
	}

	if req.GetVolumeCapabilities() == nil {
		return nil, status.Error(codes.InvalidArgument, "Volume Capabilities cannot be empty")
	}

	capacityRange := req.GetCapacityRange()
	if capacityRange == nil {
		return nil, status.Error(codes.InvalidArgument, "CapacityRange cannot be empty")
	}

	// align up to 1 MiB
	requiredBytes := capacityRange.GetRequiredBytes()
	limitBytes := capacityRange.GetLimitBytes()
	const MiB int64 = 1024 * 1024
	alignedCapacityBytes := ((requiredBytes + MiB - 1) / MiB) * MiB
	if requiredBytes <= 0 || limitBytes < 0 || alignedCapacityBytes < 0 || (limitBytes > 0 && alignedCapacityBytes > limitBytes) {
		return nil, status.Errorf(codes.OutOfRange, "Invalid CapacityRange: required_bytes (%d), limit_bytes (%d), aligned_capacity_bytes (%d)", requiredBytes, limitBytes, alignedCapacityBytes)
	}

	volume := csi.Volume{
		VolumeId:      req.GetName(),
		CapacityBytes: alignedCapacityBytes,
		VolumeContext: req.GetParameters(),
	}

	// Create volume CR if needed.
	volumeCR, err := getVolumeCR(ctx, d.driver.k8sClient, req.GetName())
	if err != nil && status.Code(err) != codes.NotFound { //nolint:gocritic // prefer else-if here
		return nil, err
	} else if status.Code(err) == codes.NotFound {
		err = createVolumeCR(ctx, d.driver.k8sClient, req.GetName(), alignedCapacityBytes)
		if err != nil {
			return nil, err
		}
	} else if volumeCR.Spec.CapacityBytes != alignedCapacityBytes {
		return nil, status.Errorf(codes.AlreadyExists, "Volume with the same name exists but with different capacity")
	}

	return &csi.CreateVolumeResponse{Volume: &volume}, nil
}

// DeleteVolume deletes a volume.
//
//nolint:revive,cyclop // it is just long, not complex
func (d *controllerServer) DeleteVolume(ctx context.Context, req *csi.DeleteVolumeRequest) (*csi.DeleteVolumeResponse, error) {
	if len(req.GetVolumeId()) == 0 {
		return nil, status.Error(codes.InvalidArgument, "Volume id not provided")
	}

	volumeCR, volumeErr := getVolumeCR(ctx, d.driver.k8sClient, req.GetVolumeId())
	if volumeErr != nil && status.Code(volumeErr) != codes.NotFound {
		return nil, volumeErr
	}
	if volumeCR != nil {
		klog.Infof("Volume %s: CR %+v", req.GetVolumeId(), volumeCR)
	}

	partition, err := removeLocalPartition(req.GetVolumeId(), volumeCR)
	if err != nil {
		return nil, err
	}

	if volumeCR == nil {
		return &csi.DeleteVolumeResponse{}, nil
	}

	volumeCR.Status.Partitions = slices.DeleteFunc(volumeCR.Status.Partitions, func(partitionCR meshstorv1.MeshStorVolumePartitionStatus) bool {
		return partitionCR.State == partitionStateFailed
	})

	if partition != nil {
		volumeCR.Status.Partitions = slices.DeleteFunc(volumeCR.Status.Partitions, func(partitionCR meshstorv1.MeshStorVolumePartitionStatus) bool {
			return partitionCR.PartitionUUID == partition.PartitionUUID
		})
	}

	if len(volumeCR.Status.Partitions) == 0 {
		err = deleteVolumeCR(ctx, d.driver.k8sClient, req.GetVolumeId())
		if err != nil {
			return nil, err
		}
		klog.Infof("Volume %s: CR deleted successfully", req.GetVolumeId())

		return &csi.DeleteVolumeResponse{}, nil
	}

	klog.Infof("Volume %s: partitions to be deleted: %+v", req.GetVolumeId(), volumeCR.Status.Partitions)
	err = updateVolumeCRWithPartitionStatusDelete(ctx, d.driver.k8sClient, volumeCR)
	if err != nil {
		return nil, err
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
	if len(req.GetVolumeId()) == 0 {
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
	return nil, status.Error(codes.Unimplemented, "ListVolumes not supported")
}

// GetCapacity get capacity.
func (d *controllerServer) GetCapacity(ctx context.Context, req *csi.GetCapacityRequest) (*csi.GetCapacityResponse, error) {
	return nil, status.Error(codes.Unimplemented, "GetCapacity not supported")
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
	return nil, status.Error(codes.Unimplemented, "ControllerGetVolume not supported")
}

// ControllerModifyVolume modify a volume.
func (d *controllerServer) ControllerModifyVolume(ctx context.Context, req *csi.ControllerModifyVolumeRequest) (*csi.ControllerModifyVolumeResponse, error) {
	return nil, status.Error(codes.Unimplemented, "ControllerModifyVolume not supported")
}

//nolint:revive,cyclop // it is just long, not complex
func removeLocalPartition(volumeID string, volumeCR *meshstorv1.MeshStorVolume) (*blkid.DeviceInfo, error) {
	var localCRPartitionUUID string
	nodeID := os.Getenv("NODE_NAME")
	if nodeID != "" && volumeCR != nil {
		localCRPartitionUUID, _ = getPartitionsFromVolumeCR(volumeCR.Status.Partitions, nodeID)
		if localCRPartitionUUID == "" {
			klog.Infof("Volume %q: no local partition found for node %q", volumeID, nodeID)
			return nil, nil //nolint:nilnil // it is ok if nothing to remove
		}
	}
	if nodeID == "" {
		// if NODE_NAME is not set, we most likely are in sanity test environment
		// and we should remove local partition
		klog.Warningf("Volume %q: NODE_NAME environment variable not set", volumeID)
	}

	partition, err := findPartitionByVolumeID(volumeID)
	if err != nil {
		return nil, err
	}
	if partition == nil {
		if localCRPartitionUUID != "" {
			klog.Warningf("Volume %s: no local partition found while CR has partition %s", volumeID, localCRPartitionUUID)
		} else {
			klog.Infof("Volume %s: no local partition found", volumeID)
		}

		return nil, nil //nolint:nilnil // it is ok if nothing to remove
	}

	if localCRPartitionUUID != "" && localCRPartitionUUID != partition.PartitionUUID {
		klog.Warningf("Volume %s: local partition %s does not match CR partition %s", volumeID, partition.PartitionUUID, localCRPartitionUUID)

		return nil, nil //nolint:nilnil // it is ok if nothing to remove
	}

	klog.Infof("Volume %s: found local partition %s", volumeID, partition.PartitionUUID)
	devicePath := filepath.Join("/dev", partition.ParentName)
	err = goparted.RemovePartition(devicePath, partition.PartitionUUID)
	if err != nil {
		return nil, err
	}
	klog.Infof("Volume %s: local partition %s deleted", volumeID, partition.PartitionUUID)

	return partition, nil
}
