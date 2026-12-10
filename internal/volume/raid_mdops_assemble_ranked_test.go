// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/mdraid"
	"github.com/meshstor/meshstor-csi/internal/volume"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

// Candidates of the ranked assembly tests, named as the node sees them: column
// 1 on the first drive of each node, column 2 on the second.
const (
	columnOneLocal   = "nvme0n1p1"
	columnOneRemote  = "nvme1c0n1p1"
	columnTwoLocal   = "nvme0n2p1"
	columnTwoRemote  = "nvme1c0n2p1"
	assembleNodeID   = "ms-01-03"
	assembleCopies   = 2
	assembleVolumeID = "vol"
	plainMDName      = "md101" // the first name the fixture hands out
)

// assembleCall is one mdadm --assemble the assembly ran.
type assembleCall struct {
	mdDeviceName string
	paths        []string
	force        bool
}

// rankedFixture is what the ranked assembly tests read back: the CR each
// GetVolume returns a copy of, the mdadm --assemble calls and the md arrays
// given a rank write.
type rankedFixture struct {
	volumeCR   *meshstorv1.MeshStorVolume
	calls      []assembleCall
	rankWrites []string
}

// patchRankedAssembly lays a formatted CR, numbered md device names, recorded
// mdadm calls and rank writes over assembleSuperblocks.
func patchRankedAssembly(t *testing.T, volumeCR *meshstorv1.MeshStorVolume, readings map[string]blkid.MDSuperblock) *rankedFixture {
	t.Helper()
	assembleSuperblocks(t, readings)
	fixture := &rankedFixture{volumeCR: volumeCR}
	mdDeviceNumber := 100
	patches := gomonkey.ApplyMethodFunc(&k8s.Client{}, "GetVolume", func(_ context.Context, _ string) (*meshstorv1.MeshStorVolume, error) {
		return fixture.volumeCR.DeepCopy(), nil
	})
	patches.ApplyFunc(mdraid.CalculateNextDeviceName, func(_ string) string {
		mdDeviceNumber++

		return fmt.Sprintf("md%d", mdDeviceNumber)
	})
	patches.ApplyFunc(mdraid.Assemble, func(_ context.Context, mdDeviceName string, partitionPaths []string, force bool) error {
		fixture.calls = append(fixture.calls, assembleCall{mdDeviceName: mdDeviceName, paths: slices.Clone(partitionPaths), force: force})

		return nil
	})
	patches.ApplyMethodFunc(&k8s.Client{}, "BumpObservedGenerations", func(_ context.Context, _ string, _ string, mdDeviceName string, _ bool) error {
		fixture.rankWrites = append(fixture.rankWrites, mdDeviceName)

		return nil
	})
	t.Cleanup(patches.Reset)

	return fixture
}

// formattedVolumeCR is a formatted volume owned by this node.
func formattedVolumeCR(replicaCount, stripeWidth int, entries ...meshstorv1.MeshStorVolumePartition) *meshstorv1.MeshStorVolume {
	now := metav1.Now()
	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Name = assembleVolumeID
	volumeCR.Spec.ReplicaCount = replicaCount
	volumeCR.Spec.StripeWidth = stripeWidth
	volumeCR.Spec.FormattedAt = &now
	volumeCR.Status.NodeName = assembleNodeID
	volumeCR.Status.Partitions = entries

	return volumeCR
}

// rankedEntry is a Synced CR entry of the candidate, recorded in the column at
// the generation.
func rankedEntry(partitionName string, column int, generation int64) meshstorv1.MeshStorVolumePartition {
	return meshstorv1.MeshStorVolumePartition{
		NodeID: "node-" + partitionName, NVMEoFNamespaceID: 1, State: k8s.StateSynced,
		PartitionUUID: "uuid-" + partitionName, Column: &column, Generation: &generation,
	}
}

// rankedDevices are candidates whose device name keys their reading and whose
// partition UUID keys their CR entry.
func rankedDevices(partitionNames ...string) []blkid.DeviceInfo {
	devices := make([]blkid.DeviceInfo, 0, len(partitionNames))
	for _, partitionName := range partitionNames {
		devices = append(devices, blkid.DeviceInfo{Name: partitionName, PartitionUUID: "uuid-" + partitionName, MDUUID: testAssembleMDUUID})
	}

	return devices
}

func devicePaths(partitionNames ...string) []string {
	paths := make([]string, 0, len(partitionNames))
	for _, partitionName := range partitionNames {
		paths = append(paths, "/dev/"+partitionName)
	}

	return paths
}

// completeReading is a complete member in the slot of a stripeWidth-wide md
// array of two copies.
func completeReading(slot, events, stripeWidth int) blkid.MDSuperblock {
	return blkid.MDSuperblock{
		Events: events, Role: fmt.Sprintf("Active device %d", slot),
		RaidDisks: assembleCopies * stripeWidth, Copies: assembleCopies, FeatureMap: 0x1,
	}
}

// halfRebuiltReading is a member of the slot whose first rebuild never ended.
func halfRebuiltReading(slot, events, stripeWidth int) blkid.MDSuperblock {
	reading := completeReading(slot, events, stripeWidth)
	reading.RecoveryOffset, reading.FeatureMap = true, featureFirstRebuild

	return reading
}

