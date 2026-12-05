// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package v1 //nolint:revive // it is expected to have that much struct declarations in the file

import (
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// NOTE: json tags are required. Any new fields you add must have json tags for the fields to be serialized.

// MeshStorNodeDeviceSpec defines the desired state of MeshStorNodeDevice.
type MeshStorNodeDeviceSpec struct {
	Node       string            `json:"node,omitempty"`
	Device     string            `json:"device,omitempty"`
	UsedAlias  string            `json:"usedAlias,omitempty"`
	Model      string            `json:"model,omitempty"`
	Serial     string            `json:"serial,omitempty"`
	Size       resource.Quantity `json:"size,omitempty"`
	MultiQueue uint16            `json:"multiQueue,omitempty"`
	SectorSize uint16            `json:"sectorSize,omitempty"`
	// ZeroingMethod is how the kernel zeroes a new partition on this drive,
	// read from its sysfs Write Zeroes limits and, on a kernel that does not
	// report the unmap limit, from the NVMe namespace itself: Unmap (the
	// drive may deallocate instead of writing, several times faster than
	// writing but not instant), WriteZeroes (the drive zeroes it, at its
	// firmware's speed) or Overwrite (the node writes zeros at the drive's
	// write speed). Empty when the limits are unreadable.
	// +kubebuilder:validation:Enum=Unmap;WriteZeroes;Overwrite
	ZeroingMethod string `json:"zeroingMethod,omitempty"`
}

// MeshStorNodeDeviceStatus defines the observed state of MeshStorNodeDevice.
type MeshStorNodeDeviceStatus struct {
	// BiggestUsableFreeSpace is the largest aligned free region on the drive,
	// or -1 when its partition table did not read in time: free space unknown,
	// and the drive takes no new partition until it reads again.
	BiggestUsableFreeSpace resource.Quantity `json:"biggestUsableFreeSpace,omitempty"`
	LocalPartitions        uint16            `json:"localPartitions,omitempty"`
	RemotePartitions       uint16            `json:"remotePartitions,omitempty"`
	UnknownPartitions      uint16            `json:"unknownPartitions,omitempty"`
	// SplitBrainPartitions counts partitions a MeshStorVolume holds in
	// quarantinedPartitions: md never adds them, and only DeleteVolume or
	// meshstor-cleanup erases them. Not counted as local or remote.
	SplitBrainPartitions uint16 `json:"splitBrainPartitions,omitempty"`
	// Module is the loaded ms kernel module version, composed from
	// /sys/module/ms_mod/{version,srcversion} as "version (srcversion)".
	// Empty when the module is not loaded.
	Module    string       `json:"module,omitempty"`
	UpdatedAt *metav1.Time `json:"updatedAt,omitempty"`
}

// +kubebuilder:resource:scope=Cluster,shortName=msnd
// +kubebuilder:printcolumn:name="Model",type=string,JSONPath=".spec.model"
// +kubebuilder:printcolumn:name="Serial",type=string,JSONPath=".spec.serial"
// +kubebuilder:printcolumn:name="Local",type=number,JSONPath=".status.localPartitions"
// +kubebuilder:printcolumn:name="Remote",type=number,JSONPath=".status.remotePartitions"
// +kubebuilder:printcolumn:name="Unknown",type=number,JSONPath=".status.unknownPartitions"
// +kubebuilder:printcolumn:name="SplitBrain",type=number,JSONPath=".status.splitBrainPartitions"
// +kubebuilder:printcolumn:name="Usable",type=string,JSONPath=".status.biggestUsableFreeSpace"
// +kubebuilder:printcolumn:name="Size",type=string,JSONPath=".spec.size"
// +kubebuilder:printcolumn:name="Sector",type=number,JSONPath=".spec.sectorSize"
// +kubebuilder:printcolumn:name="Zeroing",type=string,JSONPath=".spec.zeroingMethod"
// +kubebuilder:printcolumn:name="Module",type=string,JSONPath=".status.module"
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=".status.updatedAt"
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status

// MeshStorNodeDevice is the Schema for the meshstornodedevices API.
type MeshStorNodeDevice struct {
	metav1.TypeMeta   `json:",inline"` //nolint:revive // controller-gen needs it
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   MeshStorNodeDeviceSpec   `json:"spec,omitempty"`
	Status MeshStorNodeDeviceStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// MeshStorNodeDeviceList contains a list of MeshStorNodeDevice.
type MeshStorNodeDeviceList struct {
	metav1.TypeMeta `json:",inline"` //nolint:revive // controller-gen needs it
	metav1.ListMeta `json:"metadata,omitempty"`

	Items []MeshStorNodeDevice `json:"items"`
}

func init() { //nolint:gochecknoinits // this init is simple enough
	SchemeBuilder.Register(&MeshStorNodeDevice{}, &MeshStorNodeDeviceList{})
}
