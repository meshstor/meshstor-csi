// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package nodeinfo //nolint:testpackage // it tests internal functions

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/pkg/csilog"
	"github.com/meshstor/meshstor-csi/pkg/goparted"
)

//nolint:paralleltest,funlen // it is a test, not a function
func TestResolveDeviceAlias(t *testing.T) {
	// Do NOT call t.Parallel() because we modify global variable devicePathPrefixes

	// Setup temporary directory structure to mock /dev
	tempDir := t.TempDir()

	// Create subdirectories
	dirs := []string{
		tempDir, // mocks /dev
		filepath.Join(tempDir, "disk", "by-id"),
		filepath.Join(tempDir, "disk", "by-path"),
	}

	for _, dir := range dirs {
		err := os.MkdirAll(dir, 0o750)
		if err != nil {
			t.Fatalf("failed to create directory %s: %v", dir, err)
		}
	}

	// Save original prefixes and restore after test
	originalPrefixes := devicePathPrefixes
	devicePathPrefixes = dirs // override with our temp dirs
	defer func() {
		devicePathPrefixes = originalPrefixes
	}()

	// Create a dummy device file in "dev"
	deviceFile := filepath.Join(dirs[0], "sda")
	err := os.WriteFile(deviceFile, []byte("device"), 0o600)
	if err != nil {
		t.Fatalf("failed to create device file: %v", err)
	}

	// Create a symlink in "by-id" pointing to the device file
	symlinkFile := filepath.Join(dirs[1], "scsi-0QEMU_QEMU_HARDDISK_drive-scsi0")
	err = os.Symlink("../../sda", symlinkFile)
	if err != nil {
		t.Fatalf("failed to create symlink: %v", err)
	}

	// Create a nested symlink in "by-path" pointing to the "by-id" symlink
	nestedSymlinkFile := filepath.Join(dirs[2], "pci-0000:00:00.0-scsi-0:0:0:0")
	err = os.Symlink("../../disk/by-id/scsi-0QEMU_QEMU_HARDDISK_drive-scsi0", nestedSymlinkFile)
	if err != nil {
		t.Fatalf("failed to create nested symlink: %v", err)
	}

	// Create a broken symlink
	brokenSymlinkFile := filepath.Join(dirs[1], "broken-link")
	err = os.Symlink("../../sdb", brokenSymlinkFile)
	if err != nil {
		t.Fatalf("failed to create broken symlink: %v", err)
	}

	// Test cases
	tests := []struct {
		name       string
		alias      string
		wantDevice string
		wantFound  bool
	}{
		{
			name:       "found_in_dev",
			alias:      "sda",
			wantDevice: "sda",
			wantFound:  true,
		},
		{
			name:       "found_in_by_id_symlink",
			alias:      "scsi-0QEMU_QEMU_HARDDISK_drive-scsi0",
			wantDevice: "sda", // Should resolve to sda
			wantFound:  true,
		},
		{
			name:       "found_in_by_path_nested_symlink",
			alias:      "pci-0000:00:00.0-scsi-0:0:0:0",
			wantDevice: "sda", // Should resolve to sda
			wantFound:  true,
		},
		{
			name:       "not_found_non_existent",
			alias:      "sdb",
			wantDevice: "sdb", // Returns alias if not found
			wantFound:  false,
		},
		{
			name:       "not_found_broken_symlink",
			alias:      "broken-link",
			wantDevice: "broken-link", // Returns alias if resolution fails
			wantFound:  false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			gotDevice, gotFound := ResolveDeviceAlias(ctx, tt.alias)

			if gotFound != tt.wantFound {
				t.Errorf("ResolveDeviceAlias(%q) found=%v, want %v", tt.alias, gotFound, tt.wantFound)
			}
			if gotDevice != tt.wantDevice {
				t.Errorf("ResolveDeviceAlias(%q) device=%q, want %q", tt.alias, gotDevice, tt.wantDevice)
			}
		})
	}
}

func TestFindVolumeByPartitionUUID(t *testing.T) {
	t.Parallel()

	matchingVolume := meshstorv1.MeshStorVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "vol-match"},
		Status: meshstorv1.MeshStorVolumeStatus{
			NodeName: "node-a",
			Partitions: []meshstorv1.MeshStorVolumePartition{
				{NodeID: "node-a", PartitionUUID: "uuid-one"},
			},
		},
	}
	otherVolume := meshstorv1.MeshStorVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "vol-other"},
		Status: meshstorv1.MeshStorVolumeStatus{
			NodeName: "node-b",
			Partitions: []meshstorv1.MeshStorVolumePartition{
				{NodeID: "node-b", PartitionUUID: "uuid-two"},
			},
		},
	}
	vols := []meshstorv1.MeshStorVolume{matchingVolume, otherVolume}

	got := findVolumeByPartitionUUID("node-a", "uuid-one", vols)
	if got == nil || got.Name != "vol-match" {
		t.Fatalf("findVolumeByPartitionUUID(node-a, uuid-one) = %v, want vol-match", got)
	}

	got = findVolumeByPartitionUUID("node-a", "uuid-missing", vols)
	if got != nil {
		t.Fatalf("findVolumeByPartitionUUID(node-a, uuid-missing) = %v, want nil", got)
	}

	got = findVolumeByPartitionUUID("node-b", "uuid-one", vols)
	if got != nil {
		t.Fatalf("findVolumeByPartitionUUID(node-b, uuid-one) = %v, want nil: node-a's entry", got)
	}
}

