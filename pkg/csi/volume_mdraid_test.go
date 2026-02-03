package csi //nolint:testpackage // it tests internal functions

import (
	"errors"
	"fmt"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

func TestGetVolumeCustomResourceByPartitionUUID(t *testing.T) {
	t.Parallel()

	volumeResource := meshstorv1.MeshStorVolume{
		ObjectMeta: metav1.ObjectMeta{
			Name: "volume-one",
		},
		Spec: meshstorv1.MeshStorVolumeSpec{
			NVMEoFNamespaceID: 7,
		},
		Status: meshstorv1.MeshStorVolumeStatus{
			NodeName: "local-node",
			Partitions: []meshstorv1.MeshStorVolumePartitionStatus{
				{
					NodeID:        "remote-node",
					PartitionUUID: "partition-uuid",
					State:         partitionStateSynced,
				},
			},
		},
	}

	qualifiedName := fmt.Sprintf("%s:%s:%s:%s", blkid.NVMEoFSubsystemPrefix, nvmeTransportTCP, "remote-node", "local-node")
	devicePartition := blkid.DeviceInfo{
		PartitionUUID:       "partition-uuid",
		NVMEoFNamespaceID:   7,
		NVMEoFQualifiedName: qualifiedName,
	}

	volumeResourceResult, err := getVolumeCRByPartitionUUID(devicePartition, "local-node", []meshstorv1.MeshStorVolume{volumeResource})
	if err != nil {
		t.Fatalf("getVolumeCRByPartitionUUID returned error: %v", err)
	}
	if volumeResourceResult == nil {
		t.Fatal("getVolumeCRByPartitionUUID returned nil volume resource")
	}
	if volumeResourceResult.GetName() != volumeResource.GetName() {
		t.Fatalf("volume name=%q, want %q", volumeResourceResult.GetName(), volumeResource.GetName())
	}
	if volumeResourceResult.Status.NodeName != volumeResource.Status.NodeName {
		t.Fatalf("node name=%q, want %q", volumeResourceResult.Status.NodeName, volumeResource.Status.NodeName)
	}

	nonMatchingQualifiedName := fmt.Sprintf("%s:%s:%s:%s", blkid.NVMEoFSubsystemPrefix, nvmeTransportTCP, "other-node", "local-node")
	nonMatchingPartition := blkid.DeviceInfo{
		PartitionUUID:       "partition-uuid",
		NVMEoFNamespaceID:   7,
		NVMEoFQualifiedName: nonMatchingQualifiedName,
	}

	volumeResourceResult, err = getVolumeCRByPartitionUUID(nonMatchingPartition, "local-node", []meshstorv1.MeshStorVolume{volumeResource})
	if err == nil {
		t.Fatal("getVolumeCRByPartitionUUID expected error, got nil")
	}
	if !errors.Is(err, ErrVolumeCRNotFound) {
		t.Fatalf("getVolumeCRByPartitionUUID error=%v, want ErrVolumeCRNotFound", err)
	}
	if volumeResourceResult != nil {
		t.Fatal("getVolumeCRByPartitionUUID expected nil volume resource")
	}
}
