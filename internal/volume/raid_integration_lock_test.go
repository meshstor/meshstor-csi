// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume //nolint:testpackage // patches unexported collaborators

import (
	"context"
	"errors"
	"testing"

	"github.com/agiledragon/gomonkey/v2"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/nodeinfo"
	"github.com/meshstor/meshstor-csi/internal/nvmeof"
	"github.com/meshstor/meshstor-csi/internal/volumelock"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

var errAssembleInjected = errors.New("assemble: mdadm failed")

// patchImportPath stubs the reconciler's import path down to the choke point:
// the fixture volume's remote member reconnects with no array running and no
// local partition, so it is queued for assembly; AssembleMDDevice records
// whether it was reached and returns assembleErr.
func patchImportPath(t *testing.T, assembleErr error) *bool {
	t.Helper()
	reached := false
	patches := gomonkey.ApplyFunc(AssembleMDDevice,
		func(_ context.Context, _ *k8s.Client, _ string, _ string, _ string, _ string, _ []blkid.DeviceInfo, _ []blkid.DeviceInfo) (string, error) {
			reached = true

			return "", assembleErr
		})
	patches.ApplyFunc(ConnectRemotePartitions,
		func(_ context.Context, _ []meshstorv1.MeshStorVolume, _ string, _ map[string]nodeinfo.NodeInfo, _ nvmeof.AuthenticationKeys) ([]blkid.DeviceInfo, []blkid.DeviceInfo, error) {
			return nil, []blkid.DeviceInfo{reconnectedRemote()}, nil
		})
	patches.ApplyFunc(devicecache.GetDevices,
		func(_ context.Context) ([]blkid.DeviceInfo, error) { return nil, nil })
	t.Cleanup(patches.Reset)

	return &reached
}

func addImportedFixture(volumeLock *volumelock.Map) error {
	return AddImportedPartitions(context.Background(), &k8s.Client{}, volumeLock,
		[]meshstorv1.MeshStorVolume{*gateVolumeCR(1, 1)}, "node-this", nil, tickKeys)
}

// Positive control: with the lock free the reconnected remote reaches the
// choke point, so the skip below cannot pass vacuously.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestAddImportedPartitionsAssemblesWhenUnlocked(t *testing.T) {
	reached := patchImportPath(t, nil)

	err := addImportedFixture(&volumelock.Map{})
	if err != nil {
		t.Fatalf("AddImportedPartitions: %v", err)
	}
	if !*reached {
		t.Fatal("fixture broken: the reconnected remote never reached the choke point")
	}
}

// A volume whose lock a lifecycle call holds is skipped for the tick: the
// reconciler must not stop and reassemble the array under that call's feet,
// and must leave the caller's lock in place.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestAddImportedPartitionsSkipsLockedVolume(t *testing.T) {
	reached := patchImportPath(t, nil)
	volumeLock := &volumelock.Map{}
	volumeID := gateVolumeCR(1, 1).Name
	err := volumeLock.Lock(volumeID) // NodeStage holds it
	if err != nil {
		t.Fatalf("pre-lock: %v", err)
	}

	err = addImportedFixture(volumeLock)
	if err != nil {
		t.Fatalf("AddImportedPartitions: %v", err)
	}
	if *reached {
		t.Fatal("locked volume must be skipped for the tick, not assembled")
	}
	if !volumeLock.IsLocked(volumeID) {
		t.Fatal("the skip released a lock it does not hold")
	}
}

// The lock is held only for the assembly and released whether or not it
// succeeded; a lock left behind would wedge every later lifecycle call.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestAddImportedPartitionsReleasesTheLockAfterAssembly(t *testing.T) {
	for name, assembleErr := range map[string]error{"assembled": nil, "assembly failed": errAssembleInjected} {
		t.Run(name, func(t *testing.T) {
			reached := patchImportPath(t, assembleErr)
			volumeLock := &volumelock.Map{}

			err := addImportedFixture(volumeLock)
			if err != nil {
				t.Fatalf("AddImportedPartitions: %v", err)
			}
			if !*reached {
				t.Fatal("fixture broken: the reconnected remote never reached the choke point")
			}
			if volumeLock.IsLocked(gateVolumeCR(1, 1).Name) {
				t.Fatal("the volume lock must be released after the assembly")
			}
		})
	}
}