//nolint:funlen // table-driven test, length comes from data
func TestCountCSIPartitionsByLocality(t *testing.T) {
	t.Parallel()

	const (
		thisNode      = "node-a"
		otherNode     = "node-b"
		uuidNotMSPart = "non-matching-prefix"
	)
	var (
		uuidLocal     = "77777701-aaaa-44a4-9b2a-07d927c803a7"
		uuidRemote    = "77777702-bbbb-44a4-9b2a-07d927c803a7"
		uuidTransient = "77777703-cccc-44a4-9b2a-07d927c803a7"
		uuidOrphan    = "77777704-dddd-44a4-9b2a-07d927c803a7"
		uuidWrongDev  = "77777705-eeee-44a4-9b2a-07d927c803a7"
	)

	volumeResources := []meshstorv1.MeshStorVolume{
		{
			ObjectMeta: metav1.ObjectMeta{Name: "vol-local"},
			Status: meshstorv1.MeshStorVolumeStatus{
				NodeName: thisNode,
				Partitions: []meshstorv1.MeshStorVolumePartition{
					{NodeID: thisNode, PartitionUUID: uuidLocal},
				},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "vol-remote"},
			Status: meshstorv1.MeshStorVolumeStatus{
				NodeName: otherNode,
				Partitions: []meshstorv1.MeshStorVolumePartition{
					{NodeID: thisNode, PartitionUUID: uuidRemote},
				},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "vol-transient"},
			Status: meshstorv1.MeshStorVolumeStatus{
				NodeName: "", // pre-assembly window
				Partitions: []meshstorv1.MeshStorVolumePartition{
					{NodeID: thisNode, PartitionUUID: uuidTransient},
				},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "vol-wrong-device"},
			Status: meshstorv1.MeshStorVolumeStatus{
				NodeName: thisNode,
				Partitions: []meshstorv1.MeshStorVolumePartition{
					{NodeID: thisNode, PartitionUUID: uuidWrongDev},
				},
			},
		},
	}

	ctx := devicecache.NewContext(context.Background())
	devicecache.Preload(ctx, []blkid.DeviceInfo{
		{Name: "device1p1", ParentName: "device1", DeviceType: blkid.TypePartition, PartitionUUID: uuidLocal},
		{Name: "device1p2", ParentName: "device1", DeviceType: blkid.TypePartition, PartitionUUID: uuidRemote},
		{Name: "device1p3", ParentName: "device1", DeviceType: blkid.TypePartition, PartitionUUID: uuidTransient},
		{Name: "device1p4", ParentName: "device1", DeviceType: blkid.TypePartition, PartitionUUID: uuidOrphan},
		{Name: "device1p5", ParentName: "device1", DeviceType: blkid.TypePartition, PartitionUUID: uuidNotMSPart},
		{Name: "device2p1", ParentName: "device2", DeviceType: blkid.TypePartition, PartitionUUID: uuidWrongDev},
		{Name: "device1", ParentName: "", DeviceType: blkid.TypeDisk, PartitionUUID: "77777706-ffff-44a4-9b2a-07d927c803a7"},
	})

	local, remote, unknown, splitBrain := countCSIPartitionsByLocality(ctx, "device1", thisNode, volumeResources, nil)

	if local != 1 || remote != 2 || unknown != 1 || splitBrain != 0 {
		t.Fatalf("countCSIPartitionsByLocality = (local=%d remote=%d unknown=%d splitBrain=%d), want (1, 2, 1, 0)",
			local, remote, unknown, splitBrain)
	}
}

func TestCountCSIPartitionsByLocality_LockedSkip(t *testing.T) {
	t.Parallel()

	const thisNode = "node-a"
	var (
		uuidLocal     = "77777701-0000-492c-addd-e06455a5c2bd"
		uuidInflight  = "77777702-4cd7-492c-addd-e06455a5c2bd"
		uuidUnrelated = "77777703-0000-1111-2222-333333333333"
	)

	volumeResources := []meshstorv1.MeshStorVolume{
		{
			ObjectMeta: metav1.ObjectMeta{Name: "pvc-a2d0a9ca-0058-492c-addd-e06455a5c2bd"},
			Status: meshstorv1.MeshStorVolumeStatus{
				NodeName: thisNode,
				Partitions: []meshstorv1.MeshStorVolumePartition{
					{NodeID: thisNode, PartitionUUID: uuidLocal},
				},
			},
		},
	}

	ctx := devicecache.NewContext(context.Background())
	devicecache.Preload(ctx, []blkid.DeviceInfo{
		{Name: "device1p1", ParentName: "device1", DeviceType: blkid.TypePartition, PartitionUUID: uuidLocal},
		{Name: "device1p2", ParentName: "device1", DeviceType: blkid.TypePartition, PartitionUUID: uuidInflight},
		{Name: "device1p3", ParentName: "device1", DeviceType: blkid.TypePartition, PartitionUUID: uuidUnrelated},
	})

	lockedSuffixes := map[string]struct{}{
		"492c-addd-e06455a5c2bd": {},
	}

	local, remote, unknown, splitBrain := countCSIPartitionsByLocality(ctx, "device1", thisNode, volumeResources, lockedSuffixes)

	if local != 1 || remote != 0 || unknown != 1 || splitBrain != 0 {
		t.Fatalf("with lock-aware skip: got (local=%d remote=%d unknown=%d splitBrain=%d), want (1, 0, 1, 0) — "+
			"uuidLocal stays local, uuidInflight skipped, uuidUnrelated still unknown",
			local, remote, unknown, splitBrain)
	}
}

