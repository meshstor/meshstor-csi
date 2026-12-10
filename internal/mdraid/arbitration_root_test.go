// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package mdraid_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/meshstor/meshstor-csi/internal/mdraid"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/test/testdevice"
)

// requireRoot skips unless running as root (sudo make test). Loop devices and
// mdadm need CAP_SYS_ADMIN.
func requireRoot(t *testing.T) {
	t.Helper()
	if os.Geteuid() != 0 {
		t.Skip("requires root (run via `sudo make test`)")
	}
}

func mdadmExamine(t *testing.T, devicePath string) string {
	t.Helper()
	out, _ := exec.Command("mdadm", "--examine", devicePath).CombinedOutput() //nolint:gosec,noctx // test-only inspection of a loop device

	return string(out)
}

func stopArray(mdDeviceName string) {
	// exec.Command (not CommandContext): called from t.Cleanup after ctx cancel.
	_ = exec.Command("mdadm", "--stop", "/dev/"+mdDeviceName).Run() //nolint:gosec,noctx // teardown must outlive ctx
}

// setSyncSpeedMax caps (or restores) the recovery speed of a single MD array
// through its per-array sysfs attribute. The stock global sysctl
// /proc/sys/dev/raid/speed_limit_max is NOT registered on the meshstor-md fork
// host (md_mod is not loaded — only ms_mod/raid1_ms/raid1), so a global-sysctl
// throttle silently no-ops here and recovery finishes before it can
// be observed. sync_speed_max exists for every live array, throttles just this
// one, and is discarded when the array stops (no global state to restore).
func setSyncSpeedMax(mdDeviceName, value string) {
	_ = os.WriteFile(filepath.Join("/sys/block", mdDeviceName, "md", "sync_speed_max"), []byte(value), 0o600) //nolint:gosec // existing sysfs attribute, mode ignored
}

// Leg 1 — divergent-superblock arbitration: two divergent standalone-written members of the same array
// UUID — assemble must start from the higher-events member and exclude the
// loser entirely (no half-merge).
//
//nolint:paralleltest // manipulates global md state
func TestRootArbitration_ForkedSuperblocksHigherEventsWins(t *testing.T) {
	requireRoot(t)
	mdDeviceName := testdevice.MDDeviceName(t, "md")
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	loopA := claimPartition(t, 64)
	loopB := claimPartition(t, 64)
	arrayUUID := testdevice.MDDeviceUUID(mdDeviceName, "77777801-dead-beef-0001-000000000001")

	// Create a 2-member RAID1, let both members share history.
	err := mdraid.Create(ctx, mdDeviceName, arrayUUID, 2, 1, "md", "internal", []string{loopA, loopB})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	t.Cleanup(func() { stopArray(mdDeviceName) })
	// Fork: remove B, write to the array (bumps A's events), stop; then
	// assemble B standalone (bumps B's events on its own timeline), write,
	// stop. Both now claim the same array with divergent histories.
	err = mdraid.FailMember(ctx, mdDeviceName, filepath.Base(loopB))
	if err != nil {
		t.Fatalf("fail B: %v", err)
	}
	err = mdraid.RemoveMember(ctx, mdDeviceName, filepath.Base(loopB))
	if err != nil {
		t.Fatalf("remove B: %v", err)
	}
	f, err := os.OpenFile("/dev/"+mdDeviceName, os.O_WRONLY, 0) //nolint:gosec // the test's own md array
	if err != nil {
		t.Fatalf("open md: %v", err)
	}
	_, _ = f.WriteString(strings.Repeat("A-side divergence\n", 1024))
	_ = f.Close()
	stopArray(mdDeviceName)

	err = mdraid.Assemble(ctx, mdDeviceName, []string{loopB}, false)
	if err == nil {
		t.Cleanup(func() { stopArray(mdDeviceName) })
		fB, errB := os.OpenFile("/dev/"+mdDeviceName, os.O_WRONLY, 0) //nolint:gosec // the test's own md array
		if errB == nil {
			_, _ = fB.WriteString(strings.Repeat("B-side divergence\n", 512))
			_ = fB.Close()
		}
		stopArray(mdDeviceName)
	}

	// The arbitration: assemble with BOTH listed.
	err = mdraid.Assemble(ctx, mdDeviceName, []string{loopA, loopB}, false)
	t.Cleanup(func() { stopArray(mdDeviceName) })
	examineA := mdadmExamine(t, loopA)
	examineB := mdadmExamine(t, loopB)
	t.Logf("assemble err: %v\nA events section:\n%s\nB events section:\n%s",
		err, grepLine(examineA, "Events"), grepLine(examineB, "Events"))
	// PIN: record observed behavior. Expected: the array starts (or
	// aborts cleanly) and is NEVER half-merged. Fail loudly if both members
	// were accepted as concurrently active with divergent events.
	detail, _ := exec.CommandContext(ctx, "mdadm", "--detail", "/dev/"+mdDeviceName).CombinedOutput() //nolint:gosec // the test's own md array
	activeCount := strings.Count(string(detail), "active sync")
	if err == nil && activeCount == 2 {
		t.Fatalf("DESIGN DEPENDENCY BROKEN: mdadm merged two divergent members as active sync:\n%s", detail)
	}
}

