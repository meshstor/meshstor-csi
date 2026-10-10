// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume

import (
	"context"
	"slices"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/nvmeof"
	"github.com/meshstor/meshstor-csi/internal/volumeid"
	"github.com/meshstor/meshstor-csi/pkg/csilog"
)

// ExpiredMissingState returns the state an expired Missing entry moves to,
// evaluated on the owner node. A Missing entry is one no live holder matched
// by UUID; once memberMissingTimeout has elapsed it is deleted (Deleting) —
// unless its member is in the array after all. Without a serving array on the
// owner — none assembled, or one with no in_sync member or broken
// (ClassifyMDDevices, the rule the re-add path uses) — nothing can be shown
// absent or redundant, so every entry of the volume is held (Missing,
// unchanged): the reconciler evicts and stops such an array, the owner is
// cleared only at the unstage that follows, and reassembly, not deletion, is
// the way out. Against a serving array, a holder carrying the entry's own UUID
// holds the entry whatever its node or slot: the member read again, or a
// remote namespace reconnected and was re-added, after the last observed
// snapshot — the only writer that moves an entry out of Missing — and the
// next snapshot re-states it. Otherwise the member is absent from the array
// and the entry is Deleting; the Deleting path never touches a partition it
// cannot name.
func ExpiredMissingState(ctx context.Context, volumeCR *meshstorv1.MeshStorVolume, entry meshstorv1.MeshStorVolumePartition) string {
	devices, err := devicecache.GetDevices(ctx)
	if err != nil {
		csilog.LogWarningS(ctx, "holding expired Missing partition: device scan failed", "partition", nvmeof.NiceMeshstorPartitionName(entry), "error", err.Error())

		return k8s.StateMissing
	}
	healthyMDDevices, _ := ClassifyMDDevices(ctx, devices)
	mdDevice, running := healthyMDDevices[volumeid.GetMDDeviceUUID(volumeCR.Name)]
	if !running {
		csilog.LogWarningS(ctx, "holding expired Missing partition: no serving array on the owner", "partition", nvmeof.NiceMeshstorPartitionName(entry))

		return k8s.StateMissing
	}
	for _, device := range devices {
		if !slices.Contains(device.Holders, mdDevice.Name) {
			continue
		}
		if device.PartitionUUID != "" && device.PartitionUUID == entry.PartitionUUID {
			csilog.LogInfoS(ctx, "holding expired Missing partition: its member is back in the array; awaiting the next observed snapshot", "partition", nvmeof.NiceMeshstorPartitionName(entry))

			return k8s.StateMissing
		}
	}

	return k8s.StateDeleting
}