func TestCountCSIPartitionsByLocality_LockedDoesNotOverrideCRMatch(t *testing.T) {
	t.Parallel()

	const (
		thisNode  = "node-a"
		otherNode = "node-b"
	)
	uuidRemote := "77777701-0000-492c-addd-e06455a5c2bd"

	volumeResources := []meshstorv1.MeshStorVolume{
		{
			ObjectMeta: metav1.ObjectMeta{Name: "pvc-a2d0a9ca-0058-492c-addd-e06455a5c2bd"},
			Status: meshstorv1.MeshStorVolumeStatus{
				NodeName: otherNode,
				Partitions: []meshstorv1.MeshStorVolumePartition{
					{NodeID: thisNode, PartitionUUID: uuidRemote},
				},
			},
		},
	}

	ctx := devicecache.NewContext(context.Background())
	devicecache.Preload(ctx, []blkid.DeviceInfo{
		{Name: "device1p1", ParentName: "device1", DeviceType: blkid.TypePartition, PartitionUUID: uuidRemote},
	})

	// Suffix is locked AND the partition is in a CR. The CR match must win.
	lockedSuffixes := map[string]struct{}{
		"492c-addd-e06455a5c2bd": {},
	}

	local, remote, unknown, splitBrain := countCSIPartitionsByLocality(ctx, "device1", thisNode, volumeResources, lockedSuffixes)

	if local != 0 || remote != 1 || unknown != 0 || splitBrain != 0 {
		t.Fatalf("CR-claimed partition with locked suffix: got (local=%d remote=%d unknown=%d splitBrain=%d), want (0, 1, 0, 0) — "+
			"lock-aware skip must not override an explicit CR match",
			local, remote, unknown, splitBrain)
	}
}

// TestCountCSIPartitionsByLocality_RecordIsNotUnknown: a local partition that
// only a quarantine record claims belongs to its volume. Counted as unknown, it
// would read as an orphan and stop the e2e suite from starting. It counts as
// split-brain, not as a local or remote copy: md never adds it.
//
//nolint:paralleltest // gomonkey patches are process-global
func TestCountCSIPartitionsByLocality_RecordIsNotUnknown(t *testing.T) {
	const (
		thisNode        = "node-a"
		ownerNode       = "node-b"
		quarantinedUUID = "77777701-1111-44a4-9b2a-07d927c803a7"
		orphanMessage   = "found partition without corresponding MeshStorVolume CR"
	)
	volumeResources := []meshstorv1.MeshStorVolume{
		{
			ObjectMeta: metav1.ObjectMeta{Name: "pvc-00b37c01-6223-44a4-9b2a-07d927c803a7"},
			Status: meshstorv1.MeshStorVolumeStatus{
				NodeName:   ownerNode,
				Partitions: []meshstorv1.MeshStorVolumePartition{{NodeID: ownerNode, PartitionUUID: "77777701-bbbb-44a4-9b2a-07d927c803a7"}},
				QuarantinedPartitions: []meshstorv1.MeshStorVolumePartition{
					{NodeID: thisNode, PartitionUUID: quarantinedUUID, State: "SplitBrain"},
				},
			},
		},
	}
	ctx := devicecache.NewContext(context.Background())
	devicecache.Preload(ctx, []blkid.DeviceInfo{
		{Name: "device1p1", ParentName: "device1", DeviceType: blkid.TypePartition, PartitionUUID: quarantinedUUID},
	})
	var orphanLogs int
	patches := gomonkey.ApplyFunc(csilog.LogInfoS, func(_ context.Context, message string, _ ...any) {
		if message == orphanMessage {
			orphanLogs++
		}
	})
	t.Cleanup(patches.Reset)

	local, remote, unknown, splitBrain := countCSIPartitionsByLocality(ctx, "device1", thisNode, volumeResources, nil)
	if local != 0 || remote != 0 || unknown != 0 || splitBrain != 1 {
		t.Fatalf("countCSIPartitionsByLocality = (local=%d remote=%d unknown=%d splitBrain=%d), want (0, 0, 0, 1)", local, remote, unknown, splitBrain)
	}
	LogOrphanPartitions(ctx, thisNode, "device1", volumeResources)
	if orphanLogs != 0 {
		t.Fatalf("logged %d orphan(s), want none: a record claims the partition", orphanLogs)
	}
}

