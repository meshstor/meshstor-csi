// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package v1 //nolint:revive // it is expected to have that much struct declarations in the file

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// NOTE: json tags are required. Any new fields you add must have json tags for the fields to be serialized.

// MeshStorVolumeSpec defines the desired state of MeshStorVolume.
type MeshStorVolumeSpec struct {
	CapacityBytes        int64        `json:"capacityBytes"`
	NumberOfCopies       int          `json:"numberOfCopies"`
	DrivesPerCopy        int          `json:"drivesPerCopy"`
	MemberMissingTimeout int          `json:"memberMissingTimeout"`
	FormattedAt          *metav1.Time `json:"formattedAt,omitempty"`
	NVMEoFNamespaceIDs   []uint32     `json:"nvmeofNamespaceIDs"` //nolint:tagliatelle // NVME tools consistently uses "nsid" as field name; CRD renders as int32 (OpenAPI limitation, values stay in [1, 8192])
}

// MeshStorVolumeStatus defines the observed state of MeshStorVolume.
type MeshStorVolumeStatus struct {
	Phase          string                    `json:"phase,omitempty"`
	NodeName       string                    `json:"nodeName,omitempty"`
	MDState        string                    `json:"mdState,omitempty"`
	TotalDevices   int64                     `json:"totalDevices,omitempty"`
	ActiveDevices  int64                     `json:"activeDevices,omitempty"`
	FailedDevices  int64                     `json:"failedDevices,omitempty"`
	DownDevices    int64                     `json:"downDevices,omitempty"`
	SyncPercentage string                    `json:"syncPercentage,omitempty"`
	Partitions     []MeshStorVolumePartition `json:"partitions,omitempty"`
}

// MeshStorVolumePartition defines the status of a particular partition of the volume.
type MeshStorVolumePartition struct {
	NodeID            string       `json:"nodeID"`                      //nolint:tagliatelle // Kubernetes core API consistently preserves "ID" as uppercase at the end of field names
	PartitionUUID     string       `json:"partitionUUID,omitempty"`     //nolint:tagliatelle // Kubernetes core API consistently preserves "UUID" as uppercase at the end of field names
	NVMEoFNamespaceID uint32       `json:"nvmeofNamespaceID,omitempty"` //nolint:tagliatelle // NVME tools consistently uses "nsid" as field name; CRD renders as int32 (OpenAPI limitation, values stay in [1, 8192])
	State             string       `json:"state,omitempty"`
	UpdatedAt         *metav1.Time `json:"updatedAt,omitempty"`
}

// +kubebuilder:resource:scope=Cluster,shortName=msvol
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=".status.phase"
// +kubebuilder:printcolumn:name="MDState",type=string,JSONPath=".status.mdState"
// +kubebuilder:printcolumn:name="TotalDevices",type=integer,JSONPath=".status.totalDevices"
// +kubebuilder:printcolumn:name="ActiveDevices",type=integer,JSONPath=".status.activeDevices"
// +kubebuilder:printcolumn:name="FailedDevices",type=integer,JSONPath=".status.failedDevices"
// +kubebuilder:printcolumn:name="DownDevices",type=integer,JSONPath=".status.downDevices"
// +kubebuilder:printcolumn:name="Sync",type=string,JSONPath=".status.syncPercentage"
// +kubebuilder:printcolumn:name="Partitions",type=string,JSONPath=".status.partitions[*].nodeID"
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=".metadata.creationTimestamp"
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status

// MeshStorVolume is the Schema for the meshstorvolumes API.
type MeshStorVolume struct {
	metav1.TypeMeta   `json:",inline"` //nolint:revive // controller-gen needs it
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   MeshStorVolumeSpec   `json:"spec,omitempty"`
	Status MeshStorVolumeStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// MeshStorVolumeList contains a list of MeshStorVolume.
type MeshStorVolumeList struct {
	metav1.TypeMeta `json:",inline"` //nolint:revive // controller-gen needs it
	metav1.ListMeta `json:"metadata,omitempty"`

	Items []MeshStorVolume `json:"items"`
}

func init() { //nolint:gochecknoinits // this init is simple enough
	SchemeBuilder.Register(&MeshStorVolume{}, &MeshStorVolumeList{})
}