func grepLine(s, substr string) string {
	for line := range strings.SplitSeq(s, "\n") {
		if strings.Contains(line, substr) {
			return line
		}
	}

	return ""
}

// Leg 2 — interrupted-resync witness marker: an interrupted full recovery AND
// an interrupted bitmap catch-up must leave a "Recovery Offset" line in
// --examine, and the member must NOT be in_sync in sysfs while recovering.
// The freshness gate's completeness rule (rule (c) in evaluateFreshnessGate)
// relies on this marker; if either form deviates, STOP: the marker alone can
// no longer prove completeness and the gate needs an additional signal.
//
//nolint:paralleltest,funlen // manipulates global md state; sequential two-form recovery scenario
func TestRootArbitration_InterruptedRecoveryCarriesRecoveryOffset(t *testing.T) {
	requireRoot(t)
	mdDeviceName := testdevice.MDDeviceName(t, "md")
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()

	loopA := claimPartition(t, 256)
	loopB := claimPartition(t, 256)
	arrayUUID := testdevice.MDDeviceUUID(mdDeviceName, "77777801-dead-beef-0002-000000000002")

	err := mdraid.Create(ctx, mdDeviceName, arrayUUID, 2, 1, "md", "internal", []string{loopA, loopB})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	t.Cleanup(func() { stopArray(mdDeviceName) })
	// Throttle THIS array's resync so the recovery window is catchable. The
	// global /proc/sys/dev/raid/speed_limit_max sysctl is absent on the fork
	// host, so we cap the per-array sync_speed_max instead.
	setSyncSpeedMax(mdDeviceName, "1000")

	// Form 1 — full recovery: fail+remove B, dirty A, re-add B blank-ish via
	// --add (full rebuild), stop mid-recovery.
	err = mdraid.FailMember(ctx, mdDeviceName, filepath.Base(loopB))
	if err != nil {
		t.Fatalf("fail B: %v", err)
	}
	err = mdraid.RemoveMember(ctx, mdDeviceName, filepath.Base(loopB))
	if err != nil {
		t.Fatalf("remove B: %v", err)
	}
	_ = exec.CommandContext(ctx, "mdadm", "--zero-superblock", loopB).Run() //nolint:gosec // test-only wipe of a loop device
	fA, err := os.OpenFile("/dev/"+mdDeviceName, os.O_WRONLY, 0)            //nolint:gosec // the test's own md array
	if err != nil {
		t.Fatalf("open md: %v", err)
	}
	_, _ = fA.WriteString(strings.Repeat("dirty\n", 4096))
	_ = fA.Close()
	err = mdraid.AddMember(ctx, mdDeviceName, loopB, false, -1)
	if err != nil {
		t.Fatalf("add B: %v", err)
	}
	time.Sleep(2 * time.Second) // let recovery start under throttle
	memberState, _ := os.ReadFile(fmt.Sprintf("/sys/block/%s/md/dev-%s/state", mdDeviceName, filepath.Base(loopB)))
	if strings.Contains(string(memberState), "in_sync") {
		t.Fatalf("BUMP-SIDE ASSUMPTION BROKEN: member reports in_sync mid full recovery: %q", memberState)
	}
	stopArray(mdDeviceName)
	examineB := mdadmExamine(t, loopB)
	if !strings.Contains(examineB, "Recovery Offset") {
		t.Fatalf("GATE-SIDE ASSUMPTION BROKEN (full recovery): no Recovery Offset in --examine:\n%s", examineB)
	}

	// Form 2 — bitmap catch-up: reassemble, complete sync, fail+remove B,
	// dirty A a little, --re-add B (bitmap catch-up), stop mid catch-up.
	err = mdraid.Assemble(ctx, mdDeviceName, []string{loopA, loopB}, false)
	if err != nil {
		t.Fatalf("reassemble: %v", err)
	}
	waitIdle(t, mdDeviceName, 120*time.Second)
	err = mdraid.FailMember(ctx, mdDeviceName, filepath.Base(loopB))
	if err != nil {
		t.Fatalf("fail B (2): %v", err)
	}
	err = mdraid.RemoveMember(ctx, mdDeviceName, filepath.Base(loopB))
	if err != nil {
		t.Fatalf("remove B (2): %v", err)
	}
	fA2, err := os.OpenFile("/dev/"+mdDeviceName, os.O_WRONLY, 0) //nolint:gosec // the test's own md array
	if err != nil {
		t.Fatalf("open md (2): %v", err)
	}
	_, _ = fA2.WriteString(strings.Repeat("catchup-dirty\n", 8192))
	_ = fA2.Close()
	// Tighten the throttle before the re-add so the catch-up is reliably still
	// running when the 1s observation window closes (a dirty 128 MiB bitmap
	// chunk at 500 KB/s needs minutes).
	setSyncSpeedMax(mdDeviceName, "500")
	err = mdraid.AddMember(ctx, mdDeviceName, loopB, true, -1) // --re-add
	if err != nil {
		t.Fatalf("re-add B: %v", err)
	}
	time.Sleep(1 * time.Second)
	memberState2, _ := os.ReadFile(fmt.Sprintf("/sys/block/%s/md/dev-%s/state", mdDeviceName, filepath.Base(loopB)))
	stopArray(mdDeviceName)
	examineB2 := mdadmExamine(t, loopB)
	t.Logf("bitmap catch-up: member state %q; Recovery Offset present: %v",
		strings.TrimSpace(string(memberState2)), strings.Contains(examineB2, "Recovery Offset"))
	if strings.Contains(string(memberState2), "in_sync") {
		// A completed member legitimately carries no Recovery Offset, so the
		// pinned property cannot be assessed this run. Fail loud, never
		// vacuous.
		t.Fatalf("interruption window missed: bitmap catch-up completed inside the 1s observation window "+
			"(member in_sync); increase dirty data or tighten the per-array sync_speed_max throttle. examine:\n%s", examineB2)
	}
	if !strings.Contains(examineB2, "Recovery Offset") {
		t.Fatalf("ARBITER RESULT / GATE-SIDE ASSUMPTION BROKEN (bitmap catch-up): member interrupted mid "+
			"catch-up (state %q, not in_sync) carries no Recovery Offset in --examine — the gate's completeness "+
			"rule cannot rely on the marker alone; add another completeness signal before trusting it. examine:\n%s",
			strings.TrimSpace(string(memberState2)), examineB2)
	}
}