// atReplicaCount moves readings written for two slots a column to the same
// place in a column of the md array the replicaCount builds.
func atReplicaCount(readings map[string]blkid.MDSuperblock, replicaCount, stripeWidth int) {
	copies := max(replicaCount, assembleCopies)
	for partitionName, reading := range readings {
		slot := reading.GetSuperblockSlot()
		reading.Role = fmt.Sprintf("Active device %d", slot/assembleCopies*copies+slot%assembleCopies)
		reading.RaidDisks, reading.Copies = copies*stripeWidth, copies
		readings[partitionName] = reading
	}
}

func assembleFrom(candidates []blkid.DeviceInfo) (string, error) {
	return volume.AssembleMDDevice(context.Background(), &k8s.Client{}, assembleNodeID, assembleVolumeID, "md", "internal", nil, candidates)
}

// assertCalls fails unless the mdadm --assemble calls are want, in order.
func assertCalls(t *testing.T, got []assembleCall, want ...assembleCall) {
	t.Helper()
	if !slices.EqualFunc(got, want, func(gotCall, wantCall assembleCall) bool {
		return gotCall.mdDeviceName == wantCall.mdDeviceName && gotCall.force == wantCall.force && slices.Equal(gotCall.paths, wantCall.paths)
	}) {
		t.Fatalf("mdadm --assemble calls = %+v, want %+v", got, want)
	}
}

// stalledColumnState is a volume whose column 1 lost its only complete
// partition, the remote one, to a stall while the local one was being rebuilt:
// md kept writing the local partition's superblock, which ends lead events
// ahead. Two columns wide, column 2 holds a pair that stopped with column 1.
func stalledColumnState(replicaCount, stripeWidth, lead int) (*meshstorv1.MeshStorVolume, map[string]blkid.MDSuperblock, []blkid.DeviceInfo) {
	entries := []meshstorv1.MeshStorVolumePartition{rankedEntry(columnOneLocal, 1, 2), rankedEntry(columnOneRemote, 1, 3)}
	readings := map[string]blkid.MDSuperblock{
		columnOneLocal:  halfRebuiltReading(0, 10+lead, stripeWidth),
		columnOneRemote: completeReading(1, 10, stripeWidth),
	}
	names := []string{columnOneLocal, columnOneRemote}
	if stripeWidth == 2 { //nolint:mnd // the raid10 shape
		entries = append(entries, rankedEntry(columnTwoLocal, 2, 3), rankedEntry(columnTwoRemote, 2, 3))
		readings[columnTwoLocal], readings[columnTwoRemote] = completeReading(2, 10, stripeWidth), completeReading(3, 10, stripeWidth)
		names = append(names, columnTwoLocal, columnTwoRemote)
	}
	atReplicaCount(readings, replicaCount, stripeWidth)

	return formattedVolumeCR(replicaCount, stripeWidth, entries...), readings, rankedDevices(names...)
}

// A stall on a column's last complete partition leaves the partition being
// rebuilt two or more events ahead. That partition holds no complete copy, and
// the gate requires each column's top-ranked complete partition: the md array
// starts from the complete partitions alone, at every replicaCount.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestAssembleMDDevice_StartsBesideAPartitionBeingRebuiltThatIsAhead(t *testing.T) {
	for _, replicaCount := range []int{1, 2, 3} {
		for _, stripeWidth := range []int{1, 2} {
			t.Run(fmt.Sprintf("rc%d_sw%d", replicaCount, stripeWidth), func(t *testing.T) {
				volumeCR, readings, candidates := stalledColumnState(replicaCount, stripeWidth, 3)
				fixture := patchRankedAssembly(t, volumeCR, readings)

				mdDeviceName, err := assembleFrom(candidates)
				if err != nil {
					t.Fatalf("AssembleMDDevice() returned error: %v", err)
				}
				want := devicePaths(columnOneRemote)
				if stripeWidth == 2 { //nolint:mnd // the raid10 shape
					want = devicePaths(columnOneRemote, columnTwoLocal, columnTwoRemote)
				}
				assertCalls(t, fixture.calls, assembleCall{mdDeviceName: plainMDName, paths: want})
				if mdDeviceName != plainMDName || !slices.Equal(fixture.rankWrites, []string{plainMDName}) {
					t.Fatalf("returned %q with rank writes %v, want %s for both", mdDeviceName, fixture.rankWrites, plainMDName)
				}
			})
		}
	}
}

// The complete partition at hand is not the column's top-ranked one, which is
// out of reach: it may be stale, and the gate fences the assembly whatever the
// partition being rebuilt reads. mdadm never runs and no rank is written.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestAssembleMDDevice_FencesWithoutTheTopRankedCompletePartition(t *testing.T) {
	for _, replicaCount := range []int{2, 3} {
		for _, stripeWidth := range []int{1, 2} {
			t.Run(fmt.Sprintf("rc%d_sw%d", replicaCount, stripeWidth), func(t *testing.T) {
				volumeCR, readings, candidates := stalledColumnState(replicaCount, stripeWidth, 3)
				lower := int64(2)
				volumeCR.Status.Partitions[1].Generation = &lower
				volumeCR.Status.Partitions = append(volumeCR.Status.Partitions, rankedEntry("nvme3c0n1p1", 1, 3))
				fixture := patchRankedAssembly(t, volumeCR, readings)

				_, err := assembleFrom(candidates)
				if !errors.Is(err, volume.ErrFreshnessFenced) {
					t.Fatalf("err = %v, want ErrFreshnessFenced", err)
				}
				assertCalls(t, fixture.calls)
				if len(fixture.rankWrites) != 0 {
					t.Fatalf("rank writes = %v, want none", fixture.rankWrites)
				}
			})
		}
	}
}