// The reconcile pass re-adds a reconnected remote partition only under the
// volume lock: its mdadm freezes the md array, and NodeGetVolumeStats reads a
// freeze under the volume lock as the lock holder's own. A volume locked by a
// lifecycle call is skipped this tick.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestIntegrateNonEmptyPartitionsReAddsOnlyUnderTheVolumeLock(t *testing.T) {
	volumeCR := mirrorVolumeCR()
	added := patchIntegration(t)
	patchExamine(t, map[string]blkid.MDSuperblock{uuidA: memberWithEvents(100), uuidB: memberWithEvents(100)})
	volumeLock := &volumelock.Map{}

	if volumeLock.Lock(volumeCR.Name) != nil {
		t.Fatal("cannot lock the volume")
	}
	assemble := integrateReconnectedRemote(volumeLock, volumeCR)
	if len(*added) != 0 || len(assemble) != 0 {
		t.Fatalf("locked volume: added = %+v, assemble = %v, want both untouched", *added, assemble)
	}

	volumeLock.Unlock(volumeCR.Name)
	integrateReconnectedRemote(volumeLock, volumeCR)
	if len(*added) != 1 {
		t.Fatalf("unlocked volume: added = %+v, want the reconnected remote", *added)
	}
	if volumeLock.IsLocked(volumeCR.Name) {
		t.Fatal("the volume lock is still held after the re-add")
	}
}

// Fresh remote partitions join under the volume lock on both routes, the
// pinned add into a full md array and the serialized heal of a missing
// member, and a volume locked by a lifecycle call is skipped this tick.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestIntegrateEmptyPartitionsAddsOnlyUnderTheVolumeLock(t *testing.T) {
	routes := map[string]map[string]string{
		"full md array":        {"nvme0n1p1": "in_sync", "nvme2n1p1": "in_sync"},
		"md array missing one": {"nvme0n1p1": "in_sync"},
	}
	for route, members := range routes {
		t.Run(route, func(t *testing.T) {
			volumeCR := mirrorVolumeCR()
			mdDevice := healthyMDDevice()
			mdDevice.MDMembers = members
			adds := 0
			patches := gomonkey.ApplyFunc(AddPartitionsToMDDevice,
				func(context.Context, string, string, string, int, []blkid.DeviceInfo, []blkid.DeviceInfo) error {
					adds++

					return nil
				})
			patches.ApplyFunc(addFreshSpareSerialized,
				func(context.Context, string, blkid.DeviceInfo, []blkid.DeviceInfo, int, int) error {
					adds++

					return nil
				})
			t.Cleanup(patches.Reset)
			volumeLock := &volumelock.Map{}
			integrate := func() {
				IntegrateEmptyPartitions(context.Background(), volumeLock, []blkid.DeviceInfo{reconnectedRemote()}, "node-this",
					[]meshstorv1.MeshStorVolume{*volumeCR}, map[string]blkid.DeviceInfo{mdDevice.MDUUID: mdDevice})
			}

			if volumeLock.Lock(volumeCR.Name) != nil {
				t.Fatal("cannot lock the volume")
			}
			integrate()
			if adds != 0 {
				t.Fatalf("locked volume: %d adds, want none", adds)
			}

			volumeLock.Unlock(volumeCR.Name)
			integrate()
			if adds != 1 {
				t.Fatalf("unlocked volume: %d adds, want one", adds)
			}
			if volumeLock.IsLocked(volumeCR.Name) {
				t.Fatal("the volume lock is still held after the add")
			}
		})
	}
}