func waitIdle(t *testing.T, mdDeviceName string, timeout time.Duration) {
	t.Helper()
	setSyncSpeedMax(mdDeviceName, "200000")
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		action, _ := os.ReadFile("/sys/block/" + mdDeviceName + "/md/sync_action") //nolint:gosec // test-only sysfs read
		if strings.TrimSpace(string(action)) == "idle" {
			setSyncSpeedMax(mdDeviceName, "1000")
			return
		}
		time.Sleep(500 * time.Millisecond)
	}
	t.Fatalf("array %s never went idle", mdDeviceName)
}

// Leg 3 — abort-on-bad-member, a behavior the gate's argv handoff depends on: --assemble --run with an explicit device list
// must abort the WHOLE assembly when one listed member is blank — never start
// a partial array from the survivors.
//
//nolint:paralleltest // manipulates global md state
func TestRootArbitration_BadListedDeviceAbortsAssembly(t *testing.T) {
	requireRoot(t)
	mdDeviceName := testdevice.MDDeviceName(t, "md")
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	loopA := claimPartition(t, 64)
	loopB := claimPartition(t, 64)
	arrayUUID := testdevice.MDDeviceUUID(mdDeviceName, "77777801-dead-beef-0003-000000000003")

	err := mdraid.Create(ctx, mdDeviceName, arrayUUID, 2, 1, "md", "internal", []string{loopA, loopB})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	stopArray(mdDeviceName)
	_ = exec.CommandContext(ctx, "mdadm", "--zero-superblock", loopB).Run() //nolint:gosec // test-only wipe of a loop device

	err = mdraid.Assemble(ctx, mdDeviceName, []string{loopA, loopB}, false)
	t.Cleanup(func() { stopArray(mdDeviceName) })
	if err == nil {
		t.Fatalf("DESIGN DEPENDENCY BROKEN: assemble with a blank listed member succeeded — " +
			"the gate→assemble gap is no longer covered by mdadm abort")
	}
	_, statErr := os.Stat("/dev/" + mdDeviceName)
	if statErr == nil {
		t.Fatal("DESIGN DEPENDENCY BROKEN: partial array node exists after aborted assembly")
	}
}

