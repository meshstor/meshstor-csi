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
// the device scan holds the running array's local member, the mount table is
// empty, the split-brain check lets every copy through, and
// ReAddPartitionsToMDDevice records the partitions it would add.
func patchIntegration(t *testing.T) *[]blkid.DeviceInfo {
	t.Helper()
	added := &[]blkid.DeviceInfo{}
	withFakeMountPoints(t, nil)
	patchSplitBrainHold(t, nil, false)
	patches := gomonkey.ApplyFunc(devicecache.GetDevices,
		func(_ context.Context) ([]blkid.DeviceInfo, error) {
			return []blkid.DeviceInfo{candidateWithUUID(uuidA)}, nil
		})
	patches.ApplyFunc(ReAddPartitionsToMDDevice,
		func(_ context.Context, _ string, _ string, _ string, partitions []blkid.DeviceInfo) error {
			*added = append(*added, partitions...)

			return nil
		})
	t.Cleanup(patches.Reset)

	return added
}

func integrateReconnectedRemote(volumeLock *volumelock.Map, volumeCR *meshstorv1.MeshStorVolume) map[string][]blkid.DeviceInfo {
	healthy := map[string]blkid.DeviceInfo{healthyMDDevice().MDUUID: healthyMDDevice()}

	return IntegrateNonEmptyPartitions(context.Background(), &fakeSplitBrainClient{volumeCR: volumeCR}, volumeLock, []blkid.DeviceInfo{reconnectedRemote()}, "node-this",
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

			assemble := integrateReconnectedRemote(&volumelock.Map{}, volumeCR)
			if len(*added) != 1 || (*added)[0].PartitionUUID != uuidB {
				t.Fatalf("added = %+v, want the reconnected remote", *added)
			}
			if len(assemble) != 0 {
				t.Fatalf("assemble = %v, want nothing queued", assemble)
			}
		})
	}
}

// THE udev repro on the reconciler path: the running array was auto-assembled
// from the stale local member and the reconnected remote carries more events.
// Re-adding would rebuild the fresh copy from stale data, so the member is
// queued for a gated reassembly, which stops the stale array first.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestIntegrateNonEmptyPartitionsQueuesAFresherMemberForGatedReassembly(t *testing.T) {
	volumeCR := mirrorVolumeCR()
	added := patchIntegration(t)
	patchExamine(t, map[string]blkid.MDSuperblock{uuidA: memberWithEvents(100), uuidB: memberWithEvents(105)})

	assemble := integrateReconnectedRemote(&volumelock.Map{}, volumeCR)
	if len(*added) != 0 {
		t.Fatalf("added = %+v, want no re-add into the stale array", *added)
	}
	queued := assemble[volumeCR.Name]
	if len(queued) != 1 || queued[0].PartitionUUID != uuidB {
		t.Fatalf("assemble[%s] = %+v, want the fresher remote queued", volumeCR.Name, queued)
	}
}

// A stall on the column's complete member leaves the member md was still
// rebuilding ahead of the md array started from the complete one. It holds no
// complete copy, so it is re-added (the re-add wipes a cut copy before its
// pin), neither held out nor queued for a reassembly.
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

			assemble := integrateReconnectedRemote(&volumelock.Map{}, volumeCR)
			if len(*added) != 1 || (*added)[0].PartitionUUID != uuidB {
				t.Fatalf("added = %+v, want the remote partition being rebuilt", *added)
			}
			if len(assemble) != 0 {
				t.Fatalf("assemble = %v, want nothing queued", assemble)
			}
		})
	}
}

// Unreadable or unknown events on either side fail closed: no re-add, no
// reassembly, the next tick retries. An unknown counter is a sentinel below
// every real one, so the comparison must not treat it as "behind".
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

			assemble := integrateReconnectedRemote(&volumelock.Map{}, volumeCR)
			if len(*added) != 0 || len(assemble) != 0 {
				t.Fatalf("added = %+v, assemble = %v, want both untouched", *added, assemble)
			}
		})
	}
}
