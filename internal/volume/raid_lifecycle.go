// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/samber/lo"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/mdraid"
	"github.com/meshstor/meshstor-csi/internal/nodeinfo"
	"github.com/meshstor/meshstor-csi/internal/nvmeof"
	"github.com/meshstor/meshstor-csi/internal/volumeid"
	"github.com/meshstor/meshstor-csi/internal/volumelock"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/pkg/csilog"
)

const keepAliveTimeout = 1 * time.Second

// FindFaultyOrSlowestPartition measures NVMe controller latency for all remote
// partitions in the MD device and returns the one with the highest latency.
// Partitions on draining (unschedulable) nodes are prioritized over latency.
func FindFaultyOrSlowestPartition(ctx context.Context, localNodeID string, mdDeviceName string, nodes map[string]nodeinfo.NodeInfo) (*blkid.DeviceInfo, error) {
	devices, err := devicecache.GetDevices(ctx)
	if err != nil {
		return nil, err
	}

	var drainingPartition *blkid.DeviceInfo
	var slowestPartition *blkid.DeviceInfo
	var maxLatency time.Duration

	for _, device := range devices {
		if !slices.Contains(device.Holders, mdDeviceName) {
			continue
		}

		if mdraid.IsMemberFaulty(device.MDState) {
			return &device, nil
		}

		// Only consider remote NVMe-oF partitions
		if !volumeid.IsMeshstorRemotePartition(device) {
			continue
		}

		// Prioritize partitions on draining (unschedulable) nodes
		sourceNodeID := nvmeof.ParseRemoteNodeIDFromNQN(device.NVMEoFQualifiedName)
		if drainingPartition == nil {
			if node, found := nodes[sourceNodeID]; found && node.Unschedulable {
				d := device
				drainingPartition = &d

				continue
			}
		}

		latency, err := nvmeof.MeasureControllerLatency(ctx, device.Name)
		if err != nil {
			csilog.LogErrorS(ctx, err, "failed to measure latency, treating as slowest", "partition", nvmeof.NicePartitionName(device, localNodeID))
			d := device

			return &d, nil
		}

		if latency > maxLatency {
			maxLatency = latency
			d := device
			slowestPartition = &d
		}
	}

	if drainingPartition != nil {
		return drainingPartition, nil
	}

	return slowestPartition, nil
}

func StopMDDevices(ctx context.Context, nodeID string, k8sClient *k8s.Client, volumeLock *volumelock.Map, volumeCRs []meshstorv1.MeshStorVolume) error {
	mdVolumeCR := make(map[string]meshstorv1.MeshStorVolume, 0)
	for _, volumeCR := range volumeCRs {
		if volumeCR.Status.NodeName != nodeID {
			continue
		}
		mdVolumeCR[volumeid.GetMDDeviceUUID(volumeCR.GetName())] = volumeCR
	}

	devices, err := devicecache.GetDevices(ctx)
	if err != nil {
		return err
	}

	for _, device := range devices {
		if !device.IsMDDevice() {
			continue
		}
		if device.MDState != "inactive" && !volumeid.IsMeshstorMDUUID(device.MDUUID) {
			continue
		}
		ProcessMDDevice(ctx, k8sClient, volumeLock, nodeID, device, mdVolumeCR)
	}

	return nil
}