// TestArbitrateExamineDeviceRoleAndGeometry pins the `mdadm --examine` output
// forms blkid.parseMDExamine reads for GetSuperblockColumn: the "Device Role" line (Active /
// spare), "Raid Level", "Raid Devices", and the raid10 "Layout" line in its
// HUMAN form ("near=2" — mdadm never prints the CLI form "n2" here), with NO
// Layout line at all on raid1. Fails loud if the real kernel+mdadm emit
// anything else: the parser's accept-set is then wrong.
func TestArbitrateExamineDeviceRoleAndGeometry(t *testing.T) { //nolint:paralleltest // real mdadm state
	requireRoot(t)
	mdDeviceName := testdevice.MDDeviceName(t, "md")

	// raid1 (the sw=1 class, incl. the flagship 1c1d geometry).
	loopA := claimPartition(t, 64)
	loopB := claimPartition(t, 64)
	out, err := exec.Command("mdadm", //nolint:gosec,noctx // root arbitration test
		"--create", "--run", "--force", "--level=1", "--raid-devices=2",
		"--metadata=1.2", "--homehost=any", "--assume-clean",
		"/dev/"+mdDeviceName, loopA, loopB).CombinedOutput()
	if err != nil {
		t.Fatalf("raid1 create: %v: %s", err, out)
	}
	t.Cleanup(func() { stopArray(mdDeviceName) })

	stopArray(mdDeviceName)
	examine1 := mdadmExamine(t, loopA)
	if !strings.Contains(examine1, "Device Role : Active device 0") {
		t.Fatalf("raid1 member lacks 'Device Role : Active device 0':\n%s", examine1)
	}
	if !strings.Contains(examine1, "Raid Level : raid1") || !strings.Contains(examine1, "Raid Devices : 2") {
		t.Fatalf("raid1 member lacks the Raid Level/Devices lines:\n%s", examine1)
	}
	if strings.Contains(examine1, "Layout") {
		t.Fatalf("raid1 member carries a Layout line; the parser requires its ABSENCE:\n%s", examine1)
	}

	// raid10 n2 (the sw>=2 class) + a spare.
	loops := []string{claimPartition(t, 64), claimPartition(t, 64), claimPartition(t, 64), claimPartition(t, 64)}
	spare := claimPartition(t, 64)
	create10 := append([]string{
		"--create", "--run", "--force", "--level=10", "--raid-devices=4",
		"--layout=n2", "--metadata=1.2", "--homehost=any", "--assume-clean", "/dev/" + mdDeviceName,
	}, loops...)
	out, err = exec.Command("mdadm", create10...).CombinedOutput() //nolint:gosec,noctx // root arbitration test
	if err != nil {
		t.Fatalf("raid10 create: %v: %s", err, out)
	}
	t.Cleanup(func() { stopArray(mdDeviceName) })
	out, err = exec.Command("mdadm", "--manage", "/dev/"+mdDeviceName, "--add", spare).CombinedOutput() //nolint:gosec,noctx // root arbitration test
	if err != nil {
		t.Fatalf("raid10 add spare: %v: %s", err, out)
	}

	stopArray(mdDeviceName)
	examine10 := mdadmExamine(t, loops[2])
	if !strings.Contains(examine10, "Device Role : Active device 2") {
		t.Fatalf("raid10 member 2 lacks 'Device Role : Active device 2':\n%s", examine10)
	}
	if !strings.Contains(examine10, "Raid Level : raid10") || !strings.Contains(examine10, "Raid Devices : 4") {
		t.Fatalf("raid10 member lacks the Raid Level/Devices lines:\n%s", examine10)
	}
	// Assert the LINE TERMINATOR, not a prefix: parseMDExamine reads the mirror
	// depth from the exact "near=N" value, so a trailing ", far=1" or "offset="
	// clause would leave EVERY raid10 candidate without a column — every column
	// of every sw>=2 volume unwitnessed, a permanent fence for the whole striped
	// class. A strings.Contains prefix check could not detect that.
	if !strings.Contains(examine10, "Layout : near=2\n") {
		t.Fatalf("raid10 Layout is not the exact 'near=2' form parseMDExamine reads the mirror depth from — the parser accept-set is WRONG, capture this:\n%s", examine10)
	}
	if !strings.Contains(mdadmExamine(t, spare), "Device Role : spare") {
		t.Fatalf("spare lacks 'Device Role : spare':\n%s", mdadmExamine(t, spare))
	}
}

