// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package blkid //nolint:testpackage // tests unexported probeBlockIdentity and scanState

import (
	"context"
	"fmt"
	"os/exec"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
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
