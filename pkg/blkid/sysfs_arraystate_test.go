// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package blkid //nolint:testpackage // tests unexported scanState.mdArrayStateFromDir

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
)

const arrayStateStatTail = "      1048512 blocks super 1.2 64K chunks 2 near-copies [4/3] [U_UU]\n\nunused devices: <none>\n"

// stageArrayState writes array_state into a fresh md directory and points the
// stat paths at files with the given contents: "" leaves a file absent, "dir"
// makes it a directory, "fifo" a pipe that holds its reader.
func stageArrayState(t *testing.T, arrayState string, mdStat string, msStat string) string {
	t.Helper()

	dir := t.TempDir()
	mdDir := filepath.Join(dir, "md")
	mdStatPath, msStatPath := filepath.Join(dir, "mdstat"), filepath.Join(dir, "msstat")
	for statPath, content := range map[string]string{mdStatPath: mdStat, msStatPath: msStat} {
		var err error
		switch content {
		case "":
		case "dir":
			err = os.Mkdir(statPath, 0o750)
		case "fifo":
			err = syscall.Mkfifo(statPath, 0o600)
			// A writer that opens and closes the pipe lets the held reader go.
			t.Cleanup(func() {
				writer, openErr := os.OpenFile(statPath, os.O_WRONLY|syscall.O_NONBLOCK, 0) //nolint:gosec // test path
				if openErr == nil {
					_ = writer.Close()
				}
			})
		default:
			err = os.WriteFile(statPath, []byte(content), 0o600)
		}
		if err != nil {
			t.Fatalf("stage %s: %v", statPath, err)
		}
	}
	err := os.Mkdir(mdDir, 0o750)
	if err != nil {
		t.Fatalf("mkdir %s: %v", mdDir, err)
	}
	err = os.WriteFile(filepath.Join(mdDir, "array_state"), []byte(arrayState), 0o600)
	if err != nil {
		t.Fatalf("write array_state: %v", err)
	}

	originalMDStatPath, originalMSStatPath := MDStatPath, MSStatPath
	MDStatPath, MSStatPath = mdStatPath, msStatPath
	t.Cleanup(func() { MDStatPath, MSStatPath = originalMDStatPath, originalMSStatPath })

	return mdDir
}

// TestMDArrayStateFromDir checks that an md array the stat file prints as
// broken reads broken whatever array_state says, that array_state is reported
// in every other case, and that a stat file that gave the scan nothing, absent
// included, leaves the scan's record of it empty.
//
//nolint:paralleltest // modifies the MDStatPath/MSStatPath globals
func TestMDArrayStateFromDir(t *testing.T) {
	tests := []struct {
		name           string
		mdDeviceName   string
		arrayState     string
		mdStat         string
		msStat         string
		want           string
		wantUnreadable bool
	}{
		{
			name: "broken in the stat file while array_state still reads active", mdDeviceName: "md193", arrayState: "active\n",
			mdStat: "Personalities : [raid10]\nmd193 : broken raid10 dm-3[3] dm-2[2] dm-1[1](F) dm-0[0]\n" + arrayStateStatTail, want: "broken",
		},
		{
			name: "broken in the stat file of a read-auto md array", mdDeviceName: "md193", arrayState: "read-auto\n",
			mdStat: "Personalities : [raid10]\nmd193 : broken (auto-read-only) raid10 dm-3[3] dm-2[2] dm-1[1](F) dm-0[0]\n" + arrayStateStatTail, want: "broken",
		},
		{
			name: "an ms array reads the ms stat file", mdDeviceName: "ms193", arrayState: "active\n",
			mdStat: "Personalities : [raid10]\nms193 : active raid10 dm-3[3] dm-2[2] dm-1[1] dm-0[0]\n" + arrayStateStatTail,
			msStat: "Personalities : [raid10]\nms193 : broken raid10 dm-3[3] dm-2[2] dm-1[1](F) dm-0[0]\n" + arrayStateStatTail, want: "broken",
		},
		{
			name: "active in the stat file", mdDeviceName: "md193", arrayState: "clean\n",
			mdStat: "Personalities : [raid10]\nmd193 : active raid10 dm-3[3] dm-2[2] dm-1[1] dm-0[0]\n" + arrayStateStatTail, want: "clean",
		},
		{
			name: "another md array is the broken one", mdDeviceName: "md19", arrayState: "clean\n",
			mdStat: "Personalities : [raid10]\nmd193 : broken raid10 dm-3[3] dm-2[2] dm-1[1](F) dm-0[0]\n" + arrayStateStatTail +
				"md19 : active raid10 dm-7[3] dm-6[2] dm-5[1] dm-4[0]\n" + arrayStateStatTail, want: "clean",
		},
		{
			name: "broken while a recovery line follows", mdDeviceName: "md193", arrayState: "active\n",
			mdStat: "Personalities : [raid1]\nmd193 : broken raid1 dm-1[1] dm-0[0](F)\n      1048512 blocks super 1.2 [2/1] [_U]\n" +
				"      [=>....................]  recovery =  8.5% (89088/1048512) finish=0.1min speed=89088K/sec\n\nunused devices: <none>\n", want: "broken",
		},
		{
			name: "not listed in the stat file", mdDeviceName: "md193", arrayState: "clean\n",
			mdStat: "Personalities : [raid1]\nmd194 : broken raid1 dm-3[1] dm-2[0](F)\n" + arrayStateStatTail, want: "clean",
		},
		{name: "stat file absent", mdDeviceName: "md193", arrayState: "clean\n", want: "clean", wantUnreadable: true},
		{name: "stat file unreadable", mdDeviceName: "md193", arrayState: "read-auto\n", mdStat: "dir", want: "read-auto", wantUnreadable: true},
		{name: "stat file holds its reader", mdDeviceName: "md193", arrayState: "active\n", mdStat: "fifo", want: "active", wantUnreadable: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mdDir := stageArrayState(t, tt.arrayState, tt.mdStat, tt.msStat)

			scan := newScanState()
			got := scan.mdArrayStateFromDir(mdDir, tt.mdDeviceName)
			if got != tt.want {
				t.Fatalf("mdArrayStateFromDir() = %q, want %q", got, tt.want)
			}
			// An empty record is what makes ProcessAllDevices fail the scan.
			unreadable := len(scan.mdStat(tt.mdDeviceName)) == 0
			if unreadable != tt.wantUnreadable {
				t.Fatalf("stat file unreadable = %v, want %v", unreadable, tt.wantUnreadable)
			}
		})
	}
}