// TestCountCSIPartitionsByLocality_OtherNodesRecordSameUUID: two nodes drew
// the same partition UUID for one volume (same slot, same 16 random bits).
// Node A's copy is quarantined; node B's copy is a live member. Node B's msnd
// counts its own copy as remote, not as split-brain.
func TestCountCSIPartitionsByLocality_OtherNodesRecordSameUUID(t *testing.T) {
	t.Parallel()

	const (
		nodeA      = "node-a"
		nodeB      = "node-b"
		ownerNode  = "node-c"
		sharedUUID = "77777701-abcd-44a4-9b2a-07d927c803a7"
	)
	volumeResources := []meshstorv1.MeshStorVolume{
		{
			ObjectMeta: metav1.ObjectMeta{Name: "pvc-00b37c01-6223-44a4-9b2a-07d927c803a7"},
			Status: meshstorv1.MeshStorVolumeStatus{
				NodeName:              ownerNode,
				Partitions:            []meshstorv1.MeshStorVolumePartition{{NodeID: nodeB, PartitionUUID: sharedUUID}},
				QuarantinedPartitions: []meshstorv1.MeshStorVolumePartition{{NodeID: nodeA, PartitionUUID: sharedUUID, State: "SplitBrain"}},
			},
		},
	}
	ctx := devicecache.NewContext(context.Background())
	devicecache.Preload(ctx, []blkid.DeviceInfo{
		{Name: "device1p1", ParentName: "device1", DeviceType: blkid.TypePartition, PartitionUUID: sharedUUID},
	})

	local, remote, unknown, splitBrain := countCSIPartitionsByLocality(ctx, "device1", nodeB, volumeResources, nil)
	if local != 0 || remote != 1 || unknown != 0 || splitBrain != 0 {
		t.Fatalf("on node-b: (local=%d remote=%d unknown=%d splitBrain=%d), want (0, 1, 0, 0)", local, remote, unknown, splitBrain)
	}
}

