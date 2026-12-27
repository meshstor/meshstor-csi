// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume //nolint:testpackage // patches unexported collaborators

import (
	"context"
	"slices"
	"testing"

	"github.com/agiledragon/gomonkey/v2"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/mdraid"
	"github.com/meshstor/meshstor-csi/internal/nodeinfo"
	"github.com/meshstor/meshstor-csi/internal/nvmeof"
	"github.com/meshstor/meshstor-csi/internal/volumelock"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

// patchImportPath stubs the pass's import path: ConnectRemotePartitions hands
// it the given partitions, the scan shows devices, nothing is mounted, a stop
// does nothing, and AssembleMDDevice records whether it was reached.
func patchImportPath(t *testing.T, devices, emptyPartitions, nonEmptyPartitions []blkid.DeviceInfo) *bool {
	t.Helper()
	reached := false
	withFakeMountPoints(t, nil)
	patches := gomonkey.ApplyFunc(AssembleMDDevice,
		func(_ context.Context, _ *k8s.Client, _ string, _ string, _ string, _ string, _ []blkid.DeviceInfo, _ []blkid.DeviceInfo) (string, error) {
			reached = true

			return "", nil
		})
	patches.ApplyFunc(ConnectRemotePartitions,
		func(_ context.Context, _ []meshstorv1.MeshStorVolume, _ string, _ map[string]nodeinfo.NodeInfo, _ nvmeof.AuthenticationKeys) ([]blkid.DeviceInfo, []blkid.DeviceInfo, error) {
			return emptyPartitions, nonEmptyPartitions, nil
		})
	patches.ApplyFunc(devicecache.GetDevices,
		func(_ context.Context) ([]blkid.DeviceInfo, error) { return devices, nil })
	patches.ApplyFunc(mdraid.Stop, func(_ context.Context, _ string) error { return nil })
	t.Cleanup(patches.Reset)

	return &reached
}

// The reconcile pass starts no md array, neither for a volume that has none nor
// in place of an unmounted one that is behind a returned partition. It does not
// wait for nodes that are still away, so its start could rank an outdated
// partition above the one that holds the last acknowledged writes.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestAddImportedPartitionsStartsNoMDArray(t *testing.T) {
	for name, devices := range map[string][]blkid.DeviceInfo{
		"no md array": nil,
		"unmounted md array behind the partition": {healthyMDDevice(), candidateWithUUID(uuidA)},
	} {
		t.Run(name, func(t *testing.T) {
			volumeCR := mirrorVolumeCR()
			added := patchIntegration(t)
			patchExamine(t, map[string]blkid.MDSuperblock{uuidA: memberWithEvents(100), uuidB: memberWithEvents(105)})
			reached := patchImportPath(t, devices, nil, []blkid.DeviceInfo{reconnectedRemote()})
			volumeLock := &volumelock.Map{}

			err := AddImportedPartitions(context.Background(), &k8s.Client{}, volumeLock, []meshstorv1.MeshStorVolume{*volumeCR}, "node-this", nil, tickKeys)
			if err != nil {
				t.Fatalf("AddImportedPartitions: %v", err)
			}
			if *reached {
				t.Fatal("the pass started the md array; only NodeStageVolume and NodePublishVolume may")
			}
			if len(*added) != 0 {
				t.Fatalf("added = %+v, want no re-add", *added)
			}
			if volumeLock.IsLocked(volumeCR.Name) {
				t.Fatal("the volume lock is still held after the pass")
			}
		})
	}
}

