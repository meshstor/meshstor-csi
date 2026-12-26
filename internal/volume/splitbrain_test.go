// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume //nolint:testpackage // patches the superblock reads and the member examine behind HoldSplitBrainCopy

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/mdraid"
	"github.com/meshstor/meshstor-csi/internal/volumeid"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/pkg/csilog"
)

const (
	splitBrainVolume    = "pvc-00b37c01-6223-44a4-9b2a-07d927c803a7"
	splitBrainU1        = "77777701-1111-44a4-9b2a-07d927c803a7"
	splitBrainU2        = "77777701-2222-44a4-9b2a-07d927c803a7"
	splitBrainNodeA     = "node-a"
	splitBrainNodeB     = "node-b"
	splitBrainPartition = "nvme0n1p1"
	splitBrainMDName    = "md127"
	splitBrainMember    = "nvme1n1p1"
	splitBrainRuleL     = "it was the last copy of its mirror column"
	splitBrainRuleE     = "its events counter is ahead of the running md array"
)

// The hold is handed the real client in Tasks 5 and 6.
var _ SplitBrainClient = (*k8s.Client)(nil)

var errSplitBrainFake = errors.New("fake failure")

// fakeSplitBrainClient serves one msvol, records each move and event, and
// applies a move to its msvol the way QuarantineVolumePartition does.
type fakeSplitBrainClient struct {
	volumeCR      *meshstorv1.MeshStorVolume
	getErr        error
	moveErr       error
	racingHold    bool // another hold moves the entry between this hold's read and its move
	dropEvents    bool
	moves         []string
	events        []string
	eventMessages []string
}

func (f *fakeSplitBrainClient) GetVolume(_ context.Context, _ string) (*meshstorv1.MeshStorVolume, error) {
	if f.getErr != nil {
		return nil, f.getErr
	}

	return f.volumeCR.DeepCopy(), nil
}

func (f *fakeSplitBrainClient) QuarantineVolumePartition(_ context.Context, _ string, nodeID string, partitionUUID string) (bool, error) {
	f.moves = append(f.moves, nodeID+" "+partitionUUID)
	if f.moveErr != nil {
		return false, f.moveErr
	}
	if f.racingHold {
		f.addRecord(nodeID, partitionUUID)
		f.removeEntry(nodeID, partitionUUID)
	}
	if f.hasRecord(nodeID, partitionUUID) {
		return false, nil
	}
	if !f.hasEntry(nodeID, partitionUUID) {
		return false, k8s.ErrQuarantineEntryNotFound
	}
	f.addRecord(nodeID, partitionUUID)
	f.removeEntry(nodeID, partitionUUID)

	return true, nil
}

func (f *fakeSplitBrainClient) RecordVolumeClaimEvent(_ context.Context, volumeID string, nodeID string, eventType string, reason string, message string) {
	if f.dropEvents {
		return
	}
	f.events = append(f.events, fmt.Sprintf("%s %s %s %s", volumeID, nodeID, eventType, reason))
	f.eventMessages = append(f.eventMessages, message)
}

func (f *fakeSplitBrainClient) addRecord(nodeID string, partitionUUID string) {
	f.volumeCR.Status.QuarantinedPartitions = append(f.volumeCR.Status.QuarantinedPartitions, splitBrainEntry(nodeID, partitionUUID, k8s.StateSplitBrain))
}

func (f *fakeSplitBrainClient) removeEntry(nodeID string, partitionUUID string) {
	f.volumeCR.Status.Partitions = slices.DeleteFunc(f.volumeCR.Status.Partitions, func(entry meshstorv1.MeshStorVolumePartition) bool {
		return entry.NodeID == nodeID && entry.PartitionUUID == partitionUUID
	})
}

func (f *fakeSplitBrainClient) hasEntry(nodeID string, partitionUUID string) bool {
	return slices.ContainsFunc(f.volumeCR.Status.Partitions, func(entry meshstorv1.MeshStorVolumePartition) bool {
		return entry.NodeID == nodeID && entry.PartitionUUID == partitionUUID
	})
}

