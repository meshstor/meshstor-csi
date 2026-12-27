// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume //nolint:testpackage // uses shared unexported fixtures

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/mdraid"
	"github.com/meshstor/meshstor-csi/internal/volumelock"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

var errExpiryConflict = errors.New("conflict")

const (
	expiryOld   = 20 * time.Minute
	expiryYoung = 10 * time.Minute
)

// expiryMember is an in_sync member of the md array.
type expiryMember struct {
	name   string
	nodeID string
	column int
	slot   int
}

// expiryUUID is the partition UUID of nodeID's partition in column.
func expiryUUID(nodeID string, column int) string {
	return fmt.Sprintf("777777%02d-%04x-44a4-9b2a-07d927c803a7", column, nodeID[len(nodeID)-1])
}

func expiryEntry(nodeID string, column int, state string, age time.Duration) meshstorv1.MeshStorVolumePartition {
	updatedAt := metav1.Time{Time: time.Now().Add(-age)}

	return meshstorv1.MeshStorVolumePartition{
		NodeID: nodeID, PartitionUUID: expiryUUID(nodeID, column), NVMEoFNamespaceID: uint32(column), State: state, UpdatedAt: &updatedAt, //nolint:gosec // small test value
	}
}

// expiryCopy is a present, non-member partition of the entry for nodeID in
// column: a remote namespace, or a local partition on the owner.
func expiryCopy(name, nodeID string, column int) blkid.DeviceInfo {
	if nodeID == testNodeA {
		return blkid.DeviceInfo{
			Name: name, DeviceType: blkid.TypePartition, DeviceTransport: blkid.TransportNVME,
			PartitionUUID: expiryUUID(nodeID, column), Size: testColumnSize, Slot: -1, Column: blkid.ColumnNone,
		}
	}
	device := remoteMember(name, nodeID, expiryUUID(nodeID, column), -1, blkid.ColumnNone, "")
	device.Holders = nil
	device.Size = testColumnSize

	return device
}

func expiryDefaultMembers(stripeWidth int) []expiryMember {
	if stripeWidth == 1 {
		return []expiryMember{{"a1", testNodeA, 1, 0}, {"b1", testNodeB, 1, 1}}
	}

	return []expiryMember{{"a1", testNodeA, 1, 0}, {"b1", testNodeB, 1, 1}, {"a2", testNodeA, 2, 2}, {"b2", testNodeB, 2, 3}}
}

