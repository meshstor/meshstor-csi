// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package v1 //nolint:revive // it is expected to have that much struct declarations in the file

import (
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// NOTE: json tags are required. Any new fields you add must have json tags for the fields to be serialized.

// MeshStorVolumeSpec defines the desired state of MeshStorVolume.
type MeshStorVolumeSpec struct {
	Capacity             resource.Quantity `json:"capacity"`
	ReplicaCount         int               `json:"replicaCount"`
	StripeWidth          int               `json:"stripeWidth"`
	MemberMissingTimeout int               `json:"memberMissingTimeout"`
	// MemberRequestedTimeout is the seconds a Requested partition entry
	// counts toward its node's copy before the owner may ask another node.
	// Optional so CRs created before the field existed stay valid; read via
	// k8s.GetMemberRequestedTimeout, which maps an unset value to the default.
	MemberRequestedTimeout int `json:"memberRequestedTimeout,omitempty"`
	// OwnerNotReadyTimeout is the seconds the owner node's Ready condition
	// must stay not True before another node may take the volume over.
	// Optional so CRs created before the field existed stay valid; read via
	// k8s.GetOwnerNotReadyTimeout, which maps an unset value to the default.
	OwnerNotReadyTimeout int `json:"ownerNotReadyTimeout,omitempty"`
	// Subsystem pins the kernel RAID subsystem ("auto", "md", or "ms").
	// Legacy CRs may be empty; read via k8s.EffectiveSubsystem which
	// coerces to "auto". Immutable after creation.
	Subsystem string `json:"subsystem,omitempty"`
	// Bitmap selects the mdadm write-intent bitmap mode ("internal" or
	// "lockless").
	Bitmap string `json:"bitmap,omitempty"`
	// SectorSize is the logical block size (bytes) every member of this
	// volume must report. Decided at create from StorageClass `sectorSize`
	// (default 4096) and immutable afterward: an MD array's logical_block_size
	// cannot change once data exists. Matches MeshStorNodeDevice.Spec.SectorSize
	// so member/volume comparisons need no conversion. 0 on legacy/manual CRs
	// means "unconstrained".
	SectorSize uint16 `json:"sectorSize,omitempty"`
	// StableWrites keeps the mirror's partitions identical if a program changes
	// data in memory at the exact moment that data is being saved to disk. It
	// makes direct I/O slower, and protects it only on kernel 7.0 or newer.
	//
	// Recommended for KubeVirt virtual machines, QuestDB and Qdrant.
	// Not needed, as far as we know, for the programs below (no issue was found
	// in their latest versions with default settings):
	// PostgreSQL, MySQL, MariaDB (InnoDB), MongoDB, SQL Server, CockroachDB, TiKV,
	// FoundationDB, Cassandra, ScyllaDB, CouchDB, Neo4j, Redis, Valkey, Memcached,
	// etcd, ZooKeeper, RocksDB, Elasticsearch, OpenSearch, ClickHouse,
	// InfluxDB Core, VictoriaMetrics, VictoriaLogs, Milvus, Pulsar, MinIO, Kafka,
	// RabbitMQ, NATS JetStream, SQLite, Aerospike, Prometheus, Loki, Tempo,
	// Weaviate, SeaweedFS.
	StableWrites       bool         `json:"stableWrites,omitempty"`
	FormattedAt        *metav1.Time `json:"formattedAt,omitempty"`
	NVMEoFNamespaceIDs []uint32     `json:"nvmeofNamespaceIDs"` //nolint:tagliatelle // CRD renders as int32 (OpenAPI limit, values in [1,8192])
}

// MeshStorVolumeStatus defines the observed state of MeshStorVolume.
type MeshStorVolumeStatus struct {
	Phase          string `json:"phase,omitempty"`
	NodeName       string `json:"nodeName,omitempty"`
	MDState        string `json:"mdState,omitempty"`
	Ready          string `json:"ready,omitempty"`
	Degraded       int64  `json:"degraded,omitempty"`
	TotalDevices   int64  `json:"totalDevices,omitempty"`
	ActiveDevices  int64  `json:"activeDevices,omitempty"`
	FailedDevices  int64  `json:"failedDevices,omitempty"`
	DownDevices    int64  `json:"downDevices,omitempty"`
	SyncPercentage string `json:"syncPercentage,omitempty"`
	// +listType=map
	// +listMapKey=nodeID
	// +listMapKey=nvmeofNamespaceID
	Partitions []MeshStorVolumePartition `json:"partitions,omitempty"`
	// QuarantinedPartitions holds entries moved out of Partitions in state SplitBrain: never added, counted or
	// exported, and erased only by DeleteVolume or meshstor-cleanup. Merge patches replace it whole: atomic.
	// +listType=atomic
	QuarantinedPartitions []MeshStorVolumePartition `json:"quarantinedPartitions,omitempty"`
}

// MeshStorVolumePartition defines the status of a particular partition of the volume.
type MeshStorVolumePartition struct {
	NodeID            string            `json:"nodeID"`                  //nolint:tagliatelle // Kubernetes core API consistently preserves "ID" as uppercase at the end of field names
	PartitionUUID     string            `json:"partitionUUID,omitempty"` //nolint:tagliatelle // Kubernetes core API consistently preserves "UUID" as uppercase at the end of field names
	NVMEoFNamespaceID uint32            `json:"nvmeofNamespaceID"`       //nolint:tagliatelle // CRD renders as int32 (OpenAPI limit, values in [1,8192])
	State             string            `json:"state,omitempty"`
	Size              resource.Quantity `json:"size,omitempty"`
	Slot              *int              `json:"slot,omitempty"`
	Column            *int              `json:"column,omitempty"`
	Generation        *int64            `json:"generation,omitempty"`
	UpdatedAt         *metav1.Time      `json:"updatedAt,omitempty"`
}

// +kubebuilder:resource:scope=Cluster,shortName=msvol
// +kubebuilder:printcolumn:name="Capacity",type=string,JSONPath=".spec.capacity"
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=".status.phase"
// +kubebuilder:printcolumn:name="MDState",type=string,JSONPath=".status.mdState"
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=".status.ready"
// +kubebuilder:printcolumn:name="Degraded",type=integer,JSONPath=".status.degraded"
// +kubebuilder:printcolumn:name="Sync",type=string,JSONPath=".status.syncPercentage"
// +kubebuilder:printcolumn:name="Node",type=string,JSONPath=".status.nodeName"
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=".metadata.creationTimestamp"
// +kubebuilder:printcolumn:name="Total",type=integer,JSONPath=".status.totalDevices",priority=1
// +kubebuilder:printcolumn:name="Active",type=integer,JSONPath=".status.activeDevices",priority=1
// +kubebuilder:printcolumn:name="Failed",type=integer,JSONPath=".status.failedDevices",priority=1
// +kubebuilder:printcolumn:name="Missing",type=integer,JSONPath=".status.downDevices",priority=1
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