func (f *fakeSplitBrainClient) hasRecord(nodeID string, partitionUUID string) bool {
	return slices.ContainsFunc(f.volumeCR.Status.QuarantinedPartitions, func(record meshstorv1.MeshStorVolumePartition) bool {
		return record.NodeID == nodeID && record.PartitionUUID == partitionUUID
	})
}

// splitBrainFixture is what the hold reads from the devices: each device's
// superblock by name, the holders, the md array lookup (nil mdDevice: no md
// array on node-a), and the scan behind the running md array's in-sync member.
// warnings holds each warning the hold logs, its fields after the message.
type splitBrainFixture struct {
	client      *fakeSplitBrainClient
	partition   *blkid.DeviceInfo
	readings    map[string]blkid.MDSuperblock
	rereadErr   error
	examineErr  map[string]error
	holders     map[string][]string
	mdDevice    *blkid.DeviceInfo
	mdErr       error
	rereads     int
	mdLookups   int
	memberReads int
	warnings    []string
}

// lastOfColumn is a raid1 copy that saw its partner fail and ran alone.
func lastOfColumn() blkid.MDSuperblock {
	return blkid.MDSuperblock{Events: 42, Role: "Active device 1", ArrayState: ".A", RaidDisks: 2, Copies: 2}
}

// notLastOfColumn is the same copy while its partner was still active.
func notLastOfColumn(events int) blkid.MDSuperblock {
	return blkid.MDSuperblock{Events: events, Role: "Active device 1", ArrayState: "AA", RaidDisks: 2, Copies: 2}
}

func splitBrainEntry(nodeID string, partitionUUID string, state string) meshstorv1.MeshStorVolumePartition {
	return meshstorv1.MeshStorVolumePartition{NodeID: nodeID, PartitionUUID: partitionUUID, State: state}
}

// newSplitBrainFixture is node-a's local partition u1 outside the md array,
// with its Missing entry beside node-b's Synced u2, reading last of its column.
func newSplitBrainFixture(t *testing.T) *splitBrainFixture {
	t.Helper()
	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Name = splitBrainVolume
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		splitBrainEntry(splitBrainNodeA, splitBrainU1, k8s.StateMissing),
		splitBrainEntry(splitBrainNodeB, splitBrainU2, k8s.StateSynced),
	}
	fixture := &splitBrainFixture{
		client:     &fakeSplitBrainClient{volumeCR: volumeCR},
		partition:  &blkid.DeviceInfo{Name: splitBrainPartition, ParentName: "nvme0n1", PartitionUUID: splitBrainU1, MDUUID: volumeid.GetMDDeviceUUID(splitBrainVolume)},
		readings:   map[string]blkid.MDSuperblock{splitBrainPartition: lastOfColumn(), splitBrainMember: notLastOfColumn(42)},
		examineErr: map[string]error{},
		holders:    map[string][]string{},
	}

	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	patches.ApplyFunc(csilog.LogWarningS, func(_ context.Context, message string, keysAndValues ...any) {
		fixture.warnings = append(fixture.warnings, fmt.Sprintf("%s %v", message, keysAndValues))
	})
	patches.ApplyFunc(blkid.GetDeviceHolders, func(deviceName string, _ bool) []string {
		return fixture.holders[deviceName]
	})
	patches.ApplyMethod(reflect.TypeFor[*blkid.DeviceInfo](), "RereadMDSuperblock",
		func(device *blkid.DeviceInfo, _ context.Context) (blkid.MDSuperblock, error) {
			fixture.rereads++
			if fixture.rereadErr != nil {
				return blkid.MDSuperblock{Events: blkid.EventsUnknown}, fixture.rereadErr
			}

			return fixture.readings[device.Name], nil
		})
	// The candidate's examine stands for the memo the reread leaves behind.
	patches.ApplyMethod(reflect.TypeFor[*blkid.DeviceInfo](), "ExamineMDSuperblock",
		func(device *blkid.DeviceInfo, _ context.Context) (blkid.MDSuperblock, error) {
			if device.Name == splitBrainMember {
				fixture.memberReads++
			}

			return fixture.readings[device.Name], fixture.examineErr[device.Name]
		})
	patches.ApplyFunc(devicecache.GetDevices, func(_ context.Context) ([]blkid.DeviceInfo, error) {
		return []blkid.DeviceInfo{{Name: splitBrainMember, ParentName: "nvme1n1", PartitionUUID: splitBrainU2, MDUUID: volumeid.GetMDDeviceUUID(splitBrainVolume)}}, nil
	})
	patches.ApplyFunc(FindMDDeviceByVolumeID, func(_ context.Context, _ string) (*blkid.DeviceInfo, error) {
		fixture.mdLookups++
		if fixture.mdErr != nil {
			return nil, fixture.mdErr
		}
		if fixture.mdDevice == nil {
			return nil, ErrMDDeviceNotFound
		}

		return fixture.mdDevice, nil
	})

	return fixture
}

