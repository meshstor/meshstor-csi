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
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/samber/lo"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	mountutils "k8s.io/mount-utils"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/pkg/goparted"
)

type nodeServer struct {
	csi.UnimplementedNodeServer

	driver        *Driver
	nodeID        string
	volumeLockMap sync.Map
}

var _ csi.NodeServer = &nodeServer{}

func newNodeServer(nodeID string, driver *Driver) nodeServer {
	return nodeServer{
		driver: driver,
		nodeID: nodeID,
	}
}

// NodeGetCapabilities get the node capabilities.
func (n *nodeServer) NodeGetCapabilities(ctx context.Context, req *csi.NodeGetCapabilitiesRequest) (*csi.NodeGetCapabilitiesResponse, error) {
	// capabilities are static for this CSI.
	nodeCaps := []csi.NodeServiceCapability_RPC_Type{
		csi.NodeServiceCapability_RPC_STAGE_UNSTAGE_VOLUME,
		csi.NodeServiceCapability_RPC_GET_VOLUME_STATS,
		csi.NodeServiceCapability_RPC_VOLUME_CONDITION,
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
//nolint:funlen,gocognit,gocyclo // yes, it is complex, we need to simplify it
func (n *nodeServer) NodeStageVolume(ctx context.Context, req *csi.NodeStageVolumeRequest) (*csi.NodeStageVolumeResponse, error) {
	err := n.validateNodeStageVolumeRequest(req)
	if err != nil {
		return nil, err
	}

	err = n.lockVolume(req.GetVolumeId())
	if err != nil {
		return nil, err
	}
	defer n.unlockVolume(req.GetVolumeId())

	volumeCR, err := getVolumeCR(ctx, n.driver.k8sClient, req.GetVolumeId())
	if err != nil {
		return nil, err
	}

	nodeDevices, networkTCPAddresses, networkRDMAAddresses, err := listK8sNodes(ctx, n.driver.k8sClient, n.nodeID)
	if err != nil {
		return nil, err
	}

	// find local partition
	partition, err := findPartitionByVolumeID(ctx, req.GetVolumeId())
	if err != nil {
		return nil, err
	}
	if partition != nil {
		logInfoS(ctx, "existing local partition", "partitionName", partition.Name, "partitionUUID", partition.PartitionUUID)
		partition.MDEventsCounter = getMDPartitionEventsCounter(ctx, *partition)
	}

	// get expected partitions from volume CR
	localCRPartitionUUID, remoteCRPartitions := getPartitionsFromVolumeCR(volumeCR.Status.Partitions, volumeCR.Spec.NVMEoFNamespaceID, n.nodeID)
	remoteCRPartitionsStrings := lo.Map(remoteCRPartitions, func(p NVMEoFPartition, _ int) string { return p.PartitionUUID + "@" + p.RemoteNodeID })
	logInfoS(ctx, "CR partitions", "localCRPartitionUUID", localCRPartitionUUID, "remoteCRPartitions", remoteCRPartitionsStrings)
	if partition != nil && localCRPartitionUUID != "" && localCRPartitionUUID != partition.PartitionUUID {
		logErrorS(ctx, nil, "local partition does not match CR partition", "localCRPartitionUUID", localCRPartitionUUID, "localPartitionUUID", partition.PartitionUUID)
	}

	// connect remote partitions from expected partitions
	var emptyPartitions []blkid.DeviceInfo
	var connectedPartitions []blkid.DeviceInfo
	if len(remoteCRPartitions) > 0 {
		emptyPartitions, connectedPartitions, err = connectRemotePartitions(ctx, []meshstorv1.MeshStorVolume{*volumeCR}, n.nodeID, networkTCPAddresses, networkRDMAAddresses)
		if err != nil {
			return nil, err
		}
		emptyPartitionNames := lo.Map(emptyPartitions, func(p blkid.DeviceInfo, _ int) string { return p.Name })
		if len(emptyPartitionNames) > 0 {
			logInfoS(ctx, "empty remote partitions", "partitions", emptyPartitionNames)
		}
		connectedPartitionNames := lo.Map(connectedPartitions, func(p blkid.DeviceInfo, _ int) string { return p.Name })
		if len(connectedPartitionNames) > 0 {
			logInfoS(ctx, "non-empty remote partitions", "partitions", connectedPartitionNames)
		}
	}

	// if PV was formatted, but no ex-raid-members found, we are in trouble
	if !volumeCR.Spec.FormattedAt.IsZero() && len(connectedPartitions) == 0 && (partition == nil || partition.MDEventsCounter == "-1") {
		return nil, status.Errorf(codes.Unavailable, "No connected remote partitions and local partition found")
	}

	// assemble MD device if there are ex-raid-members to assemble
	var mdDeviceName string
	if len(connectedPartitions) > 0 || (partition != nil && partition.MDEventsCounter != "-1") {
		mdDeviceName, err = assembleMDDevice(ctx, req.GetVolumeId(), partition, connectedPartitions)
		if err != nil {
			return nil, err
		}
	}

	// If local partition is not found, we need to create it locally in cases:
	// - If it is a brand new PV;
	// - If there are remote partitions with data.
	// We should not create a local partition if PV was formatted and we have not connected any remote partitions with data
	if partition == nil {
		// we are in trouble here if we have formatted PV, but no ex-raid-members found
		if !volumeCR.Spec.FormattedAt.IsZero() && mdDeviceName == "" {
			return nil, status.Errorf(codes.Unavailable, "No connected block devices and local partition found, retry")
		}

		// create local partition if PV never was formatted or if there are remote partitions with data
		partition, err = createLocalPartition(ctx, req.GetVolumeId(), volumeCR, nodeDevices[n.nodeID])
		if err != nil {
			return nil, err
		}
	}

	// request remote block devices
	err = requestVolumeCRPartitions(ctx, n.driver.k8sClient, volumeCR, nodeDevices, n.nodeID, partition, req.GetVolumeContext())
	if err != nil {
		return nil, err
	}

	// add empty partitions to MD device
	if mdDeviceName == "" {
		mdDeviceName, err = createMDDevice(ctx, req.GetVolumeId(), partition, emptyPartitions)
		if err != nil {
			return nil, err
		}
	} else {
		mdDeviceUUID := getMDDeviceUUID(req.GetVolumeId())
		err = addPartitionsToMDDevice(ctx, mdDeviceUUID, mdDeviceName, true, partition, emptyPartitions)
		if err != nil {
			return nil, err
		}
	}

	if volumeCR.Spec.FormattedAt.IsZero() {
		fsUUID := getFilesystemUUID(req.GetVolumeId())
		err = goparted.FormatXFS(ctx, mdDeviceName, fsUUID)
		if err != nil {
			return nil, err
		}
		logInfoS(ctx, "formatted MD device", "mdDeviceName", mdDeviceName)

		err = updateVolumeCRFormattedAt(ctx, n.driver.k8sClient, volumeCR)
		if err != nil {
			return nil, err
		}
		logInfoS(ctx, "updated CR with formatted at", "formattedAt", volumeCR.Spec.FormattedAt.Time)
	}

	return &csi.NodeStageVolumeResponse{}, nil
}

// NodeUnstageVolume is called by the CO when a workload
// that was using the specified volume is being moved to a different node.
func (n *nodeServer) NodeUnstageVolume(ctx context.Context, req *csi.NodeUnstageVolumeRequest) (*csi.NodeUnstageVolumeResponse, error) {
	if req.GetVolumeId() == "" {
		return nil, status.Error(codes.InvalidArgument, "Volume id not provided")
	}

	if req.GetStagingTargetPath() == "" {
		return nil, status.Error(codes.InvalidArgument, "Staging target path not provided")
	}

	err := n.lockVolume(req.GetVolumeId())
	if err != nil {
		return nil, err
	}
	defer n.unlockVolume(req.GetVolumeId())

	volumeCRs, err := listVolumeCRsByNodeID(ctx, n.driver.k8sClient, n.nodeID)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "Failed to get volume CRs by node ID: %v", err)
	}

	volumeCRIndex := slices.IndexFunc(volumeCRs, func(volumeCR meshstorv1.MeshStorVolume) bool {
		return volumeCR.Name == req.GetVolumeId()
	})

	// if volume CR is not found anymore, this controller was offline in the moment of deletion
	// we will not have any other event for deletion of this volume
	if volumeCRIndex == -1 {
		partition, err := findPartitionByVolumeID(ctx, req.GetVolumeId())
		if err != nil {
			return nil, err
		}
		if partition != nil {
			logInfoS(ctx, "found removed local partition", "partitionUUID", partition.PartitionUUID)
			err = goparted.RemovePartition(ctx, partition)
			if err != nil {
				return nil, err
			}
			logInfoS(ctx, "local partition deleted", "partitionUUID", partition.PartitionUUID)
		}

		return &csi.NodeUnstageVolumeResponse{}, nil
	}

	// we update volume CR with empty node name to indicate that volume is not mounted on any node
	volumeCRs[volumeCRIndex].Status.NodeName = ""
	err = n.driver.k8sClient.Status().Update(ctx, &volumeCRs[volumeCRIndex])
	if err != nil {
		return nil, err
	}
	logInfoS(ctx, "updated CR with empty node name")

	// stop MD device for the local partitions
	err = stopMDDevices(ctx, volumeCRs, n.nodeID)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "Failed to stop MD devices: %v", err)
	}

	return &csi.NodeUnstageVolumeResponse{}, nil
}

