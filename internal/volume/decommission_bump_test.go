// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume //nolint:testpackage // it tests internal functions

import (
	"context"
	"slices"
	"testing"

	"github.com/agiledragon/gomonkey/v2"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/mdraid"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

const decommissionMDDevice = "ms200"

// decommissionFixture is the fixture volume with its remote copy marked
// Replacing, assembled as a two-member array whose local member is in_sync
// and whose Replacing member the kernel reports as memberState.
func decommissionFixture(memberState string) (*meshstorv1.MeshStorVolume, blkid.DeviceInfo, map[string]blkid.DeviceInfo) {
	volumeCR := gateVolumeCR(1, 1)
	volumeCR.Status.Partitions[1].State = k8s.StateReplacing
	mdDevice := blkid.DeviceInfo{
		Name: decommissionMDDevice, MDState: "active", MDAction: "idle",
		MDMembers: map[string]string{"nvme0n1p1": "in_sync", "nvme1n1p1": memberState},
	}
	deviceByName := map[string]blkid.DeviceInfo{
		"nvme0n1p1": {Name: "nvme0n1p1", PartitionUUID: uuidA, Slot: 0, Column: 1, MDState: "in_sync"},
		"nvme1n1p1": {Name: "nvme1n1p1", PartitionUUID: uuidB, Slot: 1, Column: 1, MDState: memberState},
	}

	return volumeCR, mdDevice, deviceByName
}

// patchDecommissionPath stubs the mdadm calls and the CR writers a completion
// step reaches and returns the order in which they were reached. bump receives
// the retry flag.
func patchDecommissionPath(t *testing.T, volumeCR *meshstorv1.MeshStorVolume, bump func(retryOnConflict bool) error) *[]string {
	t.Helper()
	order := &[]string{}

	patches := gomonkey.ApplyFunc(mdraid.FailMember, func(_ context.Context, _ string, _ string) error {
		*order = append(*order, "fail")

		return nil
	})
	patches.ApplyMethodFunc(&k8s.Client{}, "BumpObservedGenerations",
		func(_ context.Context, volumeName string, localNodeID string, mdDeviceName string, retryOnConflict bool) error {
			if volumeName != volumeCR.Name || localNodeID != volumeCR.Status.NodeName || mdDeviceName != decommissionMDDevice {
				t.Errorf("bump(%q, %q, %q), want (%q, %q, %q)", volumeName, localNodeID, mdDeviceName, volumeCR.Name, volumeCR.Status.NodeName, decommissionMDDevice)
			}
			*order = append(*order, "bump")

			return bump(retryOnConflict)
		})
	patches.ApplyFunc(mdraid.RemoveMember, func(_ context.Context, _ string, _ string) error {
		*order = append(*order, "remove")

		return nil
	})
	patches.ApplyMethodFunc(&k8s.Client{}, "RequestVolumePartitionStateUpdate",
		func(_ context.Context, _ *meshstorv1.MeshStorVolume, _ string, state string) error {
			if state != k8s.StateDeleting {
				t.Errorf("transition to %q, want %q", state, k8s.StateDeleting)
			}
			*order = append(*order, "transition")

			return nil
		})
	t.Cleanup(patches.Reset)

	return order
}

// The fail+remove path ranks the survivors after the --fail and before the
// --remove, never retries a lost race, and a refused bump defers the removal:
// the member stays in the array, so the next Probe reaches the bump again and
// completes once it lands.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestCompleteFailRemoveBumpsBeforeRemoveAndDefersOnRefusal(t *testing.T) {
	volumeCR, mdDevice, deviceByName := decommissionFixture("in_sync")
	replacing := &volumeCR.Status.Partitions[1]
	bumpErr := errBumpInjected
	order := patchDecommissionPath(t, volumeCR, func(retryOnConflict bool) error {
		if retryOnConflict {
			t.Error("the decommission bump must not retry a lost resourceVersion race")
		}

		return bumpErr
	})

	err := completeFailRemove(context.Background(), nil, volumeCR, mdDevice, deviceByName, volumeCR.Status.NodeName, replacing)
	if err != nil {
		t.Fatalf("a refused bump must defer the removal, not fail the Probe: %v", err)
	}
	if !slices.Equal(*order, []string{"fail", "bump"}) {
		t.Fatalf("order = %v, want [fail bump]: the removal is deferred", *order)
	}

	// The next Probe finds the member faulty and the bump lands.
	bumpErr = nil
	*order = nil
	mdDevice.MDMembers["nvme1n1p1"] = "faulty"
	err = completeFailRemove(context.Background(), nil, volumeCR, mdDevice, deviceByName, volumeCR.Status.NodeName, replacing)
	if err != nil {
		t.Fatalf("retry failed: %v", err)
	}
	if !slices.Equal(*order, []string{"bump", "transition", "remove"}) {
		t.Fatalf("order = %v, want [bump transition remove]", *order)
	}
}

// The --replace path ranks the survivors before removing the replaced member
// and defers the removal on a refused bump the same way.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestCompleteReplaceMemberBumpsBeforeRemoveAndDefersOnRefusal(t *testing.T) {
	volumeCR, mdDevice, deviceByName := decommissionFixture("faulty")
	volumeCR.Spec.ReplicaCount = 2
	replacing := &volumeCR.Status.Partitions[1]
	bumpErr := errBumpInjected
	order := patchDecommissionPath(t, volumeCR, func(retryOnConflict bool) error {
		if retryOnConflict {
			t.Error("the decommission bump must not retry a lost resourceVersion race")
		}

		return bumpErr
	})

	err := completeReplaceMember(context.Background(), nil, volumeCR, mdDevice, deviceByName, volumeCR.Status.NodeName, replacing)
	if err != nil {
		t.Fatalf("a refused bump must defer the removal, not fail the Probe: %v", err)
	}
	if !slices.Equal(*order, []string{"bump"}) {
		t.Fatalf("order = %v, want [bump]: the removal is deferred", *order)
	}

	bumpErr = nil
	*order = nil
	err = completeReplaceMember(context.Background(), nil, volumeCR, mdDevice, deviceByName, volumeCR.Status.NodeName, replacing)
	if err != nil {
		t.Fatalf("retry failed: %v", err)
	}
	if !slices.Equal(*order, []string{"bump", "remove", "transition"}) {
		t.Fatalf("order = %v, want [bump remove transition]", *order)
	}
}
