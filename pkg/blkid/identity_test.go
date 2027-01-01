// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package blkid //nolint:testpackage // tests unexported probeBlockIdentity and scanState

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/diskfs/go-diskfs/partition/gpt"
)

// blkidArgv is the exact argument vector getDeviceInfo has always used; a
// double that ignores argv would also pass for `blkid -p` (cache-less but
// tag-less), so every fake pins it.
func blkidArgv(devicePath string) []string {
	return []string{"-o", "export", "-p", devicePath}
}

const testDevicePath = "/dev/nvme9n1p1"

// fakeBlkid returns an exec.CommandContext double for `blkid -o export -p
// testDevicePath` that prints output and exits with exitCode; any other program
// or argument vector fails the test.
func fakeBlkid(t *testing.T, output string, exitCode int) func(context.Context, string, ...string) *exec.Cmd {
	t.Helper()

	return func(_ context.Context, name string, args ...string) *exec.Cmd {
		if name != "blkid" || !reflect.DeepEqual(args, blkidArgv(testDevicePath)) {
			t.Errorf("exec %s %v, want blkid %v", name, args, blkidArgv(testDevicePath))
		}

		return exec.Command("sh", "-c", fmt.Sprintf("printf '%%s' '%s'; exit %d", output, exitCode)) //nolint:gosec,noctx // test double; exec.CommandContext is the patched target
	}
}

const testPartitionTags = "DEVNAME=/dev/nvme9n1p1\nUUID=77777801-3f1b-437d-a954-8235423f6c49\n" +
	"PART_ENTRY_SCHEME=gpt\nPART_ENTRY_NAME=meshstor-01-f9ea-pvc\nPART_ENTRY_UUID=77777701-f9ea-437d-a954-8235423f6c49\n"

func TestProbeBlockIdentity_ParsesTags(t *testing.T) { //nolint:paralleltest // gomonkey patches package-level funcs
	patches := gomonkey.ApplyFunc(exec.CommandContext, fakeBlkid(t, testPartitionTags, 0))
	defer patches.Reset()

	identity := probeBlockIdentity(t.Context(), testDevicePath)
	if identity.verdict != blkidTagsFound {
		t.Fatalf("probeBlockIdentity() verdict = %v, want blkidTagsFound", identity.verdict)
	}
	if identity.fsUUID != "77777801-3f1b-437d-a954-8235423f6c49" ||
		identity.partitionUUID != "77777701-f9ea-437d-a954-8235423f6c49" ||
		identity.partitionLabel != "meshstor-01-f9ea-pvc" {
		t.Fatalf("probeBlockIdentity() = %+v, tags not parsed", identity)
	}
}

func TestProbeBlockIdentity_ParsesPartitionType(t *testing.T) { //nolint:paralleltest // gomonkey patches package-level funcs
	patches := gomonkey.ApplyFunc(exec.CommandContext, fakeBlkid(t, testPartitionTags+"PART_ENTRY_TYPE=4be17215-8f54-4485-b42a-e41c394572e4\n", 0))
	defer patches.Reset()

	identity := probeBlockIdentity(t.Context(), testDevicePath)
	if identity.partitionType != CreatingPartitionType {
		t.Fatalf("probeBlockIdentity() partitionType = %q, want %q", identity.partitionType, CreatingPartitionType)
	}
}

// TestProbeBlockIdentity_ExitTwoIsNothingFound: blkid exits 2 with no output
// for a blank device, an EIO on its first read and an unopenable path alike, so
// exit 2 is "nothing found", never "blank" — only a media read settles that.
func TestProbeBlockIdentity_ExitTwoIsNothingFound(t *testing.T) { //nolint:paralleltest // gomonkey patches package-level funcs
	patches := gomonkey.ApplyFunc(exec.CommandContext, fakeBlkid(t, "", blkidExitNotFound))
	defer patches.Reset()

	identity := probeBlockIdentity(t.Context(), testDevicePath)
	if identity.verdict != blkidNothingFound {
		t.Fatalf("probeBlockIdentity() verdict = %v, want blkidNothingFound", identity.verdict)
	}
	if identity.fsUUID != "" || identity.partitionUUID != "" || identity.partitionLabel != "" {
		t.Fatalf("probeBlockIdentity() = %+v, want no tags", identity)
	}
}