//nolint:paralleltest // gomonkey patches are process-global
func TestGetSelectedBlockDevicesWithStatus_TolerateNoGPT(t *testing.T) {
	patches := gomonkey.NewPatches()
	defer patches.Reset()

	// Stub the partition-table reader: simulate a freshly added disk with no GPT.
	patches.ApplyFunc(goparted.GetBiggestGap, func(_ string) (int64, error) {
		return 0, goparted.ErrDiskNotGPT
	})

	// devicecache lookups inside countCSIPartitionsByLocality should see an
	// empty device list — no MeshStor partitions yet on this fresh disk.
	ctx := devicecache.NewContext(context.Background())
	devicecache.Preload(ctx, []blkid.DeviceInfo{})

	node := NodeInfo{
		NodeID:  "test-node",
		IsLocal: false, // bypass the local discovery path; PreSelectedDevices is returned as-is
		PreSelectedDevices: []meshstorv1.MeshStorNodeDevice{
			{
				ObjectMeta: metav1.ObjectMeta{Name: "test-node-nvme0n1"},
				Spec: meshstorv1.MeshStorNodeDeviceSpec{
					Node:   "test-node",
					Device: "nvme0n1",
				},
			},
		},
	}

	got, err := node.GetSelectedBlockDevicesWithStatus(ctx, nil, 0, nil)
	if err != nil {
		t.Fatalf("GetSelectedBlockDevicesWithStatus: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("GetSelectedBlockDevicesWithStatus: returned %d devices, want 1", len(got))
	}
	if got[0].Spec.Device != "nvme0n1" {
		t.Fatalf("GetSelectedBlockDevicesWithStatus: device = %q, want nvme0n1", got[0].Spec.Device)
	}
	if !got[0].Status.BiggestUsableFreeSpace.IsZero() {
		t.Fatalf("GetSelectedBlockDevicesWithStatus: BiggestUsableFreeSpace = %q, want zero",
			got[0].Status.BiggestUsableFreeSpace.String())
	}
}

//nolint:paralleltest // gomonkey patches are process-global and we mutate devicePathPrefixes
func TestGetSelectedBlockDevices_NoGPTRecommendsGPT(t *testing.T) {
	// Mock /dev with a single bare disk node so ResolveDeviceAlias resolves it.
	tempDir := t.TempDir()
	err := os.WriteFile(filepath.Join(tempDir, "nvme0n1"), []byte("device"), 0o600)
	if err != nil {
		t.Fatalf("failed to create device file: %v", err)
	}
	originalPrefixes := devicePathPrefixes
	devicePathPrefixes = []string{tempDir}
	defer func() { devicePathPrefixes = originalPrefixes }()

	patches := gomonkey.NewPatches()
	defer patches.Reset()

	// The disk accepts writes but has no GPT label, so the free-space probe
	// reports ErrDiskNotGPT.
	patches.ApplyFunc(blkid.GetDeviceReadOnlyReason, func(_ string) string {
		return ""
	})
	patches.ApplyFunc(goparted.GetBiggestGap, func(_ string) (int64, error) {
		return 0, goparted.ErrDiskNotGPT
	})

	// Capture warnings emitted while selecting devices.
	var warnings []string
	patches.ApplyFunc(csilog.LogWarningS, func(_ context.Context, message string, _ ...any) {
		warnings = append(warnings, message)
	})

	// Cache must report the device as a disk (allowed type) so selection reaches the free-space check.
	// Another disk's partition must not count as one of this disk's.
	ctx := devicecache.NewContext(context.Background())
	devicecache.Preload(ctx, []blkid.DeviceInfo{
		{Name: "nvme0n1", ParentName: "", DeviceType: blkid.TypeDisk},
		{Name: "nvme1n1p1", ParentName: "nvme1n1", DeviceType: blkid.TypePartition},
	})

	selected, err := getSelectedBlockDevices(ctx, []string{"nvme0n1"}, 512*1024*1024)
	if err != nil {
		t.Fatalf("getSelectedBlockDevices: %v", err)
	}

	// A disk with no GPT must be skipped, not selected.
	if len(selected) != 0 {
		t.Fatalf("getSelectedBlockDevices selected %d devices, want 0 (no-GPT disk must be skipped)", len(selected))
	}

	// The warning must point the operator at the real fix (create a GPT),
	// not the misleading "not enough space".
	if len(warnings) != 1 {
		t.Fatalf("got %d warnings, want 1: %v", len(warnings), warnings)
	}
	if strings.Contains(warnings[0], "not enough space") {
		t.Errorf("warning is misleading for a no-GPT disk: %q", warnings[0])
	}
	if !strings.Contains(warnings[0], "GPT") || !strings.Contains(warnings[0], "sgdisk -o") {
		t.Errorf("warning should recommend creating a GPT, got: %q", warnings[0])
	}
}

// TestGetSelectedBlockDevices_ReadOnlySkipped keeps a drive that refuses
// writes out of the selection, so it gets no new partitions and drops out of
// placement, and names the reason in the warning; a drive that accepts writes
// is selected as before. Both drives have room and a GPT, so the read-only
// check alone decides.
//
//nolint:paralleltest,funlen // gomonkey patches are process-global and we mutate devicePathPrefixes; it is a test
func TestGetSelectedBlockDevices_ReadOnlySkipped(t *testing.T) {
	tests := []struct {
		name         string
		reason       string
		wantSelected int
		wantWarnings int
	}{
		{name: "kernel read-only", reason: blkid.ReadOnlyKernel, wantSelected: 0, wantWarnings: 1},
		{name: "writable", reason: "", wantSelected: 1, wantWarnings: 0},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			tempDir := t.TempDir()
			err := os.WriteFile(filepath.Join(tempDir, "nvme0n1"), []byte("device"), 0o600)
			if err != nil {
				t.Fatalf("failed to create device file: %v", err)
			}
			originalPrefixes := devicePathPrefixes
			devicePathPrefixes = []string{tempDir}
			defer func() { devicePathPrefixes = originalPrefixes }()

			patches := gomonkey.NewPatches()
			defer patches.Reset()

			patches.ApplyFunc(blkid.GetDeviceReadOnlyReason, func(deviceName string) string {
				if deviceName != "nvme0n1" {
					t.Errorf("read-only check for %q, want nvme0n1", deviceName)
				}

				return test.reason
			})
			patches.ApplyFunc(goparted.GetBiggestGap, func(_ string) (int64, error) {
				return 8 * 1024 * 1024 * 1024, nil
			})
			var warnings []string
			var warningArgs [][]any
			patches.ApplyFunc(csilog.LogWarningS, func(_ context.Context, message string, keysAndValues ...any) {
				warnings = append(warnings, message)
				warningArgs = append(warningArgs, keysAndValues)
			})

			ctx := devicecache.NewContext(context.Background())
			devicecache.Preload(ctx, []blkid.DeviceInfo{
				{Name: "nvme0n1", ParentName: "", DeviceType: blkid.TypeDisk},
			})

			selected, err := getSelectedBlockDevices(ctx, []string{"nvme0n1"}, 512*1024*1024)
			if err != nil {
				t.Fatalf("getSelectedBlockDevices: %v", err)
			}
			if len(selected["nvme0n1"]) != test.wantSelected {
				t.Fatalf("getSelectedBlockDevices selected %d devices, want %d", len(selected["nvme0n1"]), test.wantSelected)
			}
			if len(warnings) != test.wantWarnings {
				t.Fatalf("got %d warnings, want %d: %v", len(warnings), test.wantWarnings, warnings)
			}
			if test.wantWarnings == 0 {
				return
			}
			if !strings.Contains(warnings[0], "read-only") {
				t.Errorf("warning should say the drive is read-only, got: %q", warnings[0])
			}
			if !slices.Contains(warningArgs[0], any(test.reason)) {
				t.Errorf("warning should carry the reason %q, got: %v", test.reason, warningArgs[0])
			}
		})
	}
}

