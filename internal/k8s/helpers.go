// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package k8s

import (
	"context"
	"fmt"
	"hash/fnv"
	"slices"
	"strconv"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/network"
	"github.com/meshstor/meshstor-csi/internal/volumeid"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

// IsNodeReady checks if a node has a Ready condition with a status of True.
func IsNodeReady(node corev1.Node) bool {
	for _, condition := range node.Status.Conditions {
		if condition.Type == corev1.NodeReady {
			return condition.Status == corev1.ConditionTrue
		}
	}

	return false
}

// nodeOutOfServiceTimeout is how long a node must stay not Ready before the
// driver treats it as gone: the attach-detach controller's
// maxWaitForUnmountDuration, a constant there as well.
const nodeOutOfServiceTimeout = 6 * time.Minute

// IsNodeOutOfService reports whether Kubernetes has given the node up: it
// carries the out-of-service taint, or its Ready condition has not been True
// for nodeOutOfServiceTimeout. The node lifecycle controller stamps that
// transition when kubelet stops reporting, so a dead node writes nothing.
// Without a timed Ready condition the node is not given up.
func IsNodeOutOfService(node corev1.Node) bool {
	for _, taint := range node.Spec.Taints {
		if taint.Key == corev1.TaintNodeOutOfService {
			return true
		}
	}
	for _, condition := range node.Status.Conditions {
		if condition.Type == corev1.NodeReady {
			return condition.Status != corev1.ConditionTrue &&
				!condition.LastTransitionTime.IsZero() &&
				time.Since(condition.LastTransitionTime.Time) >= nodeOutOfServiceTimeout
		}
	}

	return false
}

const mib int64 = 1024 * 1024

// AlignToMiB rounds the given byte count up to the nearest 1 MiB boundary.
func AlignToMiB(bytes int64) int64 {
	return ((bytes + mib - 1) / mib) * mib
}

// PartitionSizeBytes returns the per-partition size for a volume by dividing
// the total capacity evenly across stripeWidth drives. The total capacity
// is expected to be pre-aligned so that the division yields a clean MiB value.
func PartitionSizeBytes(totalCapacityBytes int64, stripeWidth int) int64 {
	return totalCapacityBytes / int64(max(stripeWidth, 1))
}

// GetPartitionCapacityBytes returns the per-partition capacity for a volume CR
// by dividing the total capacity by stripeWidth. Returns an error if the
// total capacity is negative.
func GetPartitionCapacityBytes(volumeCR *meshstorv1.MeshStorVolume) (uint64, error) {
	capacityBytes := volumeCR.Spec.Capacity.Value()
	if capacityBytes < 0 {
		return 0, fmt.Errorf("%w: %d", ErrInvalidVolumeCapacityBytes, capacityBytes)
	}

	return uint64(PartitionSizeBytes(capacityBytes, volumeCR.Spec.StripeWidth)), nil //nolint:gosec // we checked value above
}

// GetNodeNetworkAddress returns the TCP and RDMA addresses for a node.
func GetNodeNetworkAddress(ctx context.Context, node corev1.Node) (string, string) {
	annotations := node.GetAnnotations()
	networkTCPAddress, foundTCP := network.NormalizeNodeAddressList(ctx, node.Name, annotations[AddressTCPLabelKey])
	networkRDMAAddress, _ := network.NormalizeNodeAddressList(ctx, node.Name, annotations[AddressRDMALabelKey])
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

// AnnotationMatchesRDMAAddresses reports whether the current value of the RDMA
// address annotation is equivalent as a set to the discovered address list.
// Both sides are split on ",", trimmed, and sorted before comparison, so
// ordering differences and stray whitespace do not trigger false mismatches.
func AnnotationMatchesRDMAAddresses(current string, discovered []string) bool {
	currentList := make([]string, 0)
	for part := range strings.SplitSeq(current, ",") {
		trimmed := strings.TrimSpace(part)
		if trimmed == "" {
			continue
		}
		currentList = append(currentList, trimmed)
	}

	discoveredList := make([]string, 0, len(discovered))
	for _, addr := range discovered {
		trimmed := strings.TrimSpace(addr)
		if trimmed == "" {
			continue
		}
		discoveredList = append(discoveredList, trimmed)
	}

	if len(currentList) != len(discoveredList) {
		return false
	}

	slices.Sort(currentList)
	slices.Sort(discoveredList)

	return slices.Equal(currentList, discoveredList)
}

// ParseSelectedBlockDevicesLabelValue extracts device names from the selected-block-devices label.
// Device names are separated by ".." because Kubernetes label values do not allow commas.
func ParseSelectedBlockDevicesLabelValue(labels map[string]string) []string {
	selectedBlockDevicesLabelValue, found := labels[SelectedBlockDevicesLabelKey]
	if !found || strings.TrimSpace(selectedBlockDevicesLabelValue) == "" {
		return []string{}
	}

	deviceNames := make([]string, 0)
	for deviceName := range strings.SplitSeq(selectedBlockDevicesLabelValue, "..") {
		deviceName = strings.TrimSpace(deviceName)
		if deviceName == "" {
			continue
		}
		deviceNames = append(deviceNames, deviceName)
	}

	return deviceNames
}

// GetNodesFromVolumeCRPartitions returns remote node IDs from volume CR partitions.
func GetNodesFromVolumeCRPartitions(partitions []meshstorv1.MeshStorVolumePartition, nodeID string) []string {
	nodes := make([]string, 0)
	for _, partition := range partitions {
		if partition.NodeID == nodeID {
			continue
		}
		nodes = append(nodes, partition.NodeID)
	}

	return nodes
}

// IsStayingPartition reports whether the entry is a copy member that remains on nodeID: it belongs to
// the node, its partition exists (non-empty PartitionUUID) and it is not being evicted
// (State outside ReplacedPartitionStates).
func IsStayingPartition(partition meshstorv1.MeshStorVolumePartition, nodeID string) bool {
	return partition.NodeID == nodeID && partition.PartitionUUID != "" && !slices.Contains(ReplacedPartitionStates, partition.State)
}

// IsPendingRequest reports whether the entry is a request of nodeID that is not filled yet: it belongs
// to the node and is still Requested with no PartitionUUID, so it is an open slot for the node to carve.
func IsPendingRequest(partition meshstorv1.MeshStorVolumePartition, nodeID string) bool {
	return partition.NodeID == nodeID && partition.State == StateRequested && partition.PartitionUUID == ""
}

// IsExpiredRequest reports whether the entry is a pending request of nodeID (IsPendingRequest) that
// the volume owner no longer counts: it was stamped at or before cutoff (now minus
// memberRequestedTimeout). That is the owner's credit check inverted, which credits a request only
// while it is younger than the timeout. A nil UpdatedAt has no age, so such an entry never expires.
func IsExpiredRequest(partition meshstorv1.MeshStorVolumePartition, nodeID string, cutoff time.Time) bool {
	return IsPendingRequest(partition, nodeID) && partition.UpdatedAt != nil && !partition.UpdatedAt.After(cutoff)
}

// IsStaleCreating reports whether the entry is a copy still being zeroed (Creating) whose node has not
// stamped it since cutoff (now minus memberRequestedTimeout). The zeroing worker stamps UpdatedAt while
// it waits for its drive or zeroes further than it ever got, so a stale entry is a copy that is not
// arriving: its node is gone, its worker cannot start, or its drive keeps failing. The volume owner
// stops counting it, as it stops crediting an expired request. A nil UpdatedAt has no age, so such
// an entry is never stale.
func IsStaleCreating(partition meshstorv1.MeshStorVolumePartition, cutoff time.Time) bool {
	return partition.State == StateCreating && partition.UpdatedAt != nil && !partition.UpdatedAt.After(cutoff)
}

// IsCreditedRequest reports whether the entry is a Requested entry the volume owner localNodeID counts
// toward its node's copy: another node's, stamped after cutoff (now minus memberRequestedTimeout). The
// owner's own requests can be filled only by a future NodeStage, and a node that never carves must not
// be waited on forever, so neither gets a credit. A nil UpdatedAt has no age and gets none either.
func IsCreditedRequest(partition meshstorv1.MeshStorVolumePartition, localNodeID string, cutoff time.Time) bool {
	return partition.State == StateRequested && partition.NodeID != localNodeID && partition.UpdatedAt != nil && partition.UpdatedAt.After(cutoff)
}

// FullCopyNodes maps each node of the volume to whether it holds a full copy, as the volume owner
// localNodeID sees it: a partition of every column (the YY of its PartitionUUID, 1 to stripeWidth),
// each credited request (IsCreditedRequest) standing in for one missing column. Nothing is counted
// for an entry on its way out (ReplacedPartitionStates), for another node's partition whose zeroing
// stopped stamping it (IsStaleCreating), or for an entry whose UUID names no column. The keys are the
// nodes with a counted entry or a credited request; a node that is not a key holds no full copy.
func FullCopyNodes(volumeCR *meshstorv1.MeshStorVolume, localNodeID string, now time.Time) map[string]bool {
	cutoff := now.Add(-GetMemberRequestedTimeout(volumeCR))
	columnsPerNode := make(map[string]map[int]bool)
	requestsPerNode := make(map[string]int)
	for _, partition := range volumeCR.Status.Partitions {
		if slices.Contains(ReplacedPartitionStates, partition.State) {
			continue
		}
		if partition.NodeID != localNodeID && IsStaleCreating(partition, cutoff) {
			continue
		}
		if IsCreditedRequest(partition, localNodeID, cutoff) {
			requestsPerNode[partition.NodeID]++
			if columnsPerNode[partition.NodeID] == nil {
				columnsPerNode[partition.NodeID] = make(map[int]bool)
			}
		}
		column, decoded := volumeid.PartitionUUIDSeq(partition.PartitionUUID)
		if !decoded {
			continue
		}
		if columnsPerNode[partition.NodeID] == nil {
			columnsPerNode[partition.NodeID] = make(map[int]bool)
		}
		columnsPerNode[partition.NodeID][column] = true
	}

	fullCopyNodes := make(map[string]bool, len(columnsPerNode))
	for nodeID, columns := range columnsPerNode {
		missing := 0
		for column := 1; column <= volumeCR.Spec.StripeWidth; column++ {
			if !columns[column] {
				missing++
			}
		}
		fullCopyNodes[nodeID] = missing <= requestsPerNode[nodeID]
	}

	return fullCopyNodes
}

// IsAnotherNodesLiveVolume reports whether the volume has an owner other than nodeID and is not being
// deleted: the only volumes on which nodeID removes its expired requests. Its own volume is NodeStage's
// to fill, an unowned one has no owner to ask again, and a Deleting one is torn down as a whole.
func IsAnotherNodesLiveVolume(volumeCR *meshstorv1.MeshStorVolume, nodeID string) bool {
	return volumeCR.Status.NodeName != nodeID && volumeCR.Status.NodeName != "" && volumeCR.Status.Phase != PhaseDeleting
}

// ParseVolumeContextValue parses an integer value from the volume context with defaults.
func ParseVolumeContextValue(volumeContext map[string]string, fieldName string) (int, error) {
	var defaultValue, minimumValue, maximumValue int

	switch fieldName {
	case ReplicaCountContextKey:
		defaultValue = ReplicaCountDefaultValue
		minimumValue = ReplicaCountMinimumValue
	case StripeWidthContextKey:
		defaultValue = StripeWidthDefaultValue
		minimumValue = StripeWidthMinimumValue
		maximumValue = StripeWidthMaximumValue
	case MemberMissingTimeoutContextKey:
		defaultValue = MemberMissingTimeoutDefaultValue
		minimumValue = MemberMissingTimeoutMinimumValue
	case MemberRequestedTimeoutContextKey:
		defaultValue = MemberRequestedTimeoutDefaultValue
		minimumValue = MemberRequestedTimeoutMinimumValue
	case OwnerNotReadyTimeoutContextKey:
		defaultValue = OwnerNotReadyTimeoutDefaultValue
		minimumValue = OwnerNotReadyTimeoutMinimumValue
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
	if maximumValue > 0 && value > maximumValue {
		return defaultValue, fmt.Errorf("%w: %d", ErrInvalidVolumeValue, value)
	}

	return value, nil
}

// ParseVolumeContextString returns the StorageClass value for fieldName
// after validating it against the per-field allow-list. Absent keys
// return the field's default (e.g. "auto"). An empty string in the map
// is treated as an explicit invalid value and rejected.
func ParseVolumeContextString(volumeContext map[string]string, fieldName string) (string, error) {
	var defaultValue string
	var allowed []string

	switch fieldName {
	case SubsystemContextKey:
		defaultValue = SubsystemDefaultValue
		allowed = allowedSubsystemValues
	case BitmapContextKey:
		defaultValue = BitmapDefaultValue
		allowed = allowedBitmapValues
	default:
		return "", fmt.Errorf("%w: %s", ErrInvalidFieldName, fieldName)
	}

	value, ok := volumeContext[fieldName]
	if !ok {
		return defaultValue, nil
	}

	if slices.Contains(allowed, value) {
		return value, nil
	}

	return "", fmt.Errorf("%w: %s=%q", ErrInvalidVolumeValue, fieldName, value)
}

// ParseSectorSize returns the StorageClass sectorSize (bytes) after
// validating it against allowedSectorSizeValues. An absent key returns
// SectorSizeDefaultValue. An empty or unsupported value is rejected.
func ParseSectorSize(volumeContext map[string]string) (uint16, error) {
	value, ok := volumeContext[SectorSizeContextKey]
	if !ok {
		return SectorSizeDefaultValue, nil
	}

	parsed, err := strconv.Atoi(value)
	if err != nil {
		return 0, fmt.Errorf("%w: %s=%q: %w", ErrInvalidVolumeValue, SectorSizeContextKey, value, err)
	}
	if !slices.Contains(allowedSectorSizeValues, parsed) {
		return 0, fmt.Errorf("%w: %s=%q (must be one of %v)", ErrInvalidVolumeValue, SectorSizeContextKey, value, allowedSectorSizeValues)
	}

	return uint16(parsed), nil //nolint:gosec // value is constrained to {512,4096}
}

// ParseStableWrites returns the StorageClass stableWrites. An absent key
// returns StableWritesDefaultValue. A value that is not a bool is rejected.
func ParseStableWrites(volumeContext map[string]string) (bool, error) {
	value, ok := volumeContext[StableWritesContextKey]
	if !ok {
		return StableWritesDefaultValue, nil
	}

	stableWrites, err := strconv.ParseBool(value)
	if err != nil {
		return false, fmt.Errorf("%w: %s=%q: %w", ErrInvalidVolumeValue, StableWritesContextKey, value, err)
	}

	return stableWrites, nil
}

// EffectiveSubsystem returns Spec.Subsystem, coercing legacy empty CRs
// (created before the field existed) to SubsystemDefaultValue. Never
// returns an empty string.
func EffectiveSubsystem(volumeCR *meshstorv1.MeshStorVolume) string {
	if volumeCR == nil || volumeCR.Spec.Subsystem == "" {
		return SubsystemDefaultValue
	}

	return volumeCR.Spec.Subsystem
}

// EffectiveBitmap returns Spec.Bitmap, coercing legacy empty CRs to
// BitmapDefaultValue. Never returns an empty string.
func EffectiveBitmap(volumeCR *meshstorv1.MeshStorVolume) string {
	if volumeCR == nil || volumeCR.Spec.Bitmap == "" {
		return BitmapDefaultValue
	}

	return volumeCR.Spec.Bitmap
}

// GetStartIndexFromStartingToken returns the start index for pagination.
func GetStartIndexFromStartingToken(volumeList []meshstorv1.MeshStorVolume, startingToken string) (int, error) {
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

// GetNodeLabelFromName generates a deterministic label key from a node name.
func GetNodeLabelFromName(name string) (string, error) {
	hash := fnv.New64a()
	_, err := hash.Write([]byte(name))
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrGetNodeLabelFromName, err)
	}

	return fmt.Sprintf("%s%x", NodeLabelPrefix, hash.Sum64()), nil
}

// IsPodManaged checks if the pod is part of statefulset, daemonset, deployment, etc.
func IsPodManaged(pod *corev1.Pod) bool {
	for _, owner := range pod.OwnerReferences {
		if owner.Kind == "StatefulSet" || owner.Kind == "DaemonSet" || owner.Kind == "ReplicaSet" {
			return true
		}
	}

	return false
}

// GetGracePeriodSeconds returns the termination grace period for a pod.
func GetGracePeriodSeconds(pod *corev1.Pod) int64 {
	if pod.Spec.TerminationGracePeriodSeconds != nil {
		return *pod.Spec.TerminationGracePeriodSeconds
	}

	return DefaultGracePeriodSeconds
}

// GetPodUIDFromTargetPath extracts the pod UID from a target path.
func GetPodUIDFromTargetPath(targetPath string) (string, error) {
	elements := strings.Split(targetPath, "/")
	for i, element := range elements {
		if element == "pods" {
			if i+1 < len(elements) && elements[i+1] != "" {
				return elements[i+1], nil
			}
		}
	}

	return targetPath, fmt.Errorf("%w: %s", ErrFailedToExtractPodUUID, targetPath)
}

// RunningContainers returns the names of all running containers in a pod.
func RunningContainers(pod *corev1.Pod) []string {
	runningContainerNames := make([]string, 0)

	allContainerStatuses := make([]corev1.ContainerStatus, 0,
		len(pod.Status.InitContainerStatuses)+len(pod.Status.ContainerStatuses)+len(pod.Status.EphemeralContainerStatuses))
	allContainerStatuses = append(allContainerStatuses, pod.Status.InitContainerStatuses...)
	allContainerStatuses = append(allContainerStatuses, pod.Status.ContainerStatuses...)
	allContainerStatuses = append(allContainerStatuses, pod.Status.EphemeralContainerStatuses...)

	for _, containerStatus := range allContainerStatuses {
		if containerStatus.State.Running != nil {
			runningContainerNames = append(runningContainerNames, containerStatus.Name)
		}
	}

	return runningContainerNames
}

// calculateNVMEoFNamespaceIDs computes unique NVMEoF namespace IDs for a volume.
// Allocates 2x stripeWidth IDs so that replacement partitions created during
// expansion can coexist with old partitions on the same node.
// Each ID is in range [1, 8192] and does not collide with any ID from existing volumes.
func calculateNVMEoFNamespaceIDs(existingVolumes []meshstorv1.MeshStorVolume, volumeID string, stripeWidth int) ([]uint32, error) {
	usedNSIDs := make(map[uint32]bool)
	for _, volumeCR := range existingVolumes {
		for _, nsid := range volumeCR.Spec.NVMEoFNamespaceIDs {
			usedNSIDs[nsid] = true
		}
	}

	nsidsPerNode := stripeWidth * 2 //nolint:mnd // yes, magic number
	result := make([]uint32, 0, nsidsPerNode)
	for i := range nsidsPerNode {
		nsid, err := hashNVMEoFNamespaceID(usedNSIDs, volumeID+strconv.Itoa(i))
		if err != nil {
			return nil, err
		}
		usedNSIDs[nsid] = true
		result = append(result, nsid)
	}

	return result, nil
}

// hashNVMEoFNamespaceID hashes the input string to produce a unique namespace ID in [1, 8192].
func hashNVMEoFNamespaceID(usedNSIDs map[uint32]bool, input string) (uint32, error) {
	const maxNSID = 8192

	candidate := input
	for range maxNSID {
		hasher := fnv.New32a()
		_, err := hasher.Write([]byte(candidate))
		if err != nil {
			return 0, fmt.Errorf("%w: %w", ErrHashVolumeID, err)
		}
		namespaceID := (hasher.Sum32() & 0x1FFF) + 1 //nolint:gosec,mnd // it is safe, result should be from 1 to 8192

		if !usedNSIDs[namespaceID] {
			return namespaceID, nil
		}
		candidate += "1"
	}

	return 0, fmt.Errorf("%w: all %d namespace IDs are in use", ErrHashVolumeID, maxNSID)
}

// GetPartitionsFromVolumeCR extracts local partition UUIDs and remote partitions from volume CR partitions.
// With StripeWidth > 1, a single node can have multiple local partitions for the same volume.
// Each partition carries its own NVMEoFNamespaceID assigned at partition request time.
func GetPartitionsFromVolumeCR(partitions []meshstorv1.MeshStorVolumePartition, nodeID string) ([]string, []RemotePartition) {
	var localPartitionUUIDs []string
	var remotePartitions []RemotePartition
	for _, partition := range partitions {
		if partition.NodeID == nodeID {
			localPartitionUUIDs = append(localPartitionUUIDs, partition.PartitionUUID)
		} else if slices.Contains(MountablePartitionStates, partition.State) {
			remotePartitions = append(remotePartitions, RemotePartition{
				RemoteNodeID:      partition.NodeID,
				PartitionUUID:     partition.PartitionUUID,
				NVMEoFNamespaceID: partition.NVMEoFNamespaceID,
			})
		}
	}

	return localPartitionUUIDs, remotePartitions
}

// LocalPartitionState returns the state a newly recorded local partition enters
// the volume CR with. The media marker is the truth for "zeroed": a partition
// still marked CREATING is recorded as StateCreating, with its UUID, so the
// delete path can find it while nothing exports or mounts it. Any other type,
// including an unreadable one, is ready and enters as StateCreated.
func LocalPartitionState(partition blkid.DeviceInfo) string {
	if partition.IsCreating() {
		return StateCreating
	}

	return StateCreated
}

// GetMemberMissingTimeout returns the duration after which a Missing
// partition triggers a replacement request on a new node,
// reading the value in seconds from the volume CR spec.
func GetMemberMissingTimeout(volumeCR *meshstorv1.MeshStorVolume) time.Duration {
	timeoutSeconds := volumeCR.Spec.MemberMissingTimeout
	if timeoutSeconds < MemberMissingTimeoutMinimumValue {
		timeoutSeconds = MemberMissingTimeoutDefaultValue
	}

	return time.Duration(timeoutSeconds) * time.Second
}

// GetMemberRequestedTimeout returns how long a Requested partition entry
// counts toward its node's copy before the owner may ask another node,
// reading the value in seconds from the volume CR spec. Legacy CRs
// without the field get the default.
func GetMemberRequestedTimeout(volumeCR *meshstorv1.MeshStorVolume) time.Duration {
	timeoutSeconds := volumeCR.Spec.MemberRequestedTimeout
	if timeoutSeconds < MemberRequestedTimeoutMinimumValue {
		timeoutSeconds = MemberRequestedTimeoutDefaultValue
	}

	return time.Duration(timeoutSeconds) * time.Second
}

// GetOwnerNotReadyTimeout returns how long the volume's owner node must stay
// not Ready before another node may take the volume over, reading the value
// in seconds from the volume CR spec. Legacy CRs without the field get the
// default.
func GetOwnerNotReadyTimeout(volumeCR *meshstorv1.MeshStorVolume) time.Duration {
	timeoutSeconds := volumeCR.Spec.OwnerNotReadyTimeout
	if timeoutSeconds < OwnerNotReadyTimeoutMinimumValue {
		timeoutSeconds = OwnerNotReadyTimeoutDefaultValue
	}

	return time.Duration(timeoutSeconds) * time.Second
}
