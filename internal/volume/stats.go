// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume

import (
	"context"
	"fmt"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/prometheus/procfs"
	"golang.org/x/sys/unix"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/mdraid"
	"github.com/meshstor/meshstor-csi/pkg/csilog"
)

func GetVolumeUsage(path string) ([]*csi.VolumeUsage, error) {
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

func GetVolumeConditionFromVolumeCR(ctx context.Context, volumeCR *meshstorv1.MeshStorVolume) *csi.VolumeCondition {
	volCtx := csilog.ContextEnrichPVC(ctx, volumeCR.Name)
	mdStat := procfs.MDStat{
		ActivityState: volumeCR.Status.MDState,
		DisksActive:   volumeCR.Status.ActiveDevices,
		DisksTotal:    volumeCR.Status.TotalDevices,
		DisksFailed:   volumeCR.Status.FailedDevices,
		DisksDown:     volumeCR.Status.DownDevices,
	}

	return GetVolumeConditionFromMDStat(volCtx, &mdStat, volumeCR.Spec.NumberOfCopies, volumeCR.Spec.DrivesPerCopy, nil)
}

func GetVolumeConditionFromMDStat(ctx context.Context, stat *procfs.MDStat, numberOfCopies int, drivesPerCopy int, mdMembers map[string]string) *csi.VolumeCondition {
	expectedMembers := int64(numberOfCopies * drivesPerCopy)
	if stat == nil {
		return &csi.VolumeCondition{
			Abnormal: true,
			Message:  "Volume is not found in mdstat",
		}
	}

	activityState := stat.ActivityState
	if stat.DisksTotal < expectedMembers {
		csilog.LogErrorS(ctx, nil, "MD device is not correctly created", "expectedMembers", expectedMembers, "DisksTotal", stat.DisksTotal)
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
	for memberName, memberState := range mdMembers {
		if mdraid.IsMemberFaulty(memberState) {
			abnormal = true
			message += fmt.Sprintf(", Device: %s is %s", memberName, memberState) //nolint:perfsprint // it is not a performance critical code
		}
	}
	csilog.LogInfoS(ctx, "volume condition", "condition", message, "abnormal", abnormal)

	return &csi.VolumeCondition{
		Abnormal: abnormal,
		Message:  message,
	}
}
