package csi

import (
	"context"
	"fmt"
	"math"
	"net/netip"
	"strconv"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
)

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

func getPartitionState(partitions []meshstorv1.MeshStorVolumePartitionStatus, nodeID string) (string, bool) {
	for _, partition := range partitions {
		if partition.NodeID == nodeID {
			return partition.State, true
		}
	}

	return "", false
}

// this function is needed for properly mocking volume size in tests.
func getVolumeCapacityBytes(volumeCR *meshstorv1.MeshStorVolume) (uint64, error) {
	if volumeCR.Spec.CapacityBytes < 0 {
		return 0, status.Errorf(codes.InvalidArgument, "Invalid volume capacityBytes: %d", volumeCR.Spec.CapacityBytes)
	}

	return uint64(volumeCR.Spec.CapacityBytes), nil //nolint:gosec // we checked value above
}

func getHumanReadableSize(valueBytes uint64) string {
	if valueBytes < 1024 { //nolint:mnd // yes, magic number
		return fmt.Sprintf("%dB", valueBytes)
	}

	value := float64(valueBytes)
	units := []string{"Ki", "Mi", "Gi", "Ti", "Pi", "Ei"}

	valueUnit := value / 1024 //nolint:mnd // yes, magic number here too
	unitIndex := 0
	for unitIndex < len(units)-1 && valueUnit >= 1024 {
		valueUnit /= 1024
		unitIndex++
	}

	// Keep this stable and readable: 1 decimal, no trailing zeros.
	rounded := math.Round(valueUnit*10) / 10 //nolint:mnd // yes, also magic number
	if rounded == math.Trunc(rounded) {
		return fmt.Sprintf("%.0f%s", rounded, units[unitIndex])
	}

	return fmt.Sprintf("%.1f%s", rounded, units[unitIndex])
}

func getNodeNetworkAddress(ctx context.Context, node corev1.Node) (string, string) {
	annotations := node.GetAnnotations()
	networkTCPAddress, foundTCP := normalizeNodeAddressList(ctx, node.Name, annotations[meshstorAddressTCPLabelKey])
	networkRDMAAddress, _ := normalizeNodeAddressList(ctx, node.Name, annotations[meshstorAddressRDMALabelKey])
	if foundTCP {
		return networkTCPAddress, networkRDMAAddress
	}

	calicoAddress, foundCalico := normalizeAddress(ctx, node.Name, annotations[calicoAddressLabelKey])
	if foundCalico {
		return calicoAddress, networkRDMAAddress
	}

	for _, address := range node.Status.Addresses {
		if address.Type == corev1.NodeInternalIP {
			return strings.TrimSpace(address.Address), networkRDMAAddress
		}
	}

	return "", networkRDMAAddress
}

func normalizeNodeAddressList(ctx context.Context, nodeName string, addressList string) (string, bool) {
	addressList = strings.TrimSpace(addressList)
	if addressList == "" {
		return "", false
	}

	parts := strings.Split(addressList, ",")
	normalized := make([]string, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		address, ok := normalizeAddress(ctx, nodeName, part)
		if !ok {
			continue
		}
		normalized = append(normalized, address)
	}

	return strings.Join(normalized, ","), true
}

func normalizeAddress(ctx context.Context, nodeName string, address string) (string, bool) {
	if address == "" {
		return "", false
	}

	if strings.Contains(address, "/") {
		prefix, err := netip.ParsePrefix(address)
		if err != nil {
			logErrorS(ctx, err, "failed to parse address", "nodeName", nodeName, "address", address)
			return "", false
		}
		if !prefix.IsValid() {
			logErrorS(ctx, nil, "invalid address prefix", "nodeName", nodeName, "address", address)
			return "", false
		}

		return prefix.Addr().String() + "/" + strconv.Itoa(prefix.Bits()), true
	}

	logWarningS(ctx, "address should be in CIDR format (e.g. 10.0.0.1/24)", "nodeName", nodeName, "address", address)
	addr, err := netip.ParseAddr(address)
	if err != nil {
		logErrorS(ctx, err, "failed to parse address", "nodeName", nodeName, "address", address)
		return "", false
	}

	return addr.String(), true
}

