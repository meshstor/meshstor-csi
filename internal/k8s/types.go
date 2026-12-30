// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package k8s

import (
	"errors"
	"time"
)

// TickInterval is how often the reconciler's ReconcileNode is invoked,
// driven by the kubelet CSI Probe. It MUST match the
// livenessProbe.periodSeconds values in deploy/statefulset.yaml and
// deploy/daemonset.yaml. Changing one side without the other silently
// drifts driver-alive detection out of tune.
const TickInterval = 10 * time.Second

const (
	SelectedBlockDevicesLabelKey = "meshstor.io/selected-block-devices"
	NodeLabelPrefix              = "meshstor.io/node-"
	AddressTCPLabelKey           = "meshstor.io/nvme-over-tcp-address"
	AddressRDMALabelKey          = "meshstor.io/nvme-over-rdma-address"
	// RelocationReservePercentAnnotationKey names the node annotation that sets the node's own relocation reserve.
	RelocationReservePercentAnnotationKey = "meshstor.io/relocation-reserve-percent"
	// RebuildSpeedLimitAnnotationKey names the node annotation that sets the node's own rebuild speed limit.
	RebuildSpeedLimitAnnotationKey = "meshstor.io/rebuild-speed-limit"
)

const (
	PhaseNew       = "New"
	PhaseRequested = "Requested"
	PhaseSyncing   = "Syncing"
	PhaseSynced    = "Synced"
	PhaseExpanding = "Expanding"
	PhaseReplacing = "Replacing"
	PhaseDeleting  = "Deleting"

	StateRequested       = "Requested"       // partition doesn't exist yet, but is requested to be created
	StateCreating        = "Creating"        // partition exists and is being zeroed; not exportable, not mountable
	StateCreated         = "Created"         // partition exists and not mounted yet
	StateSyncing         = "Syncing"         // partition is mounted and syncing
	StateSynced          = "Synced"          // partition is mounted and synced
	StateIdleSpare       = "Spare"           // partition is an idle spare (slot=none), available for replacement
	StateFaulty          = "Faulty"          // md failed the partition in the md array that holds or last held it
	StateMissing         = "Missing"         // partition exsists, was mounted but is not mounted anymore
	StateWantReplacement = "WantReplacement" // partition still serves data but the reconciler marked it for eviction
	StateReplacing       = "Replacing"       // partition is being replaced
	StateDeleting        = "Deleting"        // partition is going to be deleted
	StateUnknown         = "Unknown"         // partition state is unknown
	StateSplitBrain      = "SplitBrain"      // partition may hold writes the running md array lacks; the move's state for a status.quarantinedPartitions record
)

const (
	// FieldManagerIntent owns partition fields driven by the control flow
	// (state transitions, partitionUUID assignment, sizeBytes after
	// partition creation/resize). Uses client.ForceOwnership. The
	// production manager name is scoped per-partition by
	// intentManagerForPartition so SSA list-map merging does not drop
	// sibling entries.
	FieldManagerIntent = "meshstor-csi-intent"

	// FieldManagerObserved owns partition state derived from kernel
	// observations (Syncing, Synced, Faulty, Missing, IdleSpare). Uses
	// client.ForceOwnership — observed is the authority for kernel-derived
	// states and seizes .state and .updatedAt from intent when a partition
	// transitions into them (for example Created → Syncing). The client-side
	// FilterObservedPartitions guard is the sole mechanism that keeps
	// observed out of intent-only state territory (Replacing, Deleting).
	FieldManagerObserved = "meshstor-csi-observed"

	// FieldManagerNonPartition owns non-partition status fields
	// (Phase, NodeName, MDState, capacity, etc.) written via MergeFrom.
	// Retained for parity with SSA managers; MergeFrom does not track
	// ownership but we pass the field owner for apiserver audit logs.
	FieldManagerNonPartition = "meshstor-csi"
)

