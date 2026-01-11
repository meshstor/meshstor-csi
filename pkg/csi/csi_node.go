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
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/klog"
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
//nolint:revive,cyclop,funlen,gocognit // yes, it is complex. TODO: refactor it.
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
	// klog.Infof("Volume %s: CR %+v", req.GetVolumeId(), volumeCR)

	nodeDevices, networkAddresses, err := getMeshStorNodes(ctx, n.driver.k8sClient, n.nodeID)
	if err != nil {
		return nil, err
	}

	partition, err := findPartitionByVolumeID(req.GetVolumeId())
	if err != nil {
		return nil, err
	}
	if partition != nil {
		klog.Infof("Volume %s: existing local partition %q with UUID %q", req.GetVolumeId(), partition.Name, partition.PartitionUUID)
	}

	localPartitionUUID, remotePartitions := getPartitionsFromVolumeCR(volumeCR.Status.Partitions, volumeCR.Spec.NVMEoFNamespaceID, n.nodeID)
	klog.Infof("Volume %s: CR partitions local=%q, remote=%+v", req.GetVolumeId(), localPartitionUUID, remotePartitions)
	if partition != nil && localPartitionUUID != "" && localPartitionUUID != partition.PartitionUUID {
		klog.Warningf("Volume %s: local partition %q does not match CR partition %q", req.GetVolumeId(), partition.PartitionUUID, localPartitionUUID)
	}
	var connectedPartitionNames []string
	if len(remotePartitions) > 0 {
		connectedPartitionNames, err = connectRemotePartitions(ctx, *volumeCR, n.nodeID, networkAddresses)
		if err != nil {
			return nil, err
		}
		klog.Infof("Volume %s: connected remote partitions %q", req.GetVolumeId(), connectedPartitionNames)
	}

	if !volumeCR.Spec.FormattedAt.IsZero() && len(connectedPartitionNames) == 0 && localPartitionUUID == "" {
		return nil, status.Errorf(codes.Unavailable, "No connected remote partitions and local partition found")
	}

	err = assembleMDDevice(partition, connectedPartitionNames)
	if err != nil {
		return nil, err
	}

	// If local partition is not found, we need to create it locally in cases:
	// - If it is a brand new PV;
	// - If there are remote partitions with data.
	// We should not create a local partition if PV was formatted and we have not connected any remote partitions with data
	if partition == nil {
		// we are in trouble here if we have formatted PV, but no local partition and no connected block devices
		if len(connectedPartitionNames) == 0 && !volumeCR.Spec.FormattedAt.IsZero() {
			return nil, status.Errorf(codes.Unavailable, "No connected block devices and local partition found, retry")
		}

		// create local partition if PV never was formatted or if there are remote partitions with data
		partition, err = createLocalPartition(ctx, req.GetVolumeId(), volumeCR, nodeDevices[n.nodeID])
		if err != nil {
			return nil, err
		}
	}

	// request remote block devices
	err = updateVolumeCRWithRequest(ctx, n.driver.k8sClient, volumeCR, nodeDevices, n.nodeID, partition, req.GetVolumeContext())
	if err != nil {
		return nil, err
	}

	if partition == nil && len(connectedPartitionNames) == 0 {
		return nil, status.Errorf(codes.Unavailable, "No connected block devices and local partition found, retry")
	}

	if volumeCR.Spec.FormattedAt.IsZero() {
		mdDeviceName, err := createMDDevice(ctx, req.GetVolumeId(), partition, connectedPartitionNames)
		if err != nil {
			return nil, err
		}
		klog.Infof("Volume %s: created %s MD device", req.GetVolumeId(), mdDeviceName)

		err = formatMDDevice(ctx, mdDeviceName, req.GetVolumeId())
		if err != nil {
			return nil, err
		}
		klog.Infof("Volume %s: formatted %s MD device", req.GetVolumeId(), mdDeviceName)

		err = updateVolumeCRWithFormattedAt(ctx, n.driver.k8sClient, volumeCR)
		if err != nil {
			return nil, err
		}
		klog.Infof("Volume %s: updated CR with formatted at %s", req.GetVolumeId(), volumeCR.Spec.FormattedAt.Time)
	}

	return &csi.NodeStageVolumeResponse{}, nil
}