// The pass stops an unmounted md array behind a returned partition, or leaves
// it to a later pass. Either way no fresh partition may be added to it: it would
// be rebuilt from the outdated data, and the rebuild moves the md array's events
// counter towards the returned partition's.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestAddImportedPartitionsAddsNoFreshPartitionToAnOutdatedMDArray(t *testing.T) {
	for name, testCase := range map[string]struct{ returnedEvents, wantAdds int }{
		"md array behind the returned partition": {returnedEvents: 105, wantAdds: 0},
		"md array up to date":                    {returnedEvents: 100, wantAdds: 1},
	} {
		t.Run(name, func(t *testing.T) {
			volumeCR := mirrorVolumeCR()
			volumeCR.Spec.ReplicaCount = 3
			volumeCR.Status.Partitions = append(volumeCR.Status.Partitions, meshstorv1.MeshStorVolumePartition{
				NodeID: "node-third", NVMEoFNamespaceID: 3, State: k8s.StateCreated, PartitionUUID: uuidC, Column: ptrInt(1),
			})
			fresh := candidateWithUUID(uuidC)
			fresh.Name = testDevice2n1
			fresh.NVMEoFQualifiedName = "nqn.2025-12.io.meshstor:tcp:node-third:node-this"
			patchIntegration(t)
			patchExamine(t, map[string]blkid.MDSuperblock{uuidA: memberWithEvents(100), uuidB: memberWithEvents(testCase.returnedEvents)})
			patchImportPath(t, []blkid.DeviceInfo{healthyMDDevice(), candidateWithUUID(uuidA)}, []blkid.DeviceInfo{fresh}, []blkid.DeviceInfo{reconnectedRemote()})
			adds := 0
			patches := gomonkey.ApplyFunc(addFreshSpareSerialized,
				func(context.Context, string, blkid.DeviceInfo, []blkid.DeviceInfo, int, int) error {
					adds++

					return nil
				})
			t.Cleanup(patches.Reset)

			err := AddImportedPartitions(context.Background(), &k8s.Client{}, &volumelock.Map{}, []meshstorv1.MeshStorVolume{*volumeCR}, "node-this", nil, tickKeys)
			if err != nil {
				t.Fatalf("AddImportedPartitions: %v", err)
			}
			if adds != testCase.wantAdds {
				t.Fatalf("%d adds of the fresh partition, want %d", adds, testCase.wantAdds)
			}
		})
	}
}

// An unmounted md array behind a returned partition is stopped: left running, it
// would be ranked above that partition by the next NodeUnstageVolume. The stop
// needs the volume lock and goes by a scan taken under it, because a call may
// have stopped the md array since and another volume may have taken its name. It
// unmounts nothing: a call may have mounted the volume since the first scan.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestIntegrateNonEmptyPartitionsStopsAnOutdatedMDArray(t *testing.T) {
	otherVolume := healthyMDDevice()
	otherVolume.MDUUID = "77777801-aaaa-bbbb-cccc-07d927c803a7"
	for name, testCase := range map[string]struct {
		locked    bool
		underLock blkid.DeviceInfo
		want      []string
	}{
		"it still runs":                 {underLock: healthyMDDevice(), want: []string{"ms200"}},
		"another volume took its name":  {underLock: otherVolume},
		"a lifecycle call has the lock": {locked: true, underLock: healthyMDDevice()},
	} {
		t.Run(name, func(t *testing.T) {
			volumeCR := mirrorVolumeCR()
			added := patchIntegration(t)
			patchExamine(t, map[string]blkid.MDSuperblock{uuidA: memberWithEvents(100), uuidB: memberWithEvents(105)})
			volumeLock := &volumelock.Map{}
			if testCase.locked && volumeLock.Lock(volumeCR.Name) != nil {
				t.Fatal("cannot lock the volume")
			}
			var stopped []string
			scan := []blkid.DeviceInfo{healthyMDDevice(), candidateWithUUID(uuidA)}
			patches := gomonkey.ApplyFunc(devicecache.GetDevices,
				func(_ context.Context) ([]blkid.DeviceInfo, error) { return scan, nil })
			patches.ApplyFunc(devicecache.Invalidate, func(_ context.Context) {
				if volumeLock.IsLocked(volumeCR.Name) {
					scan = []blkid.DeviceInfo{testCase.underLock, candidateWithUUID(uuidA)}
				}
			})
			patches.ApplyFunc(mdraid.Stop, func(_ context.Context, deviceName string) error {
				if !volumeLock.IsLocked(volumeCR.Name) {
					t.Error("the stop is not under the volume lock")
				}
				stopped = append(stopped, deviceName)

				return nil
			})
			patches.ApplyFunc(UnmountMDDevice, func(_ context.Context, mdDeviceName string) error {
				t.Errorf("%s was unmounted", mdDeviceName)

				return nil
			})
			t.Cleanup(patches.Reset)

			integrateReconnectedRemote(volumeLock, volumeCR)
			if !slices.Equal(stopped, testCase.want) {
				t.Fatalf("stopped = %v, want %v", stopped, testCase.want)
			}
			if len(*added) != 0 {
				t.Fatalf("added = %+v, want none", *added)
			}
			if volumeLock.IsLocked(volumeCR.Name) != testCase.locked {
				t.Fatal("the pass changed the volume lock's state")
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
	integrateReconnectedRemote(volumeLock, volumeCR)
	if len(*added) != 0 {
		t.Fatalf("locked volume: added = %+v, want none", *added)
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