// runningMDDevice is the md array of the volume running on node-a, with one in-sync member.
func runningMDDevice() *blkid.DeviceInfo {
	return &blkid.DeviceInfo{
		Name:       splitBrainMDName,
		DeviceType: blkid.TypeMD1,
		MDUUID:     volumeid.GetMDDeviceUUID(splitBrainVolume),
		MDMembers:  map[string]string{splitBrainMember: mdraid.MemberStateInSync},
	}
}

func (fixture *splitBrainFixture) hold() bool {
	return HoldSplitBrainCopy(context.Background(), fixture.client, splitBrainVolume, splitBrainNodeA, fixture.partition)
}

func (fixture *splitBrainFixture) assertNoMoveNoEvent(t *testing.T) {
	t.Helper()
	if len(fixture.client.moves) != 0 || len(fixture.client.events) != 0 {
		t.Fatalf("moves = %v, events = %v, want neither", fixture.client.moves, fixture.client.events)
	}
}

// quarantineLogs returns the warnings that report a quarantine.
func (fixture *splitBrainFixture) quarantineLogs() []string {
	return slices.DeleteFunc(slices.Clone(fixture.warnings), func(warning string) bool {
		return !strings.HasPrefix(warning, "quarantined a partition")
	})
}

// assertOneQuarantineLog checks the single quarantine line in the driver log and that it names the partition,
// the node and the rule: the PVC event expires, the log line stays.
func (fixture *splitBrainFixture) assertOneQuarantineLog(t *testing.T, holderNode string, why string) {
	t.Helper()
	logs := fixture.quarantineLogs()
	if len(logs) != 1 {
		t.Fatalf("quarantine log lines = %q, want one", logs)
	}
	for _, want := range []string{splitBrainU1, holderNode, why} {
		if !strings.Contains(logs[0], want) {
			t.Fatalf("quarantine log line %q lacks %q", logs[0], want)
		}
	}
}

// assertQuarantineReported checks the single Warning event on the PVC, that its message names the node and the
// rule and says to check the data before a removal, and the single quarantine line in the driver log.
func (fixture *splitBrainFixture) assertQuarantineReported(t *testing.T, holderNode string, why string) {
	t.Helper()
	fixture.assertOneQuarantineLog(t, holderNode, why)
	wantEvent := fmt.Sprintf("%s %s %s %s", splitBrainVolume, splitBrainNodeA, corev1.EventTypeWarning, splitBrainEventReason)
	if !slices.Equal(fixture.client.events, []string{wantEvent}) {
		t.Fatalf("events = %v, want [%s]", fixture.client.events, wantEvent)
	}
	message := fixture.client.eventMessages[0]
	checkFirst := "first check its data and copy out what you need"
	cleanup := "meshstor-cleanup --apply --force on node " + holderNode
	for _, want := range []string{splitBrainU1, "node " + holderNode, why, checkFirst, cleanup} {
		if !strings.Contains(message, want) {
			t.Fatalf("event message %q lacks %q", message, want)
		}
	}
	if strings.Index(message, checkFirst) > strings.Index(message, cleanup) {
		t.Fatalf("event message %q names the cleanup before the check of the data", message)
	}
}