// A drive with a partition right beside its partition table leaves the
// selection: the heartbeat, which asks for no size, does not list it either,
// so the driver neither places anything on it nor makes its table longer. The
// other drives stay, and the warning names the drive and the partition.
//
//nolint:paralleltest // gomonkey patches are process-global and we mutate devicePathPrefixes
func TestGetSelectedBlockDevices_PartitionBesideTableSkipped(t *testing.T) {
	useFakeDevDirs(t, []string{"nvme4n1", "nvme5n1"}, nil)

	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)

	patches.ApplyFunc(blkid.GetDeviceReadOnlyReason, func(_ string) string { return "" })
	patches.ApplyFunc(goparted.GetBiggestGap, func(deviceName string) (int64, error) {
		if deviceName == "nvme4n1" {
			return 0, fmt.Errorf("%w: partition 20", goparted.ErrPartitionBesideTable)
		}

		return 100 << 30, nil
	})
	var warnings []string
	patches.ApplyFunc(csilog.LogWarningS, func(_ context.Context, msg string, keysAndValues ...any) {
		warnings = append(warnings, msg+" "+fmt.Sprint(keysAndValues...))
	})

	ctx := devicecache.NewContext(context.Background())
	devicecache.Preload(ctx, []blkid.DeviceInfo{
		{Name: "nvme4n1", DeviceType: blkid.TypeDisk, DeviceTransport: blkid.TransportNVME, ControllerTransports: []string{"pcie"}},
		{Name: "nvme5n1", DeviceType: blkid.TypeDisk, DeviceTransport: blkid.TransportNVME, ControllerTransports: []string{"pcie"}},
	})

	for _, capacityBytes := range []uint64{0, 1 << 30} {
		warnings = nil
		selected, err := getSelectedBlockDevices(ctx, []string{"nvme4n1", "nvme5n1"}, capacityBytes)
		if err != nil {
			t.Fatalf("getSelectedBlockDevices: %v", err)
		}
		if len(selected["nvme4n1"]) != 0 || len(selected["nvme5n1"]) != 1 {
			t.Errorf("size %d: selected %v, want only nvme5n1", capacityBytes, selected)
		}
		if len(warnings) != 1 || !strings.Contains(warnings[0], "nvme4n1") || !strings.Contains(warnings[0], "partition 20") {
			t.Errorf("size %d: warnings %q, want one that names nvme4n1 and partition 20", capacityBytes, warnings)
		}
	}
}

// TestGetSelectedBlockDevices_NoGPTWithPartitionsWarnsAgainstNewTable skips a
// disk whose GPT cannot be read while the kernel still sees partitions on it,
// and must not tell the operator to create a new table: with a damaged
// primary GPT the kernel partitions the disk from the backup, and a new table
// would erase those partitions, and the copies on them, at the next reboot.
//
//nolint:paralleltest // gomonkey patches are process-global and we mutate devicePathPrefixes
func TestGetSelectedBlockDevices_NoGPTWithPartitionsWarnsAgainstNewTable(t *testing.T) {
	tempDir := t.TempDir()
	err := os.WriteFile(filepath.Join(tempDir, "nvme0n1"), []byte("device"), 0o600)
	if err != nil {
		t.Fatalf("failed to create device file: %v", err)
	}
	originalPrefixes := devicePathPrefixes
	devicePathPrefixes = []string{tempDir}
	defer func() { devicePathPrefixes = originalPrefixes }()

	patches := gomonkey.NewPatches()
	defer patches.Reset()

	patches.ApplyFunc(blkid.GetDeviceReadOnlyReason, func(_ string) string {
		return ""
	})
	patches.ApplyFunc(goparted.GetBiggestGap, func(_ string) (int64, error) {
		return 0, goparted.ErrDiskNotGPT
	})
	var warnings []string
	patches.ApplyFunc(csilog.LogWarningS, func(_ context.Context, message string, _ ...any) {
		warnings = append(warnings, message)
	})

	ctx := devicecache.NewContext(context.Background())
	devicecache.Preload(ctx, []blkid.DeviceInfo{
		{Name: "nvme0n1", ParentName: "", DeviceType: blkid.TypeDisk},
		{Name: "nvme0n1p1", ParentName: "nvme0n1", DeviceType: blkid.TypePartition},
		{Name: "nvme1n1p1", ParentName: "nvme1n1", DeviceType: blkid.TypePartition},
	})

	selected, err := getSelectedBlockDevices(ctx, []string{"nvme0n1"}, 512*1024*1024)
	if err != nil {
		t.Fatalf("getSelectedBlockDevices: %v", err)
	}
	if len(selected) != 0 {
		t.Fatalf("getSelectedBlockDevices selected %d devices, want 0 (a disk without a readable GPT must be skipped)", len(selected))
	}
	if len(warnings) != 1 {
		t.Fatalf("got %d warnings, want 1: %v", len(warnings), warnings)
	}
	if strings.Contains(warnings[0], "sgdisk -o") {
		t.Errorf("warning tells the operator to create a new table on a disk the kernel still partitions: %q", warnings[0])
	}
	if !strings.Contains(warnings[0], "partitions") {
		t.Errorf("warning should say the disk has partitions, got: %q", warnings[0])
	}
	if !strings.Contains(warnings[0], "sgdisk -v /dev/nvme0n1") || !strings.Contains(warnings[0], "sgdisk -e /dev/nvme0n1") {
		t.Errorf("warning should give the check and the fix command, got: %q", warnings[0])
	}
}

