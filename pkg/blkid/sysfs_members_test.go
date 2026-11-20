// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package blkid //nolint:testpackage // tests unexported mdDeviceMembersFromDir

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
)

// stageMember creates a fake sysfs dev-<name> directory under mdDir with the
// given state and slot and a backing "block" link, returning the directory.
func stageMember(t *testing.T, mdDir, name, state, slot string) string {
	t.Helper()
	memberDir := filepath.Join(mdDir, "dev-"+name)
	err := os.MkdirAll(memberDir, 0o750)
	if err != nil {
		t.Fatal(err)
	}
	writeMemberFile(t, memberDir, "state", state)
	writeMemberFile(t, memberDir, "slot", slot)
	writeMemberFile(t, memberDir, "block", "")

	return memberDir
}

// TestMDDeviceMembersFromDir_SlotsAreArraySide pins that member slots come from
// the ARRAY's md directory in the same readdir as the states, so a member whose
// block device is not enumerable this scan (NVMe-oF namespace gone, hidden, or
// its dev-*/block link dangling) still reports its kernel slot as occupied: the
// rdev keeps raid_disk until md kicks it, and the kick is what clears the slot.
// Unpositioned members (slot "none") carry no slot entry.
func TestMDDeviceMembersFromDir_SlotsAreArraySide(t *testing.T) {
	t.Parallel()

	mdDir := t.TempDir()
	stageMember(t, mdDir, "nvme0n1p1", "in_sync", "0")
	vanished := stageMember(t, mdDir, "nvme1n1", "in_sync", "1")
	err := os.Remove(filepath.Join(vanished, "block")) // device vanished, rdev still positioned
	if err != nil {
		t.Fatal(err)
	}
	stageMember(t, mdDir, "nvme2n1p1", "spare", "none")

	states, slots := mdDeviceMembersFromDir(mdDir)

	if states["nvme0n1p1"] != "in_sync" || states["nvme1n1"] != MDMemberStateMissing || states["nvme2n1p1"] != MDMemberStateIdleSpare {
		t.Fatalf("states = %v", states)
	}
	if slots["nvme0n1p1"] != 0 {
		t.Fatalf("slots[nvme0n1p1] = %d, want 0", slots["nvme0n1p1"])
	}
	slot, present := slots["nvme1n1"]
	if !present || slot != 1 {
		t.Fatalf("vanished member slot = %d (present=%v), want 1: its kernel slot is still occupied", slot, present)
	}
	_, present = slots["nvme2n1p1"]
	if present {
		t.Fatal("idle spare (slot none) must have no slot entry")
	}
	if len(states) != 3 || len(slots) != 2 {
		t.Fatalf("len(states) = %d, len(slots) = %d, want 3 and 2", len(states), len(slots))
	}
}

// TestMDDeviceMembersFromDir_ReplacementSharesSlot pins the documented trap:
// MDMemberSlots is NOT injective. An in-progress replacement is positioned at
// the SAME numeric slot as the primary it replaces (raid10_add_disk sets
// rdev->raid_disk = repl_slot), so two members map to one slot; only an
// abandoned "spare,replacement" leftover reads slot "none". Consumers may use
// the map as an occupancy set but must never invert it slot → member.
func TestMDDeviceMembersFromDir_ReplacementSharesSlot(t *testing.T) {
	t.Parallel()

	mdDir := t.TempDir()
	stageMember(t, mdDir, "nvme0n1p1", "in_sync,want_replacement", "0")
	stageMember(t, mdDir, "nvme3n1", "spare,replacement", "0")
	stageMember(t, mdDir, "nvme4n1", "spare,replacement", "none")

	states, slots := mdDeviceMembersFromDir(mdDir)

	if states["nvme3n1"] != "spare,replacement" || states["nvme4n1"] != "spare,replacement" {
		t.Fatalf("states = %v, want both replacements to keep their raw state", states)
	}
	if slots["nvme0n1p1"] != 0 || slots["nvme3n1"] != 0 {
		t.Fatalf("slots = %v, want primary and active replacement both at slot 0", slots)
	}
	_, present := slots["nvme4n1"]
	if present {
		t.Fatal("abandoned replacement (slot none) must have no slot entry")
	}
}

