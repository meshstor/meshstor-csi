// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package csidriver

import (
	"context"
	"math"
	"slices"
	"time"

	"github.com/samber/lo"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/network"
	"github.com/meshstor/meshstor-csi/internal/volumeid"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/pkg/csilog"
	"github.com/meshstor/meshstor-csi/pkg/goparted"
)

type NodeInfo struct {
	NodeID             string
	RDMAAddresses      string
	TCPAddresses       string
	IsRDMAReachable    bool
	IsTCPReachable     bool
	isLocal            bool
	preSelectedDevices []meshstorv1.MeshStorNodeDevice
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

	for _, node := range nodes {
		nodeInfo := NodeInfo{NodeID: node.GetName()}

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
			nodeInfo.preSelectedDevices = append(nodeInfo.preSelectedDevices, nodeDevice)
		}

		// add network addresses
		nodeInfo.TCPAddresses, nodeInfo.RDMAAddresses = k8s.GetNodeNetworkAddress(ctx, node)
		if node.GetName() == localNodeID {
			nodeInfo.TCPAddresses = localNodeTCPAddresses
			nodeInfo.RDMAAddresses = localNodeRDMAAddresses
			nodeInfo.IsTCPReachable = nodeInfo.TCPAddresses != ""
			nodeInfo.IsRDMAReachable = nodeInfo.RDMAAddresses != ""
			nodeInfo.isLocal = true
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

	nodeInfo := NodeInfo{NodeID: node.GetName(), isLocal: true}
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
		nodeInfo.preSelectedDevices = append(nodeInfo.preSelectedDevices, nodeDevice)
	}

	nodeInfo.TCPAddresses, nodeInfo.RDMAAddresses, err = getLocalNodeNetworkAddress(ctx, node)
	if err != nil {
		return NodeInfo{}, err
	}
	nodeInfo.IsTCPReachable = nodeInfo.TCPAddresses != ""
	nodeInfo.IsRDMAReachable = nodeInfo.RDMAAddresses != ""

	return nodeInfo, nil
}

func (n *NodeInfo) GetSelectedDevices(ctx context.Context, capacityBytes uint64) ([]meshstorv1.MeshStorNodeDevice, error) {
	if !n.isLocal {
		return n.preSelectedDevices, nil
	}

	nodeLabel, err := k8s.GetNodeLabelFromName(n.NodeID)
	if err != nil {
		return nil, err
	}

	localDevices, err := devicecache.GetDevices(ctx)
	if err != nil {
		return nil, err
	}

	preSelectedDeviceNames := lo.Map(n.preSelectedDevices, func(device meshstorv1.MeshStorNodeDevice, _ int) string { return device.Spec.Device })
	selectedBlockDeviceNames, err := getSelectedBlockDevices(ctx, preSelectedDeviceNames, capacityBytes)
	if err != nil {
		return nil, err
	}
	selectedDevices := make([]meshstorv1.MeshStorNodeDevice, 0)
	for _, deviceName := range selectedBlockDeviceNames {
		deviceIndex := slices.IndexFunc(localDevices, func(device blkid.DeviceInfo) bool {
			return device.Name == deviceName
		})
		if deviceIndex == -1 {
			continue
		}
		device := localDevices[deviceIndex]
		deviceCR := meshstorv1.MeshStorNodeDevice{
			ObjectMeta: metav1.ObjectMeta{
				Name: n.NodeID + "-" + device.Name,
				Labels: map[string]string{
					nodeLabel: n.NodeID,
				},
			},
			Spec: meshstorv1.MeshStorNodeDeviceSpec{
				Node:       n.NodeID,
				Device:     device.Name,
				Model:      device.Model,
				Serial:     device.Serial,
				Size:       k8s.GetHumanReadableSize(device.Size),
				MultiQueue: device.MultiQueue,
				SectorSize: device.LogicalSectorSize,
			},
		}
		selectedDevices = append(selectedDevices, deviceCR)
	}

	return selectedDevices, nil
}

func (n *NodeInfo) GetSelectedBlockDevicesWithStatus(ctx context.Context, volumeCRs []meshstorv1.MeshStorVolume, capacityBytes uint64) ([]meshstorv1.MeshStorNodeDevice, error) {
	selectedDevices, err := n.GetSelectedDevices(ctx, capacityBytes)
	if err != nil {
		return nil, err
	}
	for index := range selectedDevices {
		deviceCR := &selectedDevices[index]
		biggestUsableFreeSpace, err := goparted.GetBiggestGap(deviceCR.Spec.Device)
		if err != nil {
			return nil, err
		}
		knownCount, unknownCount := countCSIPartitions(ctx, deviceCR.Spec.Device, volumeCRs)
		deviceCR.Status = meshstorv1.MeshStorNodeDeviceStatus{
			BiggestUsableFreeSpace: k8s.GetHumanReadableSize(biggestUsableFreeSpace),
			NumberOfVolumes:        knownCount,
			NumberOfUnknownVolumes: unknownCount,
			UpdatedAt:              &metav1.Time{Time: time.Now()},
		}
	}

	return selectedDevices, nil
}

