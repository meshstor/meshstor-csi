package csi

import (
	"fmt"
	"math"
	"strconv"
	"strings"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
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

func getPartitionState(partitions []meshstorv1.MeshStorVolumePartitionStatus, nodeID string) string {
	for _, partition := range partitions {
		if partition.NodeID == nodeID {
			return partition.State
		}
	}

	return ""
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

//nolint:revive // it is just long, not complex
func getNodeNetworkAddress(node corev1.Node) (string, bool) {
	annotations := node.GetAnnotations()
	networkAddress, found := annotations[meshstorAddressLabelKey]
	if found {
		return strings.TrimSpace(networkAddress), true
	}

	calicoAddress, found := annotations[calicoAddressLabelKey]
	if found {
		calicoAddress = strings.TrimSpace(calicoAddress)
		calicoAddressParts := strings.Split(calicoAddress, "/")
		if len(calicoAddressParts) == 0 {
			return "", true
		}

		return strings.TrimSpace(calicoAddressParts[0]), true
	}

	for _, address := range node.Status.Addresses {
		if address.Type == corev1.NodeInternalIP {
			return strings.TrimSpace(address.Address), true
		}
		if address.Type == corev1.NodeHostName {
			return strings.TrimSpace(address.Address), true
		}
	}

	return "", false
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