//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestHoldSplitBrainCopy_LastMovesAndPostsEventOnce(t *testing.T) {
	fixture := newSplitBrainFixture(t)

	if !fixture.hold() {
		t.Fatal("hold = false, want the last copy of its column held")
	}
	wantMove := splitBrainNodeA + " " + splitBrainU1
	if !slices.Equal(fixture.client.moves, []string{wantMove}) {
		t.Fatalf("moves = %v, want [%s]", fixture.client.moves, wantMove)
	}
	fixture.assertQuarantineReported(t, splitBrainNodeA, splitBrainRuleL)

	if !fixture.hold() {
		t.Fatal("second hold = false, want the quarantined copy held")
	}
	if len(fixture.client.moves) != 1 || len(fixture.client.events) != 1 || len(fixture.quarantineLogs()) != 1 {
		t.Fatalf("after the second call: moves = %v, events = %v, quarantine log lines = %q, want no new move, event or line",
			fixture.client.moves, fixture.client.events, fixture.quarantineLogs())
	}
}

//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestHoldSplitBrainCopy_QuarantinedHolds(t *testing.T) {
	fixture := newSplitBrainFixture(t)
	fixture.client.volumeCR.Status.Partitions = fixture.client.volumeCR.Status.Partitions[1:]
	fixture.client.volumeCR.Status.QuarantinedPartitions = []meshstorv1.MeshStorVolumePartition{splitBrainEntry(splitBrainNodeA, splitBrainU1, k8s.StateSplitBrain)}

	if !fixture.hold() {
		t.Fatal("hold = false, want a quarantined partition held")
	}
	if fixture.rereads != 0 {
		t.Fatalf("rereads = %d, want none for a quarantined partition", fixture.rereads)
	}
	fixture.assertNoMoveNoEvent(t)
}

//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestHoldSplitBrainCopy_HeldPartitionIsNotJudged(t *testing.T) {
	fixture := newSplitBrainFixture(t)
	fixture.holders[splitBrainPartition] = []string{splitBrainMDName}

	if fixture.hold() {
		t.Fatal("hold = true, want a partition an md array holds left alone")
	}
	if fixture.rereads != 0 {
		t.Fatalf("rereads = %d, want none for a held partition", fixture.rereads)
	}
	fixture.assertNoMoveNoEvent(t)
}

//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestHoldSplitBrainCopy_QuarantinedHeldPartitionHolds(t *testing.T) {
	fixture := newSplitBrainFixture(t)
	fixture.client.volumeCR.Status.Partitions = fixture.client.volumeCR.Status.Partitions[1:]
	fixture.client.volumeCR.Status.QuarantinedPartitions = []meshstorv1.MeshStorVolumePartition{splitBrainEntry(splitBrainNodeA, splitBrainU1, k8s.StateSplitBrain)}
	fixture.holders[splitBrainPartition] = []string{splitBrainMDName}

	if !fixture.hold() {
		t.Fatal("hold = false, want a quarantined partition held even with a holder")
	}
}

//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestHoldSplitBrainCopy_NotLastProceeds(t *testing.T) {
	fixture := newSplitBrainFixture(t)
	fixture.readings[splitBrainPartition] = notLastOfColumn(42)

	if fixture.hold() {
		t.Fatal("hold = true, want a copy whose partner was active to proceed")
	}
	fixture.assertNoMoveNoEvent(t)
}

//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestHoldSplitBrainCopy_EmptyProceeds(t *testing.T) {
	for _, events := range []int{blkid.EventsNone, 0} {
		t.Run(fmt.Sprintf("events %d", events), func(t *testing.T) {
			fixture := newSplitBrainFixture(t)
			reading := lastOfColumn()
			reading.Events = events
			fixture.readings[splitBrainPartition] = reading

			if fixture.hold() {
				t.Fatal("hold = true, want a partition with no data to proceed")
			}
			fixture.assertNoMoveNoEvent(t)
		})
	}
}

//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestHoldSplitBrainCopy_UnreadableHolds(t *testing.T) {
	fixture := newSplitBrainFixture(t)
	fixture.rereadErr = blkid.ErrSuperblockUnreadable

	if !fixture.hold() {
		t.Fatal("hold = false, want an unreadable superblock held")
	}
	fixture.assertNoMoveNoEvent(t)
}