// NodeUnstageVolume is called by the CO when a workload
// that was using the specified volume is being moved to a different node.
//
//nolint:revive,cyclop // it is readable code
func (n *nodeServer) NodeUnstageVolume(ctx context.Context, req *csi.NodeUnstageVolumeRequest) (*csi.NodeUnstageVolumeResponse, error) {
	if len(req.GetVolumeId()) == 0 {
		return nil, status.Error(codes.InvalidArgument, "Volume id not provided")
	}

	if len(req.GetStagingTargetPath()) == 0 {
		return nil, status.Error(codes.InvalidArgument, "Staging target path not provided")
	}

	err := n.lockVolume(req.GetVolumeId())
	if err != nil {
		return nil, err
	}
	defer n.unlockVolume(req.GetVolumeId())

	volumeCRs, err := getVolumeCRsByNodeID(ctx, n.driver.k8sClient, n.nodeID)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "Failed to get volume CRs by node ID: %v", err)
	}

	// we update volume CR with empty node name to indicate that volume is not mounted on any node
	volumeCRIndex := slices.IndexFunc(volumeCRs, func(volumeCR meshstorv1.MeshStorVolume) bool {
		return volumeCR.Name == req.GetVolumeId()
	})
	if volumeCRIndex == -1 {
		return nil, status.Errorf(codes.NotFound, "Volume CR not found: %s", req.GetVolumeId())
	}

	// if volume CR is not found anymore, this controller was offline in the moment of deletion
	// we will not have any other event for deletion of this volume
	if volumeCRIndex == -1 {
		partition, err := findPartitionByVolumeID(req.GetVolumeId())
		if err != nil {
			return nil, err
		}
		if partition != nil {
			klog.Infof("Volume %s: found removed local partition %s", req.GetVolumeId(), partition.PartitionUUID)
			err = zeroMDSuperblock(ctx, partition.Name)
			if err != nil {
				return nil, err
			}
			err = goparted.RemovePartition(ctx, partition.ParentName, partition.PartitionUUID)
			if err != nil {
				return nil, err
			}
			klog.Infof("Volume %s: local partition %s deleted", req.GetVolumeId(), partition.PartitionUUID)
		}

		return &csi.NodeUnstageVolumeResponse{}, nil
	}

	volumeCRs[volumeCRIndex].Status.NodeName = ""
	err = n.driver.k8sClient.Status().Update(ctx, &volumeCRs[volumeCRIndex])
	if err != nil {
		return nil, err
	}
	klog.Infof("Volume %s: updated CR with empty node name", req.GetVolumeId())

	err = stopMDDevices(ctx, volumeCRs, n.nodeID)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "Failed to stop MD devices: %v", err)
	}

	return &csi.NodeUnstageVolumeResponse{}, nil
}

// NodePublishVolume mounts the volume on the node.
//
//nolint:revive,cyclop // it is just long, not complex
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

	mdDeviceName, err := getMDDeviceByVolumeID(req.GetVolumeId())
	if err != nil {
		return nil, status.Errorf(codes.NotFound, "Failed to get device by volume ID: %v", err)
	}

	mounted, err := isMounted(mdDeviceName, req.GetTargetPath())
	if err != nil {
		return nil, err
	}
	if !mounted {
		mdDevicePath := filepath.Join("/dev", mdDeviceName)
		mountVolume := req.GetVolumeCapability().GetMount()
		options := buildMountOptions(req, mountVolume)

		err = mountutils.New("").Mount(mdDevicePath, req.GetTargetPath(), mountVolume.GetFsType(), options)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "Failed to mount device %s: %v", mdDeviceName, err)
		}
	}

	return &csi.NodePublishVolumeResponse{}, nil
}

