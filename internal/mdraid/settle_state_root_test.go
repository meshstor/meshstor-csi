// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package mdraid_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/meshstor/meshstor-csi/internal/mdraid"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/test/testdevice"
)

func readArrayState(t *testing.T, mdDeviceName string) string {
	t.Helper()
	state, err := os.ReadFile(mdraid.MDAttributePath(mdDeviceName, "array_state")) //nolint:gosec // test-only sysfs read
	if err != nil {
		t.Fatalf("read array_state of %s: %v", mdDeviceName, err)
	}

	return strings.TrimSpace(string(state))
}

// writeMDAttribute retries a write md refuses as busy: udev may still hold a
// new md array open, and md does not turn an open one read-only.
func writeMDAttribute(t *testing.T, mdDeviceName string, attribute string, value string) {
	t.Helper()
	var err error
	for range 50 {
		err = os.WriteFile(mdraid.MDAttributePath(mdDeviceName, attribute), []byte(value), 0o600) //nolint:gosec // existing sysfs attribute, mode ignored
		if !errors.Is(err, syscall.EBUSY) {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("write %q to %s of %s: %v", value, attribute, mdDeviceName, err)
	}
}

// createRaid1 builds a raid1 of two pooled partitions and returns their paths.
func createRaid1(ctx context.Context, t *testing.T, mdDeviceName string, subsystem string) (string, string) {
	t.Helper()
	partitionA := claimPartition(t, 256)
	partitionB := claimPartition(t, 256)
	err := mdraid.Create(ctx, mdDeviceName, testdevice.MDDeviceUUID(mdDeviceName, "77777801-dead-beef-0010-000000000010"), 2, 1, subsystem, "internal", []string{partitionA, partitionB})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	t.Cleanup(func() { stopSubsysArray(mdDeviceName) })
	waitSyncIdle(t, mdDeviceName)

	return partitionA, partitionB
}

func failAndRemove(ctx context.Context, t *testing.T, mdDeviceName string, partitionPath string) {
	t.Helper()
	err := mdraid.FailMember(ctx, mdDeviceName, filepath.Base(partitionPath))
	if err != nil {
		t.Fatalf("fail %s: %v", partitionPath, err)
	}
	err = mdraid.RemoveMember(ctx, mdDeviceName, filepath.Base(partitionPath))
	if err != nil {
		t.Fatalf("remove %s: %v", partitionPath, err)
	}
}

// holdActive makes one write with md's own switch to clean put off for ten
// minutes: the md array then reads active with no write moving.
func holdActive(t *testing.T, mdDeviceName string) {
	t.Helper()
	writeMDAttribute(t, mdDeviceName, "safe_mode_delay", "600")
	writeBlock(t, "/dev/"+mdDeviceName, 1<<20, "HELD")
}

// startWriter writes direct 4 KiB blocks with a pause between them until the
// returned function is called, which gives the number of writes and the error
// that ended them early.
func startWriter(t *testing.T, mdDevicePath string, pause time.Duration) func() (int, error) {
	t.Helper()
	device, err := os.OpenFile(mdDevicePath, os.O_WRONLY|syscall.O_DIRECT|os.O_SYNC, 0) //nolint:gosec // the test's own md array
	if err != nil {
		t.Fatalf("open %s: %v", mdDevicePath, err)
	}
	buffer, err := syscall.Mmap(-1, 0, blockBytes, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_ANON|syscall.MAP_PRIVATE)
	if err != nil {
		_ = device.Close()
		t.Fatalf("aligned buffer: %v", err)
	}

	stop := make(chan struct{})
	done := make(chan struct{})
	writes := 0
	var writeErr error
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
			}
			copy(buffer, fmt.Sprintf("WRITE %d", writes))
			_, writeErr = device.WriteAt(buffer, int64(writes%1024)*blockBytes)
			if writeErr != nil {
				return
			}
			writes++
			time.Sleep(pause)
		}
	}()

	stopped := false
	finish := func() (int, error) {
		if !stopped {
			stopped = true
			close(stop)
			<-done
			_ = device.Close()
			_ = syscall.Munmap(buffer)
		}

		return writes, writeErr
	}
	t.Cleanup(func() { _, _ = finish() })

	return finish
}

