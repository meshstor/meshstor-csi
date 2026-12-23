// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package mdraid_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/meshstor/meshstor-csi/internal/mdraid"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/test/testdevice"
)

const blockBytes = 4096

// writeBlock writes text as one 4 KiB block at offset with O_DIRECT|O_SYNC,
// so the write reaches the members before the call returns.
func writeBlock(t *testing.T, devicePath string, offset int64, text string) {
	t.Helper()
	buffer, err := syscall.Mmap(-1, 0, blockBytes, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_ANON|syscall.MAP_PRIVATE)
	if err != nil {
		t.Fatalf("aligned buffer: %v", err)
	}
	defer syscall.Munmap(buffer) //nolint:errcheck // test buffer
	copy(buffer, text)
	device, err := os.OpenFile(devicePath, os.O_WRONLY|syscall.O_DIRECT|os.O_SYNC, 0) //nolint:gosec // test device path
	if err != nil {
		t.Fatalf("open %s: %v", devicePath, err)
	}
	defer device.Close() //nolint:errcheck // checked by the write
	_, err = device.WriteAt(buffer, offset)
	if err != nil {
		t.Fatalf("write %s at %d: %v", devicePath, offset, err)
	}
}

// readBlock reads the text of one 4 KiB block at offset with O_DIRECT.
func readBlock(t *testing.T, devicePath string, offset int64) string {
	t.Helper()
	buffer, err := syscall.Mmap(-1, 0, blockBytes, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_ANON|syscall.MAP_PRIVATE)
	if err != nil {
		t.Fatalf("aligned buffer: %v", err)
	}
	defer syscall.Munmap(buffer)                                            //nolint:errcheck // test buffer
	device, err := os.OpenFile(devicePath, os.O_RDONLY|syscall.O_DIRECT, 0) //nolint:gosec // test device path
	if err != nil {
		t.Fatalf("open %s: %v", devicePath, err)
	}
	defer device.Close() //nolint:errcheck // read-only
	_, err = device.ReadAt(buffer, offset)
	if err != nil {
		t.Fatalf("read %s at %d: %v", devicePath, offset, err)
	}

	return strings.TrimRight(string(buffer[:64]), "\x00")
}

// examineNumber returns the leading number of an `mdadm --examine` field.
func examineNumber(t *testing.T, devicePath string, field string) int64 {
	t.Helper()
	line := grepLine(mdadmExamine(t, devicePath), field+" :")
	_, value, _ := strings.Cut(line, ":")
	fields := strings.Fields(value)
	if len(fields) == 0 {
		t.Fatalf("%s: no %q in mdadm --examine", devicePath, field)
	}
	number, err := strconv.ParseInt(fields[0], 10, 64)
	if err != nil {
		t.Fatalf("%s: %q: %v", devicePath, line, err)
	}

	return number
}

// copyAt reads a member's own data at offset into its data area.
func copyAt(t *testing.T, memberPath string, offset int64) string {
	t.Helper()

	return readBlock(t, memberPath, examineNumber(t, memberPath, "Data Offset")*512+offset)
}

// bumpEventsPast writes through the md array until the running member's
// events exceed the returning one's: a degraded md array counts every
// clean/dirty switch, one per write after the safe-mode delay.
func bumpEventsPast(t *testing.T, mdDevicePath string, runningPath string, returningPath string) {
	t.Helper()
	target := examineNumber(t, returningPath, "Events")
	for range 80 {
		if examineNumber(t, runningPath, "Events") > target {
			return
		}
		writeBlock(t, mdDevicePath, 1<<20, "NEWPOD")
		time.Sleep(400 * time.Millisecond)
	}
	t.Fatalf("%s events never passed %s's %d", runningPath, returningPath, target)
}

func waitMemberInSync(t *testing.T, mdDeviceName string, memberPath string) {
	t.Helper()
	statePath := mdraid.MDAttributePath(mdDeviceName, "dev-"+filepath.Base(memberPath)+"/state")
	for range 240 {
		state, _ := os.ReadFile(statePath) //nolint:gosec // test-only sysfs read
		if strings.Contains(string(state), "in_sync") {
			return
		}
		time.Sleep(250 * time.Millisecond)
	}
	t.Fatalf("%s never reached in_sync in %s", memberPath, mdDeviceName)
}

func waitSyncIdle(t *testing.T, mdDeviceName string) {
	t.Helper()
	for range 480 {
		action, _ := os.ReadFile(mdraid.MDAttributePath(mdDeviceName, "sync_action")) //nolint:gosec // test-only sysfs read
		if strings.TrimSpace(string(action)) == "idle" {
			return
		}
		time.Sleep(250 * time.Millisecond)
	}
	t.Fatalf("%s never went idle", mdDeviceName)
}