func (n *NodeInfo) GetMultiQueueRatio(ctx context.Context, volumeCRs []meshstorv1.MeshStorVolume, capacityBytes uint64) (float64, error) {
	selectedDevices, err := n.GetSelectedBlockDevicesWithStatus(ctx, volumeCRs, capacityBytes)
	if err != nil {
		return math.MaxFloat64, err
	}
	if len(selectedDevices) == 0 {
		return math.MaxFloat64, nil
	}
	minMultiQueueRatio := slices.MinFunc(selectedDevices, func(a, b meshstorv1.MeshStorNodeDevice) int {
		if a.Status.NumberOfVolumes == 0 {
			return 1
		}
		aMultiQueueRatio := float64(a.Spec.MultiQueue) / float64(a.Status.NumberOfVolumes)
		if b.Status.NumberOfVolumes == 0 {
			return -1
		}
		bMultiQueueRatio := float64(b.Spec.MultiQueue) / float64(b.Status.NumberOfVolumes)
		if aMultiQueueRatio > bMultiQueueRatio {
			return 1
		}
		if aMultiQueueRatio < bMultiQueueRatio {
			return -1
		}

		return 0
	})
	if minMultiQueueRatio.Status.NumberOfVolumes == 0 {
		return math.MaxFloat64, nil
	}

	return float64(minMultiQueueRatio.Spec.MultiQueue) / float64(minMultiQueueRatio.Status.NumberOfVolumes), nil
}

func (n *NodeInfo) GetNetworkLatency() float64 {
	// TODO: implement network latency measurement
	return 0.0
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

// getSelectedBlockDevices gets the selected block devices for the node.
// If no selected block devices are found, we should fallback to remote block devices.
func getSelectedBlockDevices(ctx context.Context, preSelectedBlockDevices []string, capacityBytes uint64) ([]string, error) {
	if len(preSelectedBlockDevices) == 0 {
		// no log entry here, because lack of devices is should be logged on upper level
		return []string{}, nil
	}

	selectedBlockDevices := make([]string, 0)
	if len(preSelectedBlockDevices) == 1 && preSelectedBlockDevices[0] == "any" {
		nvmeDevices, err := volumeid.GetNvmeDevices(ctx)
		if err != nil {
			return []string{}, err
		}
		preSelectedBlockDevices = nvmeDevices
		csilog.LogInfoS(ctx, "found NVME devices", "devices", preSelectedBlockDevices)
	}

	if len(preSelectedBlockDevices) == 0 {
		// no log entry here, because lack of devices is should be logged on upper level
		return []string{}, nil
	}

	cachedDevices, err := devicecache.GetDevices(ctx)
	if err != nil {
		return []string{}, err
	}

	for _, deviceAlias := range preSelectedBlockDevices {
		// try to find the device in /dev directory
		deviceName, found := resolveDeviceAlias(ctx, deviceAlias)
		if !found {
			csilog.LogErrorS(ctx, nil, "failed to access device", "device", deviceAlias)
			continue
		}

		// when found, check if the device type is allowed (use cached device info)
		deviceIndex := slices.IndexFunc(cachedDevices, func(d blkid.DeviceInfo) bool {
			return d.Name == deviceName
		})
		deviceType := ""
		if deviceIndex != -1 {
			deviceType = cachedDevices[deviceIndex].DeviceType
		}
		if !slices.Contains(allowedDeviceTypes, deviceType) {
			csilog.LogErrorS(ctx, nil, "device type is not allowed", "deviceType", deviceType, "device", deviceAlias)
			continue
		}

		// check if it has enough space
		freeSpaceBytes, err := goparted.GetBiggestGap(deviceName)
		if err != nil {
			csilog.LogErrorS(ctx, err, "failed to get free space on device", "devicePath", deviceName)
			continue
		}
		if freeSpaceBytes < capacityBytes {
			csilog.LogWarningS(ctx, "device has not enough space", "device", deviceName, "freeSpaceBytes", freeSpaceBytes, "capacityBytes", capacityBytes)
			continue
		}
		selectedBlockDevices = append(selectedBlockDevices, deviceName)
	}

	return selectedBlockDevices, nil
}

func isPartitionKnown(localPartition blkid.DeviceInfo, volumeCRs []meshstorv1.MeshStorVolume) bool {
	for _, volumeCR := range volumeCRs {
		for _, crPartition := range volumeCR.Status.Partitions {
			if crPartition.PartitionUUID == localPartition.PartitionUUID {
				return true
			}
		}
	}

	return false
}

func countCSIPartitions(ctx context.Context, deviceName string, volumeCRs []meshstorv1.MeshStorVolume) (uint16, uint16) {
	devices, err := devicecache.GetDevices(ctx)
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to get devices for partition count")
		return 0, 0
	}

	knownCount := uint16(0)
	unknownCount := uint16(0)
	for _, partition := range devices {
		if partition.ParentName != deviceName || !volumeid.IsMeshstorPartition(partition) {
			continue
		}
		if isPartitionKnown(partition, volumeCRs) {
			knownCount++
			continue
		}
		csilog.LogInfoS(ctx, "found partition without corresponding MeshStorVolume CR", "deviceName", partition.Name, "partitionUUID", partition.PartitionUUID)
		unknownCount++
	}

	return knownCount, unknownCount
}