// An idle md array that md left in active is healthy: the look proves it, and
// it reads clean afterwards.
//
//nolint:paralleltest // manipulates global md state
func TestRootSettle_AHealthyArrayIsProven(t *testing.T) {
	requireRoot(t)
	for _, subsystem := range rootSubsystems() {
		t.Run(subsystem, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
			defer cancel()
			mdDeviceName := testdevice.MDDeviceName(t, subsystem)
			createRaid1(ctx, t, mdDeviceName, subsystem)
			holdActive(t, mdDeviceName)
			state := readArrayState(t, mdDeviceName)
			if state != mdraid.MDArrayStateActive {
				t.Fatalf("array_state reads %q before the look, want active", state)
			}

			if !blkid.IsMDDeviceProvenNotBroken(ctx, mdDeviceName) {
				t.Error("healthy idle md array: look is false, want true")
			}
			state = readArrayState(t, mdDeviceName)
			if state != mdraid.MDArrayStateClean {
				t.Errorf("array_state reads %q after the look, want clean", state)
			}
		})
	}
}

// An md array that lost its last in-sync partition while it read active goes on
// reading active: the look must bring the break out and refuse the add.
//
//nolint:paralleltest // manipulates global md state
func TestRootSettle_AHiddenBreakShows(t *testing.T) {
	requireRoot(t)
	for _, subsystem := range rootSubsystems() {
		t.Run(subsystem, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
			defer cancel()
			mdDeviceName := testdevice.MDDeviceName(t, subsystem)
			partitionA, partitionB := createRaid1(ctx, t, mdDeviceName, subsystem)
			failAndRemove(ctx, t, mdDeviceName, partitionB)
			holdActive(t, mdDeviceName)
			// The write answers EBUSY for the last member and sets md's broken flag.
			_ = os.WriteFile(mdraid.MDAttributePath(mdDeviceName, "dev-"+filepath.Base(partitionA)+"/state"), []byte("faulty"), 0o600) //nolint:gosec // existing sysfs attribute, mode ignored
			state := readArrayState(t, mdDeviceName)
			if state != mdraid.MDArrayStateActive {
				t.Fatalf("array_state reads %q after the last member failed, want active: the break is not hidden", state)
			}

			if blkid.IsMDDeviceProvenNotBroken(ctx, mdDeviceName) {
				t.Error("broken md array: look is true, want false")
			}
			state = readArrayState(t, mdDeviceName)
			if state != mdraid.MDArrayStateBroken {
				t.Errorf("array_state reads %q after the look, want broken", state)
			}
			err := mdraid.AddMember(ctx, mdDeviceName, partitionB, false, -1)
			if !errors.Is(err, mdraid.ErrMDArrayNotProven) {
				t.Errorf("add into a broken md array: got %v, want ErrMDArrayNotProven", err)
			}
		})
	}
}

// A write of clean turns a read-only md array read-write, so the state must be
// left as it is.
//
//nolint:paralleltest // manipulates global md state
func TestRootSettle_LeavesAReadOnlyArray(t *testing.T) {
	requireRoot(t)
	for _, subsystem := range rootSubsystems() {
		for _, readOnlyState := range []string{"readonly", "read-auto"} {
			t.Run(subsystem+"/"+readOnlyState, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
				defer cancel()
				mdDeviceName := testdevice.MDDeviceName(t, subsystem)
				createRaid1(ctx, t, mdDeviceName, subsystem)
				writeMDAttribute(t, mdDeviceName, "array_state", readOnlyState)

				got := blkid.SettleMDDeviceState(ctx, mdDeviceName)
				state := readArrayState(t, mdDeviceName)
				if got != readOnlyState || state != readOnlyState {
					t.Errorf("SettleMDDeviceState() = %q, array_state reads %q; want %q for both", got, state, readOnlyState)
				}
			})
		}
	}
}