// TestProbeBlockIdentity_OtherFailuresAreFailed: only exit 2 may reach the
// "nothing found" path. Usage errors (4), ambivalent probes (8), a getopt
// failure (1), a signal, and an unrunnable binary all leave the tags unknown
// even though the media may be perfectly readable — they must not be certified
// blank by a successful media read.
func TestProbeBlockIdentity_OtherFailuresAreFailed(t *testing.T) { //nolint:paralleltest,tparallel // gomonkey patches package-level funcs
	testCases := []struct {
		name string
		fake func(context.Context, string, ...string) *exec.Cmd
	}{
		{name: "exit_1_getopt", fake: fakeBlkid(t, "blkid: unrecognized option\n", 1)},
		{name: "exit_4_usage", fake: fakeBlkid(t, "blkid: The low-level probing mode requires a device\n", 4)},
		{name: "exit_8_ambivalent", fake: fakeBlkid(t, "blkid: /dev/nvme9n1p1: ambivalent result\n", 8)},
		{name: "killed_by_signal", fake: func(context.Context, string, ...string) *exec.Cmd {
			return exec.Command("sh", "-c", "kill -9 $$") //nolint:noctx // test double
		}},
		{name: "exec_not_found", fake: func(context.Context, string, ...string) *exec.Cmd {
			return exec.Command("/nonexistent/blkid", "-o", "export", "-p", "/dev/nvme9n1p1") //nolint:noctx // test double
		}},
	}
	for _, testCase := range testCases { //nolint:paralleltest // gomonkey patches package-level funcs
		t.Run(testCase.name, func(t *testing.T) {
			patches := gomonkey.ApplyFunc(exec.CommandContext, testCase.fake)
			defer patches.Reset()

			identity := probeBlockIdentity(t.Context(), testDevicePath)
			if identity.verdict != blkidFailed {
				t.Fatalf("probeBlockIdentity() verdict = %v, want blkidFailed", identity.verdict)
			}
		})
	}
}

// TestProbeBlockIdentity_ExpiredContextSkipsExec: with the scan's context
// already done there is no budget left to run blkid; the verdict is failed
// (identity unknown) and no process is spawned.
func TestProbeBlockIdentity_ExpiredContextSkipsExec(t *testing.T) { //nolint:paralleltest // gomonkey patches package-level funcs
	spawned := false
	patches := gomonkey.ApplyFunc(exec.CommandContext, func(context.Context, string, ...string) *exec.Cmd {
		spawned = true

		return exec.Command("sh", "-c", "printf '"+testPartitionTags+"'") //nolint:noctx // test double
	})
	defer patches.Reset()

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	identity := probeBlockIdentity(ctx, testDevicePath)
	if identity.verdict != blkidFailed {
		t.Fatalf("probeBlockIdentity(cancelled ctx) verdict = %v, want blkidFailed", identity.verdict)
	}
	if spawned {
		t.Fatal("probeBlockIdentity(cancelled ctx) spawned blkid, want no exec")
	}
}

// TestProbeBlockIdentity_HungChildIsBounded pins the bound against a child that
// does not die when the context expires: a blkid stuck in a D-state read
// ignores SIGKILL until the I/O completes, and exec.Cmd.Wait blocks in waitpid
// regardless of WaitDelay (which only shortens the pipe drain). The probe must
// give up on ctx expiry and report failed, leaving the wait to finish on its own.
func TestProbeBlockIdentity_HungChildIsBounded(t *testing.T) { //nolint:paralleltest // gomonkey patches package-level funcs
	const hang = 3 * time.Second
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	patches := gomonkey.ApplyMethod(reflect.TypeFor[*exec.Cmd](), "CombinedOutput", func(*exec.Cmd) ([]byte, error) {
		// Stays blocked long after the ctx below expires, like a D-state child.
		select {
		case <-release:
		case <-time.After(hang):
		}

		return nil, errTestIO
	})
	defer patches.Reset()

	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	identity := probeBlockIdentity(ctx, testDevicePath)
	if identity.verdict != blkidFailed {
		t.Fatalf("probeBlockIdentity(hung blkid) verdict = %v, want blkidFailed (a hung probe is not a blank device)", identity.verdict)
	}
	if time.Since(start) >= hang/2 {
		t.Fatalf("probeBlockIdentity(hung blkid) returned after %v, want ~ctx deadline: the exec is not bounded", time.Since(start))
	}
}

// identityProbes records what the identity fakes were asked for: the device
// paths handed to blkid, the device paths read directly, and those reads as
// "path@offset+size".
type identityProbes struct {
	blkidPaths  []string
	readPaths   []string
	readRegions []string
}

// patchIdentity replaces probeBlockIdentity with a stub returning identity and
// readMediaRegion with a stub failing for the paths in unreadable, recording
// every call.
func patchIdentity(patches *gomonkey.Patches, identity blockIdentity, unreadable ...string) *identityProbes {
	probes := &identityProbes{}
	patches.ApplyFunc(probeBlockIdentity, func(_ context.Context, devicePath string) blockIdentity {
		probes.blkidPaths = append(probes.blkidPaths, devicePath)

		return identity
	})
	patches.ApplyFunc(readMediaRegion, func(_ context.Context, devicePath string, offset int64, size int) ([]byte, error) {
		probes.readPaths = append(probes.readPaths, devicePath)
		probes.readRegions = append(probes.readRegions, fmt.Sprintf("%s@%d+%d", devicePath, offset, size))
		if slices.Contains(unreadable, devicePath) {
			return nil, errTestIO
		}

		return make([]byte, size), nil
	})

	return probes
}

