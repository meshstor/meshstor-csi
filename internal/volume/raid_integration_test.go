// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume_test

import (
	"errors"
	"fmt"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/network"
	"github.com/meshstor/meshstor-csi/internal/volume"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

func TestGetVolumeCustomResourceByPartitionUUID(t *testing.T) {
	t.Parallel()

	volumeResource := meshstorv1.MeshStorVolume{
		ObjectMeta: metav1.ObjectMeta{
			Name: "volume-one",
		},
		Spec: meshstorv1.MeshStorVolumeSpec{
			NVMEoFNamespaceIDs: []uint32{7},
		},
		Status: meshstorv1.MeshStorVolumeStatus{
			NodeName: "local-node",
			Partitions: []meshstorv1.MeshStorVolumePartition{
				{
					NodeID:        "remote-node",
					PartitionUUID: "partition-uuid",
					State:         k8s.StateSynced,
				},
			},
		},
	}

	qualifiedName := fmt.Sprintf("%s:%s:%s:%s", blkid.NVMEoFSubsystemPrefix, network.TransportTCP, "remote-node", "local-node")
	devicePartition := blkid.DeviceInfo{
		PartitionUUID:       "partition-uuid",
		NVMEoFNamespaceID:   7,
		NVMEoFQualifiedName: qualifiedName,
	}

	volumeResourceResult, err := volume.FindVolumeCRByPartitionUUID(devicePartition, "local-node", []meshstorv1.MeshStorVolume{volumeResource})
	if err != nil {
		t.Fatalf("FindVolumeCRByPartitionUUID returned error: %v", err)
	}
	if volumeResourceResult == nil {
		t.Fatal("FindVolumeCRByPartitionUUID returned nil volume resource")
	}
	if volumeResourceResult.GetName() != volumeResource.GetName() {
		t.Fatalf("volume name=%q, want %q", volumeResourceResult.GetName(), volumeResource.GetName())
	}
	if volumeResourceResult.Status.NodeName != volumeResource.Status.NodeName {
		t.Fatalf("node name=%q, want %q", volumeResourceResult.Status.NodeName, volumeResource.Status.NodeName)
	}

	nonMatchingQualifiedName := fmt.Sprintf("%s:%s:%s:%s", blkid.NVMEoFSubsystemPrefix, network.TransportTCP, "other-node", "local-node")
	nonMatchingPartition := blkid.DeviceInfo{
		PartitionUUID:       "partition-uuid",
		NVMEoFNamespaceID:   7,
		NVMEoFQualifiedName: nonMatchingQualifiedName,
	}

	volumeResourceResult, err = volume.FindVolumeCRByPartitionUUID(nonMatchingPartition, "local-node", []meshstorv1.MeshStorVolume{volumeResource})
	if err == nil {
		t.Fatal("FindVolumeCRByPartitionUUID expected error, got nil")
	}
	if !errors.Is(err, volume.ErrVolumeCRNotFound) {
		t.Fatalf("FindVolumeCRByPartitionUUID error=%v, want ErrVolumeCRNotFound", err)
	}
	if volumeResourceResult != nil {
		t.Fatal("FindVolumeCRByPartitionUUID expected nil volume resource")
	}
}