// md refuses clean while a write is pending: on a degraded md array whose pod
// never stops writing, no write fails and no answer looks like a break.
//
//nolint:paralleltest // manipulates global md state
func TestRootSettle_UnderConstantWrites(t *testing.T) {
	requireRoot(t)
	for _, subsystem := range rootSubsystems() {
		t.Run(subsystem, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
			defer cancel()
			mdDeviceName := testdevice.MDDeviceName(t, subsystem)
			_, partitionB := createRaid1(ctx, t, mdDeviceName, subsystem)
			failAndRemove(ctx, t, mdDeviceName, partitionB)

			stopWriter := startWriter(t, "/dev/"+mdDeviceName, 0)
			answers := map[string]int{}
			for range 200 {
				answers[blkid.SettleMDDeviceState(ctx, mdDeviceName)]++
				time.Sleep(5 * time.Millisecond)
			}
			writes, err := stopWriter()
			t.Logf("answers %v, %d writes", answers, writes)

			if err != nil || writes == 0 {
				t.Errorf("the writer ended after %d writes with %v, want writes and no error", writes, err)
			}
			for answer, count := range answers {
				switch answer {
				case mdraid.MDArrayStateActive, "active-idle", mdraid.MDArrayStateClean, "write-pending":
				default:
					t.Errorf("%d answers read %q", count, answer)
				}
			}
		})
	}
}

// The reconcile pass takes the step on every degraded md array, so also on one
// that is being rebuilt: the rebuild must end in sync with equal partitions.
//
//nolint:paralleltest // manipulates global md state
func TestRootSettle_DuringARebuild(t *testing.T) {
	requireRoot(t)
	for _, subsystem := range rootSubsystems() {
		t.Run(subsystem, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 300*time.Second)
			defer cancel()
			mdDeviceName := testdevice.MDDeviceName(t, subsystem)
			partitionA, partitionB := createRaid1(ctx, t, mdDeviceName, subsystem)
			failAndRemove(ctx, t, mdDeviceName, partitionB)
			err := testdevice.WipePartition(filepath.Base(partitionB))
			if err != nil {
				t.Fatalf("wipe %s: %v", partitionB, err)
			}
			writeMDAttribute(t, mdDeviceName, "sync_speed_max", "1000")
			err = mdraid.AddMember(ctx, mdDeviceName, partitionB, false, -1)
			if err != nil {
				t.Fatalf("add %s: %v", partitionB, err)
			}

			// The pauses let md accept some of the writes of clean.
			stopWriter := startWriter(t, "/dev/"+mdDeviceName, 3*time.Millisecond)
			answers := map[string]int{}
			accepted := 0
			deadline := time.Now().Add(5 * time.Second)
			for time.Now().Before(deadline) {
				before := readArrayState(t, mdDeviceName)
				answer := blkid.SettleMDDeviceState(ctx, mdDeviceName)
				answers[answer]++
				if before == mdraid.MDArrayStateActive && answer == mdraid.MDArrayStateClean {
					accepted++
				}
				time.Sleep(50 * time.Millisecond)
			}
			action := blkid.GetMDDeviceAction(mdDeviceName)
			writes, err := stopWriter()
			t.Logf("answers %v, %d of them switched it from active to clean, %d writes", answers, accepted, writes)
			if err != nil || writes == 0 {
				t.Errorf("the writer ended after %d writes with %v, want writes and no error", writes, err)
			}
			if accepted == 0 {
				t.Fatal("md refused every write of clean: none met the rebuild")
			}
			if action != "recover" {
				t.Fatalf("sync_action reads %q after the calls, want recover: they did not meet the rebuild", action)
			}

			writeMDAttribute(t, mdDeviceName, "sync_speed_max", "system")
			waitMemberInSync(t, mdDeviceName, partitionB)
			waitMemberInSync(t, mdDeviceName, partitionA)
			mismatch := mismatchAfterCheck(t, mdDeviceName)
			if mismatch != "0" {
				t.Errorf("mismatch_cnt %s after the rebuild, want 0; %s", mismatch, diffCopies(t, mdDeviceName, partitionA, partitionB))
			}
		})
	}
}