// NodePublishVolume mounts the volume on the node.
func (n *nodeServer) NodePublishVolume(ctx context.Context, req *csi.NodePublishVolumeRequest) (*csi.NodePublishVolumeResponse, error) {
	err := n.validateNodePublishVolumeRequest(req)
	if err != nil {
		return nil, err
	}

	err = n.lockVolume(req.GetVolumeId())
	if err != nil {
		return nil, err
	}
	defer n.unlockVolume(req.GetVolumeId())

	err = os.MkdirAll(req.GetTargetPath(), 0o750) //nolint:mnd // one time operation
	if err != nil {
		return nil, status.Error(codes.Internal, "Failed to create target path")
	}

	err = mountMDDevice(ctx, req)
	if err != nil {
		return nil, err
	}

	return &csi.NodePublishVolumeResponse{}, nil
}

// NodeUnpublishVolume unmount the volume from the target path.
func (n *nodeServer) NodeUnpublishVolume(ctx context.Context, req *csi.NodeUnpublishVolumeRequest) (*csi.NodeUnpublishVolumeResponse, error) {
	if req.GetVolumeId() == "" {
		return nil, status.Error(codes.InvalidArgument, "Volume id not provided")
	}

	if req.GetTargetPath() == "" {
		return nil, status.Error(codes.InvalidArgument, "Target path not provided")
	}

	err := n.lockVolume(req.GetVolumeId())
	if err != nil {
		return nil, err
	}
	defer n.unlockVolume(req.GetVolumeId())

	// Unmount the volume if needed.
	mounter := mountutils.New("")
	mounted, err := mounter.IsMountPoint(req.GetTargetPath())
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, status.Errorf(codes.Internal, "Failed to check if target path is mounted: %v", err)
	}
	if mounted {
		err = mounter.Unmount(req.GetTargetPath())
		if err != nil {
			return nil, status.Errorf(codes.Internal, "Failed to unmount device %s: %v", req.GetTargetPath(), err)
		}
	}

	err = os.Remove(req.GetTargetPath())
	if err != nil && !os.IsNotExist(err) {
		return nil, status.Errorf(codes.Internal, "Failed to remove empty directory: %v", err)
	}

	return &csi.NodeUnpublishVolumeResponse{}, nil
}