// NodeUnpublishVolume unmount the volume from the target path.
//
//nolint:revive,cyclop // it is just long, not complex
func (n *nodeServer) NodeUnpublishVolume(ctx context.Context, req *csi.NodeUnpublishVolumeRequest) (*csi.NodeUnpublishVolumeResponse, error) {
	if len(req.GetVolumeId()) == 0 {
		return nil, status.Error(codes.InvalidArgument, "Volume id not provided")
	}

	if len(req.GetTargetPath()) == 0 {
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
//
//nolint:revive // it is just long, not complex
func (n *nodeServer) NodeGetVolumeStats(ctx context.Context, req *csi.NodeGetVolumeStatsRequest) (*csi.NodeGetVolumeStatsResponse, error) {
	if len(req.GetVolumeId()) == 0 {
		return nil, status.Error(codes.InvalidArgument, "Volume id not provided")
	}

	if len(req.GetVolumePath()) == 0 {
		return nil, status.Error(codes.InvalidArgument, "Volume path not provided")
	}

	mdDeviceName, err := getMDDeviceByVolumeID(req.GetVolumeId())
	if err != nil {
		return nil, status.Errorf(codes.NotFound, "Failed to get device by volume ID: %v", err)
	}

	mounted, err := isMounted(mdDeviceName, req.GetVolumePath())
	if err != nil {
		return nil, status.Errorf(codes.Internal, "Failed to check if volume is mounted: %v", err)
	}
	if !mounted {
		return nil, status.Errorf(codes.NotFound, "Volume %s is not mounted", req.GetVolumeId())
	}

	volumeCondition, err := getVolumeConditionFromMDStat(req.GetVolumeId(), mdDeviceName)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "Failed to get volume condition: %v", err)
	}

	usage, err := getVolumeUsage(req.GetVolumePath())
	if err != nil {
		return nil, status.Errorf(codes.Internal, "Failed to get volume usage: %v", err)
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

// resolveDeviceAlias resolves the device alias to the canonical kernel name (e.g. sda, nvme0n1).
func resolveDeviceAlias(devAlias string) (string, bool) {
	// first, try to resolve the device by name in the /dev directory
	// unfortunately, /dev/disk/... paths are generated by udev
	// and not available inside csi-plugin container
	for _, prefix := range []string{"", "/dev"} {
		filePath := filepath.Join(prefix, devAlias)
		_, err := os.Stat(filePath)
		if err != nil {
			continue
		}

		return filepath.Base(filePath), true
	}

	// we haven't found the device in the /dev directory, so we need to resolve it by serial
	deviceName, err := getDeviceBySerial(devAlias)
	if err == nil {
		return deviceName, true
	}

	// then, try to resolve the device by maj:min
	deviceName, err = getDeviceByMajMin(devAlias)
	if err == nil {
		return deviceName, true
	}

	return devAlias, false
}

// NodeGetInfo get the node info.
func (n *nodeServer) NodeGetInfo(ctx context.Context, req *csi.NodeGetInfoRequest) (*csi.NodeGetInfoResponse, error) {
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
	if len(req.GetVolumeId()) == 0 {
		return status.Error(codes.InvalidArgument, "Volume id not provided")
	}

	if len(req.GetStagingTargetPath()) == 0 {
		return status.Error(codes.InvalidArgument, "Staging target path not provided")
	}

	if req.GetVolumeCapability() == nil {
		return status.Error(codes.InvalidArgument, "Volume capability not provided")
	}

	return n.driver.ValidateVolumeCapability(req.GetVolumeCapability())
}

func (n *nodeServer) validateNodePublishVolumeRequest(req *csi.NodePublishVolumeRequest) error {
	if len(req.GetVolumeId()) == 0 {
		return status.Error(codes.InvalidArgument, "Volume id not provided")
	}

	if len(req.GetTargetPath()) == 0 {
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

func isMounted(mdDeviceName, target string) (bool, error) {
	mountPoints, err := mountutils.New("").List()
	if err != nil {
		return false, status.Errorf(codes.Internal, "Failed to list mount points: %v", err)
	}

	for _, mountPoint := range mountPoints { // short-circuit if already mounted
		if mountPoint.Path != target {
			continue
		}

		if mountPoint.Device == filepath.Join("/dev", mdDeviceName) {
			return true, nil
		}

		return false, status.Errorf(codes.FailedPrecondition, "Target path %s already mounted by %s", target, mountPoint.Device)
	}

	return false, nil
}

func buildMountOptions(req *csi.NodePublishVolumeRequest, mountVolume *csi.VolumeCapability_MountVolume) []string {
	options := []string{"noatime", "nodiratime", "logbufs=8", "logbsize=256k", "largeio", "inode64", "swalloc", "allocsize=131072k"}
	if req.GetReadonly() {
		options = append(options, "ro")
	}

	if mountVolume != nil {
		options = append(options, mountVolume.GetMountFlags()...)
	}

	return options
}

// getSelectedBlockDevices gets the selected block devices for the node.
// If no selected block devices are found, we should fallback to remote block devices.
//
//nolint:revive,cyclop,funlen // it is just long, not complex
func getSelectedBlockDevices(volumeID string, preSelectedBlockDevices []string, capacityBytes uint64) ([]string, error) {
	if len(preSelectedBlockDevices) == 0 {
		klog.Warningf("Volume %s: no selected block devices found, using remote block devices", volumeID)
		return []string{}, nil
	}

	selectedBlockDevices := make([]string, 0)
	if len(preSelectedBlockDevices) == 1 && preSelectedBlockDevices[0] == "any" {
		nvmeDevices, err := getNvmeDevices()
		if err != nil {
			return []string{}, err
		}
		preSelectedBlockDevices = nvmeDevices
		klog.Infof("Volume %s: found NVME devices: %v", volumeID, strings.Join(preSelectedBlockDevices, ","))
	}

	if len(preSelectedBlockDevices) == 0 {
		klog.Warningf("Volume %s: no selected block devices found, using remote block devices", volumeID)
		return []string{}, nil
	}

	for _, devAlias := range preSelectedBlockDevices {
		if strings.HasPrefix(devAlias, "/dev/disk/") { // TODO: fix it!
			klog.Infof("Volume %s: /dev/disk/... paths are generated by udev and not available inside csi-plugin container. Skipping %s", volumeID, devAlias)
			continue
		}

		// try to find the device in /dev directory
		deviceName, found := resolveDeviceAlias(devAlias)
		if !found {
			klog.Warningf("Volume %s: failed to access device: %s", volumeID, devAlias)
			continue
		}

		// when found, check if the device type is allowed
		deviceType := blkid.GetDeviceType(deviceName)
		if !slices.Contains(allowedDeviceTypes, deviceType) {
			klog.Warningf("Volume %s: device type %s is not allowed for %s", volumeID, deviceType, devAlias)
			continue
		}

		// check if it has enough space
		devicePath := filepath.Join("/dev", deviceName)
		freeSpaceBytes, err := goparted.GetBiggestGap(devicePath)
		if err != nil {
			klog.Warningf("Volume %s: failed to get free space on %s: %v", volumeID, devicePath, err)
			continue
		}
		if freeSpaceBytes < capacityBytes {
			klog.Warningf("Volume %s: device %s has not enough space: %d < %d", volumeID, deviceName, freeSpaceBytes, capacityBytes)
			continue
		}
		selectedBlockDevices = append(selectedBlockDevices, deviceName)
	}

	if len(selectedBlockDevices) == 0 {
		klog.Warningf("Volume %s: no selected block devices found, using remote block devices", volumeID)
	}

	return selectedBlockDevices, nil
}

func createLocalPartition(ctx context.Context, volumeID string, volumeCR *meshstorv1.MeshStorVolume, localNodeDevices []string) (*blkid.DeviceInfo, error) {
	klog.Infof("Volume %s: local partition not found", volumeID)

	capacityBytes, err := getVolumeCapacityBytes(volumeCR)
	if err != nil {
		return nil, err
	}

	selectedBlockDevices, err := getSelectedBlockDevices(volumeID, localNodeDevices, capacityBytes)
	if err != nil {
		return nil, err
	}

	if len(selectedBlockDevices) == 0 {
		klog.Warningf("Volume %s: no selected block devices found", volumeID)
		return nil, nil //nolint:nilnil // it is ok if no free space is found
	}

	klog.Infof("Volume %s: selected block devices %q", volumeID, selectedBlockDevices)
	partition, err := createPartition(ctx, selectedBlockDevices, volumeID, capacityBytes)
	if err != nil {
		return nil, err
	}
	klog.Infof("Volume %s: created new partition %s with UUID %s", volumeID, partition.Name, partition.PartitionUUID)

	return partition, nil
}

//nolint:revive // it is just long, not complex
func connectRemotePartitions(ctx context.Context, volumeCR meshstorv1.MeshStorVolume, nodeID string, networkAddresses map[string]string) ([]string, error) {
	connectedPartitionNames := make([]string, 0, len(volumeCR.Status.Partitions))
	err := importPartitions(ctx, []meshstorv1.MeshStorVolume{volumeCR}, nodeID, networkAddresses)
	if err != nil {
		return connectedPartitionNames, err
	}

	mountedPartitions, err := blkid.ProcessAllDevices()
	if err != nil {
		return connectedPartitionNames, err
	}
	for _, mountedPartition := range mountedPartitions {
		if !strings.HasPrefix(mountedPartition.NVMEoFQualifiedName, blkid.NVMEoFSubsystemPrefix) {
			continue
		}
		if mountedPartition.NVMEoFNamespaceID != volumeCR.Spec.NVMEoFNamespaceID {
			continue
		}
		remoteNodeID := parseRemoteNodeIDFromNQN(mountedPartition.NVMEoFQualifiedName)
		if remoteNodeID == "" {
			continue
		}

		found := slices.ContainsFunc(volumeCR.Status.Partitions, func(partition meshstorv1.MeshStorVolumePartitionStatus) bool {
			return partition.NodeID == remoteNodeID && partition.PartitionUUID == mountedPartition.PartitionUUID
		})
		if !found {
			continue
		}

		connectedPartitionNames = append(connectedPartitionNames, mountedPartition.Name)
	}

	return connectedPartitionNames, nil
}

func assembleMDDevice(partition *blkid.DeviceInfo, connectedPartitionNames []string) error {
	allPartitionPaths := make([]string, 0)
	for _, partitionName := range connectedPartitionNames {
		allPartitionPaths = append(allPartitionPaths, filepath.Join("/dev", partitionName))
	}
	if partition != nil {
		allPartitionPaths = append(allPartitionPaths, filepath.Join("/dev", partition.Name))
	}
	klog.Infof("All partition paths: %q", allPartitionPaths)

	// TODO
	// mdadm --assemble --scan --config=auto --homehost=any --verbose --run /dev/md444 /dev/nvme0n1p4 /dev/nvme0n1p5

	return nil
}

func getPartitionsFromVolumeCR(partitions []meshstorv1.MeshStorVolumePartitionStatus, nvmeofNamespaceID uint16, nodeID string) (string, []NVMEoFPartition) {
	var localPartitionUUID string
	var remotePartitions []NVMEoFPartition
	for _, partition := range partitions {
		if partition.NodeID == nodeID {
			localPartitionUUID = partition.PartitionUUID
		} else if partition.State == partitionStateCreated || partition.State == partitionStateSyncing || partition.State == partitionStateSynced {
			remotePartitions = append(remotePartitions, NVMEoFPartition{
				RemoteNodeID:      partition.NodeID,
				PartitionUUID:     partition.PartitionUUID,
				NVMEoFNamespaceID: nvmeofNamespaceID,
			})
		}
	}

	return localPartitionUUID, remotePartitions
}

func calculateMDDeviceName() string {
	globPattern := "/dev/md[0-9][0-9][0-9]*"
	files, err := filepath.Glob(globPattern)
	if err != nil || len(files) == 0 {
		return "md101"
	}

	highestNumber := 100
	for _, file := range files {
		number := strings.TrimPrefix(filepath.Base(file), "md")
		numberInt, err := strconv.Atoi(number)
		if err != nil {
			continue
		}
		if numberInt > highestNumber {
			highestNumber = numberInt
		}
	}

	return fmt.Sprintf("md%d", highestNumber+1)
}