const (
	ReplicaCountContextKey           = "replicaCount"
	ReplicaCountDefaultValue         = 2
	ReplicaCountMinimumValue         = 1
	StripeWidthContextKey            = "stripeWidth"
	StripeWidthDefaultValue          = 1
	StripeWidthMinimumValue          = 1
	StripeWidthMaximumValue          = 99
	MemberMissingTimeoutContextKey   = "memberMissingTimeout"
	MemberMissingTimeoutDefaultValue = 900 // seconds (15 minutes)
	MemberMissingTimeoutMinimumValue = 60  // seconds (1 minute)

	MemberRequestedTimeoutContextKey   = "memberRequestedTimeout"
	MemberRequestedTimeoutDefaultValue = 300 // seconds (5 minutes)
	MemberRequestedTimeoutMinimumValue = 120 // seconds (2 minutes), above NodeStage's 90 s wait

	OwnerNotReadyTimeoutContextKey   = "ownerNotReadyTimeout"
	OwnerNotReadyTimeoutDefaultValue = 360 // seconds (6 minutes), the attach-detach controller's force-detach wait
	OwnerNotReadyTimeoutMinimumValue = 60  // seconds (1 minute)

	SubsystemContextKey    = "subsystem"
	SubsystemDefaultValue  = "auto"
	BitmapContextKey       = "bitmap"
	BitmapDefaultValue     = "internal"
	SectorSizeContextKey   = "sectorSize"
	SectorSizeDefaultValue = 512 // bytes; logical_block_size when StorageClass omits sectorSize

	StableWritesContextKey   = "stableWrites"
	StableWritesDefaultValue = false // from kernel 7.0 on it copies every direct read and write in memory

	// ClaimNameContextKey and ClaimNamespaceContextKey name the claim a
	// CreateVolume provisions; csi-provisioner --extra-create-metadata adds
	// them to the parameters.
	ClaimNameContextKey      = "csi.storage.k8s.io/pvc/name"
	ClaimNamespaceContextKey = "csi.storage.k8s.io/pvc/namespace"
	// SelectedNodeAnnotationKey names the node the scheduler picked for the
	// pod of a WaitForFirstConsumer claim; it is set before provisioning.
	SelectedNodeAnnotationKey = "volume.kubernetes.io/selected-node"
)

//nolint:gochecknoglobals // it is constant...
var (
	MountedPartitionStates   = []string{StateSyncing, StateSynced, StateIdleSpare, StateFaulty, StateWantReplacement}
	MountablePartitionStates = []string{StateCreated, StateMissing, StateSyncing, StateSynced, StateIdleSpare, StateFaulty, StateWantReplacement, StateReplacing}
	ReplacedPartitionStates  = []string{StateWantReplacement, StateReplacing, StateDeleting}

	//nolint:gochecknoglobals // per-field allow-lists for string StorageClass params
	allowedSubsystemValues = []string{"auto", "md", "ms"}
	//nolint:gochecknoglobals // per-field allow-lists for string StorageClass params
	allowedBitmapValues = []string{"internal", "lockless"}
	//nolint:gochecknoglobals // per-field allow-list for the sectorSize StorageClass param
	allowedSectorSizeValues = []int{512, 4096}
)

// RemotePartition holds the minimal info for a remote partition extracted from
// a volume CR. This is intentionally transport-agnostic so the k8s package
// does not depend on internal/nvmeof.
type RemotePartition struct {
	RemoteNodeID      string
	PartitionUUID     string
	NVMEoFNamespaceID uint32
}

// Partition represents a volume partition on a node.
type Partition struct {
	NodeID        string `json:"nodeID"` //nolint:tagliatelle // Kubernetes core API consistently preserves "ID" as uppercase at the end of field names
	State         string `json:"state,omitempty"`
	PartitionUUID string `json:"partitionUUID,omitempty"` //nolint:tagliatelle // Kubernetes core API consistently preserves "UUID" as uppercase at the end of field names
	UpdatedAt     string `json:"updatedAt,omitempty"`
}

const (
	DefaultGracePeriodSeconds = int64(10)
	// maxGracePeriodSeconds is the most time the driver gives a pod to end. Its
	// volume serves nobody until then, and some operators ask for a week.
	maxGracePeriodSeconds = int64(30)
	// maxLabelValueLength is the Kubernetes label value length limit.
	maxLabelValueLength = 63
)

var (
	ErrPodNotFoundOnNode      = errors.New("pod not found")
	ErrFailedToExtractPodUUID = errors.New("failed to extract pod UUID from target path")

	ErrInvalidVolumeCapacityBytes = errors.New("invalid volume capacity bytes")
	ErrInvalidVolumeValue         = errors.New("invalid volume value")
	ErrInvalidFieldName           = errors.New("invalid field name")

	ErrGetNodeLabelFromName = errors.New("failed to get node label from name")
	ErrHashVolumeID         = errors.New("failed to hash volume ID")

	ErrQuarantineEntryNotFound = errors.New("no partition entry to quarantine")
	ErrQuarantineLastEntry     = errors.New("refusing to quarantine the volume's last partition entry")
	ErrPartitionQuarantined    = errors.New("partition is quarantined")
)
