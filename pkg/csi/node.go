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

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/klog"
)

type nodeServer struct {
	csi.UnimplementedNodeServer

	nodeID string
}

var _ csi.NodeServer = &nodeServer{}

func newNodeServer(nodeID string) nodeServer {
	return nodeServer{
		nodeID: nodeID,
	}
}

// NodeGetCapabilities get the node capabilities.
func (n *nodeServer) NodeGetCapabilities(ctx context.Context, req *csi.NodeGetCapabilitiesRequest) (*csi.NodeGetCapabilitiesResponse, error) {
	// capabilities are static for this CSI.
	nodeCaps := []csi.NodeServiceCapability_RPC_Type{
		csi.NodeServiceCapability_RPC_STAGE_UNSTAGE_VOLUME,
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
func (n *nodeServer) NodeStageVolume(ctx context.Context, req *csi.NodeStageVolumeRequest) (*csi.NodeStageVolumeResponse, error) {
	klog.Infof("NodeStageVolume: %+v", req)
	return &csi.NodeStageVolumeResponse{}, nil
}

// NodeUnstageVolume is called by the CO when a workload
// that was using the specified volume is being moved to a different node.
func (n *nodeServer) NodeUnstageVolume(ctx context.Context, req *csi.NodeUnstageVolumeRequest) (*csi.NodeUnstageVolumeResponse, error) {
	klog.Infof("NodeUnstageVolume: %+v", req)
	return &csi.NodeUnstageVolumeResponse{}, nil
}

// NodePublishVolume mounts the volume on the node.
func (n *nodeServer) NodePublishVolume(ctx context.Context, req *csi.NodePublishVolumeRequest) (*csi.NodePublishVolumeResponse, error) {
	err := validateNodePublishVolumeRequest(req)
	if err != nil {
		return nil, err
	}

	options := make(map[string]string)
	volCap := req.GetVolumeCapability()

	if m := volCap.GetMount(); m != nil {
		for _, f := range m.GetMountFlags() {
			// get mountOptions from PV.spec.mountOptions
			options[f] = ""
		}
	}

	if req.GetReadonly() {
		options["ro"] = ""
	}

	klog.Infof("NodePublishVolume: %s, %s, %+v", req.GetVolumeId(), req.GetTargetPath(), options)
	return &csi.NodePublishVolumeResponse{}, nil //nolint:nlreturn,wsl_v5 // log above return is ok
}

// NodeUnpublishVolume unmount the volume from the target path.
func (n *nodeServer) NodeUnpublishVolume(ctx context.Context, req *csi.NodeUnpublishVolumeRequest) (*csi.NodeUnpublishVolumeResponse, error) {
	target := req.GetTargetPath()
	if len(target) == 0 {
		return nil, status.Error(codes.InvalidArgument, "Target path not provided")
	}

	klog.Infof("NodeUnpublishVolume: %s", target)
	return &csi.NodeUnpublishVolumeResponse{}, nil //nolint:nlreturn,wsl_v5 // log above return is ok
}

// NodeGetVolumeStats get the volume stats.
func (n *nodeServer) NodeGetVolumeStats(ctx context.Context, req *csi.NodeGetVolumeStatsRequest) (*csi.NodeGetVolumeStatsResponse, error) {
	return nil, status.Error(codes.Unimplemented, "NodeGetVolumeStats not supported")
}

// NodeExpandVolume expand the volume.
func (n *nodeServer) NodeExpandVolume(ctx context.Context, req *csi.NodeExpandVolumeRequest) (*csi.NodeExpandVolumeResponse, error) {
	return nil, status.Error(codes.Unimplemented, "NodeExpandVolume not supported")
}

// NodeGetInfo get the node info.
func (n *nodeServer) NodeGetInfo(ctx context.Context, req *csi.NodeGetInfoRequest) (*csi.NodeGetInfoResponse, error) {
	return &csi.NodeGetInfoResponse{NodeId: n.nodeID}, nil
}

func isValidVolumeCapabilities(volCaps []*csi.VolumeCapability) bool {
	// capabilities are static for this CSI.
	supported := map[csi.VolumeCapability_AccessMode_Mode]struct{}{
		csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER:      {},
		csi.VolumeCapability_AccessMode_SINGLE_NODE_READER_ONLY: {},
	}

	for _, volCap := range volCaps {
		requested := volCap.GetAccessMode().GetMode()
		if _, ok := supported[requested]; !ok {
			return false
		}
	}

	return true
}

func validateNodePublishVolumeRequest(req *csi.NodePublishVolumeRequest) error {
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

	if !isValidVolumeCapabilities([]*csi.VolumeCapability{volCap}) {
		return status.Error(codes.InvalidArgument, "Volume capability not supported")
	}

	return nil
}