// resyncCopies runs md's repair, so copies made with --assume-clean over
// partitions an earlier test wrote start identical.
func resyncCopies(t *testing.T, mdDeviceName string) {
	t.Helper()
	waitSyncIdle(t, mdDeviceName)
	err := os.WriteFile(mdraid.MDAttributePath(mdDeviceName, "sync_action"), []byte("repair"), 0o600) //nolint:gosec // existing sysfs attribute, mode ignored
	if err != nil {
		t.Fatalf("repair %s: %v", mdDeviceName, err)
	}
	time.Sleep(time.Second)
	waitSyncIdle(t, mdDeviceName)
}

// mismatchAfterCheck runs md's check over the whole md array and returns
// mismatch_cnt: 0 when every mirror holds the same data.
func mismatchAfterCheck(t *testing.T, mdDeviceName string) string {
	t.Helper()
	waitSyncIdle(t, mdDeviceName)
	started := false
	for range 100 {
		if os.WriteFile(mdraid.MDAttributePath(mdDeviceName, "sync_action"), []byte("check"), 0o600) == nil { //nolint:gosec // existing sysfs attribute, mode ignored
			started = true

			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if !started {
		t.Fatalf("check never started on %s", mdDeviceName)
	}
	time.Sleep(time.Second)
	waitSyncIdle(t, mdDeviceName)
	last, _ := os.ReadFile(mdraid.MDAttributePath(mdDeviceName, "last_sync_action")) //nolint:gosec // test-only sysfs read
	if strings.TrimSpace(string(last)) != "check" {
		t.Fatalf("last_sync_action %q, want check", strings.TrimSpace(string(last)))
	}
	mismatch, _ := os.ReadFile(mdraid.MDAttributePath(mdDeviceName, "mismatch_cnt")) //nolint:gosec // test-only sysfs read

	return strings.TrimSpace(string(mismatch))
}

// requireBitmapExport fails unless the mdadm in PATH lists dirty chunks with
// --examine-bitmap --export (the meshstor mdadm fork, not stock mdadm).
func requireBitmapExport(t *testing.T, memberPath string) {
	t.Helper()
	output, err := exec.Command("mdadm", "--examine-bitmap", "--export", "--force", memberPath).CombinedOutput() //nolint:gosec,noctx // test-only read
	if err != nil || !strings.Contains(string(output), "MD_BITMAP_DIRTY_CHUNKS=") {
		t.Fatalf("the mdadm in PATH cannot export a bitmap (needs the meshstor mdadm fork): %v: %s", err, output)
	}
}

// stopSubsysArray stops an md or ms array; called from t.Cleanup after ctx ends.
func stopSubsysArray(mdDeviceName string) {
	_ = exec.Command("mdadm", "--subsys="+blkid.MDSysfsSubdir(mdDeviceName), "--stop", "/dev/"+mdDeviceName).Run() //nolint:gosec,noctx // teardown must outlive ctx
}

// rootSubsystems lists md, and ms where the meshstor md module is loaded.
func rootSubsystems() []string {
	_, err := os.Stat("/sys/module/ms_mod")
	if err != nil {
		return []string{"md"}
	}

	return []string{"md", "ms"}
}

// diffCopies lists the 64 KiB blocks where two copies of one column differ,
// with each side's first bytes, so a mismatch names its place.
func diffCopies(t *testing.T, mdDeviceName string, memberX string, memberY string) string {
	t.Helper()
	const block = 64 << 10
	componentText, _ := os.ReadFile(mdraid.MDAttributePath(mdDeviceName, "component_size")) //nolint:gosec // test-only sysfs read
	componentKiB, err := strconv.ParseInt(strings.TrimSpace(string(componentText)), 10, 64)
	if err != nil {
		t.Fatalf("component_size of %s: %v", mdDeviceName, err)
	}
	size := componentKiB << 10
	readAll := func(memberPath string) []byte {
		device, err := os.Open(memberPath) //nolint:gosec // test device path
		if err != nil {
			t.Fatalf("open %s: %v", memberPath, err)
		}
		defer device.Close() //nolint:errcheck // read-only
		data := make([]byte, size)
		_, err = device.ReadAt(data, examineNumber(t, memberPath, "Data Offset")*512)
		if err != nil {
			t.Fatalf("read %s: %v", memberPath, err)
		}

		return data
	}
	dataX, dataY := readAll(memberX), readAll(memberY)
	var differences []string
	for offset := int64(0); offset+block <= size; offset += block {
		if string(dataX[offset:offset+block]) == string(dataY[offset:offset+block]) {
			continue
		}
		differences = append(differences, fmt.Sprintf("%d KiB: %q vs %q", offset>>10,
			strings.TrimRight(string(dataX[offset:offset+16]), "\x00"), strings.TrimRight(string(dataY[offset:offset+16]), "\x00")))
	}

	return fmt.Sprintf("%s vs %s: %d blocks differ %v", filepath.Base(memberX), filepath.Base(memberY), len(differences), differences[:min(len(differences), 8)])
}

// H2 on raid1 rc3: the old owner A ran alone and wrote OLDPOD in a chunk the
// new owner B+C never dirtied. The re-add must copy that chunk too, so A
// holds B's data there and md's check finds no mismatch.
//
//nolint:paralleltest // manipulates global md state
func TestRootAddMember_ReAddCopiesWhatOnlyTheReturningMemberWrote(t *testing.T) {
	requireRoot(t)
	for _, subsystem := range rootSubsystems() {
		// mdadm tries a re-add inside an unpinned --add too
		for _, reAdd := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/reAdd=%v", subsystem, reAdd), func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), 300*time.Second)
				defer cancel()

				memberA := claimPartition(t, 256)
				memberB := claimPartition(t, 256)
				memberC := claimPartition(t, 256)
				mdDeviceName := testdevice.MDDeviceName(t, subsystem)
				mdDevicePath := "/dev/" + mdDeviceName
				err := mdraid.Create(ctx, mdDeviceName, testdevice.MDDeviceUUID(mdDeviceName, "77777251-dead-beef-0001-000000000001"), 3, 1, subsystem, "internal", []string{memberA, memberB, memberC})
				if err != nil {
					t.Fatalf("create: %v", err)
				}
				t.Cleanup(func() { stopSubsysArray(mdDeviceName) })
				requireBitmapExport(t, memberA)
				resyncCopies(t, mdDeviceName)
				// 128 MiB bitmap chunks: 1 MiB is chunk 0, 200 MiB chunk 1.
				writeBlock(t, mdDevicePath, 1<<20, "BASE1")
				writeBlock(t, mdDevicePath, 200<<20, "BASE200")
				stopSubsysArray(mdDeviceName)

				// The old owner runs on alone; B's and C's superblocks stay as they
				// were, so the two assemble together afterwards.
				err = mdraid.Assemble(ctx, mdDeviceName, []string{memberA}, false)
				if err != nil {
					t.Fatalf("assemble the old owner's md array: %v", err)
				}
				writeBlock(t, mdDevicePath, 200<<20, "OLDPOD")
				stopSubsysArray(mdDeviceName)

				err = mdraid.Assemble(ctx, mdDeviceName, []string{memberB, memberC}, false)
				if err != nil {
					t.Fatalf("assemble the new owner's md array: %v", err)
				}
				writeBlock(t, mdDevicePath, 1<<20, "NEWPOD")
				bumpEventsPast(t, mdDevicePath, memberB, memberA)

				err = mdraid.AddMember(ctx, mdDeviceName, memberA, reAdd, -1)
				if err != nil {
					t.Fatalf("re-add the old owner's copy: %v", err)
				}
				waitMemberInSync(t, mdDeviceName, memberA)
				mismatch := mismatchAfterCheck(t, mdDeviceName)
				gotA, gotB := copyAt(t, memberA, 200<<20), copyAt(t, memberB, 200<<20)
				if mismatch != "0" || gotA != "BASE200" || gotB != "BASE200" {
					t.Fatalf("after the re-add: mismatch_cnt %s, A at 200 MiB %q, B %q; want 0 and BASE200 on both; %s",
						mismatch, gotA, gotB, diffCopies(t, mdDeviceName, memberA, memberB))
				}
			})
		}
	}
}

