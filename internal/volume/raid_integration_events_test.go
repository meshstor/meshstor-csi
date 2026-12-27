// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume //nolint:testpackage // patches unexported collaborators

import (
	"context"
	"fmt"
	"testing"

	"github.com/agiledragon/gomonkey/v2"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/internal/mdraid"
	"github.com/meshstor/meshstor-csi/internal/volumelock"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

// mirrorVolumeCR is the fixture volume as a real two-copy mirror: at
// replicaCount 1 the lone local member already satisfies HasAllMembers and
// the reconciler never re-adds.
func mirrorVolumeCR() *meshstorv1.MeshStorVolume {
	volumeCR := gateVolumeCR(1, 1)
	volumeCR.Spec.ReplicaCount = 2

	return volumeCR
}

// patchIntegration stubs the re-add path around IntegrateNonEmptyPartitions:
// the device scan holds the running array and its local member, the mount table
// is empty, a stop does nothing, the split-brain check lets every copy through,
// and ReAddPartitionsToMDDevice records the partitions it would add.
func patchIntegration(t *testing.T) *[]blkid.DeviceInfo {
	t.Helper()
	added := &[]blkid.DeviceInfo{}
	withFakeMountPoints(t, nil)
	patchSplitBrainHold(t, nil, false)
	patches := gomonkey.ApplyFunc(devicecache.GetDevices,
		func(_ context.Context) ([]blkid.DeviceInfo, error) {
			return []blkid.DeviceInfo{healthyMDDevice(), candidateWithUUID(uuidA)}, nil
		})
	patches.ApplyFunc(mdraid.Stop, func(_ context.Context, _ string) error { return nil })
	patches.ApplyFunc(ReAddPartitionsToMDDevice,
		func(_ context.Context, _ string, _ string, _ string, partitions []blkid.DeviceInfo) error {
			*added = append(*added, partitions...)

			return nil
		})
	t.Cleanup(patches.Reset)

	return added
}

func integrateReconnectedRemote(volumeLock *volumelock.Map, volumeCR *meshstorv1.MeshStorVolume) {
	healthy := map[string]blkid.DeviceInfo{healthyMDDevice().MDUUID: healthyMDDevice()}

	IntegrateNonEmptyPartitions(context.Background(), &fakeSplitBrainClient{volumeCR: volumeCR}, volumeLock, []blkid.DeviceInfo{reconnectedRemote()}, "node-this",
		[]meshstorv1.MeshStorVolume{*volumeCR}, healthy, nil)
}

// A member at or behind the running array is the ordinary reconnect: it is
// re-added and catches up from the array.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestIntegrateNonEmptyPartitionsReAddsAMemberAtOrBehindTheArray(t *testing.T) {
	for _, events := range []int{100, 99} {
		t.Run(fmt.Sprintf("events %d", events), func(t *testing.T) {
			volumeCR := mirrorVolumeCR()
			added := patchIntegration(t)
			patchExamine(t, map[string]blkid.MDSuperblock{uuidA: memberWithEvents(100), uuidB: memberWithEvents(events)})

			integrateReconnectedRemote(&volumelock.Map{}, volumeCR)
			if len(*added) != 1 || (*added)[0].PartitionUUID != uuidB {
				t.Fatalf("added = %+v, want the reconnected remote", *added)
			}
		})
	}
}

// THE udev repro on the reconciler path: the running array was auto-assembled
// from the stale local member and the reconnected remote carries more events.
// Re-adding would rebuild the fresh copy from stale data, so the member stays
// out until NodeStageVolume or NodePublishVolume starts from it.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestIntegrateNonEmptyPartitionsDoesNotReAddAFresherMember(t *testing.T) {
	volumeCR := mirrorVolumeCR()
	added := patchIntegration(t)
	patchExamine(t, map[string]blkid.MDSuperblock{uuidA: memberWithEvents(100), uuidB: memberWithEvents(105)})

	integrateReconnectedRemote(&volumelock.Map{}, volumeCR)
	if len(*added) != 0 {
		t.Fatalf("added = %+v, want no re-add into the stale array", *added)
	}
}

// A stall on the column's complete member leaves the member md was still
// rebuilding ahead of the md array started from the complete one. It holds no
// complete copy, so it is re-added (the re-add wipes a cut copy before its
// pin), not held out.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestIntegrateNonEmptyPartitionsReAddsARebuildingMemberAhead(t *testing.T) {
	for _, featureMap := range []uint64{0x3, 0x83} { // first rebuild, cut catch-up
		t.Run(fmt.Sprintf("feature map %#x", featureMap), func(t *testing.T) {
			volumeCR := mirrorVolumeCR()
			added := patchIntegration(t)
			rebuilding := memberWithEvents(105)
			rebuilding.RecoveryOffset, rebuilding.FeatureMap = true, featureMap
			patchExamine(t, map[string]blkid.MDSuperblock{uuidA: memberWithEvents(100), uuidB: rebuilding})

			integrateReconnectedRemote(&volumelock.Map{}, volumeCR)
			if len(*added) != 1 || (*added)[0].PartitionUUID != uuidB {
				t.Fatalf("added = %+v, want the remote partition being rebuilt", *added)
			}
		})
	}
}

// Unreadable or unknown events on either side fail closed: no re-add, the next
// tick retries. An unknown counter is a sentinel below every real one, so the
// comparison must not treat it as "behind".
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestIntegrateNonEmptyPartitionsSkipsWhenEventsAreUnreadable(t *testing.T) {
	for name, readings := range map[string]map[string]blkid.MDSuperblock{
		"array member unreadable": {uuidB: memberWithEvents(105)},
		"candidate unreadable":    {uuidA: memberWithEvents(100)},
		"array member unknown":    {uuidA: memberWithEvents(blkid.EventsUnknown), uuidB: memberWithEvents(105)},
		"candidate unknown":       {uuidA: memberWithEvents(100), uuidB: memberWithEvents(blkid.EventsUnknown)},
	} {
		t.Run(name, func(t *testing.T) {
			volumeCR := mirrorVolumeCR()
			added := patchIntegration(t)
			patchExamine(t, readings)

			integrateReconnectedRemote(&volumelock.Map{}, volumeCR)
			if len(*added) != 0 {
				t.Fatalf("added = %+v, want none", *added)
			}
		})
	}
}