// NodeGetVolumeStats get the volume stats.
func (n *nodeServer) NodeGetVolumeStats(ctx context.Context, req *csi.NodeGetVolumeStatsRequest) (*csi.NodeGetVolumeStatsResponse, error) {
	if req.GetVolumeId() == "" {
		return nil, status.Error(codes.InvalidArgument, "Volume id not provided")
	}

	if req.GetVolumePath() == "" {
		return nil, status.Error(codes.InvalidArgument, "Volume path not provided")
	}

	mdDeviceName, err := getFilesystemDeviceByVolumeID(ctx, req.GetVolumeId())
	if err != nil {
		return nil, status.Errorf(codes.NotFound, "Failed to get device by volume ID: %v", err)
	}

	mounted, err := isMounted(mdDeviceName, req.GetVolumePath())
	if err != nil {
		return nil, status.Errorf(codes.Internal, "Failed to check if volume is mounted: %v", err)
	}
	if !mounted {
		return nil, status.Errorf(codes.NotFound, "Volume is not mounted")
	}

	volumeCR, err := getVolumeCR(ctx, n.driver.k8sClient, req.GetVolumeId())
	if err != nil {
		return nil, status.Errorf(codes.Internal, "Failed to get volume CR: %v", err)
	}

	mdStat, err := getMDStat(mdDeviceName)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "Failed to get volume condition: %v", err)
	}
	volumeCondition := getVolumeConditionFromMDStat(ctx, mdStat, volumeCR.Spec.NumberOfCopies, volumeCR.Spec.DrivesPerCopy)

	usage, err := getVolumeUsage(req.GetVolumePath())
	if err != nil {
		return nil, status.Errorf(codes.Internal, "Failed to get volume usage: %v", err)
	}

	err = updateVolumeCRMDStats(ctx, n.driver.k8sClient, volumeCR, mdStat)
	if err != nil {
		logWarningS(ctx, fmt.Sprintf("failed to update volume CR with volume stats: %v", err))
	}

	err = updateVolumeCRNodeLabels(ctx, n.driver.k8sClient, volumeCR)
	if err != nil {
		logWarningS(ctx, fmt.Sprintf("failed to update volume CR node labels: %v", err))
	}

	return &csi.NodeGetVolumeStatsResponse{
		Usage:           usage,
		VolumeCondition: volumeCondition,
	}, nil
}