// The rc=1 expansion retry: a partition that was only an idle spare (its own
// bitmap header never written by md, its events ahead of it) is removed and
// added again unpinned into a free slot. It holds no data, so the add runs
// without a merge and makes a full copy.
//
//nolint:paralleltest // manipulates global md state
func TestRootAddMember_AddsAnIdleSpareAgain(t *testing.T) {
	requireRoot(t)
	for _, subsystem := range rootSubsystems() {
		t.Run(subsystem, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 300*time.Second)
			defer cancel()

			memberA := claimPartition(t, 256)
			memberB := claimPartition(t, 256)
			spare := claimPartition(t, 256)
			mdDeviceName := testdevice.MDDeviceName(t, subsystem)
			mdDevicePath := "/dev/" + mdDeviceName
			err := mdraid.Create(ctx, mdDeviceName, testdevice.MDDeviceUUID(mdDeviceName, "77777253-dead-beef-0001-000000000001"), 2, 1, subsystem, "internal", []string{memberA, memberB})
			if err != nil {
				t.Fatalf("create: %v", err)
			}
			t.Cleanup(func() { stopSubsysArray(mdDeviceName) })
			resyncCopies(t, mdDeviceName)
			err = mdraid.AddMember(ctx, mdDeviceName, spare, false, -1)
			if err != nil {
				t.Fatalf("add the spare: %v", err)
			}
			for i := range 6 {
				writeBlock(t, mdDevicePath, int64(i+1)*(30<<20), "AFTERSPARE")
				time.Sleep(300 * time.Millisecond)
			}
			for _, args := range [][]string{{"--remove", spare}, {"--fail", memberB}, {"--remove", memberB}} {
				output, err := exec.CommandContext(ctx, "mdadm", append([]string{"--subsys=" + subsystem, "--manage", mdDevicePath}, args...)...).CombinedOutput() //nolint:gosec // test devices
				if err != nil {
					t.Fatalf("mdadm %v: %v: %s", args, err, output)
				}
			}
			if !strings.Contains(mdadmExamine(t, spare), "Device Role : spare") {
				t.Fatalf("the removed spare's superblock is not a spare's:\n%s", mdadmExamine(t, spare))
			}

			err = mdraid.AddMember(ctx, mdDeviceName, spare, false, -1)
			if err != nil {
				t.Fatalf("add the former spare again: %v", err)
			}
			waitMemberInSync(t, mdDeviceName, spare)
			mismatch := mismatchAfterCheck(t, mdDeviceName)
			if mismatch != "0" || copyAt(t, spare, 60<<20) != "AFTERSPARE" {
				t.Fatalf("after the add: mismatch_cnt %s, the copy at 60 MiB %q; want 0 and AFTERSPARE; %s", mismatch, copyAt(t, spare, 60<<20), diffCopies(t, mdDeviceName, memberA, spare))
			}
		})
	}
}