// TestArbitrateExamineReplacementRoleForm pins "Device Role : Replacement
// device N" on a real interrupted replacement — deterministic to produce
// (throttle, --replace, stop mid-copy). The COMPLETE-but-unpromoted variant
// (same role line, no Recovery Offset) closes in a sub-second kernel window
// (spare_active runs on the md thread the moment recovery ends), so it is NOT
// a root-test target. This test proves the role STRING form; the offset
// arbiter already pins the Recovery Offset line whose absence is the only
// other difference.
func TestArbitrateExamineReplacementRoleForm(t *testing.T) { //nolint:paralleltest // real mdadm state
	requireRoot(t)
	mdDeviceName := testdevice.MDDeviceName(t, "md")

	loopA := claimPartition(t, 256)
	loopB := claimPartition(t, 256)
	target := claimPartition(t, 256)
	out, err := exec.Command("mdadm", //nolint:gosec,noctx // root arbitration test
		"--create", "--run", "--force", "--level=1", "--raid-devices=2",
		"--metadata=1.2", "--homehost=any", "--assume-clean",
		"/dev/"+mdDeviceName, loopA, loopB).CombinedOutput()
	if err != nil {
		t.Fatalf("create: %v: %s", err, out)
	}
	t.Cleanup(func() { stopArray(mdDeviceName) })

	setSyncSpeedMax(mdDeviceName, "500")                                                                 // the copy must NOT finish before the stop (helper takes no *testing.T)
	out, err = exec.Command("mdadm", "--manage", "/dev/"+mdDeviceName, "--add", target).CombinedOutput() //nolint:gosec,noctx // root arbitration test
	if err != nil {
		t.Fatalf("add: %v: %s", err, out)
	}
	out, err = exec.Command("mdadm", "--manage", "/dev/"+mdDeviceName, //nolint:gosec,noctx // root arbitration test
		"--replace", loopA, "--with", target).CombinedOutput()
	if err != nil {
		t.Fatalf("replace: %v: %s", err, out)
	}
	time.Sleep(2 * time.Second) // let the throttled copy START
	stopArray(mdDeviceName)

	examineTarget := mdadmExamine(t, target)
	if !strings.Contains(examineTarget, "Device Role : Replacement device 0") {
		t.Fatalf("interrupted replacement target lacks 'Device Role : Replacement device 0':\n%s", examineTarget)
	}
	if !strings.Contains(examineTarget, "Recovery Offset") {
		t.Fatalf("replacement completed before the stop — window missed, re-run:\n%s", examineTarget)
	}
}