// TestGetSelectedBlockDevices_UnreadableDiskGetsNoTableAdvice skips a disk
// whose first sectors the scan could not read (it hangs, or the kernel gave up
// on it): it has no table problem, so the warning must not advise sgdisk.
//
//nolint:paralleltest // gomonkey patches are process-global and we mutate devicePathPrefixes
func TestGetSelectedBlockDevices_UnreadableDiskGetsNoTableAdvice(t *testing.T) {
	tempDir := t.TempDir()
	err := os.WriteFile(filepath.Join(tempDir, "nvme0n1"), []byte("device"), 0o600)
	if err != nil {
		t.Fatalf("failed to create device file: %v", err)
	}
	originalPrefixes := devicePathPrefixes
	devicePathPrefixes = []string{tempDir}
	defer func() { devicePathPrefixes = originalPrefixes }()

	patches := gomonkey.NewPatches()
	defer patches.Reset()

	patches.ApplyFunc(blkid.GetDeviceReadOnlyReason, func(_ string) string {
		return ""
	})
	patches.ApplyFunc(goparted.GetBiggestGap, func(_ string) (int64, error) {
		return 0, goparted.ErrDiskNotGPT
	})
	var warnings []string
	patches.ApplyFunc(csilog.LogWarningS, func(_ context.Context, message string, _ ...any) {
		warnings = append(warnings, message)
	})

	ctx := devicecache.NewContext(context.Background())
	devicecache.Preload(ctx, []blkid.DeviceInfo{
		{Name: "nvme0n1", ParentName: "", DeviceType: blkid.TypeDisk},
		{Name: "nvme0n1p1", ParentName: "nvme0n1", DeviceType: blkid.TypePartition, MediaUnreadable: true},
	})

	selected, err := getSelectedBlockDevices(ctx, []string{"nvme0n1"}, 512*1024*1024)
	if err != nil {
		t.Fatalf("getSelectedBlockDevices: %v", err)
	}
	if len(selected) != 0 {
		t.Fatalf("getSelectedBlockDevices selected %d devices, want 0 (an unreadable disk must be skipped)", len(selected))
	}
	if len(warnings) != 1 {
		t.Fatalf("got %d warnings, want 1: %v", len(warnings), warnings)
	}
	if strings.Contains(warnings[0], "sgdisk") {
		t.Errorf("warning advises a table command for a disk that does not answer reads: %q", warnings[0])
	}
	if !strings.Contains(warnings[0], "does not answer reads") {
		t.Errorf("warning should say the disk does not answer reads, got: %q", warnings[0])
	}
}

// TestGetSelectedBlockDevices_UnknownFreeSpaceTakesNoPartition skips, for a
// partition of a given size, a disk whose free space is unknown (-1: its table
// did not read in time), and says so instead of "not enough space".
//
//nolint:paralleltest // gomonkey patches are process-global and we mutate devicePathPrefixes
func TestGetSelectedBlockDevices_UnknownFreeSpaceTakesNoPartition(t *testing.T) {
	tempDir := t.TempDir()
	err := os.WriteFile(filepath.Join(tempDir, "nvme0n1"), []byte("device"), 0o600)
	if err != nil {
		t.Fatalf("failed to create device file: %v", err)
	}
	originalPrefixes := devicePathPrefixes
	devicePathPrefixes = []string{tempDir}
	defer func() { devicePathPrefixes = originalPrefixes }()

	patches := gomonkey.NewPatches()
	defer patches.Reset()

	patches.ApplyFunc(blkid.GetDeviceReadOnlyReason, func(_ string) string {
		return ""
	})
	patches.ApplyFunc(goparted.GetBiggestGap, func(_ string) (int64, error) {
		return -1, nil
	})
	var warnings []string
	patches.ApplyFunc(csilog.LogWarningS, func(_ context.Context, message string, _ ...any) {
		warnings = append(warnings, message)
	})

	ctx := devicecache.NewContext(context.Background())
	devicecache.Preload(ctx, []blkid.DeviceInfo{
		{Name: "nvme0n1", ParentName: "", DeviceType: blkid.TypeDisk},
	})

	selected, err := getSelectedBlockDevices(ctx, []string{"nvme0n1"}, 512*1024*1024)
	if err != nil {
		t.Fatalf("getSelectedBlockDevices: %v", err)
	}
	if len(selected) != 0 {
		t.Fatalf("getSelectedBlockDevices selected %d devices, want 0 (a disk of unknown free space takes no partition)", len(selected))
	}
	if len(warnings) != 1 {
		t.Fatalf("got %d warnings, want 1: %v", len(warnings), warnings)
	}
	if !strings.Contains(warnings[0], "did not read in time") {
		t.Errorf("warning should say the partition table did not read in time, got: %q", warnings[0])
	}
}

// TestGetSelectedBlockDevices_UnknownFreeSpaceStaysListedForTheHeartbeat keeps
// a disk of unknown free space when no size is asked (the heartbeat): dropping
// it would delete its MeshStorNodeDevice CR.
//
//nolint:paralleltest // gomonkey patches are process-global and we mutate devicePathPrefixes
func TestGetSelectedBlockDevices_UnknownFreeSpaceStaysListedForTheHeartbeat(t *testing.T) {
	tempDir := t.TempDir()
	err := os.WriteFile(filepath.Join(tempDir, "nvme0n1"), []byte("device"), 0o600)
	if err != nil {
		t.Fatalf("failed to create device file: %v", err)
	}
	originalPrefixes := devicePathPrefixes
	devicePathPrefixes = []string{tempDir}
	defer func() { devicePathPrefixes = originalPrefixes }()

	patches := gomonkey.NewPatches()
	defer patches.Reset()

	patches.ApplyFunc(blkid.GetDeviceReadOnlyReason, func(_ string) string {
		return ""
	})
	patches.ApplyFunc(goparted.GetBiggestGap, func(_ string) (int64, error) {
		return -1, nil
	})

	ctx := devicecache.NewContext(context.Background())
	devicecache.Preload(ctx, []blkid.DeviceInfo{
		{Name: "nvme0n1", ParentName: "", DeviceType: blkid.TypeDisk},
	})

	selected, err := getSelectedBlockDevices(ctx, []string{"nvme0n1"}, 0)
	if err != nil {
		t.Fatalf("getSelectedBlockDevices: %v", err)
	}
	if len(selected["nvme0n1"]) != 1 {
		t.Fatalf("getSelectedBlockDevices = %v, want nvme0n1 kept for the heartbeat", selected)
	}
}