// H2 on raid10 rc2 sw2 [A0 B0 A1 B1]: A0+A1 ran alone and wrote in both
// columns; each re-add merges its own bitmap, which indexes array addresses.
//
//nolint:paralleltest // manipulates global md state
func TestRootAddMember_ReAddCopiesWhatOnlyTheReturningMembersWroteRaid10(t *testing.T) {
	requireRoot(t)
	for _, subsystem := range rootSubsystems() {
		t.Run(subsystem, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 300*time.Second)
			defer cancel()

			memberA0 := claimPartition(t, 64)
			memberB0 := claimPartition(t, 64)
			memberA1 := claimPartition(t, 64)
			memberB1 := claimPartition(t, 64)
			mdDeviceName := testdevice.MDDeviceName(t, subsystem)
			mdDevicePath := "/dev/" + mdDeviceName
			// 8 MiB bitmap chunks so the 128 MiB md array has several.
			output, err := exec.CommandContext(ctx, "mdadm", "--subsys="+subsystem, "--create", mdDevicePath, "--run", "--level=10", "--layout=n2", "--chunk=64", //nolint:gosec // test devices
				"--raid-devices=4", "--metadata=1.2", "--homehost=any", "--assume-clean", "--bitmap=internal", "--bitmap-chunk=8M",
				"--consistency-policy=bitmap", "--uuid="+testdevice.MDDeviceUUID(mdDeviceName, "77777252:dead0000:00000000:00000001"), memberA0, memberB0, memberA1, memberB1).CombinedOutput()
			if err != nil {
				t.Fatalf("create: %v: %s", err, output)
			}
			t.Cleanup(func() { stopSubsysArray(mdDeviceName) })
			requireBitmapExport(t, memberA0)
			resyncCopies(t, mdDeviceName)
			// 64 KiB raid chunks: array 100 MiB lands on slots 0,1, the next 64 KiB on
			// slots 2,3, both at member 50 MiB; bitmap chunk 12, NEWPOD's is chunk 0.
			writeBlock(t, mdDevicePath, 1<<20, "BASE1")
			writeBlock(t, mdDevicePath, 100<<20, "BASE100C1")
			writeBlock(t, mdDevicePath, 100<<20+64<<10, "BASE100C2")
			stopSubsysArray(mdDeviceName)

			// A0+A1 run on alone; B0's and B1's superblocks stay as they were.
			err = mdraid.Assemble(ctx, mdDeviceName, []string{memberA0, memberA1}, false)
			if err != nil {
				t.Fatalf("assemble the old owner's md array: %v", err)
			}
			writeBlock(t, mdDevicePath, 100<<20, "OLDPODC1")
			writeBlock(t, mdDevicePath, 100<<20+64<<10, "OLDPODC2")
			stopSubsysArray(mdDeviceName)

			err = mdraid.Assemble(ctx, mdDeviceName, []string{memberB0, memberB1}, false)
			if err != nil {
				t.Fatalf("assemble the new owner's md array: %v", err)
			}
			writeBlock(t, mdDevicePath, 1<<20, "NEWPOD")
			bumpEventsPast(t, mdDevicePath, memberB0, memberA0)

			for _, member := range []string{memberA0, memberA1} {
				err = mdraid.AddMember(ctx, mdDeviceName, member, true, -1)
				if err != nil {
					t.Fatalf("re-add %s: %v", member, err)
				}
				waitMemberInSync(t, mdDeviceName, member)
				waitSyncIdle(t, mdDeviceName) // the next merge is refused until then
			}
			mismatch := mismatchAfterCheck(t, mdDeviceName)
			got := []string{copyAt(t, memberA0, 50<<20), copyAt(t, memberB0, 50<<20), copyAt(t, memberA1, 50<<20), copyAt(t, memberB1, 50<<20)}
			want := []string{"BASE100C1", "BASE100C1", "BASE100C2", "BASE100C2"}
			if mismatch != "0" || strings.Join(got, " ") != strings.Join(want, " ") {
				t.Fatalf("after the re-adds: mismatch_cnt %s, copies at member 50 MiB %q; want 0 and %q; %s; %s",
					mismatch, got, want, diffCopies(t, mdDeviceName, memberA0, memberB0), diffCopies(t, mdDeviceName, memberA1, memberB1))
			}
		})
	}
}