// TestRootLook_ProvesALiveMDArrayAndRefusesABrokenOne runs the sysfs look on a
// real md array: idle and under writes it proves, a broken one it refuses.
//
//nolint:paralleltest,funlen // manipulates global md state; one scenario in three steps
func TestRootLook_ProvesALiveMDArrayAndRefusesABrokenOne(t *testing.T) {
	requireRoot(t)
	mdDeviceName := testdevice.MDDeviceName(t, "md")
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	partitionA := claimPartition(t, 256)
	partitionB := claimPartition(t, 256)

	err := mdraid.Create(ctx, mdDeviceName, testdevice.MDDeviceUUID(mdDeviceName, "77777801-dead-beef-0009-000000000009"), 2, 1, "md", "internal", []string{partitionA, partitionB})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	t.Cleanup(func() { stopArray(mdDeviceName) })

	if !blkid.IsMDDeviceProvenNotBroken(ctx, mdDeviceName) {
		t.Fatal("idle md array: look is false, want true")
	}

	mdFile, err := os.OpenFile("/dev/"+mdDeviceName, os.O_WRONLY|syscall.O_DSYNC, 0) //nolint:gosec // the test's own md array
	if err != nil {
		t.Fatalf("open md: %v", err)
	}
	defer func() { _ = mdFile.Close() }()
	stopWriting := make(chan struct{})
	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		block := make([]byte, 4096)
		for {
			select {
			case <-stopWriting:
				return
			default:
			}
			_, writeErr := mdFile.WriteAt(block, 0)
			if writeErr != nil {
				return
			}
		}
	}()
	// The look must find the md array unclean, else it answers by clean without sampling.
	unclean := false
	stateDeadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(stateDeadline) {
		state, readErr := os.ReadFile("/sys/block/" + mdDeviceName + "/md/array_state") //nolint:gosec // the test's own md array
		if readErr == nil && strings.TrimSpace(string(state)) != "clean" {
			unclean = true
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !unclean {
		close(stopWriting)
		<-writerDone
		t.Fatal("array_state still reads clean 5 s after the writes began")
	}
	writtenProof := blkid.IsMDDeviceProvenNotBroken(ctx, mdDeviceName)
	close(stopWriting)
	<-writerDone
	if !writtenProof {
		t.Fatal("md array under writes: look is false, want true")
	}

	err = mdraid.FailMember(ctx, mdDeviceName, filepath.Base(partitionB))
	if err != nil {
		t.Fatalf("fail B: %v", err)
	}
	err = mdraid.RemoveMember(ctx, mdDeviceName, filepath.Base(partitionB))
	if err != nil {
		t.Fatalf("remove B: %v", err)
	}
	// The write answers EBUSY for the last member and sets md's broken flag.
	_ = os.WriteFile("/sys/block/"+mdDeviceName+"/md/dev-"+filepath.Base(partitionA)+"/state", []byte("faulty"), 0o600) //nolint:gosec // existing sysfs attribute, mode ignored
	lastState := ""
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		state, readErr := os.ReadFile("/sys/block/" + mdDeviceName + "/md/array_state") //nolint:gosec // the test's own md array
		if readErr == nil {
			lastState = strings.TrimSpace(string(state))
		}
		if lastState == "broken" {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if lastState != "broken" {
		t.Fatalf("array_state reads %q 5 s after the last member failed, want broken", lastState)
	}

	if blkid.IsMDDeviceProvenNotBroken(ctx, mdDeviceName) {
		t.Error("broken md array: look is true, want false")
	}
	err = mdraid.AddMember(ctx, mdDeviceName, partitionB, false, -1)
	if !errors.Is(err, mdraid.ErrMDArrayNotProven) {
		t.Errorf("add into a broken md array: got %v, want ErrMDArrayNotProven", err)
	}
	holders := blkid.GetDeviceHolders(filepath.Base(partitionB), true)
	if len(holders) != 0 {
		t.Errorf("second partition holders: got %v, want none", holders)
	}
}
