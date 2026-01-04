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
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/klog"
	mountutils "k8s.io/mount-utils"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/pkg/blkidprobe"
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
	klog.Infof("NodeGetCapabilities: %s", n.nodeID)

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
	klog.Infof("NodeStageVolume: %s", req.GetVolumeId())

	err := n.validateNodeStageVolumeRequest(req)
	if err != nil {
		return nil, err
	}

	err = n.lockVolume(req.GetVolumeId())
	if err != nil {
		return nil, err
	}
	defer n.unlockVolume(req.GetVolumeId())

	partitions := make([]meshstorv1.MeshStorVolumePartitionSpec, 0)
	volumeCR, err := getVolumeCR(ctx, n.driver.k8sClient, req.GetVolumeId())
	if err != nil {
		return nil, err
	}
	klog.Infof("Volume CR: %+v", volumeCR)

	if len(partitions) == 0 {
		capacityBytes, err := getVolumeCapacityBytes(volumeCR)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "Failed to get volume capacity bytes: %v", err)
		}

		selectedBlockDevices, err := n.getSelectedBlockDevices(ctx, capacityBytes)
		if err != nil {
			return nil, err
		}
		klog.Infof("Selected block devices: %v", strings.Join(selectedBlockDevices, ","))

		if len(selectedBlockDevices) == 0 {
			// update volume CR with remote block devices
			err = updateVolumeCRWithRequest(ctx, n.driver.k8sClient, volumeCR, n.nodeID, "")
			if err != nil {
				return nil, status.Errorf(codes.Internal, "Failed to update volume CR with remote block devices: %v", err)
			}

			return nil, status.Errorf(codes.Unavailable, "Requested remote block devices, retry")
		}

		partitionUUID, err := createMDDevice(selectedBlockDevices, req.GetVolumeId(), capacityBytes)
		if err != nil {
			return nil, err
		}
		klog.Infof("Partition UUID: %s", partitionUUID)
		err = updateVolumeCRWithRequest(ctx, n.driver.k8sClient, volumeCR, n.nodeID, partitionUUID)
		if err != nil {
			return nil, err
		}

		// mdadm --create /dev/md0 --level=1 --layout=n2 --chunk=64
		klog.Infof("MD device %s is created successfully", req.GetVolumeId())
	} else {
		klog.Infof("MD device %s already exists", req.GetVolumeId())
		// nvme connect ... --queue-size=128 --nr-poll-queues=4
		// mdadm --assemble ...
	}

	devName, err := getDeviceByVolumeID(req.GetVolumeId())
	if err != nil {
		return nil, status.Errorf(codes.Unavailable, "Failed to get device by volume ID: %v", err)
	}

	// check if formatted with blkid (device path must be passed via publish_context or volume_context)
	fsType, probeErr := blkidprobe.LookupValue(devName, blkidprobe.FSTYPE)
	switch {
	case probeErr == nil:
		klog.Infof("NodeStageVolume: device %s already has filesystem type=%q", devName, fsType)
	case errors.Is(probeErr, blkidprobe.ErrProbeFailed):
		klog.Infof("NodeStageVolume: device %s does not have filesystem type, will format", devName)

		// https://doc.beegfs.io/latest/advanced_topics/storage_tuning.html
		// mkfs.xfs -d su=128k,sw=8 -l version=2,su=128k -isize=512 agcount=128 /dev/sdX
	default:
		klog.Errorf("NodeStageVolume: failed to lookup filesystem type for device %s: %v", devName, probeErr)
		return nil, status.Errorf(codes.Internal, "Failed to lookup filesystem type for device %s: %v", devName, probeErr)
	}

	return &csi.NodeStageVolumeResponse{}, nil
}

// NodeUnstageVolume is called by the CO when a workload
// that was using the specified volume is being moved to a different node.
func (n *nodeServer) NodeUnstageVolume(ctx context.Context, req *csi.NodeUnstageVolumeRequest) (*csi.NodeUnstageVolumeResponse, error) {
	klog.Infof("NodeUnstageVolume: %s", req.GetVolumeId())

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

	// mdadm --stop /dev/md0
	// nvme disconnect

	return &csi.NodeUnstageVolumeResponse{}, nil
}

// NodePublishVolume mounts the volume on the node.
//
//nolint:revive,cyclop // it is just long, not complex
func (n *nodeServer) NodePublishVolume(ctx context.Context, req *csi.NodePublishVolumeRequest) (*csi.NodePublishVolumeResponse, error) {
	klog.Infof("NodePublishVolume: %s", req.GetVolumeId())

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

	devName, err := getDeviceByVolumeID(req.GetVolumeId())
	if err != nil {
		return nil, status.Errorf(codes.Unavailable, "Failed to get device by volume ID: %v", err)
	}

	mounted, err := isMounted(devName, req.GetTargetPath())
	if err != nil {
		return nil, err
	}
	if !mounted {
		devPath := filepath.Join("/dev", devName)
		mountVolume := req.GetVolumeCapability().GetMount()
		options := buildMountOptions(req, mountVolume)

		err = mountutils.New("").Mount(devPath, req.GetTargetPath(), mountVolume.GetFsType(), options)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "Failed to mount device %s: %v", devPath, err)
		}
	}

	return &csi.NodePublishVolumeResponse{}, nil
}

