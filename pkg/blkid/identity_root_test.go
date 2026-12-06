// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package blkid //nolint:testpackage // drives unexported getDeviceInfo and probeBlockIdentity against real media

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/meshstor/meshstor-csi/test/testdevice"
)

const (
	faultyImageSectors     = 131072 // 64 MiB scratch image
	faultyPartitionStart   = 2048
	faultyPartitionSectors = 65536 // 32 MiB: a 64 KiB multiple, so libblkid's v0.90/v1.0 MD probes land in its last 64 KiB
)

// requireRootTools skips unless running as root (sudo make test) with every
// tool the faulty-partition stack needs on PATH.
func requireRootTools(t *testing.T, tools ...string) {
	t.Helper()
	if os.Geteuid() != 0 {
		t.Skip("requires root (run via `sudo make test`)")
	}
	for _, tool := range tools {
		_, err := exec.LookPath(tool)
		if err != nil {
			t.Skipf("requires %s: %v", tool, err)
		}
	}
}

// runTool runs one setup command and fails the test on any error; it returns
// the trimmed output (losetup --show prints the device it attached).
func runTool(t *testing.T, stdin string, name string, args ...string) string {
	t.Helper()
	cmd := exec.Command(name, args...) //nolint:gosec,noctx // test-only setup of scratch loop/dm devices
	cmd.Stdin = strings.NewReader(stdin)
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s %v: %v\n%s", name, args, err, output)
	}

	return strings.TrimSpace(string(output))
}

// teardownTool runs one teardown command, ignoring failures: it runs from
// t.Cleanup, where a device may already be gone.
func teardownTool(name string, args ...string) {
	_ = exec.Command(name, args...).Run() //nolint:gosec,noctx // teardown of scratch loop/dm devices
}

// faultyPartition lays a one-partition GPT (and, with mdMember, an MD v1.2
// superblock written by mdadm) on a scratch image, then serves that image
// through loop → dm (linear, with an error target over holeSectors at
// partition-relative sector holeStart) → loop with partscan and direct I/O.
// It returns the partition's name on the last loop (e.g. "loop9p1"): its
// parent GPT and every sector outside the hole read back, and every read that
// touches the hole fails with EIO, the way one bad media region does.
func faultyPartition(t *testing.T, mdMember bool, holeStart int64, holeSectors int64) string { //nolint:revive // mdMember picks the partition's content, not a code path of the helper
	t.Helper()
	imagePath := filepath.Join(t.TempDir(), "disk.img")
	image, err := os.Create(imagePath) //nolint:gosec // path under t.TempDir
	if err != nil {
		t.Fatalf("create image: %v", err)
	}
	err = image.Truncate(faultyImageSectors * 512)
	_ = image.Close()
	if err != nil {
		t.Fatalf("size image: %v", err)
	}

	contentDevicePath := runTool(t, "", "losetup", "--find", "--show", "--partscan", imagePath)
	t.Cleanup(func() { teardownTool("losetup", "--detach", contentDevicePath) })
	runTool(t, "", "sgdisk", "--clear",
		fmt.Sprintf("--new=1:%d:%d", faultyPartitionStart, faultyPartitionStart+faultyPartitionSectors-1),
		"--change-name=1:meshstor-blkid-gap", contentDevicePath)
	runTool(t, "", "udevadm", "settle")
	if mdMember {
		// The superblock is written through the run's own md array, whose name
		// the TEST_DEVICE lock guards; the scratch device itself is not used.
		deviceName := filepath.Base(os.Getenv("TEST_DEVICE"))
		if deviceName == "" || deviceName == "." {
			t.Skip("set TEST_DEVICE to a block device (e.g. /dev/loop777) to run this case: its lock guards the md array name")
		}
		testdevice.LockDevice(t, deviceName)
		mdDevicePath := "/dev/" + testdevice.MDDeviceName(t, "md")
		t.Cleanup(func() { teardownTool("mdadm", "--stop", mdDevicePath) })
		runTool(t, "", "mdadm", "--create", mdDevicePath, "--run", "--force", "--metadata=1.2",
			"--level=1", "--raid-devices=2", contentDevicePath+"p1", "missing")
		runTool(t, "", "mdadm", "--stop", mdDevicePath)
	}
	runTool(t, "", "losetup", "--detach", contentDevicePath)
	runTool(t, "", "udevadm", "settle")

	backingDevicePath := runTool(t, "", "losetup", "--find", "--show", imagePath)
	t.Cleanup(func() { teardownTool("losetup", "--detach", backingDevicePath) })
	dmName := fmt.Sprintf("meshstor-blkid-gap-%d", os.Getpid())
	holeDiskStart := faultyPartitionStart + holeStart
	holeDiskEnd := holeDiskStart + holeSectors
	table := fmt.Sprintf("0 %d linear %s 0\n%d %d error\n%d %d linear %s %d\n",
		holeDiskStart, backingDevicePath,
		holeDiskStart, holeSectors,
		holeDiskEnd, faultyImageSectors-holeDiskEnd, backingDevicePath, holeDiskEnd)
	runTool(t, table, "dmsetup", "create", dmName)
	t.Cleanup(func() { teardownTool("dmsetup", "remove", "--retry", dmName) })

	devicePath := runTool(t, "", "losetup", "--find", "--show", "--partscan", "--direct-io=on", "/dev/mapper/"+dmName)
	partitionPath := devicePath + "p1"
	t.Cleanup(func() {
		teardownTool("losetup", "--detach", devicePath)
		teardownTool("udevadm", "settle")
	})
	runTool(t, "", "udevadm", "settle")
	// udev's own blkid already probed the new partition: drop whatever it
	// cached so every probe below reaches the media.
	runTool(t, "", "blockdev", "--flushbufs", devicePath, partitionPath)

	return filepath.Base(partitionPath)
}