// TestGetSelectedBlockDevicesWithStatus_WritesUnknownFreeSpace checks the
// heartbeat writes -1 for a disk whose table did not read in time, so the CR
// does not show it as full.
//
//nolint:paralleltest // gomonkey patches are process-global
func TestGetSelectedBlockDevicesWithStatus_WritesUnknownFreeSpace(t *testing.T) {
	patches := gomonkey.NewPatches()
	defer patches.Reset()

	patches.ApplyFunc(goparted.GetBiggestGap, func(_ string) (int64, error) {
		return -1, nil
	})

	ctx := devicecache.NewContext(context.Background())
	devicecache.Preload(ctx, []blkid.DeviceInfo{})

	node := NodeInfo{
		NodeID:  "test-node",
		IsLocal: false, // bypass the local discovery path; PreSelectedDevices is returned as-is
		PreSelectedDevices: []meshstorv1.MeshStorNodeDevice{
			{
				ObjectMeta: metav1.ObjectMeta{Name: "test-node-nvme0n1"},
				Spec:       meshstorv1.MeshStorNodeDeviceSpec{Node: "test-node", Device: "nvme0n1"},
			},
		},
	}

	got, err := node.GetSelectedBlockDevicesWithStatus(ctx, nil, 0, nil)
	if err != nil {
		t.Fatalf("GetSelectedBlockDevicesWithStatus: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("GetSelectedBlockDevicesWithStatus: returned %d devices, want 1", len(got))
	}
	if got[0].Status.BiggestUsableFreeSpace.Value() != -1 {
		t.Fatalf("GetSelectedBlockDevicesWithStatus: BiggestUsableFreeSpace = %q, want -1",
			got[0].Status.BiggestUsableFreeSpace.String())
	}
}

// TestCountCSIPartitionsByLocality_LeftoverTwinOfOtherNode: two nodes drew
// the same partition UUID for one volume. Node B keeps a leftover copy that no
// entry or record of node B names, while node A's entry and node A's record
// carry the same UUIDs. Node B counts both leftovers as unknown and logs them
// as orphans: node A's claims say nothing about node B's drive.
//
//nolint:paralleltest // gomonkey patches are process-global
func TestCountCSIPartitionsByLocality_LeftoverTwinOfOtherNode(t *testing.T) {
	const (
		nodeA         = "node-a"
		nodeB         = "node-b"
		entryUUID     = "77777701-abcd-44a4-9b2a-07d927c803a7"
		recordUUID    = "77777701-dcba-44a4-9b2a-07d927c803a7"
		orphanMessage = "found partition without corresponding MeshStorVolume CR"
	)
	volumeResources := []meshstorv1.MeshStorVolume{
		{
			ObjectMeta: metav1.ObjectMeta{Name: "pvc-00b37c01-6223-44a4-9b2a-07d927c803a7"},
			Status: meshstorv1.MeshStorVolumeStatus{
				NodeName:              nodeA,
				Partitions:            []meshstorv1.MeshStorVolumePartition{{NodeID: nodeA, PartitionUUID: entryUUID}},
				QuarantinedPartitions: []meshstorv1.MeshStorVolumePartition{{NodeID: nodeA, PartitionUUID: recordUUID, State: "SplitBrain"}},
			},
		},
	}
	ctx := devicecache.NewContext(context.Background())
	devicecache.Preload(ctx, []blkid.DeviceInfo{
		{Name: "device1p1", ParentName: "device1", DeviceType: blkid.TypePartition, PartitionUUID: entryUUID},
		{Name: "device1p2", ParentName: "device1", DeviceType: blkid.TypePartition, PartitionUUID: recordUUID},
	})
	var orphanLogs int
	patches := gomonkey.ApplyFunc(csilog.LogInfoS, func(_ context.Context, message string, _ ...any) {
		if message == orphanMessage {
			orphanLogs++
		}
	})
	t.Cleanup(patches.Reset)

	local, remote, unknown, splitBrain := countCSIPartitionsByLocality(ctx, "device1", nodeB, volumeResources, nil)
	if local != 0 || remote != 0 || unknown != 2 || splitBrain != 0 {
		t.Fatalf("on node-b: (local=%d remote=%d unknown=%d splitBrain=%d), want (0, 0, 2, 0)", local, remote, unknown, splitBrain)
	}
	LogOrphanPartitions(ctx, nodeB, "device1", volumeResources)
	if orphanLogs != 2 {
		t.Fatalf("logged %d orphan(s), want 2", orphanLogs)
	}
}
