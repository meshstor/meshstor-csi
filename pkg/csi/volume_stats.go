// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package csi

import (
	"context"
	"fmt"
	"strings"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/prometheus/procfs"
	"golang.org/x/sys/unix"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

func getVolumeUsage(path string) ([]*csi.VolumeUsage, error) {
	var stat unix.Statfs_t
	err := unix.Statfs(path, &stat)
	if err != nil {
		return nil, err
	}

	// Available is blocks available to unprivileged users
	available := int64(stat.Bavail) * int64(stat.Bsize) //nolint:gosec,unconvert // ignoring overflow for now
	// Capacity is total block count
	capacity := int64(stat.Blocks) * int64(stat.Bsize) //nolint:gosec,unconvert // ignoring overflow for now
	// Used is total - free (not available, as free includes reserved blocks)
	used := capacity - (int64(stat.Bfree) * int64(stat.Bsize)) //nolint:gosec,unconvert // ignoring overflow for now

	inodesFree := int64(stat.Ffree) //nolint:gosec,unconvert // ignoring overflow for now
	inodes := int64(stat.Files)     //nolint:gosec,unconvert // ignoring overflow for now
	inodesUsed := inodes - inodesFree

	return []*csi.VolumeUsage{
		{
			Available: available,
			Total:     capacity,
			Used:      used,
			Unit:      csi.VolumeUsage_BYTES,
		},
		{
			Available: inodesFree,
			Total:     inodes,
			Used:      inodesUsed,
			Unit:      csi.VolumeUsage_INODES,
		},
	}, nil
}

func getMDStat(mdDeviceName string) (*procfs.MDStat, error) {
	fs, err := procfs.NewFS("/proc")
	if err != nil {
		return nil, err
	}

	mdStats, err := fs.MDStat()
	if err != nil {
		return nil, err
	}

	for _, stat := range mdStats {
		if stat.Name == mdDeviceName {
			return &stat, nil
		}
	}

	return nil, nil //nolint:nilnil // we return nil if the device is not found
}

func getVolumeConditionFromVolumeCR(ctx context.Context, volumeCR *meshstorv1.MeshStorVolume) *csi.VolumeCondition {
	mdStat := procfs.MDStat{
		ActivityState: volumeCR.Status.MDState,
		DisksActive:   volumeCR.Status.ActiveDevices,
		DisksTotal:    volumeCR.Status.TotalDevices,
		DisksFailed:   volumeCR.Status.FailedDevices,
		DisksDown:     volumeCR.Status.DownDevices,
	}

	return getVolumeConditionFromMDStat(ctx, &mdStat, volumeCR.Spec.NumberOfCopies, volumeCR.Spec.DrivesPerCopy)
}

func getVolumeConditionFromMDStat(ctx context.Context, stat *procfs.MDStat, numberOfCopies int, drivesPerCopy int) *csi.VolumeCondition {
	if stat == nil {
		return &csi.VolumeCondition{
			Abnormal: true,
			Message:  "Volume is not found in mdstat",
		}
	}

	activityState := stat.ActivityState
	if int64(numberOfCopies*drivesPerCopy) > stat.DisksTotal {
		activityState = "unfulfilled"
	}

	abnormal := false
	message := fmt.Sprintf("State: %s, Partitions: %d/%d", activityState, stat.DisksActive, stat.DisksTotal)
	if activityState != "active" && activityState != "clean" {
		abnormal = true
	}
	if stat.DisksFailed > 0 || stat.DisksDown > 0 {
		abnormal = true
		message += fmt.Sprintf(", Failed: %d, Down: %d", stat.DisksFailed, stat.DisksDown)
	}
	logInfoS(ctx, "volume condition", "condition", message)

	return &csi.VolumeCondition{
		Abnormal: abnormal,
		Message:  message,
	}
}

func isPartitionKnown(localPartition blkid.DeviceInfo, volumeCRs []meshstorv1.MeshStorVolume) bool {
	for _, volumeCR := range volumeCRs {
		for _, crPartition := range volumeCR.Status.Partitions {
			if crPartition.PartitionUUID == localPartition.PartitionUUID {
				return true
			}
		}
	}

	return false
}

func countCSIPartitions(ctx context.Context, devices []blkid.DeviceInfo, deviceName string, volumeCRs []meshstorv1.MeshStorVolume) (uint16, uint16) {
	knownCount := uint16(0)
	unknownCount := uint16(0)
	for _, localPartition := range devices {
		if localPartition.ParentName != deviceName {
			continue
		}
		if localPartition.DeviceType != blkid.TypePartition {
			continue
		}
		if !strings.HasPrefix(localPartition.PartitionUUID, partitionPrefix) {
			continue
		}
		if isPartitionKnown(localPartition, volumeCRs) {
			knownCount++
			continue
		}
		logInfoS(ctx, "found partition without corresponding MeshStorVolume CR", "deviceName", localPartition.Name, "partitionUUID", localPartition.PartitionUUID)
		unknownCount++
	}

	return knownCount, unknownCount
}
