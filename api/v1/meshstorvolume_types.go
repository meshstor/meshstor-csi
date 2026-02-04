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

package v1 //nolint:revive // it is expected to have that much struct declarations in the file

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// NOTE: json tags are required. Any new fields you add must have json tags for the fields to be serialized.

// MeshStorVolumeSpec defines the desired state of MeshStorVolume.
type MeshStorVolumeSpec struct {
	CapacityBytes     int64        `json:"capacityBytes"`
	NumberOfCopies    int          `json:"numberOfCopies"`
	DrivesPerCopy     int          `json:"drivesPerCopy"`
	FormattedAt       *metav1.Time `json:"formattedAt,omitempty"`
	NVMEoFNamespaceID uint16       `json:"nvmeofNamespaceID"` //nolint:tagliatelle // NVME tools consistently uses "nsid" as field name
}

// MeshStorVolumeStatus defines the observed state of MeshStorVolume.
type MeshStorVolumeStatus struct {
	Phase          string                          `json:"phase,omitempty"`
	NodeName       string                          `json:"nodeName,omitempty"`
	MDState        string                          `json:"mdState,omitempty"`
	TotalDevices   int64                           `json:"totalDevices,omitempty"`
	ActiveDevices  int64                           `json:"activeDevices,omitempty"`
	FailedDevices  int64                           `json:"failedDevices,omitempty"`
	DownDevices    int64                           `json:"downDevices,omitempty"`
	SyncPercentage string                          `json:"syncPercentage,omitempty"`
	Partitions     []MeshStorVolumePartitionStatus `json:"partitions,omitempty"`
}

// MeshStorVolumePartitionStatus defines the status of a particular partition of the volume.
type MeshStorVolumePartitionStatus struct {
	NodeID        string       `json:"nodeID"`                  //nolint:tagliatelle // Kubernetes core API consistently preserves "ID" as uppercase at the end of field names
	PartitionUUID string       `json:"partitionUUID,omitempty"` //nolint:tagliatelle // Kubernetes core API consistently preserves "UUID" as uppercase at the end of field names
	State         string       `json:"state,omitempty"`
	UpdatedAt     *metav1.Time `json:"updatedAt,omitempty"`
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