//nolint:paralleltest,funlen,maintidx,gocognit // gomonkey patches global functions; table-driven test
func TestExpireCreatedPartitions(t *testing.T) {
	blank := blkid.MDSuperblock{Events: blkid.EventsNone}
	type row struct {
		name        string
		stripeWidth int
		members     []expiryMember
		entries     []meshstorv1.MeshStorVolumePartition
		devices     []blkid.DeviceInfo
		liveHolders map[string][]string // by device name: holders the live read shows, beyond the members'
		liveMembers map[string]string   // by device name: the live md member state when it differs from the scan's; "" = left
		examineErr  []string            // device names whose examine fails
		owner       string
		notServing  bool
		mdSizeZero  bool
		lockHeld    bool
		failWriteOf string // partition UUID whose write fails
		want        []string
		wantErr     string
	}
	// a2 is the owner's second partition of column 1, next to the member a1.
	a2UUID := expiryUUID("node-a2", 1)
	c1, c2, a2 := expiryUUID(testNodeC, 1), expiryUUID(testNodeC, 2), a2UUID //nolint:varnamelen // row labels
	withEntry := func(entry meshstorv1.MeshStorVolumePartition, mutate func(*meshstorv1.MeshStorVolumePartition)) meshstorv1.MeshStorVolumePartition {
		mutate(&entry)

		return entry
	}
	c1Old := expiryEntry(testNodeC, 1, k8s.StateCreated, expiryOld)
	c2Old := expiryEntry(testNodeC, 2, k8s.StateCreated, expiryOld)
	a2Old := withEntry(expiryEntry(testNodeA, 1, k8s.StateCreated, expiryOld), func(e *meshstorv1.MeshStorVolumePartition) { e.PartitionUUID = a2UUID })
	a2Zeroing := withEntry(a2Old, func(e *meshstorv1.MeshStorVolumePartition) { e.State = k8s.StateCreating })
	c1Copy := expiryCopy("c1", testNodeC, 1)
	c2Copy := expiryCopy("c2", testNodeC, 2)
	a2Copy := expiryCopy("a2", testNodeA, 1)
	a2Copy.PartitionUUID = a2UUID
	withDevice := func(device blkid.DeviceInfo, mutate func(*blkid.DeviceInfo)) blkid.DeviceInfo {
		mutate(&device)

		return device
	}
	one := func(entry meshstorv1.MeshStorVolumePartition) []meshstorv1.MeshStorVolumePartition {
		return []meshstorv1.MeshStorVolumePartition{entry}
	}
	halfSize := func(device *blkid.DeviceInfo) { device.Size = testColumnSize / 2 }
	rows := []row{
		{name: "c1 old, no device", entries: one(c1Old), want: []string{c1 + "=Deleting"}},
		{name: "c1 young, no device", entries: one(expiryEntry(testNodeC, 1, k8s.StateCreated, expiryYoung)), want: []string{}},
		{name: "c1 old, UpdatedAt nil", entries: one(withEntry(c1Old, func(e *meshstorv1.MeshStorVolumePartition) { e.UpdatedAt = nil })), want: []string{}},
		{name: "c1 old, PartitionUUID empty", entries: one(withEntry(c1Old, func(e *meshstorv1.MeshStorVolumePartition) { e.PartitionUUID = "" })), want: []string{}},
		{
			name: "c1 old, device holds the md array", entries: one(c1Old), want: []string{},
			devices: []blkid.DeviceInfo{withDevice(c1Copy, func(d *blkid.DeviceInfo) { d.Holders = []string{testMDName} })},
		},
		{name: "c1 old, present, blank, size = column", entries: one(c1Old), devices: []blkid.DeviceInfo{c1Copy}, want: []string{}},
		{
			name: "c1 old, present, examine fails", entries: one(c1Old), devices: []blkid.DeviceInfo{c1Copy},
			examineErr: []string{"c1"}, want: []string{c1 + "=Deleting"},
		},
		{
			name: "c1 old, present, blank, smaller than the column", entries: one(c1Old),
			devices: []blkid.DeviceInfo{withDevice(c1Copy, halfSize)}, want: []string{c1 + "=Deleting"},
		},
		{
			name: "c1 old, present, blank, size 0", entries: one(c1Old),
			devices: []blkid.DeviceInfo{withDevice(c1Copy, func(d *blkid.DeviceInfo) { d.Size = 0 })}, want: []string{},
		},
		{name: "c1 old, present, blank, md array size 0", entries: one(c1Old), devices: []blkid.DeviceInfo{c1Copy}, mdSizeZero: true, want: []string{}},
		{
			name: "c1 old, two copies, one EIO and one blank", entries: one(c1Old),
			devices: []blkid.DeviceInfo{c1Copy, expiryCopy("c1b", testNodeC, 1)}, examineErr: []string{"c1"}, want: []string{},
		},
		{name: "own a2 old, no device", entries: one(a2Old), want: []string{a2 + "=Deleting"}},
		{
			name: "own a2 old, no device, unidentified local partition holds the md array", entries: one(a2Old), want: []string{},
			devices: []blkid.DeviceInfo{{Name: "u1", DeviceType: blkid.TypePartition, DeviceTransport: blkid.TransportNVME, Holders: []string{testMDName}}},
		},
		{
			name: "own a2 old, no device, unidentified local partition without holders", entries: one(a2Old), want: []string{a2 + "=Deleting"},
			devices: []blkid.DeviceInfo{{Name: "u1", DeviceType: blkid.TypePartition, DeviceTransport: blkid.TransportNVME}},
		},
		{
			name: "own a2 old, local media CREATING", entries: one(a2Old), want: []string{a2 + "=Deleting"},
			devices: []blkid.DeviceInfo{withDevice(a2Copy, func(d *blkid.DeviceInfo) { d.PartitionType = blkid.CreatingPartitionType })},
		},
		{name: "own a2 old, local, present, blank, smaller", entries: one(a2Old), devices: []blkid.DeviceInfo{withDevice(a2Copy, halfSize)}, want: []string{a2 + "=Deleting"}},
		{name: "own a2 zeroing, old stamp, no device", entries: one(a2Zeroing), want: []string{a2 + "=Deleting"}},
		{
			name: "own a2 zeroing, old stamp, its dead drive still listed without a UUID", entries: one(a2Zeroing), want: []string{a2 + "=Deleting"},
			devices: []blkid.DeviceInfo{{Name: "u1", DeviceType: blkid.TypePartition, DeviceTransport: blkid.TransportNVME}},
		},
		{
			name: "own a2 zeroing, old stamp, no device, unidentified local partition holds the md array", entries: one(a2Zeroing), want: []string{},
			devices: []blkid.DeviceInfo{{Name: "u1", DeviceType: blkid.TypePartition, DeviceTransport: blkid.TransportNVME, Holders: []string{testMDName}}},
		},
		{
			name: "own a2 zeroing, old stamp, present: the zero is retried", entries: one(a2Zeroing), want: []string{},
			devices: []blkid.DeviceInfo{withDevice(a2Copy, func(d *blkid.DeviceInfo) { d.PartitionType = blkid.CreatingPartitionType })},
		},
		{
			name: "own a2 zeroing, old stamp, present and just zeroed, smaller", entries: one(a2Zeroing), want: []string{},
			devices: []blkid.DeviceInfo{withDevice(a2Copy, halfSize)},
		},
		{
			name: "own a2 zeroing, young stamp, no device", want: []string{},
			entries: one(withEntry(a2Zeroing, func(e *meshstorv1.MeshStorVolumePartition) {
				e.UpdatedAt = &metav1.Time{Time: time.Now().Add(-expiryYoung)}
			})),
		},
		{name: "own a2 zeroing, UpdatedAt nil, no device", entries: one(withEntry(a2Zeroing, func(e *meshstorv1.MeshStorVolumePartition) { e.UpdatedAt = nil })), want: []string{}},
		{name: "c1 zeroing, old stamp, no device: node-c gives it up", entries: one(expiryEntry(testNodeC, 1, k8s.StateCreating, expiryOld)), want: []string{}},
		{
			name: "sw2: own a2 zeroing and gone, own a1 a member", stripeWidth: 2,
			members: []expiryMember{{"a1", testNodeA, 1, 0}, {"b1", testNodeB, 1, 1}, {"b2", testNodeB, 2, 3}},
			entries: one(expiryEntry(testNodeA, 2, k8s.StateCreating, expiryOld)), want: []string{expiryUUID(testNodeA, 2) + "=Deleting"},
		},
		{name: "c1 old, no device, not the owner", entries: one(c1Old), owner: testNodeB, want: []string{}},
		{name: "c1 old, no device, md array not operational", entries: one(c1Old), notServing: true, want: []string{}},
		{name: "c1 old, no device, lock held", entries: one(c1Old), lockHeld: true, want: []string{}},
		{
			name: "sw2: c1 present, c2 gone", stripeWidth: 2, entries: []meshstorv1.MeshStorVolumePartition{c1Old, c2Old},
			devices: []blkid.DeviceInfo{c1Copy}, want: []string{c2 + "=Deleting", c1 + "=Deleting"},
		},
		{
			name: "sw2: c1 and c2 present (the waiting group)", stripeWidth: 2, entries: []meshstorv1.MeshStorVolumePartition{c1Old, c2Old},
			devices: []blkid.DeviceInfo{c1Copy, c2Copy}, want: []string{},
		},
		{
			name: "sw2: c2 already Deleting", stripeWidth: 2,
			entries: []meshstorv1.MeshStorVolumePartition{c1Old, expiryEntry(testNodeC, 2, k8s.StateDeleting, expiryOld)},
			devices: []blkid.DeviceInfo{c1Copy}, want: []string{c1 + "=Deleting"},
		},
		{
			name: "sw2: c2 already Deleting, b1 gone from the md array", stripeWidth: 2,
			members: []expiryMember{{"a1", testNodeA, 1, 0}, {"a2", testNodeA, 2, 2}, {"b2", testNodeB, 2, 3}},
			entries: []meshstorv1.MeshStorVolumePartition{c1Old, expiryEntry(testNodeC, 2, k8s.StateDeleting, expiryOld)},
			devices: []blkid.DeviceInfo{c1Copy}, want: []string{c1 + "=Deleting"},
		},
		{
			name: "sw2: c2 Missing", stripeWidth: 2,
			entries: []meshstorv1.MeshStorVolumePartition{c1Old, expiryEntry(testNodeC, 2, k8s.StateMissing, expiryOld)},
			devices: []blkid.DeviceInfo{c1Copy}, want: []string{},
		},
		{
			name: "sw2: own a1 present, own a2 Deleting", stripeWidth: 2,
			members: []expiryMember{{"b1", testNodeB, 1, 0}, {"d1", testNodeD, 1, 1}, {"b2", testNodeB, 2, 2}, {"d2", testNodeD, 2, 3}},
			entries: []meshstorv1.MeshStorVolumePartition{
				expiryEntry(testNodeA, 1, k8s.StateCreated, expiryOld), expiryEntry(testNodeA, 2, k8s.StateDeleting, expiryOld),
			},
			devices: []blkid.DeviceInfo{expiryCopy("a1x", testNodeA, 1)}, want: []string{expiryUUID(testNodeA, 1) + "=Deleting"},
		},
		{
			name: "sw2: c2 joined after the scan, live holder only", stripeWidth: 2, entries: []meshstorv1.MeshStorVolumePartition{c1Old, c2Old},
			devices: []blkid.DeviceInfo{c1Copy, c2Copy}, liveHolders: map[string][]string{"c2": {testMDName}}, want: []string{},
		},
		{
			name: "c1 old, no device, blank-UUID local partition holds the md array", entries: one(c1Old), want: []string{c1 + "=Deleting"},
			devices: []blkid.DeviceInfo{{Name: "u1", DeviceType: blkid.TypePartition, DeviceTransport: blkid.TransportNVME, Holders: []string{testMDName}}},
		},
		{
			name: "sw2: own a2 old, present, blank, full size", stripeWidth: 2, entries: one(a2Old),
			devices: []blkid.DeviceInfo{withDevice(a2Copy, func(d *blkid.DeviceInfo) { d.Name = "a2x" })}, want: []string{},
		},
		{
			name: "sw2: c2 present but unreadable", stripeWidth: 2, entries: []meshstorv1.MeshStorVolumePartition{c1Old, c2Old},
			devices: []blkid.DeviceInfo{c1Copy, c2Copy}, examineErr: []string{"c2"}, want: []string{c2 + "=Deleting", c1 + "=Deleting"},
		},
		{
			name: "sw2: c2 present but smaller", stripeWidth: 2, entries: []meshstorv1.MeshStorVolumePartition{c1Old, c2Old},
			devices: []blkid.DeviceInfo{c1Copy, withDevice(c2Copy, halfSize)}, want: []string{c2 + "=Deleting", c1 + "=Deleting"},
		},
		{
			name: "sw2: own a2 gone, own a1 present", stripeWidth: 2,
			members: []expiryMember{{"b1", testNodeB, 1, 0}, {"d1", testNodeD, 1, 1}, {"b2", testNodeB, 2, 2}, {"d2", testNodeD, 2, 3}},
			entries: []meshstorv1.MeshStorVolumePartition{expiryEntry(testNodeA, 2, k8s.StateCreated, expiryOld), expiryEntry(testNodeA, 1, k8s.StateCreated, expiryOld)},
			devices: []blkid.DeviceInfo{expiryCopy("a1x", testNodeA, 1)}, want: []string{expiryUUID(testNodeA, 2) + "=Deleting", expiryUUID(testNodeA, 1) + "=Deleting"},
		},
		{
			name: "sw2: the write of c2 fails", stripeWidth: 2, entries: []meshstorv1.MeshStorVolumePartition{c1Old, c2Old},
			devices: []blkid.DeviceInfo{c1Copy}, failWriteOf: c2, want: []string{}, wantErr: "conflict",
		},
		{
			name: "sw2: c2 joined after the scan, missing from the scan", stripeWidth: 2, entries: []meshstorv1.MeshStorVolumePartition{c1Old, c2Old},
			devices: []blkid.DeviceInfo{c1Copy}, liveMembers: map[string]string{"c2": mdraid.MemberStateInSync}, want: []string{},
		},
		{name: "c1 old, no device, b1 left the md array after the scan", entries: one(c1Old), liveMembers: map[string]string{"b1": ""}, want: []string{}},
		{
			name: "c1 old, no device, b1's device went after the scan", entries: one(c1Old),
			liveMembers: map[string]string{"b1": blkid.MDMemberStateMissing}, want: []string{},
		},
		{
			name: "c1 old, no device, a member's device gone before the scan", entries: one(c1Old),
			liveMembers: map[string]string{"x9": blkid.MDMemberStateMissing}, want: []string{c1 + "=Deleting"},
		},
	}
	for _, testRow := range rows {
		t.Run(testRow.name, func(t *testing.T) {
			stripeWidth := max(testRow.stripeWidth, 1)
			members := testRow.members
			if members == nil {
				members = expiryDefaultMembers(stripeWidth)
			}
			volumeCR := &meshstorv1.MeshStorVolume{}
			volumeCR.Name = testUnreadableVolume
			volumeCR.Spec.ReplicaCount = 2
			volumeCR.Spec.StripeWidth = stripeWidth
			volumeCR.Spec.MemberMissingTimeout = 900
			volumeCR.Status.NodeName = testNodeA
			mdDevice := blkid.DeviceInfo{
				Name: testMDName, MDAction: "idle", MDState: "clean", MDRaidDisks: 2 * stripeWidth, MDCopies: 2,
				Size: testColumnSize * uint64(stripeWidth), MDMembers: map[string]string{}, MDMemberSlots: map[string]int{},
			}
			if testRow.mdSizeZero {
				mdDevice.Size = 0
			}
			devices := slices.Clone(testRow.devices)
			for _, member := range members {
				state := mdraid.MemberStateInSync
				if testRow.notServing {
					state = mdraid.MemberStateFaulty
				}
				mdDevice.MDMembers[member.name] = state
				mdDevice.MDMemberSlots[member.name] = member.slot
				volumeCR.Status.Partitions = append(volumeCR.Status.Partitions, expiryEntry(member.nodeID, member.column, k8s.StateSynced, expiryOld))
				device := expiryCopy(member.name, member.nodeID, member.column)
				device.Holders = []string{testMDName}
				devices = append(devices, device)
			}
			volumeCR.Status.Partitions = append(volumeCR.Status.Partitions, testRow.entries...)
			if testRow.owner != "" {
				volumeCR.Status.NodeName = testRow.owner
			}

			holders := make(map[string][]string, len(devices))
			for _, member := range members {
				holders[member.name] = []string{testMDName}
			}
			maps.Copy(holders, testRow.liveHolders)
			patches := gomonkey.ApplyFunc(blkid.GetDeviceHolders, func(name string, _ bool) []string { return holders[name] })
			t.Cleanup(patches.Reset)
			liveMembers := make(map[string]string, len(devices))
			for _, device := range devices {
				if slices.Contains(device.Holders, testMDName) {
					liveMembers[device.Name] = mdraid.MemberStateInSync
				}
			}
			maps.Copy(liveMembers, testRow.liveMembers)
			maps.DeleteFunc(liveMembers, func(_ string, state string) bool { return state == "" })
			patches.ApplyFunc(blkid.MDDeviceMembersFromDir, func(mdDir string) (map[string]string, map[string]int) {
				require.Equal(t, filepath.Join(blkid.SysfsClassPath, testMDName, "md"), mdDir)

				return liveMembers, map[string]int{}
			})
			patches.ApplyMethod(reflect.TypeFor[*blkid.DeviceInfo](), "ExamineMDSuperblock",
				func(device *blkid.DeviceInfo, _ context.Context) (blkid.MDSuperblock, error) {
					if slices.Contains(testRow.examineErr, device.Name) {
						return blkid.MDSuperblock{Events: blkid.EventsUnknown}, blkid.ErrSuperblockUnreadable
					}

					return blank, nil
				})
			writes := []string{}
			patches.ApplyMethodFunc(&k8s.Client{}, "ApplyVolumeIntentPartition",
				func(_ context.Context, _ string, entry meshstorv1.MeshStorVolumePartition) error {
					if entry.PartitionUUID == testRow.failWriteOf {
						return errExpiryConflict
					}
					writes = append(writes, entry.PartitionUUID+"="+entry.State)

					return nil
				})

			ctx := devicecache.NewContext(context.Background())
			devicecache.Preload(ctx, devices)
			volumeLock := &volumelock.Map{}
			if testRow.lockHeld {
				require.NoError(t, volumeLock.Lock(volumeCR.Name))
			}

			err := ExpireCreatedPartitions(ctx, &k8s.Client{}, volumeLock, volumeCR, testNodeA, mdDevice)

			if testRow.wantErr != "" {
				require.ErrorContains(t, err, testRow.wantErr)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, testRow.want, writes)
			for _, written := range writes {
				index := slices.IndexFunc(volumeCR.Status.Partitions, func(entry meshstorv1.MeshStorVolumePartition) bool {
					return entry.PartitionUUID+"="+k8s.StateDeleting == written
				})
				require.GreaterOrEqual(t, index, 0)
				require.Equal(t, k8s.StateDeleting, volumeCR.Status.Partitions[index].State)
			}
			require.Equal(t, testRow.lockHeld, volumeLock.IsLocked(volumeCR.Name))
		})
	}
}