func TestScanStateProbeIdentity(t *testing.T) { //nolint:paralleltest,tparallel,funlen // gomonkey patches package-level funcs; one case per device class and verdict
	tagsFound := blockIdentity{fsUUID: "77777801-3f1b-437d-a954-8235423f6c49", partitionUUID: "77777701-f9ea-437d-a954-8235423f6c49", verdict: blkidTagsFound}
	nothingFound := blockIdentity{verdict: blkidNothingFound}
	failed := blockIdentity{verdict: blkidFailed}

	testCases := []struct {
		name            string
		deviceType      string
		deviceTransport string
		blkid           blockIdentity
		unreadable      []string
		wantIdentity    blockIdentity
		wantUnreadable  bool
		wantBlkidPaths  []string
		wantReadPaths   []string
	}{
		{
			name: "local_partition_tags", deviceType: TypePartition, deviceTransport: TransportNVME, blkid: tagsFound,
			wantIdentity: tagsFound, wantBlkidPaths: []string{"/dev/nvme9n1p1"}, wantReadPaths: []string{"/dev/nvme9n1"},
		},
		{
			// The readable parent GPT lists the partition, so libblkid would have
			// reported its PART_ENTRY_* tags: nothing found means the probe
			// aborted on an I/O error somewhere it reads, however the body reads.
			name: "local_partition_nothing_found", deviceType: TypePartition, deviceTransport: TransportNVME, blkid: nothingFound,
			wantIdentity: nothingFound, wantUnreadable: true, wantBlkidPaths: []string{"/dev/nvme9n1p1"}, wantReadPaths: []string{"/dev/nvme9n1"},
		},
		{
			// PARTUUID lives in the parent's GPT: with that unreadable the identity
			// is unknown whatever blkid would say about the body, so blkid is not
			// even run (one dead disk must cost one timeout, not one per partition).
			name: "local_partition_parent_gpt_unreadable", deviceType: TypePartition, deviceTransport: TransportNVME, blkid: tagsFound, unreadable: []string{"/dev/nvme9n1"},
			wantIdentity: blockIdentity{}, wantUnreadable: true, wantBlkidPaths: nil, wantReadPaths: []string{"/dev/nvme9n1"},
		},
		{
			name: "local_partition_blkid_failed", deviceType: TypePartition, deviceTransport: TransportNVME, blkid: failed,
			wantIdentity: failed, wantUnreadable: true, wantBlkidPaths: []string{"/dev/nvme9n1p1"}, wantReadPaths: []string{"/dev/nvme9n1"},
		},
		{
			// A remote namespace's MDUUID is blkid's UUID= off the media; its
			// PartitionUUID (sysfs nguid) is not, so no parent GPT sentinel applies.
			name: "remote_tags", deviceType: TypeDisk, deviceTransport: TransportNVMEoF, blkid: tagsFound,
			wantIdentity: tagsFound, wantBlkidPaths: []string{"/dev/nvme9n1p1"}, wantReadPaths: nil,
		},
		{
			name: "remote_readable_blank", deviceType: TypeDisk, deviceTransport: TransportNVMEoF, blkid: nothingFound,
			wantIdentity: nothingFound, wantBlkidPaths: []string{"/dev/nvme9n1p1"}, wantReadPaths: []string{"/dev/nvme9n1p1"},
		},
		{
			name: "remote_body_unreadable", deviceType: TypeDisk, deviceTransport: TransportNVMEoF, blkid: nothingFound, unreadable: []string{"/dev/nvme9n1p1"},
			wantIdentity: nothingFound, wantUnreadable: true, wantBlkidPaths: []string{"/dev/nvme9n1p1"}, wantReadPaths: []string{"/dev/nvme9n1p1"},
		},
		{
			name: "remote_blkid_failed", deviceType: TypeDisk, deviceTransport: TransportNVMEoF, blkid: failed,
			wantIdentity: failed, wantUnreadable: true, wantBlkidPaths: []string{"/dev/nvme9n1p1"}, wantReadPaths: nil,
		},
		{
			// An MD array's identity (MDUUID) comes from sysfs, not blkid: an
			// inactive array reads EIO yet is fully identified, so it never carries
			// the flag and its media is not probed.
			name: "md_array_blkid_failed", deviceType: TypeMD10, deviceTransport: "", blkid: failed,
			wantIdentity: failed, wantBlkidPaths: []string{"/dev/nvme9n1p1"}, wantReadPaths: nil,
		},
		{
			name: "md_array_nothing_found", deviceType: TypeMD10, deviceTransport: "", blkid: nothingFound, unreadable: []string{"/dev/nvme9n1p1"},
			wantIdentity: nothingFound, wantBlkidPaths: []string{"/dev/nvme9n1p1"}, wantReadPaths: nil,
		},
		{
			// A local whole disk carries no blkid-derived identity (its GPT is read
			// by goparted); a hung one is not flagged here.
			name: "local_disk_blkid_failed", deviceType: TypeDisk, deviceTransport: TransportNVME, blkid: failed,
			wantIdentity: failed, wantBlkidPaths: []string{"/dev/nvme9n1p1"}, wantReadPaths: nil,
		},
	}
	for _, testCase := range testCases { //nolint:paralleltest // gomonkey patches package-level funcs
		t.Run(testCase.name, func(t *testing.T) {
			patches := gomonkey.NewPatches()
			defer patches.Reset()
			probes := patchIdentity(patches, testCase.blkid, testCase.unreadable...)

			scan := newScanState()
			identity, unreadable := scan.probeIdentity(t.Context(), "/dev/nvme9n1p1", testCase.deviceType, testCase.deviceTransport, "nvme9n1")
			if identity != testCase.wantIdentity {
				t.Fatalf("probeIdentity() identity = %+v, want %+v", identity, testCase.wantIdentity)
			}
			if unreadable != testCase.wantUnreadable {
				t.Fatalf("probeIdentity() unreadable = %v, want %v", unreadable, testCase.wantUnreadable)
			}
			if !reflect.DeepEqual(probes.blkidPaths, testCase.wantBlkidPaths) {
				t.Fatalf("blkid probed %v, want %v", probes.blkidPaths, testCase.wantBlkidPaths)
			}
			if !reflect.DeepEqual(probes.readPaths, testCase.wantReadPaths) {
				t.Fatalf("media read %v, want %v", probes.readPaths, testCase.wantReadPaths)
			}
			bodyRegion := fmt.Sprintf("%s@%d+%d", testDevicePath, mdSuperblockOffset, mdSuperblockProbeSize)
			if slices.Contains(probes.readPaths, testDevicePath) && !slices.Contains(probes.readRegions, bodyRegion) {
				t.Fatalf("media read %v, want the body probe to cover the MD superblock region %s", probes.readRegions, bodyRegion)
			}
		})
	}
}

