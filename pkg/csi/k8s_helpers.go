// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package csi

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"

	"github.com/meshstor/meshstor-csi/internal/network"
	"github.com/meshstor/meshstor-csi/internal/nvmeof"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
)

var (
	ErrInvalidVolumeCapacityBytes = errors.New("invalid volume capacity bytes")
	ErrInvalidVolumeValue         = errors.New("invalid volume value")
	ErrInvalidVolumeOverflow      = errors.New("invalid volume overflow")
	ErrInvalidVolumeUnit          = errors.New("invalid volume unit")
	ErrInvalidFieldName           = errors.New("invalid field name")
	ErrFailedToExtractPodUUID     = errors.New("failed to extract pod UUID from target path")
)

func getPartitionsFromVolumeCR(partitions []meshstorv1.MeshStorVolumePartition, nvmeofNamespaceID uint16, nodeID string) (string, []nvmeof.Partition) {
	var localPartitionUUID string
	var remotePartitions []nvmeof.Partition
	for _, partition := range partitions {
		if partition.NodeID == nodeID {
			localPartitionUUID = partition.PartitionUUID
		} else if slices.Contains(mountablePartitionStates, partition.State) {
			remotePartitions = append(remotePartitions, nvmeof.Partition{
				RemoteNodeID:      partition.NodeID,
				PartitionUUID:     partition.PartitionUUID,
				NVMEoFNamespaceID: nvmeofNamespaceID,
			})
		}
	}

	return localPartitionUUID, remotePartitions
}

func getPartitionState(partitions []meshstorv1.MeshStorVolumePartition, nodeID string) (string, bool) {
	for _, partition := range partitions {
		if partition.NodeID == nodeID {
			return partition.State, true
		}
	}

	return "", false
}

// isNodeReady checks if a node has a Ready condition with a status of True.
func isNodeReady(node corev1.Node) bool {
	for _, condition := range node.Status.Conditions {
		if condition.Type == corev1.NodeReady {
			return condition.Status == corev1.ConditionTrue
		}
	}

	return false
}

// this function is needed for properly mocking volume size in tests.
func getVolumeCapacityBytes(volumeCR *meshstorv1.MeshStorVolume) (uint64, error) {
	if volumeCR.Spec.CapacityBytes < 0 {
		return 0, fmt.Errorf("%w: %d", ErrInvalidVolumeCapacityBytes, volumeCR.Spec.CapacityBytes)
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
	rounded := math.Round(valueUnit*10) / 10 //nolint:mnd // yes, 1 decimal is still magic number
	if rounded == math.Trunc(rounded) {
		return fmt.Sprintf("%.0f%s", rounded, units[unitIndex])
	}

	return fmt.Sprintf("%.1f%s", rounded, units[unitIndex])
}

func parseHumanReadableSize(value string) (int64, error) {
	trimmedValue := strings.TrimSpace(value)
	if trimmedValue == "" {
		return 0, nil
	}

	//nolint:mnd // yes, magic numbers here too
	unitMultipliers := []struct {
		suffix     string
		multiplier float64
	}{
		{suffix: "Ei", multiplier: float64(1 << 60)},
		{suffix: "Pi", multiplier: float64(1 << 50)},
		{suffix: "Ti", multiplier: float64(1 << 40)},
		{suffix: "Gi", multiplier: float64(1 << 30)},
		{suffix: "Mi", multiplier: float64(1 << 20)},
		{suffix: "Ki", multiplier: float64(1 << 10)},
		{suffix: "B", multiplier: 1},
	}

	for _, unitMultiplier := range unitMultipliers {
		if !strings.HasSuffix(trimmedValue, unitMultiplier.suffix) {
			continue
		}

		numberText := strings.TrimSpace(strings.TrimSuffix(trimmedValue, unitMultiplier.suffix))
		if numberText == "" {
			return 0, fmt.Errorf("%w: %q", ErrInvalidVolumeValue, value)
		}

		numberValue, err := strconv.ParseFloat(numberText, 64)
		if err != nil {
			return 0, fmt.Errorf("%w: %q", ErrInvalidVolumeValue, value)
		}
		if numberValue < 0 {
			return 0, fmt.Errorf("%w: %q", ErrInvalidVolumeValue, value)
		}

		bytesValue := numberValue * unitMultiplier.multiplier
		maximumSignedInteger64 := float64(math.MaxInt64)
		if bytesValue > maximumSignedInteger64 {
			return 0, fmt.Errorf("%w: %q", ErrInvalidVolumeOverflow, value)
		}

		return int64(math.Round(bytesValue)), nil
	}

	return 0, fmt.Errorf("%w: %q", ErrInvalidVolumeUnit, value)
}

func getNodeNetworkAddress(ctx context.Context, node corev1.Node) (string, string) {
	annotations := node.GetAnnotations()
	networkTCPAddress, foundTCP := network.NormalizeNodeAddressList(ctx, node.Name, annotations[meshstorAddressTCPLabelKey])
	networkRDMAAddress, _ := network.NormalizeNodeAddressList(ctx, node.Name, annotations[meshstorAddressRDMALabelKey])
	if foundTCP {
		return networkTCPAddress, networkRDMAAddress
	}

	for _, address := range node.Status.Addresses {
		if address.Type == corev1.NodeInternalIP {
			return strings.TrimSpace(address.Address), networkRDMAAddress
		}
	}

	return "", networkRDMAAddress
}

func parseSelectedBlockDevicesLabelValue(labels map[string]string) []string {
	selectedBlockDevicesLabelValue, found := labels[selectedBlockDevicesLabelKey]
	if !found || strings.TrimSpace(selectedBlockDevicesLabelValue) == "" {
		return []string{}
	}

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

func getNodesFromVolumeCRPartitions(partitions []meshstorv1.MeshStorVolumePartition, nodeID string) []string {
	nodes := make([]string, 0)
	for _, partition := range partitions {
		if partition.NodeID == nodeID {
			continue
		}
		nodes = append(nodes, partition.NodeID)
	}

	return nodes
}

func parseVolumeContextValue(volumeContext map[string]string, fieldName string) (int, error) {
	var defaultValue, minimumValue int

	switch fieldName {
	case numberOfCopiesContextKey:
		defaultValue = numberOfCopiesDefaultValue
		minimumValue = numberOfCopiesMinimumValue
	case drivesPerCopyContextKey:
		defaultValue = drivesPerCopyDefaultValue
		minimumValue = drivesPerCopyMinimumValue
	default:
		return 0, fmt.Errorf("%w: %s", ErrInvalidFieldName, fieldName)
	}

	valueString, ok := volumeContext[fieldName]
	if !ok {
		return defaultValue, nil
	}

	value, err := strconv.Atoi(valueString)
	if err != nil {
		return defaultValue, fmt.Errorf("%w: %w", ErrInvalidVolumeValue, err)
	}
	if value < minimumValue {
		return defaultValue, fmt.Errorf("%w: %d", ErrInvalidVolumeValue, value)
	}

	return value, nil
}

func getStartIndexFromStartingToken(volumeList []meshstorv1.MeshStorVolume, startingToken string) (int, error) {
	if startingToken == "" {
		return 0, nil
	}

	for index, volume := range volumeList {
		if volume.Name == startingToken {
			return index + 1, nil
		}
	}

	return 0, status.Errorf(codes.Aborted, "Invalid starting_token: %s", startingToken)
}