// NodeUnpublishVolume unmount the volume from the target path.
//
//nolint:revive,cyclop // it is just long, not complex
func (n *nodeServer) NodeUnpublishVolume(ctx context.Context, req *csi.NodeUnpublishVolumeRequest) (*csi.NodeUnpublishVolumeResponse, error) {
	klog.Infof("NodeUnpublishVolume: %s", req.GetVolumeId())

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
func (n *nodeServer) NodeGetVolumeStats(ctx context.Context, req *csi.NodeGetVolumeStatsRequest) (*csi.NodeGetVolumeStatsResponse, error) {
	klog.Infof("NodeGetVolumeStats: %s", req.GetVolumeId())

	if len(req.GetVolumeId()) == 0 {
		return nil, status.Error(codes.InvalidArgument, "Volume id not provided")
	}

	if len(req.GetVolumePath()) == 0 {
		return nil, status.Error(codes.InvalidArgument, "Volume path not provided")
	}

	devName, err := getDeviceByVolumeID(req.GetVolumeId())
	if err != nil {
		return nil, status.Errorf(codes.NotFound, "Failed to get device by volume ID: %v", err)
	}

	mounted, err := isMounted(devName, req.GetVolumePath())
	if err != nil {
		return nil, status.Errorf(codes.Internal, "Failed to check if volume is mounted: %v", err)
	}
	if !mounted {
		return nil, status.Errorf(codes.NotFound, "Volume %s is not mounted", req.GetVolumeId())
	}

	volumeCondition, err := getVolumeConditionFromMDStat(devName)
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
	devName, err := getDeviceBySerial(devAlias)
	if err == nil {
		return devName, true
	}

	// then, try to resolve the device by maj:min
	devName, err = getDeviceByMajMin(devAlias)
	if err == nil {
		return devName, true
	}

	return devAlias, false
}

// NodeGetInfo get the node info.
func (n *nodeServer) NodeGetInfo(ctx context.Context, req *csi.NodeGetInfoRequest) (*csi.NodeGetInfoResponse, error) {
	klog.Infof("NodeGetInfo: %s", n.nodeID)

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

	volCap := req.GetVolumeCapability()
	if volCap == nil {
		return status.Error(codes.InvalidArgument, "Volume capability not provided")
	}

	err := n.driver.ValidateVolumeCapability(volCap)
	if err != nil {
		return err
	}

	return nil
}

func isMounted(devName, target string) (bool, error) {
	mountPoints, err := mountutils.New("").List()
	if err != nil {
		return false, status.Errorf(codes.Internal, "Failed to list mount points: %v", err)
	}

	for _, mountPoint := range mountPoints { // short-circuit if already mounted
		if mountPoint.Path != target {
			continue
		}

		if mountPoint.Device == filepath.Join("/dev", devName) {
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
//nolint:revive,cyclop // it is just long, not complex
func (n *nodeServer) getSelectedBlockDevices(ctx context.Context, capacityBytes uint64) ([]string, error) {
	nodes, err := getMeshStorNodes(ctx, n.driver.k8sClient)
	if err != nil {
		return []string{}, err
	}

	preSelectedBlockDevices, ok := nodes[n.nodeID]
	if !ok {
		klog.Warning("No selected block devices found, using remote block devices")
		return []string{}, nil
	}

	selectedBlockDevices := make([]string, 0)
	if len(preSelectedBlockDevices) == 1 && preSelectedBlockDevices[0] == "any" {
		preSelectedBlockDevices, err = getNvmeDevices()
		if err != nil {
			return []string{}, err
		}
		klog.Infof("Found NVME devices: %v", strings.Join(preSelectedBlockDevices, ","))
	}

	if len(preSelectedBlockDevices) > 0 {
		for _, devAlias := range preSelectedBlockDevices {
			klog.Infof("Checking block device: %s", devAlias)
			if strings.HasPrefix(devAlias, "/dev/disk/") {
				klog.Infof("/dev/disk/... paths are generated by udev and not available inside csi-plugin container. Skipping %s", devAlias)
				continue
			}

			// try to find the device in /dev directory
			devName, found := resolveDeviceAlias(devAlias)
			if !found {
				klog.Warningf("Failed to access device: %s", devAlias)
				continue
			}

			// when found, check if the device type is allowed
			deviceType := blkidprobe.GetDeviceType(devName)
			if !slices.Contains(allowedDeviceTypes, deviceType) {
				klog.Warningf("Device type %s is not allowed for %s", deviceType, devAlias)
				continue
			}

			// check if it has enough space
			devPath := filepath.Join("/dev", devName)
			freeSpaceBytes, err := goparted.GetBiggestGap(devPath)
			if err != nil {
				klog.Warningf("Failed to get free space on %s: %v", devPath, err)
				continue
			}
			if freeSpaceBytes < capacityBytes {
				klog.Warningf("Device %s has not enough space: %d < %d", devName, freeSpaceBytes, capacityBytes)
				continue
			}
			selectedBlockDevices = append(selectedBlockDevices, devName)
		}
	}

	if len(selectedBlockDevices) == 0 {
		klog.Warning("No selected block devices found, using remote block devices")
	}

	return selectedBlockDevices, nil
}
