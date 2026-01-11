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

package v1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// NOTE: json tags are required. Any new fields you add must have json tags for the fields to be serialized.

// MeshStorNodeDeviceSpec defines the desired state of MeshStorNodeDevice.
type MeshStorNodeDeviceSpec struct {
	Node   string `json:"node,omitempty"`
	Device string `json:"device,omitempty"`
}

// MeshStorNodeDeviceStatus defines the observed state of MeshStorNodeDevice.
type MeshStorNodeDeviceStatus struct {
	LastUpdatedAt *metav1.Time `json:"lastUpdatedAt,omitempty"`
}

// +kubebuilder:resource:scope=Cluster,shortName=msnd
// +kubebuilder:printcolumn:name="lastUpdatedAt",type=date,JSONPath=".status.lastUpdatedAt"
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
