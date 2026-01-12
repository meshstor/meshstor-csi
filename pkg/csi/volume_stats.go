package csi

import (
	"fmt"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/prometheus/procfs"
	"golang.org/x/sys/unix"
	"k8s.io/klog"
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

//nolint:revive,cyclop // it is just long, not complex
func getVolumeConditionFromMDStat(volumeID string, mdDeviceName string) (*csi.VolumeCondition, error) {
	fs, err := procfs.NewFS("/proc")
	if err != nil {
		return nil, err
	}

	mdStats, err := fs.MDStat()
	if err != nil {
		return nil, err
	}

	abnormal := true
	message := "Volume is not found in mdstat"

	for _, stat := range mdStats {
		if stat.Name != mdDeviceName {
			continue
		}

		abnormal = false
		message = fmt.Sprintf("State: %s, Partitions: %d/%d", stat.ActivityState, stat.DisksActive, stat.DisksTotal)
		if stat.ActivityState != "active" && stat.ActivityState != "clean" {
			abnormal = true
		}
		if stat.DisksFailed > 0 || stat.DisksDown > 0 {
			abnormal = true
			message += fmt.Sprintf(", Failed: %d, Down: %d", stat.DisksFailed, stat.DisksDown)
		}
		klog.Infof("Volume %s: volume condition: %s", volumeID, message)

		break
	}

	return &csi.VolumeCondition{
		Abnormal: abnormal,
		Message:  message,
	}, nil
}