// TestMDArrayStateReadsTheStatFileOncePerScan checks that one scan answers
// every md array from a single read of the stat file, and that the next scan
// reads it again.
//
//nolint:paralleltest // modifies the MDStatPath/MSStatPath globals
func TestMDArrayStateReadsTheStatFileOncePerScan(t *testing.T) {
	broken := "Personalities : [raid10]\nmd193 : broken raid10 dm-3[3] dm-2[2] dm-1[1](F) dm-0[0]\n" + arrayStateStatTail
	mdDir := stageArrayState(t, "active\n", broken, "")

	scan := newScanState()
	first := scan.mdArrayStateFromDir(mdDir, "md193")
	err := os.WriteFile(MDStatPath, []byte("Personalities : [raid10]\nmd193 : active raid10 dm-3[3] dm-2[2] dm-1[1] dm-0[0]\n"+arrayStateStatTail), 0o600)
	if err != nil {
		t.Fatalf("rewrite the stat file: %v", err)
	}
	second := scan.mdArrayStateFromDir(mdDir, "md193")
	next := newScanState().mdArrayStateFromDir(mdDir, "md193")

	if first != "broken" || second != "broken" {
		t.Fatalf("one scan read %q then %q, want broken both times", first, second)
	}
	if next != "active" {
		t.Fatalf("the next scan read %q, want active", next)
	}
}

// TestProcessAllDevicesFailsWithoutTheStatFile checks that a scan which met an
// md array and got nothing from its stat file returns an error instead of a
// device list: array_state alone may show a broken md array as live.
//
//nolint:paralleltest // gomonkey patches package-level funcs; modifies the MDStatPath/MSStatPath globals
func TestProcessAllDevicesFailsWithoutTheStatFile(t *testing.T) {
	tests := []struct {
		name    string
		mdStat  string
		wantErr error
	}{
		{name: "the stat file answers", mdStat: "Personalities : [raid10]\nmd193 : active raid10 dm-1[1] dm-0[0]\n" + arrayStateStatTail},
		{name: "the stat file is absent", wantErr: ErrMDStatUnreadable},
		{name: "the stat file holds its reader", mdStat: "fifo", wantErr: ErrMDStatUnreadable},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stageArrayState(t, "active\n", tt.mdStat, "")
			patches := gomonkey.ApplyFunc(processDependencies, func(context.Context, *scanState, string) []DeviceInfo { return nil })
			// Every block device of the host stands in for the md array.
			patches.ApplyFunc(getDeviceInfo, func(_ context.Context, scan *scanState, deviceName string, _ string) DeviceInfo {
				scan.mdStat("md193")

				return DeviceInfo{Name: deviceName}
			})
			t.Cleanup(patches.Reset)

			devices, err := ProcessAllDevices(context.Background())
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("ProcessAllDevices() error = %v, want %v", err, tt.wantErr)
			}
			if (len(devices) == 0) != (tt.wantErr != nil) {
				t.Fatalf("ProcessAllDevices() returned %d devices with error %v", len(devices), err)
			}
		})
	}
}

// TestProcessAllDevicesTakesNoMDArrayFromANamePrefix checks that a block
// device whose name only starts like an md array's (a memory stick's mspblk0)
// is not taken for an md array, so the scan reads no stat file for it: without
// the ms module the stat file is absent and the scan would fail.
//
//nolint:paralleltest // gomonkey patches package-level funcs; modifies the MDStatPath/MSStatPath globals
func TestProcessAllDevicesTakesNoMDArrayFromANamePrefix(t *testing.T) {
	stageArrayState(t, "", "", "")
	staged := t.TempDir()
	err := os.Mkdir(filepath.Join(staged, "mspblk0"), 0o750)
	if err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	blockEntries, err := os.ReadDir(staged)
	if err != nil {
		t.Fatalf("read %s: %v", staged, err)
	}
	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	patchIdentity(patches, blockIdentity{verdict: blkidNothingFound})
	patches.ApplyFunc(isHidden, func(string) bool { return false })
	// The host's sysfs holds only the memory stick.
	patches.ApplyFunc(os.ReadDir, func(name string) ([]os.DirEntry, error) {
		if name == SysfsBlockPath {
			return blockEntries, nil
		}

		return nil, os.ErrNotExist
	})

	devices, err := ProcessAllDevices(context.Background())
	if err != nil {
		t.Fatalf("ProcessAllDevices() error = %v, want none", err)
	}
	if len(devices) != 1 || devices[0].Name != "mspblk0" || devices[0].IsMDDevice() {
		t.Fatalf("ProcessAllDevices() = %+v, want only mspblk0, not an md array", devices)
	}
}