// TestScanStateProbeIdentity_RemoteMDMagicIsUnreadable: blkid reporting
// nothing for a remote namespace whose 4 KiB region carries MD magic did not
// probe it to the end — libblkid's v0.90/v1.0 tail probes run first and abort
// it on an I/O error — so the MDUUID is unknown, not blank.
func TestScanStateProbeIdentity_RemoteMDMagicIsUnreadable(t *testing.T) { //nolint:paralleltest // gomonkey patches package-level funcs
	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyFunc(probeBlockIdentity, func(context.Context, string) blockIdentity {
		return blockIdentity{verdict: blkidNothingFound}
	})
	invoked := patchProbe(patches, mdMagicRegion(), nil)

	_, unreadable := newScanState().probeIdentity(t.Context(), testDevicePath, TypeDisk, TransportNVMEoF, "")
	if !*invoked || !unreadable {
		t.Fatalf("probeIdentity(remote, MD magic at 4 KiB) unreadable = %v (superblock region read: %v), want true", unreadable, *invoked)
	}
}

// TestScanStateProbeIdentity_ParentProbedOncePerScan: the parent GPT sentinel
// is memoized per scan, so a hung disk costs one probe timeout for all of its
// partitions instead of one each, and a healthy disk is read once, not per
// partition.
func TestScanStateProbeIdentity_ParentProbedOncePerScan(t *testing.T) { //nolint:paralleltest // gomonkey patches package-level funcs
	patches := gomonkey.NewPatches()
	defer patches.Reset()
	probes := patchIdentity(patches, blockIdentity{verdict: blkidTagsFound}, "/dev/nvme8n1")

	scan := newScanState()
	for _, partitionName := range []string{"nvme8n1p1", "nvme8n1p2", "nvme8n1p3"} {
		_, unreadable := scan.probeIdentity(t.Context(), "/dev/"+partitionName, TypePartition, TransportNVME, "nvme8n1")
		if !unreadable {
			t.Fatalf("probeIdentity(%s) unreadable = false, want true (parent GPT unreadable)", partitionName)
		}
	}
	for _, partitionName := range []string{"nvme9n1p1", "nvme9n1p2"} {
		_, unreadable := scan.probeIdentity(t.Context(), "/dev/"+partitionName, TypePartition, TransportNVME, "nvme9n1")
		if unreadable {
			t.Fatalf("probeIdentity(%s) unreadable = true, want false (parent GPT readable)", partitionName)
		}
	}
	wantRegions := []string{
		fmt.Sprintf("/dev/nvme8n1@0+%d", gptProbeSize),
		fmt.Sprintf("/dev/nvme9n1@0+%d", gptProbeSize),
	}
	if !reflect.DeepEqual(probes.readRegions, wantRegions) {
		t.Fatalf("media read %v, want each parent's primary GPT once: %v", probes.readRegions, wantRegions)
	}
	if !reflect.DeepEqual(probes.blkidPaths, []string{"/dev/nvme9n1p1", "/dev/nvme9n1p2"}) {
		t.Fatalf("blkid probed %v, want only the partitions of the readable disk", probes.blkidPaths)
	}
	// A fresh scan must not inherit last scan's verdict: the disk may be back.
	_, unreadable := newScanState().probeIdentity(t.Context(), "/dev/nvme8n1p1", TypePartition, TransportNVME, "nvme8n1")
	if !unreadable || len(probes.readPaths) != 3 {
		t.Fatalf("new scan: unreadable = %v, media read %v; want a fresh parent probe", unreadable, probes.readPaths)
	}
}