//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestHoldSplitBrainCopy_UndecidableHolds(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(reading *blkid.MDSuperblock)
	}{
		{"unknown events counter", func(reading *blkid.MDSuperblock) { reading.Events = blkid.EventsUnknown }},
		{"no array state", func(reading *blkid.MDSuperblock) { reading.ArrayState = "" }},
		{"an unknown array state character", func(reading *blkid.MDSuperblock) { reading.ArrayState = "?A" }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fixture := newSplitBrainFixture(t)
			reading := lastOfColumn()
			test.mutate(&reading)
			fixture.readings[splitBrainPartition] = reading

			if !fixture.hold() {
				t.Fatal("hold = false, want an undecidable reading held")
			}
			fixture.assertNoMoveNoEvent(t)
		})
	}
}

//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestHoldSplitBrainCopy_ForeignArrayProceeds(t *testing.T) {
	fixture := newSplitBrainFixture(t)
	fixture.partition.MDUUID = "77777801-0000-4000-8000-000000000001"

	if fixture.hold() {
		t.Fatal("hold = true, want another md array's partition left to the site's own checks")
	}
	fixture.assertNoMoveNoEvent(t)
}

//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestHoldSplitBrainCopy_VolumeDeletingProceeds(t *testing.T) {
	fixture := newSplitBrainFixture(t)
	fixture.client.volumeCR.Status.Phase = k8s.PhaseDeleting

	if fixture.hold() {
		t.Fatal("hold = true, want DeleteVolume's erase to proceed")
	}
	if fixture.rereads != 0 {
		t.Fatalf("rereads = %d, want none under DeleteVolume", fixture.rereads)
	}
	fixture.assertNoMoveNoEvent(t)
}

//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestHoldSplitBrainCopy_VolumeGoneProceeds(t *testing.T) {
	fixture := newSplitBrainFixture(t)
	fixture.client.getErr = status.Error(codes.NotFound, "meshstorvolumes not found")

	if fixture.hold() {
		t.Fatal("hold = true, want a partition of a gone msvol to proceed")
	}
	fixture.assertNoMoveNoEvent(t)
}

//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestHoldSplitBrainCopy_ReadFailsHolds(t *testing.T) {
	fixture := newSplitBrainFixture(t)
	fixture.client.getErr = status.Error(codes.Unavailable, "Failed to get volume CR")

	if !fixture.hold() {
		t.Fatal("hold = false, want a failed msvol read held")
	}
	fixture.assertNoMoveNoEvent(t)
}

// A copy of this volume with no entry on node-a is judged like any other: a
// last copy reaches the move, which refuses with no entry, so it is held with
// no record and no event; a copy that is neither last nor ahead proceeds. An
// import whose NQN names no node has no holder node and is judged the same.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestHoldSplitBrainCopy_NoEntryHoldsOnlyALastCopy(t *testing.T) {
	for _, test := range []struct {
		name      string
		nqn       string
		reading   blkid.MDSuperblock
		wantHold  bool
		wantMoves int
	}{
		{"last copy", "", lastOfColumn(), true, 1},
		{"not last", "", notLastOfColumn(42), false, 0},
		{"last copy whose NQN names no node", blkid.NVMEoFSubsystemPrefix + ":tcp:" + splitBrainNodeB, lastOfColumn(), true, 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newSplitBrainFixture(t)
			fixture.client.volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
				splitBrainEntry(splitBrainNodeB, splitBrainU1, k8s.StateSynced),
				splitBrainEntry(splitBrainNodeB, splitBrainU2, k8s.StateSynced),
			}
			fixture.partition.NVMEoFQualifiedName = test.nqn
			fixture.readings[splitBrainPartition] = test.reading

			if fixture.hold() != test.wantHold {
				t.Fatalf("hold = %v, want %v", !test.wantHold, test.wantHold)
			}
			if len(fixture.client.moves) != test.wantMoves {
				t.Fatalf("moves = %v, want %d", fixture.client.moves, test.wantMoves)
			}
			if len(fixture.client.volumeCR.Status.QuarantinedPartitions) != 0 || len(fixture.client.events) != 0 {
				t.Fatalf("records = %v, events = %v, want neither for a copy with no entry", fixture.client.volumeCR.Status.QuarantinedPartitions, fixture.client.events)
			}
		})
	}
}