// TestRootGetDeviceInfo_ReadErrorPastBodyProbe: libblkid aborts the whole
// probe — exit 2 with no tags at all, not even the PART_ENTRY_* it reads off
// the parent's GPT — on an I/O error at ANY offset it probes (32K for
// iso9660/UDF, 64K, 1M, the device tail for MD v0.90/v1.0, ...). No single
// region read after the fact — such as the 4 KiB MD superblock region — covers
// them all, so a local partition whose bad sectors lie anywhere else in blkid's
// probe window must not come out with a blank PartitionUUID and
// MediaUnreadable=false: positively blank, although nothing about its identity
// was read. A blank identity must carry the flag whenever a read failed.
//
// The control pins the premise the flag rule relies on: with the media fully
// readable, a blank GPT partition is never "nothing found" — blkid exits 0
// with its PART_ENTRY_* tags.
//
//nolint:paralleltest,gocognit // attaches loop devices and creates dm/md devices; premise checks per case keep the repro self-proving
func TestRootGetDeviceInfo_ReadErrorPastBodyProbe(t *testing.T) {
	requireRootTools(t, "losetup", "sgdisk", "dmsetup", "udevadm", "blockdev", "mdadm", "blkid")

	testCases := []struct {
		name        string
		mdMember    bool
		holeStart   int64
		holeSectors int64
		readable    bool
	}{
		{
			// the hole sits right past the partition's end: nothing the probe reads fails
			name: "control_hole_outside_partition", holeStart: faultyPartitionSectors, holeSectors: 8, readable: true,
		},
		{
			// a fresh partition (no superblock yet): blkid walks every prober and
			// hits the iso9660/UDF read at 32K
			name: "blank_partition_eio_at_32k", holeStart: 64, holeSectors: 8,
		},
		{
			// a data-bearing member: libblkid's linux_raid prober reads the
			// v0.90/v1.0 tail locations before the v1.2 superblock at 4K
			name: "md_member_eio_in_last_64k", mdMember: true, holeStart: faultyPartitionSectors - 128, holeSectors: 128,
		},
	}
	for _, testCase := range testCases { //nolint:paralleltest // attaches loop devices and creates dm/md devices
		t.Run(testCase.name, func(t *testing.T) {
			partitionName := faultyPartition(t, testCase.mdMember, testCase.holeStart, testCase.holeSectors)
			partitionPath := "/dev/" + partitionName

			identity := probeBlockIdentity(t.Context(), partitionPath)
			region, err := readMediaRegion(t.Context(), partitionPath, mdSuperblockOffset, mdSuperblockProbeSize)
			if err != nil {
				t.Fatalf("premise: the 4 KiB body probe region of %s must read back: %v", partitionPath, err)
			}
			if testCase.mdMember && !hasMDSuperblockMagic(region) {
				t.Fatalf("premise: %s must carry a live MD v1.2 superblock at 4 KiB", partitionPath)
			}
			if testCase.readable {
				if identity.verdict != blkidTagsFound || identity.partitionUUID == "" {
					t.Fatalf("premise: blkid on a readable blank GPT partition = %+v, want tags with PART_ENTRY_UUID", identity)
				}
			}
			if !testCase.readable && identity.verdict != blkidNothingFound {
				t.Fatalf("premise: blkid with EIO at partition sector %d = %+v, want exit 2 (probe aborted)", testCase.holeStart, identity)
			}

			device := getDeviceInfo(t.Context(), newScanState(), partitionName, "")
			if device.DeviceType != TypePartition || device.DeviceTransport == TransportNVMEoF {
				t.Fatalf("getDeviceInfo(%s) type %q transport %q, want a local partition", partitionName, device.DeviceType, device.DeviceTransport)
			}
			if testCase.readable {
				if device.PartitionUUID == "" || device.MediaUnreadable {
					t.Fatalf("getDeviceInfo(%s) PartitionUUID = %q, MediaUnreadable = %v; want the GPT identity, readable",
						partitionName, device.PartitionUUID, device.MediaUnreadable)
				}

				return
			}
			if device.PartitionUUID == "" && !device.MediaUnreadable {
				t.Fatalf("getDeviceInfo(%s) PartitionUUID = %q, MDUUID = %q, MediaUnreadable = false: blkid aborted on EIO at partition sector %d, "+
					"yet the partition is certified blank because the 4 KiB body probe read back", partitionName, device.PartitionUUID, device.MDUUID, testCase.holeStart)
			}
		})
	}
}