// TestScanStateProbeIdentity_DiskWithUnreadableGPTSkipsBlkid: a local disk
// whose primary GPT did not read in this scan is not asked again by blkid,
// which would only wait out its own timeout; a disk whose GPT read back, or
// whose GPT this scan never read, still is.
func TestScanStateProbeIdentity_DiskWithUnreadableGPTSkipsBlkid(t *testing.T) { //nolint:paralleltest // gomonkey patches package-level funcs
	patches := gomonkey.NewPatches()
	defer patches.Reset()
	probes := patchIdentity(patches, blockIdentity{verdict: blkidTagsFound}, "/dev/nvme8n1")

	scan := newScanState()
	scan.probeIdentity(t.Context(), "/dev/nvme8n1p1", TypePartition, TransportNVME, "nvme8n1")
	scan.probeIdentity(t.Context(), "/dev/nvme9n1p1", TypePartition, TransportNVME, "nvme9n1")
	probes.blkidPaths = nil

	identity, unreadable := scan.probeIdentity(t.Context(), "/dev/nvme8n1", TypeDisk, TransportNVME, "nvme8")
	if identity != (blockIdentity{verdict: blkidFailed}) || unreadable {
		t.Fatalf("probeIdentity(disk with unreadable GPT) = %+v, unreadable %v; want a failed blkid verdict, not unreadable", identity, unreadable)
	}
	scan.probeIdentity(t.Context(), "/dev/nvme9n1", TypeDisk, TransportNVME, "nvme9")
	scan.probeIdentity(t.Context(), "/dev/nvme7n1", TypeDisk, TransportNVME, "nvme7")
	if !reflect.DeepEqual(probes.blkidPaths, []string{"/dev/nvme9n1", "/dev/nvme7n1"}) {
		t.Fatalf("blkid probed %v, want only the disks whose GPT this scan did not find unreadable", probes.blkidPaths)
	}
}

const (
	testCreatingUUID = "77777701-f9ea-437d-a954-8235423f6c49"
	testReadyUUID    = "77777702-0b1c-437d-a954-8235423f6c49"
	testLinuxRAID    = "a19d880f-05fc-4d3b-a006-743f0f84911e"
)

// testGPTRegion writes a GPT holding a 16 MiB CREATING entry at 1 MiB and a
// 16 MiB ready entry at 17 MiB onto a sparse 64 MiB file, as go-diskfs writes
// a drive's table, and returns the file's first gptProbeSize bytes, the region
// the scan reads off a parent. tableEntries is how many entries the table has
// room for.
func testGPTRegion(t *testing.T, logicalBlockSize int, tableEntries int64) []byte {
	t.Helper()
	const sizeBytes, mebibyte = 64 << 20, 1 << 20
	sectors := uint64(mebibyte / logicalBlockSize) //nolint:gosec // 512 or 4096
	path := filepath.Join(t.TempDir(), "disk.img")
	file, err := os.Create(path) //nolint:gosec // a file in the test temp dir
	if err != nil {
		t.Fatalf("create %s: %v", path, err)
	}
	defer file.Close() //nolint:errcheck // the write is checked below
	err = file.Truncate(sizeBytes)
	if err != nil {
		t.Fatalf("size %s: %v", path, err)
	}
	table := &gpt.Table{LogicalSectorSize: logicalBlockSize, PhysicalSectorSize: logicalBlockSize, ProtectiveMBR: true, Partitions: []*gpt.Partition{
		{Index: 1, Start: sectors, End: 17*sectors - 1, Type: gpt.Type(CreatingPartitionType), Name: "meshstor-01-f9ea-pvc-458809c8-9d47", GUID: testCreatingUUID},
		{Index: 2, Start: 17 * sectors, End: 33*sectors - 1, Type: gpt.Type(testLinuxRAID), Name: "meshstor-02-0b1c-pvc-458809c8-9d47", GUID: testReadyUUID},
	}}
	arraySize := reflect.ValueOf(table).Elem().FieldByName("partitionArraySize")
	reflect.NewAt(arraySize.Type(), arraySize.Addr().UnsafePointer()).Elem().SetInt(tableEntries)
	err = table.Write(file, sizeBytes)
	if err != nil {
		t.Fatalf("write the GPT to %s: %v", path, err)
	}
	region := make([]byte, gptProbeSize)
	_, err = file.ReadAt(region, 0)
	if err != nil {
		t.Fatalf("read the GPT region of %s: %v", path, err)
	}

	return region
}