//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestHoldSplitBrainCopy_BlankWithoutEntryProceeds(t *testing.T) {
	fixture := newSplitBrainFixture(t)
	fixture.client.volumeCR.Status.Partitions = fixture.client.volumeCR.Status.Partitions[1:]
	fixture.readings[splitBrainPartition] = blkid.MDSuperblock{Events: blkid.EventsNone}

	if fixture.hold() {
		t.Fatal("hold = true, want a blank partition with no entry to proceed")
	}
	fixture.assertNoMoveNoEvent(t)
}

//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestHoldSplitBrainCopy_RemoteEntryResolvedByNQN(t *testing.T) {
	fixture := newSplitBrainFixture(t)
	fixture.partition.NVMEoFQualifiedName = blkid.NVMEoFSubsystemPrefix + ":tcp:" + splitBrainNodeB + ":" + splitBrainNodeA
	fixture.client.volumeCR.Status.Partitions = append(fixture.client.volumeCR.Status.Partitions, splitBrainEntry(splitBrainNodeB, splitBrainU1, k8s.StateMissing))

	if !fixture.hold() {
		t.Fatal("hold = false, want node-b's last copy held")
	}
	wantMove := splitBrainNodeB + " " + splitBrainU1
	if !slices.Equal(fixture.client.moves, []string{wantMove}) {
		t.Fatalf("moves = %v, want [%s]", fixture.client.moves, wantMove)
	}
	fixture.assertQuarantineReported(t, splitBrainNodeB, splitBrainRuleL)
}

//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestHoldSplitBrainCopy_RefusedMoveHolds(t *testing.T) {
	fixture := newSplitBrainFixture(t)
	fixture.client.moveErr = k8s.ErrQuarantineLastEntry

	if !fixture.hold() {
		t.Fatal("hold = false, want a refused move held")
	}
	if len(fixture.client.moves) != 1 || len(fixture.client.events) != 0 {
		t.Fatalf("moves = %v, events = %v, want one refused move and no event", fixture.client.moves, fixture.client.events)
	}
}

// Another hold made the record after this hold read the msvol: the move finds
// it and reports nothing added, so the copy is held and no second event posted.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestHoldSplitBrainCopy_RacingHoldHoldsWithoutEvent(t *testing.T) {
	fixture := newSplitBrainFixture(t)
	fixture.client.racingHold = true

	if !fixture.hold() {
		t.Fatal("hold = false, want a copy another hold just quarantined held")
	}
	if len(fixture.client.moves) != 1 || len(fixture.client.events) != 0 || len(fixture.quarantineLogs()) != 0 {
		t.Fatalf("moves = %v, events = %v, quarantine log lines = %q, want one move that finds the record, no event and no line",
			fixture.client.moves, fixture.client.events, fixture.quarantineLogs())
	}
}

// A lost PVC event leaves the driver log line as the trace of the move.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestHoldSplitBrainCopy_EventFailureStillHolds(t *testing.T) {
	fixture := newSplitBrainFixture(t)
	fixture.client.dropEvents = true

	if !fixture.hold() {
		t.Fatal("hold = false, want the copy held when its event is lost")
	}
	if len(fixture.client.moves) != 1 || !fixture.client.hasRecord(splitBrainNodeA, splitBrainU1) {
		t.Fatalf("moves = %v, records = %v, want the move done", fixture.client.moves, fixture.client.volumeCR.Status.QuarantinedPartitions)
	}
	fixture.assertOneQuarantineLog(t, splitBrainNodeA, splitBrainRuleL)
}

//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestHoldSplitBrainCopy_AheadOfRunningArrayMoves(t *testing.T) {
	fixture := newSplitBrainFixture(t)
	fixture.mdDevice = runningMDDevice()
	fixture.readings[splitBrainPartition] = notLastOfColumn(50)
	fixture.readings[splitBrainMember] = notLastOfColumn(42)

	if !fixture.hold() {
		t.Fatal("hold = false, want a copy ahead of the running md array held")
	}
	if len(fixture.client.moves) != 1 {
		t.Fatalf("moves = %v, want one", fixture.client.moves)
	}
	fixture.assertQuarantineReported(t, splitBrainNodeA, splitBrainRuleE)
}