// ProcessMDDevice handles a single MD device: removes faulty members, stops
// or evicts pods as needed. Extracted from the loop in StopMDDevices so that
// defer correctly scopes the volume lock to one device iteration.
func ProcessMDDevice(ctx context.Context, k8sClient *k8s.Client, volumeLock *volumelock.Map, nodeID string, device blkid.DeviceInfo, mdVolumeCR map[string]meshstorv1.MeshStorVolume) {
	mountPath, err := IsMountedDevice(device.Name)
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to check if MD device is mounted", "mdDeviceName", device.Name)
		return
	}

	volumeCR, crAssociated := mdVolumeCR[device.MDUUID]
	if crAssociated {
		err = volumeLock.Lock(volumeCR.Name)
		if err != nil {
			return
		}
		defer volumeLock.Unlock(volumeCR.Name)
	}

	faultyMembersToRemove := lo.PickBy(device.MDMembers, func(_ string, memberState string) bool {
		return mdraid.IsMemberFaulty(memberState)
	})
	hasActiveMembers := len(faultyMembersToRemove) < len(device.MDMembers)
	// remove faulty members only if there are healthy members left
	if hasActiveMembers {
		// Build a set of partition UUIDs in ReplacedPartitionStates so we can
		// skip members that the reconciler's RemoveFaultyMembers should handle
		// (it also transitions the CR state to StateDeleting).
		replacedPartitionUUIDs := getReplacedPartitionUUIDs(volumeCR, crAssociated)
		for memberName := range faultyMembersToRemove {
			partition, _ := volumeid.FindPartitionByDeviceName(ctx, memberName)
			if partition != nil && replacedPartitionUUIDs[partition.PartitionUUID] {
				continue
			}
			if mountPath != "" {
				WriteFakeFile(ctx, mountPath)
			}
			err = mdraid.RemoveMember(ctx, device.Name, memberName)
			if err != nil {
				csilog.LogErrorS(ctx, err, "failed to remove faulty MD device member", "mdDeviceName", device.Name, "member", nvmeof.NicePartitionName(*partition, nodeID))
			} else {
				csilog.LogInfoS(ctx, "removed faulty MD device member", "mdDeviceName", device.Name, "member", nvmeof.NicePartitionName(*partition, nodeID))
			}
		}
	}

	// stop MD device only if any of the following conditions is true:
	// - MD device have all members in "faulty" or "missing" state
	// - Volume CR is not associated with this node anymore
	if hasActiveMembers && crAssociated {
		return
	}

	if mountPath != "" {
		WriteFakeFile(ctx, mountPath)
		podNameNamespace, err := k8sClient.EvictPodByTargetPath(ctx, mountPath, nodeID)
		if err != nil {
			csilog.LogErrorS(ctx, err, "failed to evict pod", "pod", podNameNamespace)
		}

		return
	}

	err = mdraid.Stop(ctx, device.Name)
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to stop MD device", "mdDeviceName", device.Name)
	} else {
		csilog.LogInfoS(ctx, "stopped MD device", "mdDeviceName", device.Name)
	}
}

func WriteFakeFile(ctx context.Context, mountPath string) {
	ctx, cancel := context.WithTimeout(ctx, keepAliveTimeout)
	defer cancel()

	done := make(chan struct{})
	go func() {
		defer close(done)
		filePath := filepath.Join(mountPath, ".meshstor_keep_alive")
		file, err := os.OpenFile(filePath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644) //nolint:gosec,mnd // ignore security risk, no user input
		if err != nil {
			return
		}
		defer file.Close() //nolint:errcheck // ignore errors here
		_, _ = file.WriteString(time.Now().Format(time.RFC3339))
	}()

	select {
	case <-ctx.Done():
		return
	case <-done:
		return
	}
}

func StopBrokenUnmountedMDDeviceByVolumeID(ctx context.Context, volumeLock *volumelock.Map, volumeID string) error {
	mdDeviceUUID := volumeid.GetMDDeviceUUID(volumeID)
	if mdDeviceUUID == "" {
		return ErrGetMDUUIDFailed
	}

	devices, err := devicecache.GetDevices(ctx)
	if err != nil {
		return err
	}

	for _, device := range devices {
		if !device.IsMDDevice() {
			continue
		}
		if device.MDUUID != mdDeviceUUID {
			continue
		}
		if mdraid.HasActiveMembers(device) {
			continue
		}

		mountPath, err := IsMountedDevice(device.Name)
		if err != nil {
			return err
		}
		if mountPath != "" {
			return ErrMDDeviceMounted
		}

		err = volumeLock.Lock(volumeID)
		if err != nil {
			return err
		}

		err = mdraid.Stop(ctx, device.Name)
		if err == nil {
			csilog.LogInfoS(ctx, "stopped MD device", "mdDeviceName", device.Name)
		}
		volumeLock.Unlock(volumeID)
		if err != nil {
			return err
		}
	}

	return nil
}

