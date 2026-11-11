// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package blkid //nolint:testpackage // patches unexported readSysfsFile

import (
	"context"
	"os/exec"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
)

// TestGetDeviceReadOnlyReason pins the kernel's read-only flag as the only
// signal, for any drive, and pins that the check sends the drive no command:
// it runs for every selected drive on every reconcile pass, and a drive that
// does not answer must not hold that pass up.
//
//nolint:paralleltest // gomonkey patches are process-global
func TestGetDeviceReadOnlyReason(t *testing.T) {
	tests := []struct {
		name         string
		deviceName   string
		readOnlyFlag string
		want         string
	}{
		{name: "kernel flag on an NVMe drive", deviceName: "nvme0n1", readOnlyFlag: "1", want: ReadOnlyKernel},
		{name: "kernel flag on another drive", deviceName: "sda", readOnlyFlag: "1", want: ReadOnlyKernel},
		{name: "writable NVMe drive", deviceName: "nvme0n1", readOnlyFlag: "0", want: ""},
		{name: "writable other drive", deviceName: "sda", readOnlyFlag: "0", want: ""},
		{name: "unreadable kernel flag", deviceName: "nvme0n1", readOnlyFlag: "", want: ""},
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
			patches.ApplyFunc(exec.CommandContext, func(_ context.Context, name string, _ ...string) *exec.Cmd {
				t.Errorf("the read-only check ran %s, want no command", name)

				return exec.Command("false") //nolint:noctx // exec.CommandContext is the patched target
			})

			got := GetDeviceReadOnlyReason("/dev/" + test.deviceName)
			if got != test.want {
				t.Fatalf("GetDeviceReadOnlyReason(%q) = %q, want %q", test.deviceName, got, test.want)
			}
		})
	}
}
