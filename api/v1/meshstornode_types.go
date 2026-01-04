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

// MeshStorNodeSpec defines the desired state of MeshStorNode.
type MeshStorNodeSpec struct{}

// MeshStorNodeStatus defines the observed state of MeshStorNode.
type MeshStorNodeStatus struct {
	LastUpdatedAt *metav1.Time `json:"lastUpdatedAt,omitempty"`
}

// +kubebuilder:resource:scope=Cluster,shortName=msnode
// +kubebuilder:printcolumn:name="lastUpdatedAt",type=date,JSONPath=".status.lastUpdatedAt"
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status

// MeshStorNode is the Schema for the meshstornodes API.
type MeshStorNode struct {
	metav1.TypeMeta   `json:",inline"` //nolint:revive // controller-gen needs it
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   MeshStorNodeSpec   `json:"spec,omitempty"`
	Status MeshStorNodeStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// MeshStorNodeList contains a list of MeshStorNode.
type MeshStorNodeList struct {
	metav1.TypeMeta `json:",inline"` //nolint:revive // controller-gen needs it
	metav1.ListMeta `json:"metadata,omitempty"`

	Items []MeshStorNode `json:"items"`
}

func init() { //nolint:gochecknoinits // this init is simple enough
	SchemeBuilder.Register(&MeshStorNode{}, &MeshStorNodeList{})
}