func FindOrAssembleMDDevice(ctx context.Context, k8sClient *k8s.Client, nodeID string, volumeID string) (string, error) {
	volumeCR, wrappedErr := k8sClient.GetVolume(ctx, volumeID)
	if wrappedErr != nil {
		csilog.LogErrorS(ctx, wrappedErr, "failed to get volume CR")
		return "", wrappedErr
	}

	nodes, err := nodeinfo.ListNodes(ctx, k8sClient, nodeID)
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to get nodes info")
		return "", status.Errorf(codes.Unavailable, "Failed to get nodes info: %v", err)
	}

	localPartitions, err := volumeid.FindPartitionsByVolumeID(ctx, volumeID)
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to find partitions by volume ID")
		return "", status.Errorf(codes.Unavailable, "Failed to find partitions by volume ID: %v", err)
	}
	_, nonEmptyPartitions, err := ConnectRemotePartitions(ctx, []meshstorv1.MeshStorVolume{*volumeCR}, nodeID, nodes)
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to connect remote partitions")
		return "", status.Errorf(codes.Unavailable, "Failed to connect remote partitions: %v", err)
	}

	mdDeviceName, err := AssembleMDDevice(ctx, nodeID, volumeID, localPartitions, nonEmptyPartitions)
	if err != nil {
		csilog.LogErrorS(ctx, err, "failed to assemble MD device")
		return "", status.Errorf(codes.Unavailable, "Failed to assemble MD device: %v", err)
	}

	return mdDeviceName, nil
}

func RemoveFaultyMembers(ctx context.Context, k8sClient *k8s.Client, volumeCR *meshstorv1.MeshStorVolume, mdDevice blkid.DeviceInfo) bool {
	expectedMembers := volumeCR.Spec.NumberOfCopies * volumeCR.Spec.DrivesPerCopy
	membersToRemove := len(mdDevice.MDMembers) - expectedMembers
	if membersToRemove <= 0 {
		return false
	}

	foundFaulty := false
	for memberName, memberState := range mdDevice.MDMembers {
		if !mdraid.IsMemberFaulty(memberState) {
			continue
		}
		foundFaulty = true
		err := mdraid.RemoveMember(ctx, mdDevice.Name, memberName)
		if err != nil {
			csilog.LogErrorS(ctx, err, "failed to remove faulty MD device member", "mdDeviceName", mdDevice.Name, "memberName", memberName)
			continue
		}

		// update Volume CR status
		partition, err := volumeid.FindPartitionByDeviceName(ctx, memberName)
		if err != nil {
			csilog.LogErrorS(ctx, err, "failed to find partition by device name", "memberName", memberName)
			continue
		}
		err = k8sClient.RequestVolumePartitionStateUpdate(ctx, volumeCR, partition.PartitionUUID, k8s.StateDeleting)
		if err != nil {
			csilog.LogErrorS(ctx, err, "failed to update partition state", "partitionUUID", partition.PartitionUUID)
			continue
		}

		membersToRemove--
		if membersToRemove <= 0 {
			break
		}
	}

	return foundFaulty
}

// getReplacedPartitionUUIDs returns the set of partition UUIDs in
// ReplacedPartitionStates for the given volume CR. These partitions are being
// phased out and should not be removed from MD by the Probe — the reconciler
// handles their removal and CR state transition.
//
//nolint:revive // yes, crAssociated is a control flag
func getReplacedPartitionUUIDs(volumeCR meshstorv1.MeshStorVolume, crAssociated bool) map[string]bool {
	if !crAssociated {
		return nil
	}
	result := make(map[string]bool)
	for _, partition := range volumeCR.Status.Partitions {
		if slices.Contains(k8s.ReplacedPartitionStates, partition.State) {
			result[partition.PartitionUUID] = true
		}
	}

	return result
}
