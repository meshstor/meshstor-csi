// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package blkid //nolint:testpackage // tests unexported readNVMeCriticalWarning

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"reflect"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
)

// SMART / Health Information logs as nvme-cli 2.16 prints them, shortened;
// the first is from a WD_BLACK SN7100.
const (
	testHealthLogHealthy  = `{"critical_warning":0,"temperature":321,"avail_spare":100,"spare_thresh":0,"percent_used":0,"endurance_grp_critical_warning_summary":0,"media_errors":0}`
	testHealthLogReadOnly = `{"critical_warning":9,"temperature":318,"avail_spare":0,"spare_thresh":10,"percent_used":255,"endurance_grp_critical_warning_summary":8,"media_errors":0}`
	testHealthLogNoField  = `{"temperature":321,"avail_spare":100}`
)

// fakeHealthLog returns an exec.CommandContext double for `nvme smart-log
// /dev/nvme0n1 --output-format=json` that prints output and exits with
// exitCode; any other program or argument vector fails the test.
func fakeHealthLog(t *testing.T, output string, exitCode int) func(context.Context, string, ...string) *exec.Cmd {
	t.Helper()

	return func(_ context.Context, name string, args ...string) *exec.Cmd {
		wantArgs := []string{"smart-log", "/dev/nvme0n1", "--output-format=json"}
		if name != "nvme" || !reflect.DeepEqual(args, wantArgs) {
			t.Errorf("exec %s %v, want nvme %v", name, args, wantArgs)
		}

		return exec.Command("sh", "-c", fmt.Sprintf("printf '%%s' '%s'; exit %d", output, exitCode)) //nolint:gosec,noctx // test double; exec.CommandContext is the patched target
	}
}

// TestReadNVMeCriticalWarning reads the Critical Warning byte out of what
// nvme-cli prints and reports a failed, garbled or incomplete log as an
// error, never as a drive without warnings.
//
//nolint:paralleltest // gomonkey patches are process-global
func TestReadNVMeCriticalWarning(t *testing.T) {
	tests := []struct {
		name     string
		output   string
		exitCode int
		want     uint8
		wantErr  bool
	}{
		{name: "a healthy drive", output: testHealthLogHealthy, want: 0},
		{name: "a worn-out drive", output: testHealthLogReadOnly, want: 9},
		{name: "nvme-cli fails", output: "smart log: Permission denied", exitCode: 1, wantErr: true},
		{name: "not JSON", output: "Smart Log for NVME device:nvme0n1 namespace-id:ffffffff", wantErr: true},
		{name: "no critical_warning field", output: testHealthLogNoField, wantErr: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			patches := gomonkey.ApplyFunc(exec.CommandContext, fakeHealthLog(t, test.output, test.exitCode))
			defer patches.Reset()

			got, err := readNVMeCriticalWarning(context.Background(), "nvme0n1")
			if (err != nil) != test.wantErr {
				t.Fatalf("readNVMeCriticalWarning error = %v, want an error: %v", err, test.wantErr)
			}
			if got != test.want {
				t.Fatalf("readNVMeCriticalWarning = %d, want %d", got, test.want)
			}
		})
	}
}

// TestGetDeviceReadOnlyReason pins the two signals and their order: the
// kernel's read-only flag first, for any drive, then, for an NVMe drive the
// kernel calls writable, the Read Only bit of its Critical Warning. Any other
// warning bit, and a drive whose log cannot be read, count as writable.
//
//nolint:paralleltest // gomonkey patches are process-global
func TestGetDeviceReadOnlyReason(t *testing.T) {
	errHealthLog := errors.New("nvme smart-log failed") //nolint:err113 // test error
	tests := []struct {
		name            string
		deviceName      string
		readOnlyFlag    string
		criticalWarning uint8
		healthLogErr    error
		want            string
		wantAsked       bool
	}{
		{name: "kernel flag on an NVMe drive", deviceName: "nvme0n1", readOnlyFlag: "1", criticalWarning: 0x08, want: ReadOnlyKernel},
		{name: "kernel flag on another drive", deviceName: "sda", readOnlyFlag: "1", want: ReadOnlyKernel},
		{name: "media read-only", deviceName: "nvme0n1", readOnlyFlag: "0", criticalWarning: 0x08, want: ReadOnlyMedia, wantAsked: true},
		{name: "media read-only with spare below threshold", deviceName: "nvme0n1", readOnlyFlag: "0", criticalWarning: 0x09, want: ReadOnlyMedia, wantAsked: true},
		{name: "every other warning", deviceName: "nvme0n1", readOnlyFlag: "0", criticalWarning: 0x37, want: "", wantAsked: true},
		{name: "no warning", deviceName: "nvme0n1", readOnlyFlag: "0", want: "", wantAsked: true},
		{name: "unreadable kernel flag", deviceName: "nvme0n1", readOnlyFlag: "", criticalWarning: 0x08, want: ReadOnlyMedia, wantAsked: true},
		{name: "health log cannot be read", deviceName: "nvme0n1", readOnlyFlag: "0", healthLogErr: errHealthLog, want: "", wantAsked: true},
		{name: "not an NVMe drive", deviceName: "sda", readOnlyFlag: "0", criticalWarning: 0x08, want: ""},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			patches := gomonkey.NewPatches()
			defer patches.Reset()

			patches.ApplyFunc(readSysfsFile, func(path string) string {
				if path == "/sys/class/block/"+test.deviceName+"/ro" {
					return test.readOnlyFlag
				}

				return ""
			})
			asked := false
			patches.ApplyFunc(readNVMeCriticalWarning, func(_ context.Context, deviceName string) (uint8, error) {
				asked = true
				if deviceName != test.deviceName {
					t.Errorf("health log read for %q, want %q", deviceName, test.deviceName)
				}

				return test.criticalWarning, test.healthLogErr
			})

			got := GetDeviceReadOnlyReason(context.Background(), "/dev/"+test.deviceName)
			if got != test.want {
				t.Fatalf("GetDeviceReadOnlyReason(%q) = %q, want %q", test.deviceName, got, test.want)
			}
			if asked != test.wantAsked {
				t.Fatalf("health log read = %v, want %v", asked, test.wantAsked)
			}
		})
	}
}