// NodeExpandVolume expand the volume.
func (n *nodeServer) NodeExpandVolume(ctx context.Context, req *csi.NodeExpandVolumeRequest) (*csi.NodeExpandVolumeResponse, error) {
	return nil, status.Error(codes.Unimplemented, "NodeExpandVolume not supported")
}

// NodeGetInfo get the node info.
func (n *nodeServer) NodeGetInfo(ctx context.Context, req *csi.NodeGetInfoRequest) (*csi.NodeGetInfoResponse, error) {
	rdmaAddresses, err := getRDMAAddresses(ctx)
	if err != nil {
		return nil, status.Errorf(codes.Unavailable, "Failed to get RDMA addresses: %v", err)
	}

	if len(rdmaAddresses) == 0 {
		logInfoS(ctx, "no up RDMA interfaces found")
		return &csi.NodeGetInfoResponse{NodeId: n.nodeID}, nil
	}
	logInfoS(ctx, "RDMA addresses", "node", n.nodeID, meshstorAddressRDMALabelKey, strings.Join(rdmaAddresses, ","))

	err = updateK8sNodeAnnotation(ctx, n.driver.k8sClient, n.nodeID, rdmaAddresses)
	if err != nil {
		logErrorS(ctx, err, "failed to update node annotation", "node", n.nodeID)
		return nil, status.Errorf(codes.Unavailable, "Failed to update node annotation: %v", err)
	}

	return &csi.NodeGetInfoResponse{NodeId: n.nodeID}, nil
}

func (n *nodeServer) lockVolume(volumeID string) error {
	_, exists := n.volumeLockMap.LoadOrStore(volumeID, true)
	if exists {
		return status.Error(codes.Internal, "Volume is already locked")
	}

	return nil
}

func (n *nodeServer) unlockVolume(volumeID string) {
	n.volumeLockMap.Delete(volumeID)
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

	return n.driver.ValidateVolumeCapability(req.GetVolumeCapability())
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

	err := n.driver.ValidateVolumeCapability(volumeCapability)
	if err != nil {
		return err
	}

	return nil
}