// A merge leaves a resync owed, and a raid10 resync takes a member still being
// rebuilt as its source. While md rebuilds C, the re-add of A is refused and
// the md array's bitmap stays as it was; once the md array is idle the same
// call goes through and the catch-up copies what only A wrote.
//
//nolint:funlen,gocognit,paralleltest // one real-md sequence, a check per step; manipulates global md state
func TestRootAddMember_ReAddWaitsForARunningRebuild(t *testing.T) {
	requireRoot(t)
	for _, subsystem := range rootSubsystems() {
		t.Run(subsystem, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 300*time.Second)
			defer cancel()

			memberA := claimPartition(t, 256)
			memberB := claimPartition(t, 256)
			memberC := claimPartition(t, 256)
			mdDeviceName := testdevice.MDDeviceName(t, subsystem)
			mdDevicePath := "/dev/" + mdDeviceName
			err := mdraid.Create(ctx, mdDeviceName, testdevice.MDDeviceUUID(mdDeviceName, "77777254-dead-beef-0001-000000000001"), 3, 1, subsystem, "internal", []string{memberA, memberB, memberC})
			if err != nil {
				t.Fatalf("create: %v", err)
			}
			t.Cleanup(func() { stopSubsysArray(mdDeviceName) })
			requireBitmapExport(t, memberA)
			resyncCopies(t, mdDeviceName)
			writeBlock(t, mdDevicePath, 200<<20, "BEFORE")
			stopSubsysArray(mdDeviceName)

			// A runs on alone and dirties bitmap chunk 1; B and C then run without A.
			err = mdraid.Assemble(ctx, mdDeviceName, []string{memberA}, false)
			if err != nil {
				t.Fatalf("assemble the old owner's md array: %v", err)
			}
			writeBlock(t, mdDevicePath, 200<<20, "OLDPOD")
			stopSubsysArray(mdDeviceName)
			err = mdraid.Assemble(ctx, mdDeviceName, []string{memberB, memberC}, false)
			if err != nil {
				t.Fatalf("assemble the new owner's md array: %v", err)
			}
			bumpEventsPast(t, mdDevicePath, memberB, memberA)

			// C leaves and returns blank: a full rebuild, held slow.
			err = mdraid.FailMember(ctx, mdDeviceName, filepath.Base(memberC))
			if err != nil {
				t.Fatalf("fail C: %v", err)
			}
			err = mdraid.RemoveMember(ctx, mdDeviceName, filepath.Base(memberC))
			if err != nil {
				t.Fatalf("remove C: %v", err)
			}
			_ = exec.CommandContext(ctx, "mdadm", "--zero-superblock", memberC).Run()                       //nolint:gosec // test-only wipe of a loop device
			_ = os.WriteFile(mdraid.MDAttributePath(mdDeviceName, "sync_speed_max"), []byte("1000"), 0o600) //nolint:gosec // existing sysfs attribute, mode ignored
			err = mdraid.AddMember(ctx, mdDeviceName, memberC, false, -1)
			if err != nil {
				t.Fatalf("add C: %v", err)
			}
			syncAction := ""
			for range 40 {
				action, _ := os.ReadFile(mdraid.MDAttributePath(mdDeviceName, "sync_action")) //nolint:gosec // test-only sysfs read
				syncAction = strings.TrimSpace(string(action))
				if syncAction == mdraid.MDActionRecover {
					break
				}
				time.Sleep(250 * time.Millisecond)
			}
			if syncAction != mdraid.MDActionRecover {
				t.Fatalf("sync_action %q after the add of C, want recover", syncAction)
			}

			before, err := mdraid.ExamineBitmapExport(ctx, mdDeviceName, memberB, true)
			if err != nil {
				t.Fatalf("read the md array's bitmap: %v", err)
			}
			err = mdraid.AddMember(ctx, mdDeviceName, memberA, true, -1)
			if err == nil || !strings.Contains(err.Error(), "sync_action") {
				t.Fatalf("re-add of A during the rebuild of C: error %v, want a refusal that names sync_action", err)
			}
			after, err := mdraid.ExamineBitmapExport(ctx, mdDeviceName, memberB, true)
			if err != nil || after.DirtyChunks != before.DirtyChunks {
				t.Fatalf("the md array's dirty chunks after the refused re-add: %q (%v), want %q as before", after.DirtyChunks, err, before.DirtyChunks)
			}

			_ = os.WriteFile(mdraid.MDAttributePath(mdDeviceName, "sync_speed_max"), []byte("200000"), 0o600) //nolint:gosec // existing sysfs attribute, mode ignored
			waitMemberInSync(t, mdDeviceName, memberC)
			waitSyncIdle(t, mdDeviceName)
			err = mdraid.AddMember(ctx, mdDeviceName, memberA, true, -1)
			if err != nil {
				t.Fatalf("re-add of A into the idle md array: %v", err)
			}
			waitMemberInSync(t, mdDeviceName, memberA)
			mismatch := mismatchAfterCheck(t, mdDeviceName)
			gotA, gotB := copyAt(t, memberA, 200<<20), copyAt(t, memberB, 200<<20)
			if mismatch != "0" || gotA != "BEFORE" || gotB != "BEFORE" {
				t.Fatalf("after the re-add: mismatch_cnt %s, A at 200 MiB %q, B %q; want 0 and BEFORE on both; %s",
					mismatch, gotA, gotB, diffCopies(t, mdDeviceName, memberA, memberB))
			}
		})
	}
}