// TestPartitionTableIdentity: the identity of a partition whose blkid failed is
// taken from its entry in the parent's GPT region only for a CREATING entry
// that starts where sysfs says the partition starts (sysfs counts 512-byte
// sectors, the entry logical blocks), and only from a whole table whose
// checksums hold. The logical block size comes from where the header sits in
// the region, not from sysfs, whose queue attributes wait out a queue freeze.
func TestPartitionTableIdentity(t *testing.T) { //nolint:paralleltest,tparallel,funlen // gomonkey patches package-level funcs; one case per table shape
	creating := blockIdentity{partitionUUID: testCreatingUUID, partitionLabel: "meshstor-01-f9ea-pvc-458809c8-9d47", partitionType: CreatingPartitionType, verdict: blkidTagsFound}
	header512 := testGPTRegion(t, 512, 128)[512:1024]
	testCases := []struct {
		name             string
		logicalBlockSize int
		tableEntries     int64 // 128 when not given
		sysfsStart       string
		change           func(region []byte) []byte
		wantIdentity     blockIdentity
		wantFound        bool
	}{
		{name: "creating_512", logicalBlockSize: 512, sysfsStart: "2048", wantIdentity: creating, wantFound: true},
		{name: "creating_4096", logicalBlockSize: 4096, sysfsStart: "2048", wantIdentity: creating, wantFound: true},
		{name: "creating_512_in_a_table_of_256", logicalBlockSize: 512, tableEntries: 256, sysfsStart: "2048", wantIdentity: creating, wantFound: true},
		{name: "creating_4096_in_a_table_of_256", logicalBlockSize: 4096, tableEntries: 256, sysfsStart: "2048", wantIdentity: creating, wantFound: true},
		{name: "ready_entry", logicalBlockSize: 512, sysfsStart: "34816"},
		{name: "start_in_logical_blocks_is_not_sysfs_start", logicalBlockSize: 4096, sysfsStart: "256"},
		{name: "no_entry_at_start", logicalBlockSize: 512, sysfsStart: "4096"},
		{name: "sysfs_start_unreadable", logicalBlockSize: 512, sysfsStart: ""},
		{name: "entries_checksum_broken", logicalBlockSize: 512, sysfsStart: "2048", change: func(region []byte) []byte {
			region[2*512+60] = 'X' // a byte of the first entry's name

			return region
		}},
		{name: "no_gpt", logicalBlockSize: 512, sysfsStart: "2048", change: func(region []byte) []byte { return make([]byte, len(region)) }},
		{name: "region_short_of_the_entries", logicalBlockSize: 4096, sysfsStart: "2048", change: func(region []byte) []byte { return region[:16*1024] }},
		{name: "no_region", logicalBlockSize: 512, sysfsStart: "2048", change: func([]byte) []byte { return nil }},
		{name: "4096_with_a_512_header_left_at_512", logicalBlockSize: 4096, sysfsStart: "2048", wantIdentity: creating, wantFound: true, change: func(region []byte) []byte {
			copy(region[512:1024], header512) // go-diskfs does not write bytes 512-4095 of a 4096 drive

			return region
		}},
	}
	for _, testCase := range testCases { //nolint:paralleltest // gomonkey patches package-level funcs
		t.Run(testCase.name, func(t *testing.T) {
			region := testGPTRegion(t, testCase.logicalBlockSize, cmp.Or(testCase.tableEntries, 128))
			if testCase.change != nil {
				region = testCase.change(region)
			}
			patches := gomonkey.ApplyFunc(GetDeviceLogicalSectorSize, func(deviceName string) uint16 {
				t.Errorf("logical block size of %s read from sysfs, want it from the GPT region", deviceName)

				return 0
			})
			patches.ApplyFunc(readSysfsFile, func(path string) string {
				if path != filepath.Join(SysfsClassPath, "nvme9n1p1", "start") {
					t.Errorf("sysfs read %s, want the partition's start", path)
				}

				return testCase.sysfsStart
			})
			defer patches.Reset()

			identity, found := partitionTableIdentity(region, "nvme9n1p1")
			if identity != testCase.wantIdentity || found != testCase.wantFound {
				t.Fatalf("partitionTableIdentity() = %+v, %v; want %+v, %v", identity, found, testCase.wantIdentity, testCase.wantFound)
			}
		})
	}
}

