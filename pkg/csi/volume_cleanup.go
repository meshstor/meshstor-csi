package csi

import (
	"context"
	"path/filepath"
	"slices"

	"sigs.k8s.io/controller-runtime/pkg/client"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"k8s.io/klog"

	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/pkg/goparted"
)

//nolint:revive // it is just long, not complex
func cleanupLocalVolumeCR(
	ctx context.Context,
	k8sClient client.Client,
	volumeID string,
	nodeID string,
	volumeCR *meshstorv1.MeshStorVolume,
) (bool, error) {
	partition, err := removeLocalPartition(volumeID, nodeID, volumeCR)
	if err != nil {
		return false, err
	}

	if volumeCR == nil {
		return true, nil
	}

	volumeCR.Status.Partitions = slices.DeleteFunc(volumeCR.Status.Partitions, func(partitionCR meshstorv1.MeshStorVolumePartitionStatus) bool {
		return partitionCR.State == partitionStateFailed
	})

	if partition != nil {
		volumeCR.Status.Partitions = slices.DeleteFunc(volumeCR.Status.Partitions, func(partitionCR meshstorv1.MeshStorVolumePartitionStatus) bool {
			return partitionCR.PartitionUUID == partition.PartitionUUID
		})
	} else {
		// partition is already deleted or never existed, remove it from the list
		volumeCR.Status.Partitions = slices.DeleteFunc(volumeCR.Status.Partitions, func(partitionCR meshstorv1.MeshStorVolumePartitionStatus) bool {
			return partitionCR.NodeID == nodeID
		})
	}

	if len(volumeCR.Status.Partitions) == 0 {
		err = deleteVolumeCR(ctx, k8sClient, volumeID)
		if err != nil {
			return false, err
		}
		klog.Infof("Volume %s: CR deleted successfully", volumeID)

		return true, nil
	}

	klog.Infof("Volume %s: remote partitions to be deleted: %+v", volumeID, volumeCR.Status.Partitions)
	err = updateVolumeCRWithPartitionStatusDelete(ctx, k8sClient, volumeCR)
	if err != nil {
		return false, err
	}

	err = updateVolumeCRWithCalculatedLabels(ctx, k8sClient, volumeCR)
	if err != nil {
		return false, err
	}

	return false, nil
}

//nolint:revive,cyclop // it is just long, not complex
func removeLocalPartition(volumeID string, nodeID string, volumeCR *meshstorv1.MeshStorVolume) (*blkid.DeviceInfo, error) {
	var localCRPartitionUUID string
	if nodeID != "" && volumeCR != nil {
		localCRPartitionUUID, _ = getPartitionsFromVolumeCR(volumeCR.Status.Partitions, nodeID)
		if localCRPartitionUUID == "" {
			klog.Infof("Volume %q: no local partition found for node %q", volumeID, nodeID)
			return nil, nil //nolint:nilnil // it is ok if nothing to remove
		}
	}

	partition, err := findPartitionByVolumeID(volumeID)
	if err != nil {
		return nil, err
	}
	if partition == nil {
		if localCRPartitionUUID != "" {
			klog.Warningf("Volume %s: no local partition found while CR has partition %s", volumeID, localCRPartitionUUID)
		} else {
			klog.Infof("Volume %s: no local partition found", volumeID)
		}

		return nil, nil //nolint:nilnil // it is ok if nothing to remove
	}

	if localCRPartitionUUID != "" && localCRPartitionUUID != partition.PartitionUUID {
		klog.Warningf("Volume %s: local partition %s does not match CR partition %s", volumeID, partition.PartitionUUID, localCRPartitionUUID)

		return nil, nil //nolint:nilnil // it is ok if nothing to remove
	}

	klog.Infof("Volume %s: found local partition %s", volumeID, partition.PartitionUUID)
	devicePath := filepath.Join("/dev", partition.ParentName)
	err = goparted.RemovePartition(devicePath, partition.PartitionUUID)
	if err != nil {
		return nil, err
	}
	klog.Infof("Volume %s: local partition %s deleted", volumeID, partition.PartitionUUID)

	return partition, nil
}