// An md array started without a partition resyncs at once (here forced with
// --update=resync, as an unclean stop does). The re-add of A merges A's own
// marks during that resync; md keeps A out of every slot until the resync
// ends, then catches it up by bitmap, so A holds what B holds where only A
// wrote, and md's check finds no mismatch.
//
//nolint:funlen,gocognit,paralleltest // one real-md sequence, a check per step; manipulates global md state
func TestRootAddMember_ReAddDuringAStartUpResync(t *testing.T) {
	requireRoot(t)
	for _, subsystem := range rootSubsystems() {
		t.Run(subsystem, func(t *testing.T) {
			const base = "PRESYNC"
			ctx, cancel := context.WithTimeout(context.Background(), 300*time.Second)
			defer cancel()

			memberA := claimPartition(t, 256)
			memberB := claimPartition(t, 256)
			memberC := claimPartition(t, 256)
			mdDeviceName := testdevice.MDDeviceName(t, subsystem)
			mdDevicePath := "/dev/" + mdDeviceName
			err := mdraid.Create(ctx, mdDeviceName, testdevice.MDDeviceUUID(mdDeviceName, "77777255-dead-beef-0001-000000000001"), 3, 1, subsystem, "internal", []string{memberA, memberB, memberC})
			if err != nil {
				t.Fatalf("create: %v", err)
			}
			t.Cleanup(func() { stopSubsysArray(mdDeviceName) })
			requireBitmapExport(t, memberA)
			resyncCopies(t, mdDeviceName)
			// 128 MiB bitmap chunks: 1 MiB is chunk 0, 200 MiB chunk 1.
			writeBlock(t, mdDevicePath, 200<<20, base)
			stopSubsysArray(mdDeviceName)

			// A runs on alone and dirties chunk 1; B and C then run without A,
			// dirty chunk 0 and stop cleanly with more events than A.
			err = mdraid.Assemble(ctx, mdDeviceName, []string{memberA}, false)
			if err != nil {
				t.Fatalf("assemble the old owner's md array: %v", err)
			}
			writeBlock(t, mdDevicePath, 200<<20, "OLDPOD")
			stopSubsysArray(mdDeviceName)
			err = mdraid.Assemble(ctx, mdDeviceName, []string{memberB, memberC}, false)
			if err != nil {
				t.Fatalf("assemble the new owner's md array: %v", err)
			}
			bumpEventsPast(t, mdDevicePath, memberB, memberA)
			stopSubsysArray(mdDeviceName)

			// Started read-only, so the resync is held slow from its first block.
			mdadm := func(args ...string) {
				t.Helper()
				output, err := exec.CommandContext(ctx, "mdadm", append([]string{"--subsys=" + subsystem}, args...)...).CombinedOutput() //nolint:gosec // test devices
				if err != nil {
					t.Fatalf("mdadm %v: %v: %s", args, err, output)
				}
			}
			mdadm("--assemble", "--run", "--readonly", "--update=resync", mdDevicePath, memberB, memberC)
			_ = os.WriteFile(mdraid.MDAttributePath(mdDeviceName, "sync_speed_max"), []byte("1000"), 0o600) //nolint:gosec // existing sysfs attribute, mode ignored
			mdadm("--readwrite", mdDevicePath)
			syncAction := ""
			for range 40 {
				syncAction = readSysfsText(mdraid.MDAttributePath(mdDeviceName, "sync_action"))
				if syncAction == mdraid.MDActionResync {
					break
				}
				time.Sleep(250 * time.Millisecond)
			}
			if syncAction != mdraid.MDActionResync {
				t.Fatalf("sync_action %q after the start, want resync", syncAction)
			}

			err = mdraid.AddMember(ctx, mdDeviceName, memberA, true, -1)
			if err != nil {
				t.Fatalf("re-add of A during the resync: %v", err)
			}
			time.Sleep(500 * time.Millisecond)
			slot := readSysfsText(mdraid.MDAttributePath(mdDeviceName, "dev-"+filepath.Base(memberA)+"/slot"))
			syncAction = readSysfsText(mdraid.MDAttributePath(mdDeviceName, "sync_action"))
			if syncAction != mdraid.MDActionResync || slot != "none" {
				t.Fatalf("0.5 s after the re-add: sync_action %q, A's slot %q; want resync and none (md seats A only once the resync ends)", syncAction, slot)
			}

			_ = os.WriteFile(mdraid.MDAttributePath(mdDeviceName, "sync_speed_max"), []byte("200000"), 0o600) //nolint:gosec // existing sysfs attribute, mode ignored
			waitMemberInSync(t, mdDeviceName, memberA)
			mismatch := mismatchAfterCheck(t, mdDeviceName)
			gotA, gotB := copyAt(t, memberA, 200<<20), copyAt(t, memberB, 200<<20)
			if mismatch != "0" || gotA != base || gotB != base {
				t.Fatalf("after the re-add: mismatch_cnt %s, A at 200 MiB %q, B %q; want 0 and %s on both; %s",
					mismatch, gotA, gotB, base, diffCopies(t, mdDeviceName, memberA, memberB))
			}
		})
	}
}