//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestHoldSplitBrainCopy_BehindRunningArrayProceeds(t *testing.T) {
	fixture := newSplitBrainFixture(t)
	fixture.mdDevice = runningMDDevice()
	fixture.readings[splitBrainPartition] = notLastOfColumn(42)
	fixture.readings[splitBrainMember] = notLastOfColumn(50)

	if fixture.hold() {
		t.Fatal("hold = true, want a copy behind the running md array to proceed")
	}
	if fixture.memberReads != 1 {
		t.Fatalf("member reads = %d, want the running md array compared once", fixture.memberReads)
	}
	fixture.assertNoMoveNoEvent(t)
}

//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestHoldSplitBrainCopy_NoRunningArrayIsRuleLOnly(t *testing.T) {
	fixture := newSplitBrainFixture(t)
	fixture.readings[splitBrainPartition] = notLastOfColumn(50)

	if fixture.hold() {
		t.Fatal("hold = true, want rule L alone to let a not-last copy proceed")
	}
	if fixture.mdLookups != 1 || fixture.memberReads != 0 {
		t.Fatalf("md array lookups = %d, member reads = %d, want one lookup and no comparison without a running md array", fixture.mdLookups, fixture.memberReads)
	}
	fixture.assertNoMoveNoEvent(t)
}

//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestHoldSplitBrainCopy_RecoveringAheadProceeds(t *testing.T) {
	fixture := newSplitBrainFixture(t)
	fixture.mdDevice = runningMDDevice()
	reading := notLastOfColumn(50)
	reading.RecoveryOffset = true
	fixture.readings[splitBrainPartition] = reading

	if fixture.hold() {
		t.Fatal("hold = true, want a copy with a recovery offset to proceed")
	}
	if fixture.mdLookups != 0 || fixture.memberReads != 0 {
		t.Fatalf("md array lookups = %d, member reads = %d, want neither for a copy that never was whole", fixture.mdLookups, fixture.memberReads)
	}
	fixture.assertNoMoveNoEvent(t)
}

//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestHoldSplitBrainCopy_SpareAheadProceeds(t *testing.T) {
	fixture := newSplitBrainFixture(t)
	fixture.mdDevice = runningMDDevice()
	fixture.readings[splitBrainPartition] = blkid.MDSuperblock{Events: 50, Role: "spare", ArrayState: "AA", RaidDisks: 2, Copies: 2}

	if fixture.hold() {
		t.Fatal("hold = true, want a copy with no role to proceed")
	}
	if fixture.mdLookups != 0 || fixture.memberReads != 0 {
		t.Fatalf("md array lookups = %d, member reads = %d, want neither for a copy that never was whole", fixture.mdLookups, fixture.memberReads)
	}
	fixture.assertNoMoveNoEvent(t)
}

//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestHoldSplitBrainCopy_EventsCompareFailsHolds(t *testing.T) {
	fixture := newSplitBrainFixture(t)
	fixture.mdDevice = runningMDDevice()
	fixture.readings[splitBrainPartition] = notLastOfColumn(50)
	fixture.examineErr[splitBrainMember] = errSplitBrainFake

	if !fixture.hold() {
		t.Fatal("hold = false, want a failed events comparison held")
	}
	fixture.assertNoMoveNoEvent(t)
}

// A failed md array lookup cannot tell rule L alone from rule E: the copy is
// held, and nothing is compared or moved.
//
//nolint:paralleltest // gomonkey rewrites process-global symbols; must not run in parallel
func TestHoldSplitBrainCopy_MDLookupFailsHolds(t *testing.T) {
	fixture := newSplitBrainFixture(t)
	fixture.mdErr = errSplitBrainFake
	fixture.readings[splitBrainPartition] = notLastOfColumn(50)

	if !fixture.hold() {
		t.Fatal("hold = false, want a failed md array lookup held")
	}
	if fixture.memberReads != 0 {
		t.Fatalf("member reads = %d, want no comparison without the md array", fixture.memberReads)
	}
	fixture.assertNoMoveNoEvent(t)
}