// TestMDDeviceMembersFromDir_SkipsNonMembers pins the readdir filter: entries
// that are not dev-* directories, and dev-* directories without a readable
// state, contribute neither a state nor a slot. An unreadable md dir yields
// empty (non-nil) maps.
func TestMDDeviceMembersFromDir_SkipsNonMembers(t *testing.T) {
	t.Parallel()

	mdDir := t.TempDir()
	stageMember(t, mdDir, "nvme0n1p1", "in_sync", "0")
	writeMemberFile(t, mdDir, "raid_disks", "2")
	writeMemberFile(t, mdDir, "dev-notadir", "")
	err := os.MkdirAll(filepath.Join(mdDir, "dev-stateless"), 0o750)
	if err != nil {
		t.Fatal(err)
	}
	writeMemberFile(t, filepath.Join(mdDir, "dev-stateless"), "slot", "1")

	states, slots := mdDeviceMembersFromDir(mdDir)
	if len(states) != 1 || len(slots) != 1 || slots["nvme0n1p1"] != 0 {
		t.Fatalf("states = %v, slots = %v, want only nvme0n1p1 at slot 0", states, slots)
	}

	states, slots = mdDeviceMembersFromDir(filepath.Join(mdDir, "does-not-exist"))
	if states == nil || slots == nil || len(states) != 0 || len(slots) != 0 {
		t.Fatalf("unreadable md dir: states = %v, slots = %v, want empty non-nil maps", states, slots)
	}
}

// TestGetDeviceInfo_MDMemberSlots threads the array-side member slots into
// DeviceInfo.MDMemberSlots for an MD array, from the same md dir read that
// fills MDMembers, and leaves the map empty (not nil) for a non-array device.
func TestGetDeviceInfo_MDMemberSlots(t *testing.T) { //nolint:paralleltest // gomonkey patches package-level funcs
	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patchIdentity(patches, blockIdentity{verdict: blkidNothingFound})
	// md101 is the md array here; sysfs has no such device.
	patches.ApplyFunc(IsMDArrayName, func(name string) bool { return name == "md101" })
	patches.ApplyFunc(GetDeviceType, func(deviceName string) string {
		if IsMDArrayName(deviceName) {
			return TypeMD10
		}

		return TypePartition
	})
	patches.ApplyFunc(getDeviceTransport, func(string) string { return TransportNVME })
	patches.ApplyFunc(getMDDeviceUUID, func(context.Context, string) string { return "77777901-3f1b-437d-a954-8235423f6c49" })
	var readDirs []string
	patches.ApplyFunc(mdDeviceMembersFromDir, func(mdDir string) (map[string]string, map[string]int) {
		readDirs = append(readDirs, mdDir)

		return map[string]string{"nvme0n1p1": "in_sync", "nvme1n1": MDMemberStateMissing, "nvme2n1p1": MDMemberStateIdleSpare},
			map[string]int{"nvme0n1p1": 0, "nvme1n1": 1}
	})

	device := getDeviceInfo(t.Context(), newScanState(), "md101", "")
	if !reflect.DeepEqual(device.MDMemberSlots, map[string]int{"nvme0n1p1": 0, "nvme1n1": 1}) {
		t.Fatalf("getDeviceInfo(md101).MDMemberSlots = %v, want the array-side slots", device.MDMemberSlots)
	}
	if len(device.MDMembers) != 3 {
		t.Fatalf("getDeviceInfo(md101).MDMembers = %v, want all three members", device.MDMembers)
	}
	if !reflect.DeepEqual(readDirs, []string{filepath.Join(SysfsClassPath, "md101", "md")}) {
		t.Fatalf("md dir read %v, want exactly one read of the array's own md dir", readDirs)
	}

	partition := getDeviceInfo(t.Context(), newScanState(), "nvme0n1p1", "nvme0n1")
	if partition.MDMemberSlots == nil || len(partition.MDMemberSlots) != 0 {
		t.Fatalf("getDeviceInfo(nvme0n1p1).MDMemberSlots = %v, want empty non-nil map", partition.MDMemberSlots)
	}
	if len(readDirs) != 1 {
		t.Fatalf("md dir read %v, want no read for a non-array device", readDirs)
	}
}