func readSysfsText(path string) string {
	text, _ := os.ReadFile(path) //nolint:gosec // test-only sysfs read

	return strings.TrimSpace(string(text))
}

// A healthy md array is left alone: with no member's block device gone,
// `mdadm --fail detached` fails nothing and reports no error.
//
//nolint:paralleltest // manipulates global md state
func TestRootFailDetachedMembers_LeavesAHealthyArrayAlone(t *testing.T) {
	requireRoot(t)
	for _, subsystem := range rootSubsystems() {
		t.Run(subsystem, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 300*time.Second)
			defer cancel()

			memberA := claimPartition(t, 256)
			memberB := claimPartition(t, 256)
			mdDeviceName := testdevice.MDDeviceName(t, subsystem)
			err := mdraid.Create(ctx, mdDeviceName, testdevice.MDDeviceUUID(mdDeviceName, "77777253-dead-beef-0001-000000000062"), 2, 1, subsystem, "internal", []string{memberA, memberB})
			if err != nil {
				t.Fatalf("create: %v", err)
			}
			t.Cleanup(func() { stopSubsysArray(mdDeviceName) })
			resyncCopies(t, mdDeviceName)

			err = mdraid.FailDetachedMembers(ctx, mdDeviceName)
			if err != nil {
				t.Fatalf("fail detached: %v", err)
			}
			for _, memberPath := range []string{memberA, memberB} {
				state := readSysfsText(mdraid.MDAttributePath(mdDeviceName, "dev-"+filepath.Base(memberPath)+"/state"))
				if state != "in_sync" {
					t.Fatalf("%s is %q after the call; want in_sync", memberPath, state)
				}
			}
		})
	}
}