// TestScanStateProbeIdentity_CreatingEntryWhenBlkidFails: blkid on a partition
// being zeroed waits behind the zero writes and times out, so a local partition
// whose probe gave no tags is looked up in its parent's GPT, and a CREATING
// entry names it; anything else stays unreadable, and the GPT is not read for a
// partition blkid named, a parent whose GPT did not read, or a remote device.
func TestScanStateProbeIdentity_CreatingEntryWhenBlkidFails(t *testing.T) { //nolint:paralleltest,tparallel // gomonkey patches package-level funcs
	tagsFound := blockIdentity{fsUUID: "77777801-3f1b-437d-a954-8235423f6c49", partitionUUID: testCreatingUUID, verdict: blkidTagsFound}
	failed := blockIdentity{verdict: blkidFailed}
	nothingFound := blockIdentity{verdict: blkidNothingFound}
	fromTable := blockIdentity{partitionUUID: testCreatingUUID, partitionLabel: "meshstor-01", partitionType: CreatingPartitionType, verdict: blkidTagsFound}
	testCases := []struct {
		name            string
		deviceTransport string
		blkid           blockIdentity
		tableFound      bool
		unreadable      []string
		wantIdentity    blockIdentity
		wantUnreadable  bool
		wantTableReads  []string
	}{
		{name: "failed_creating_entry", deviceTransport: TransportNVME, blkid: failed, tableFound: true, wantIdentity: fromTable, wantTableReads: []string{"nvme9n1p1"}},
		{name: "nothing_found_creating_entry", deviceTransport: TransportNVME, blkid: nothingFound, tableFound: true, wantIdentity: fromTable, wantTableReads: []string{"nvme9n1p1"}},
		{name: "failed_no_creating_entry", deviceTransport: TransportNVME, blkid: failed, wantIdentity: failed, wantUnreadable: true, wantTableReads: []string{"nvme9n1p1"}},
		{name: "blkid_tags", deviceTransport: TransportNVME, blkid: tagsFound, tableFound: true, wantIdentity: tagsFound},
		{name: "parent_gpt_unreadable", deviceTransport: TransportNVME, blkid: failed, tableFound: true, unreadable: []string{"/dev/nvme9n1"}, wantIdentity: blockIdentity{}, wantUnreadable: true},
		{name: "remote_blkid_failed", deviceTransport: TransportNVMEoF, blkid: failed, tableFound: true, wantIdentity: failed, wantUnreadable: true},
	}
	for _, testCase := range testCases { //nolint:paralleltest // gomonkey patches package-level funcs
		t.Run(testCase.name, func(t *testing.T) {
			patches := gomonkey.NewPatches()
			defer patches.Reset()
			patchIdentity(patches, testCase.blkid, testCase.unreadable...)
			var tableReads []string
			patches.ApplyFunc(partitionTableIdentity, func(gptRegion []byte, partitionName string) (blockIdentity, bool) {
				if len(gptRegion) != gptProbeSize {
					t.Errorf("GPT region of %d bytes, want the scan's %d-byte read of the parent", len(gptRegion), gptProbeSize)
				}
				tableReads = append(tableReads, partitionName)
				if !testCase.tableFound {
					return blockIdentity{}, false
				}

				return fromTable, true
			})

			identity, unreadable := newScanState().probeIdentity(t.Context(), testDevicePath, TypePartition, testCase.deviceTransport, "nvme9n1")
			if identity != testCase.wantIdentity || unreadable != testCase.wantUnreadable {
				t.Fatalf("probeIdentity() = %+v, unreadable %v; want %+v, unreadable %v", identity, unreadable, testCase.wantIdentity, testCase.wantUnreadable)
			}
			if !reflect.DeepEqual(tableReads, testCase.wantTableReads) {
				t.Fatalf("GPT read for %v, want %v", tableReads, testCase.wantTableReads)
			}
		})
	}
}

// TestScanStateProbeIdentity_CreatingEntryFromTheScansGPTRead: the entry that
// names a partition whose blkid failed comes from the parent's GPT region the
// scan already read (bounded, once per parent), so the fallback opens no
// device: a drive that slowed after that read cannot stall the scan in it.
func TestScanStateProbeIdentity_CreatingEntryFromTheScansGPTRead(t *testing.T) { //nolint:paralleltest // gomonkey patches package-level funcs
	region := testGPTRegion(t, 512, 128)
	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyFunc(probeBlockIdentity, func(context.Context, string) blockIdentity {
		return blockIdentity{verdict: blkidFailed}
	})
	var mediaReads []string
	patches.ApplyFunc(readMediaRegion, func(_ context.Context, devicePath string, offset int64, size int) ([]byte, error) {
		mediaReads = append(mediaReads, fmt.Sprintf("%s@%d+%d", devicePath, offset, size))

		return region[offset : offset+int64(size)], nil
	})
	patches.ApplyFunc(GetDeviceLogicalSectorSize, func(deviceName string) uint16 {
		t.Errorf("logical block size of %s read from sysfs, want it from the GPT region", deviceName)

		return 0
	})
	patches.ApplyFunc(readSysfsFile, func(path string) string {
		if path != filepath.Join(SysfsClassPath, "nvme9n1p1", "start") {
			return ""
		}

		return "2048"
	})
	patches.ApplyFunc(os.Open, func(name string) (*os.File, error) {
		if strings.HasPrefix(name, "/dev/") {
			t.Errorf("os.Open(%s): the fallback must parse the scan's GPT read, not open a device", name)

			return nil, os.ErrNotExist
		}

		return os.OpenFile(name, os.O_RDONLY, 0) //nolint:gosec // not a device
	})

	creating := blockIdentity{partitionUUID: testCreatingUUID, partitionLabel: "meshstor-01-f9ea-pvc-458809c8-9d47", partitionType: CreatingPartitionType, verdict: blkidTagsFound}
	scan := newScanState()
	for range 2 {
		identity, unreadable := scan.probeIdentity(t.Context(), testDevicePath, TypePartition, TransportNVME, "nvme9n1")
		if identity != creating || unreadable {
			t.Fatalf("probeIdentity() = %+v, unreadable %v; want %+v from the GPT region, readable", identity, unreadable, creating)
		}
	}
	if !reflect.DeepEqual(mediaReads, []string{fmt.Sprintf("/dev/nvme9n1@0+%d", gptProbeSize)}) {
		t.Fatalf("media read %v, want only the scan's one read of the parent's GPT region", mediaReads)
	}
}

