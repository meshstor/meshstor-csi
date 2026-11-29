// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package mdraid_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/meshstor/meshstor-csi/internal/mdraid"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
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

// failTogether fails and removes the members in one mdadm call each, so
// neither superblock records the other failed: they assemble together later.
func failTogether(ctx context.Context, t *testing.T, mdDeviceName string, memberPaths ...string) {
	t.Helper()
	failArgs := make([]string, 0, 3+2*len(memberPaths))
	failArgs = append(failArgs, "--subsys="+blkid.MDSysfsSubdir(mdDeviceName), "--manage", "/dev/"+mdDeviceName)
	for _, memberPath := range memberPaths {
		failArgs = append(failArgs, "--fail", memberPath)
	}
	removeArgs := append([]string{"--subsys=" + blkid.MDSysfsSubdir(mdDeviceName), "--manage", "/dev/" + mdDeviceName, "--remove"}, memberPaths...)
	for _, args := range [][]string{failArgs, removeArgs} {
		output, err := exec.CommandContext(ctx, "mdadm", args...).CombinedOutput() //nolint:gosec // test devices
		if err != nil {
			t.Fatalf("mdadm %v: %v: %s", args, err, output)
		}
	}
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
				mdDeviceName := subsystem + "251"
				mdDevicePath := "/dev/" + mdDeviceName
				err := mdraid.Create(ctx, mdDeviceName, "77777251-dead-beef-0001-000000000001", 3, 1, subsystem, "internal", []string{memberA, memberB, memberC})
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

				err = mdraid.Assemble(ctx, mdDeviceName, []string{memberA, memberB, memberC})
				if err != nil {
					t.Fatalf("assemble the old owner's md array: %v", err)
				}
				failTogether(ctx, t, mdDeviceName, memberB, memberC)
				writeBlock(t, mdDevicePath, 200<<20, "OLDPOD")
				stopSubsysArray(mdDeviceName)

				err = mdraid.Assemble(ctx, mdDeviceName, []string{memberB, memberC})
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
			mdDeviceName := subsystem + "253"
			mdDevicePath := "/dev/" + mdDeviceName
			err := mdraid.Create(ctx, mdDeviceName, "77777253-dead-beef-0001-000000000001", 2, 1, subsystem, "internal", []string{memberA, memberB})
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
			mdDeviceName := subsystem + "252"
			mdDevicePath := "/dev/" + mdDeviceName
			// 8 MiB bitmap chunks so the 128 MiB md array has several.
			output, err := exec.CommandContext(ctx, "mdadm", "--subsys="+subsystem, "--create", mdDevicePath, "--run", "--level=10", "--layout=n2", "--chunk=64", //nolint:gosec // test devices
				"--raid-devices=4", "--metadata=1.2", "--homehost=any", "--assume-clean", "--bitmap=internal", "--bitmap-chunk=8M",
				"--consistency-policy=bitmap", "--uuid=77777252:dead0000:00000000:00000001", memberA0, memberB0, memberA1, memberB1).CombinedOutput()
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

			err = mdraid.Assemble(ctx, mdDeviceName, []string{memberA0, memberB0, memberA1, memberB1})
			if err != nil {
				t.Fatalf("assemble the old owner's md array: %v", err)
			}
			failTogether(ctx, t, mdDeviceName, memberB0, memberB1)
			writeBlock(t, mdDevicePath, 100<<20, "OLDPODC1")
			writeBlock(t, mdDevicePath, 100<<20+64<<10, "OLDPODC2")
			stopSubsysArray(mdDeviceName)

			err = mdraid.Assemble(ctx, mdDeviceName, []string{memberB0, memberB1})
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
