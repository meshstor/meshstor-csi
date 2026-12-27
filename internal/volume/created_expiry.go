// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume

import (
	"context"
	"maps"
	"path/filepath"
	"slices"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/mdraid"
	"github.com/meshstor/meshstor-csi/internal/nvmeof"
	"github.com/meshstor/meshstor-csi/internal/volumeid"
	"github.com/meshstor/meshstor-csi/internal/volumelock"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/pkg/csilog"
)

// ExpireCreatedPartitions runs on the owner against a serving md array. It marks Deleting a Created entry
// that waited memberMissingTimeout and whose partition is gone, can never join, or sits on a node lacking
// a column. It does the same with this node's own Creating entry that was not stamped for that long, but
// only when the partition is gone: one still on its drive is left to the zeroing worker, which retries it.
// Entries held by the md array are kept; written entries are updated in place.
//
//nolint:funlen,gocognit,gocyclo // one sequential algorithm over shared state; splitting it only moves the state around
func ExpireCreatedPartitions(
	ctx context.Context,
	k8sClient *k8s.Client,
	volumeLock *volumelock.Map,
	volumeCR *meshstorv1.MeshStorVolume,
	localNodeID string,
	mdDevice blkid.DeviceInfo,
) error {
	if volumeCR.Status.NodeName != localNodeID || !mdraid.IsMDDeviceOperational(mdDevice) {
		return nil
	}
	timeout := k8s.GetMemberMissingTimeout(volumeCR)
	var candidates []int
	for index, entry := range volumeCR.Status.Partitions {
		isOwnStalledZero := entry.NodeID == localNodeID && k8s.IsStaleCreating(entry, time.Now().Add(-timeout))
		if entry.PartitionUUID != "" && (isOwnStalledZero || entry.State == k8s.StateCreated && isReclaimableOrphan(&entry, timeout)) {
			candidates = append(candidates, index)
		}
	}
	if len(candidates) == 0 {
		return nil
	}
	if volumeLock.Lock(volumeCR.Name) != nil {
		return nil
	}
	defer volumeLock.Unlock(volumeCR.Name)

	devices, err := devicecache.GetDevices(ctx)
	if err != nil {
		return err
	}
	// The scan predates the lock: a member that joined or left since leaves it stale, so wait for the next call.
	var scanMembers []string
	for _, device := range devices {
		if slices.Contains(device.Holders, mdDevice.Name) {
			scanMembers = append(scanMembers, device.Name)
		}
	}
	slices.Sort(scanMembers)
	liveMembers, _ := blkid.MDDeviceMembersFromDir(filepath.Join(blkid.SysfsClassPath, mdDevice.Name, blkid.MDSysfsSubdir(mdDevice.Name)))
	maps.DeleteFunc(liveMembers, func(_ string, state string) bool { return state == blkid.MDMemberStateMissing })
	liveNames := slices.Sorted(maps.Keys(liveMembers))
	if !slices.Equal(scanMembers, liveNames) {
		csilog.LogInfoS(ctx, "the md array's members changed since the scan; retiring nothing this call",
			"mdDevice", mdDevice.Name, "scanMembers", scanMembers, "liveMembers", liveNames)

		return nil
	}
	ownHeld := slices.ContainsFunc(devices, func(device blkid.DeviceInfo) bool {
		return IsUnidentifiedLocalPartition(device) && slices.Contains(device.Holders, mdDevice.Name)
	})
	copies := make(map[int][]blkid.DeviceInfo, len(candidates))
	var waiting []int
	for _, index := range candidates {
		entry := volumeCR.Status.Partitions[index]
		if ownHeld && entry.NodeID == localNodeID {
			continue
		}
		entryCopies := slices.DeleteFunc(slices.Clone(devices), func(device blkid.DeviceInfo) bool {
			return device.PartitionUUID != entry.PartitionUUID
		})
		// The scan predates the lock; the live read keeps a partition that joined since.
		isMember := slices.ContainsFunc(entryCopies, func(device blkid.DeviceInfo) bool {
			return slices.Contains(device.Holders, mdDevice.Name) || slices.Contains(blkid.GetDeviceHolders(device.Name, false), mdDevice.Name)
		})
		if isMember || entry.State == k8s.StateCreating && len(entryCopies) > 0 {
			continue
		}
		copies[index] = entryCopies
		waiting = append(waiting, index)
	}

	now := time.Now()
	mdDeviceUUID := volumeid.GetMDDeviceUUID(volumeCR.Name)
	stripeWidth := uint64(max(volumeCR.Spec.StripeWidth, 1)) //nolint:gosec // a small positive count
	for _, index := range waiting {
		reason := "gone"
		if len(copies[index]) > 0 {
			reason = "smaller than the md array"
		}
		canJoin := false
		for _, device := range copies[index] {
			small := device.Size > 0 && device.Size*stripeWidth < mdDevice.Size
			if !small && isJoinableFreshPartition(ctx, localNodeID, mdDeviceUUID, mdDevice, device) {
				canJoin = true

				break
			}
			if !small {
				reason = "can never join"
			}
		}
		if canJoin {
			continue
		}
		err = retireCreatedPartition(ctx, k8sClient, volumeCR, index, reason, now)
		if err != nil {
			return err
		}
	}

	fullCopy := k8s.FullCopyNodes(volumeCR, localNodeID, now)
	for _, index := range waiting {
		entry := volumeCR.Status.Partitions[index]
		if entry.State != k8s.StateCreated || fullCopy[entry.NodeID] {
			continue
		}
		err = retireCreatedPartition(ctx, k8sClient, volumeCR, index, "its node lacks a column", now)
		if err != nil {
			return err
		}
	}

	return nil
}

// retireCreatedPartition writes entry index of volumeCR as Deleting, then updates volumeCR in place.
func retireCreatedPartition(ctx context.Context, k8sClient *k8s.Client, volumeCR *meshstorv1.MeshStorVolume, index int, reason string, now time.Time) error {
	entry := volumeCR.Status.Partitions[index]
	state, age := entry.State, time.Since(entry.UpdatedAt.Time).Round(time.Second)
	entry.State = k8s.StateDeleting
	entry.UpdatedAt = &metav1.Time{Time: now}
	err := k8sClient.ApplyVolumeIntentPartition(ctx, volumeCR.Name, entry)
	if err != nil {
		return err
	}
	volumeCR.Status.Partitions[index] = entry
	csilog.LogWarningS(ctx, "a partition did not join in time; marking it Deleting",
		"partition", nvmeof.NiceMeshstorPartitionName(entry), "state", state, "age", age, "reason", reason)

	return nil
}