// A resize adds space that md has yet to sync. Every column's second member
// drops before the sync reaches that space and misses a write there; the md
// array restarts without it. md forgets at the stop which added chunks still
// needed the sync, so the re-add copies the write only because mdadm --grow
// has set the added chunks in the bitmap on disk. The test looks for them right
// after the grow, and for the write after the re-add.
//
//nolint:funlen,gocognit,paralleltest // one real-md sequence, a check per step; manipulates global md state
func TestRootGrow_ReAddCopiesWhatWasWrittenToTheAddedSpace(t *testing.T) {
	requireRoot(t)
	const before, added = "BEFORE", "ADDED"
	tests := []struct {
		name            string
		levelArgs       []string
		partitionSizeMB int
		memberSizeMB    int64   // what the md array uses of each partition before the grow
		offsets         []int64 // in the md array, all in the added space: one block in each column
		memberOffset    int64   // where every member holds its column's block
	}{
		{
			name:            "raid1",
			levelArgs:       []string{"--level=1"},
			partitionSizeMB: 256,
			memberSizeMB:    100,
			offsets:         []int64{200 << 20},
			memberOffset:    200 << 20,
		},
		{
			// 64 KiB raid chunks: array 100 MiB lands on slots 0,1, the next 64 KiB
			// on slots 2,3, both at member 50 MiB.
			name:            "raid10",
			levelArgs:       []string{"--level=10", "--layout=n2", "--chunk=64"},
			partitionSizeMB: 64,
			memberSizeMB:    30,
			offsets:         []int64{100 << 20, 100<<20 + 64<<10},
			memberOffset:    50 << 20,
		},
	}
	for _, subsystem := range rootSubsystems() {
		for _, test := range tests {
			t.Run(fmt.Sprintf("%s/%s", subsystem, test.name), func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), 300*time.Second)
				defer cancel()

				var members, firstMembers, secondMembers []string
				for range test.offsets {
					first, second := claimPartition(t, test.partitionSizeMB), claimPartition(t, test.partitionSizeMB)
					members = append(members, first, second)
					firstMembers = append(firstMembers, first)
					secondMembers = append(secondMembers, second)
				}
				mdDeviceName := testdevice.MDDeviceName(t, subsystem)
				mdDevicePath := "/dev/" + mdDeviceName
				// Smaller than the partitions, so that the grow has space to add, and
				// 8 MiB bitmap chunks, so that several lie in that space.
				args := slices.Concat([]string{"--subsys=" + subsystem, "--create", mdDevicePath, "--run"}, test.levelArgs, []string{
					"--raid-devices=" + strconv.Itoa(len(members)), "--size=" + strconv.FormatInt(test.memberSizeMB<<10, 10), "--metadata=1.2", "--homehost=any",
					"--assume-clean", "--bitmap=internal", "--bitmap-chunk=8M", "--consistency-policy=bitmap",
					"--uuid=" + testdevice.MDDeviceUUID(mdDeviceName, "77777256:dead0000:00000000:00000001"),
				}, members)
				output, err := exec.CommandContext(ctx, "mdadm", args...).CombinedOutput() //nolint:gosec // test devices
				if err != nil {
					t.Fatalf("create: %v: %s", err, output)
				}
				t.Cleanup(func() { stopSubsysArray(mdDeviceName) })
				requireBitmapExport(t, members[0])
				resyncCopies(t, mdDeviceName)

				// The sync that the grow starts waits at the old end, in sectors.
				oldEnd := test.memberSizeMB * int64(len(test.offsets)) << 11
				err = os.WriteFile(mdraid.MDAttributePath(mdDeviceName, "sync_max"), []byte(strconv.FormatInt(oldEnd, 10)), 0o600) //nolint:gosec // existing sysfs attribute, mode ignored
				if err != nil {
					t.Fatalf("hold the sync at sector %d: %v", oldEnd, err)
				}
				// md frees the bitmap counters of an md array nobody writes to. After
				// that a write to the added space sets its chunk even if the grow set
				// none, and is never lost. A write right before the grow keeps the counters.
				writeBlock(t, mdDevicePath, 0, "BUSY")
				err = mdraid.Grow(ctx, mdDeviceName)
				if err != nil {
					t.Fatalf("grow: %v", err)
				}
				// The re-add does not tell whose chunks it copied: AddMember also merges
				// those of the returning member.
				for _, member := range members {
					export, err := mdraid.ExamineBitmapExport(ctx, mdDeviceName, member, true)
					if err != nil {
						t.Fatalf("read the bitmap of %s after the grow: %v", member, err)
					}
					chunkSectors := int64(export.ChunkBytes >> 9) //nolint:gosec // a power of two far below the limit
					// The first chunk that begins at or past the old end, to the last one.
					addedChunks := fmt.Sprintf("%d-%d", (oldEnd+chunkSectors-1)/chunkSectors, export.ChunkCount-1)
					covered, err := mdraid.ChunksCovered(export.DirtyChunks, addedChunks)
					if err != nil || !covered {
						t.Errorf("%s has the chunks %q set after the grow (error %v), want all of %s", member, export.DirtyChunks, err, addedChunks)
					}
				}
				for _, offset := range test.offsets {
					writeBlock(t, mdDevicePath, offset, before)
				}
				for _, member := range secondMembers {
					// Failed only: md refuses to remove a member while the sync is held.
					err = mdraid.FailMember(ctx, mdDeviceName, filepath.Base(member))
					if err != nil {
						t.Fatalf("fail %s: %v", member, err)
					}
				}
				for _, offset := range test.offsets {
					writeBlock(t, mdDevicePath, offset, added)
				}
				stopSubsysArray(mdDeviceName)

				err = mdraid.Assemble(ctx, mdDeviceName, firstMembers, false)
				if err != nil {
					t.Fatalf("assemble without the second members: %v", err)
				}
				for _, member := range secondMembers {
					got := copyAt(t, member, test.memberOffset)
					if got != before {
						t.Fatalf("%s holds %q before the re-add, want %s: it must have missed the last write", member, got, before)
					}
					err = mdraid.AddMember(ctx, mdDeviceName, member, true, -1)
					if err != nil {
						t.Fatalf("re-add %s: %v", member, err)
					}
					waitMemberInSync(t, mdDeviceName, member)
					waitSyncIdle(t, mdDeviceName) // a re-add during a rebuild is refused
				}
				for _, member := range secondMembers {
					got := copyAt(t, member, test.memberOffset)
					if got != added {
						t.Errorf("%s holds %q in the added space after the re-add, want %s", member, got, added)
					}
				}
			})
		}
	}
}