func parseSelectedBlockDevicesLabelValue(selectedBlockDevicesLabelValue string) []string {
	deviceNames := make([]string, 0)
	for deviceName := range strings.SplitSeq(selectedBlockDevicesLabelValue, ",") {
		deviceName = strings.TrimSpace(deviceName)
		if deviceName == "" {
			continue
		}
		deviceNames = append(deviceNames, deviceName)
	}

	return deviceNames
}

func getNodesFromPartitionsStatus(partitionsStatus []meshstorv1.MeshStorVolumePartitionStatus, nodeID string) []string {
	nodes := make([]string, 0)
	for _, partition := range partitionsStatus {
		if partition.NodeID == nodeID {
			continue
		}
		nodes = append(nodes, partition.NodeID)
	}

	return nodes
}

func parseRequestedReplicas(volumeContext map[string]string) (int, error) {
	const defaultReplicas = 2

	replicasString, ok := volumeContext["replicas"]
	if !ok {
		return defaultReplicas, nil
	}

	replicas, err := strconv.Atoi(replicasString)
	if err != nil {
		return defaultReplicas, status.Errorf(codes.InvalidArgument, "Failed to convert replicas to int: %v", err)
	}
	if replicas < 1 {
		return defaultReplicas, status.Errorf(codes.InvalidArgument, "Invalid replicas: %d", replicas)
	}

	return replicas, nil
}

// This function mandates very clean input from normalizeNodeAddressList function.
func addressesInSameSubnet(addresses1, addresses2 string) (string, string, bool) {
	var parsedAddress1 string
	var parsedAddress2 string
	for address1 := range strings.SplitSeq(addresses1, ",") {
		prefix1, err := netip.ParsePrefix(address1)
		if err != nil || !prefix1.IsValid() {
			continue
		}
		parsedAddress1 = prefix1.Addr().String()
		for address2 := range strings.SplitSeq(addresses2, ",") {
			prefix2, err := netip.ParsePrefix(address2)
			if err != nil || !prefix2.IsValid() {
				continue
			}
			parsedAddress2 = prefix2.Addr().String()
			if prefix1.Contains(prefix2.Addr()) || prefix2.Contains(prefix1.Addr()) {
				return parsedAddress1, parsedAddress2, true
			}
		}
	}

	return parsedAddress1, parsedAddress2, false
}

//nolint:revive // I don't see a way to make less number of return results here
func getTransportAndAddresses(
	networkTCPAddresses map[string]string,
	networkRDMAAddresses map[string]string,
	localNodeID string,
	remoteNodeID string,
) (
	string, // transport
	string, // local address
	string, // remote address
	bool, // connectivity found
) {
	localAddress, localRDMAFound := networkRDMAAddresses[localNodeID]
	remoteAddress, remoteRDMAFound := networkRDMAAddresses[remoteNodeID]
	if localRDMAFound && remoteRDMAFound {
		if !strings.Contains(remoteAddress, "/") || !strings.Contains(localAddress, "/") {
			return nvmeTransportRDMA, localAddress, remoteAddress, true
		}
		localRDMAAddress, remoteRDMAAddress, sameRDMASubnet := addressesInSameSubnet(localAddress, remoteAddress)
		if sameRDMASubnet {
			return nvmeTransportRDMA, localRDMAAddress, remoteRDMAAddress, true
		}
	}

	localAddress, localTCPFound := networkTCPAddresses[localNodeID]
	remoteAddress, remoteTCPFound := networkTCPAddresses[remoteNodeID]
	if localTCPFound && remoteTCPFound {
		if !strings.Contains(remoteAddress, "/") || !strings.Contains(localAddress, "/") {
			return nvmeTransportTCP, localAddress, remoteAddress, true
		}
		var sameTCPSubnet bool
		localAddress, remoteAddress, sameTCPSubnet = addressesInSameSubnet(localAddress, remoteAddress)
		if sameTCPSubnet {
			return nvmeTransportTCP, localAddress, remoteAddress, true
		}
	}

	return nvmeTransportTCP, localAddress, remoteAddress, false
}
