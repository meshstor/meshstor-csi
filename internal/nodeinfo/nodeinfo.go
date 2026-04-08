// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package nodeinfo

import (
	"context"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/network"
)

type NodeInfo struct {
	NodeID             string
	RDMAAddresses      string
	TCPAddresses       string
	IsRDMAReachable    bool
	IsTCPReachable     bool
	IsLocal            bool
	Unschedulable      bool
	PreSelectedDevices []meshstorv1.MeshStorNodeDevice
}

//nolint:funlen // it is just long, not complex
func ListNodes(ctx context.Context, k8sClient *k8s.Client, localNodeID string) (map[string]NodeInfo, error) {
	resultNodes := make(map[string]NodeInfo)
	nodes, err := k8sClient.ListNodes(ctx)
	if err != nil {
		return nil, err
	}

	// get local node network addresses for future calculations
	localNodeTCPAddresses := ""
	localNodeRDMAAddresses := ""
	for _, node := range nodes {
		if node.GetName() == localNodeID {
			localNodeTCPAddresses, localNodeRDMAAddresses, err = getLocalNodeNetworkAddress(ctx, node)
			if err != nil {
				return nil, err
			}

			break
		}
	}

	nodeDevices, err := k8sClient.ListNodeDevices(ctx)
	if err != nil {
		return nil, err
	}

	// build a secondary index by node+usedAlias for alias-based lookups
	nodeDevicesByAlias := make(map[string]meshstorv1.MeshStorNodeDevice)
	for _, nodeDevice := range nodeDevices {
		if nodeDevice.Spec.UsedAlias != "" {
			nodeDevicesByAlias[nodeDevice.Spec.Node+"-"+nodeDevice.Spec.UsedAlias] = nodeDevice
		}
	}

	for _, node := range nodes {
		nodeInfo := NodeInfo{NodeID: node.GetName()}
		nodeInfo.Unschedulable = node.Spec.Unschedulable

		// skip node if it is offline
		if !k8s.IsNodeReady(node) {
			// no log entry here, because lack of node is should be logged on upper level only if node is nessesary
			continue
		}

		// add pre-selected block devices
		preSelectedBlockDevices := k8s.ParseSelectedBlockDevicesLabelValue(node.GetLabels())
		for _, device := range preSelectedBlockDevices {
			nodeDevice, found := nodeDevices[node.GetName()+"-"+device]
			if !found {
				nodeDevice, found = nodeDevicesByAlias[node.GetName()+"-"+device]
			}
			if !found {
				nodeDevice = meshstorv1.MeshStorNodeDevice{
					ObjectMeta: metav1.ObjectMeta{
						Name: node.GetName() + "-" + device,
					},
					Spec: meshstorv1.MeshStorNodeDeviceSpec{
						Device: device,
						Node:   node.GetName(),
					},
				}
			}
			nodeInfo.PreSelectedDevices = append(nodeInfo.PreSelectedDevices, nodeDevice)
		}

		// add network addresses
		nodeInfo.TCPAddresses, nodeInfo.RDMAAddresses = k8s.GetNodeNetworkAddress(ctx, node)
		if node.GetName() == localNodeID {
			nodeInfo.TCPAddresses = localNodeTCPAddresses
			nodeInfo.RDMAAddresses = localNodeRDMAAddresses
			nodeInfo.IsTCPReachable = nodeInfo.TCPAddresses != ""
			nodeInfo.IsRDMAReachable = nodeInfo.RDMAAddresses != ""
			nodeInfo.IsLocal = true
			resultNodes[node.GetName()] = nodeInfo

			continue
		}
		_, remoteTCPAddress, sameTCPSubnet := network.AddressesInSameSubnet(localNodeTCPAddresses, nodeInfo.TCPAddresses)
		if sameTCPSubnet {
			nodeInfo.IsTCPReachable = true
			nodeInfo.TCPAddresses = remoteTCPAddress
		}
		_, remoteRDMAAddress, sameRDMASubnet := network.AddressesInSameSubnet(localNodeRDMAAddresses, nodeInfo.RDMAAddresses)
		if sameRDMASubnet {
			nodeInfo.IsRDMAReachable = true
			nodeInfo.RDMAAddresses = remoteRDMAAddress
		}

		resultNodes[node.GetName()] = nodeInfo
	}

	return resultNodes, nil
}

func GetLocalNode(ctx context.Context, k8sClient *k8s.Client, localNodeID string) (NodeInfo, error) {
	node, err := k8sClient.GetNode(ctx, localNodeID)
	if err != nil {
		return NodeInfo{}, err
	}

	nodeInfo := NodeInfo{NodeID: node.GetName(), IsLocal: true}
	preSelectedBlockDevices := k8s.ParseSelectedBlockDevicesLabelValue(node.GetLabels())
	for _, device := range preSelectedBlockDevices {
		nodeDevice := meshstorv1.MeshStorNodeDevice{
			ObjectMeta: metav1.ObjectMeta{
				Name: node.GetName() + "-" + device,
			},
			Spec: meshstorv1.MeshStorNodeDeviceSpec{
				Device: device,
				Node:   node.GetName(),
			},
		}
		nodeInfo.PreSelectedDevices = append(nodeInfo.PreSelectedDevices, nodeDevice)
	}

	nodeInfo.TCPAddresses, nodeInfo.RDMAAddresses, err = getLocalNodeNetworkAddress(ctx, node)
	if err != nil {
		return NodeInfo{}, err
	}
	nodeInfo.IsTCPReachable = nodeInfo.TCPAddresses != ""
	nodeInfo.IsRDMAReachable = nodeInfo.RDMAAddresses != ""

	return nodeInfo, nil
}

func getLocalNodeNetworkAddress(ctx context.Context, node corev1.Node) (string, string, error) {
	localNodeTCPAddresses, localNodeRDMAAddresses := k8s.GetNodeNetworkAddress(ctx, node)
	localNodeTCPAddresses, err := network.GetInterfaceAddressesWithMask(ctx, localNodeTCPAddresses)
	if err != nil {
		return localNodeTCPAddresses, localNodeRDMAAddresses, err
	}
	localNodeRDMAAddresses, err = network.GetInterfaceAddressesWithMask(ctx, localNodeRDMAAddresses)
	if err != nil {
		return localNodeTCPAddresses, localNodeRDMAAddresses, err
	}

	return localNodeTCPAddresses, localNodeRDMAAddresses, nil
}

func (n *NodeInfo) GetNetworkLatency() float64 {
	// TODO: implement network latency measurement
	return 0.0
}