// TestGetDeviceInfo_MediaUnreadable threads the identity verdict into
// DeviceInfo for the three device shapes getDeviceInfo distinguishes: a local
// partition (identity from blkid, parent GPT sentinel), a remote NVMe-oF
// namespace (MDUUID from blkid, PartitionUUID from sysfs nguid) and an MD array
// (identity from sysfs, never flagged).
func TestGetDeviceInfo_MediaUnreadable(t *testing.T) { //nolint:paralleltest,tparallel,funlen // gomonkey patches package-level funcs; one assertion per identity field
	testCases := []struct {
		name                string
		deviceName          string
		deviceType          string
		deviceTransport     string
		blkid               blockIdentity
		unreadable          []string
		wantMediaUnreadable bool
		wantMDUUID          string
		wantPartitionUUID   string
		wantPartitionType   string
	}{
		{
			name: "local_partition_readable", deviceName: "nvme9n1p1", deviceType: TypePartition, deviceTransport: TransportNVME,
			blkid: blockIdentity{
				fsUUID: "77777801-3f1b-437d-a954-8235423f6c49", partitionUUID: "77777701-f9ea-437d-a954-8235423f6c49", partitionType: CreatingPartitionType, verdict: blkidTagsFound,
			},
			wantMDUUID: "77777801-3f1b-437d-a954-8235423f6c49", wantPartitionUUID: "77777701-f9ea-437d-a954-8235423f6c49", wantPartitionType: CreatingPartitionType,
		},
		{
			name: "local_partition_parent_unreadable", deviceName: "nvme9n1p1", deviceType: TypePartition, deviceTransport: TransportNVME,
			blkid: blockIdentity{verdict: blkidTagsFound}, unreadable: []string{"/dev/nvme9n1"}, wantMediaUnreadable: true,
		},
		{
			name: "local_partition_blkid_failed", deviceName: "nvme9n1p1", deviceType: TypePartition, deviceTransport: TransportNVME,
			blkid: blockIdentity{verdict: blkidFailed}, wantMediaUnreadable: true,
		},
		{
			name: "remote_unreadable_keeps_nguid", deviceName: "nvme3n1", deviceType: TypeDisk, deviceTransport: TransportNVMEoF,
			blkid: blockIdentity{verdict: blkidNothingFound}, unreadable: []string{"/dev/nvme3n1"}, wantMediaUnreadable: true,
			wantPartitionUUID: "77777701-f9ea-437d-a954-8235423f6c49",
		},
		{
			name: "md_array_never_flagged", deviceName: "md101", deviceType: TypeMD10, deviceTransport: "",
			blkid: blockIdentity{verdict: blkidFailed}, unreadable: []string{"/dev/md101"},
			wantMDUUID: "77777901-3f1b-437d-a954-8235423f6c49",
		},
	}
	for _, testCase := range testCases { //nolint:paralleltest // gomonkey patches package-level funcs
		t.Run(testCase.name, func(t *testing.T) {
			patches := gomonkey.NewPatches()
			defer patches.Reset()
			patchIdentity(patches, testCase.blkid, testCase.unreadable...)
			patches.ApplyFunc(GetDeviceType, func(string) string { return testCase.deviceType })
			patches.ApplyFunc(getDeviceTransport, func(string) string { return testCase.deviceTransport })
			patches.ApplyFunc(resolvePhysicalParent, func(deviceName string, _ string) string {
				return strings.TrimSuffix(deviceName, "p1")
			})
			patches.ApplyFunc(getNVMEoFGlobalID, func(string) string { return "77777701-f9ea-437d-a954-8235423f6c49" })
			patches.ApplyFunc(getMDDeviceUUID, func(context.Context, string) string { return "77777901-3f1b-437d-a954-8235423f6c49" })

			device := getDeviceInfo(t.Context(), newScanState(), testCase.deviceName, "")
			if device.MediaUnreadable != testCase.wantMediaUnreadable {
				t.Fatalf("getDeviceInfo(%s).MediaUnreadable = %v, want %v", testCase.deviceName, device.MediaUnreadable, testCase.wantMediaUnreadable)
			}
			if device.MDUUID != testCase.wantMDUUID {
				t.Fatalf("getDeviceInfo(%s).MDUUID = %q, want %q", testCase.deviceName, device.MDUUID, testCase.wantMDUUID)
			}
			if device.PartitionUUID != testCase.wantPartitionUUID {
				t.Fatalf("getDeviceInfo(%s).PartitionUUID = %q, want %q", testCase.deviceName, device.PartitionUUID, testCase.wantPartitionUUID)
			}
			if device.PartitionType != testCase.wantPartitionType {
				t.Fatalf("getDeviceInfo(%s).PartitionType = %q, want %q", testCase.deviceName, device.PartitionType, testCase.wantPartitionType)
			}
		})
	}
}
