// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package blkid //nolint:testpackage // tests unexported zeroingMethod

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"reflect"
	"strings"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
)

// TestZeroingMethod maps the Write Zeroes queue limits, as sysfs prints them,
// to the method MeshStorNodeDevice reports.
func TestZeroingMethod(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name                  string
		writeZeroesMaxBytes   string
		unmapMaxHardwareBytes string
		want                  string
	}{
		{name: "deallocating NVMe on 6.17+", writeZeroesMaxBytes: "2097152", unmapMaxHardwareBytes: "2097152", want: ZeroingMethodUnmap},
		{name: "Write Zeroes without deallocation", writeZeroesMaxBytes: "2097152", unmapMaxHardwareBytes: "0", want: ZeroingMethodWriteZeroes},
		{name: "kernel before 6.17 has no unmap limit", writeZeroesMaxBytes: "2097152", unmapMaxHardwareBytes: "", want: ZeroingMethodWriteZeroes},
		{name: "no Write Zeroes", writeZeroesMaxBytes: "0", unmapMaxHardwareBytes: "0", want: ZeroingMethodOverwrite},
		{name: "no Write Zeroes ignores a stray unmap limit", writeZeroesMaxBytes: "0", unmapMaxHardwareBytes: "2097152", want: ZeroingMethodOverwrite},
		{name: "unreadable limits", writeZeroesMaxBytes: "", unmapMaxHardwareBytes: "", want: ""},
		{name: "garbage", writeZeroesMaxBytes: "abc", unmapMaxHardwareBytes: "2097152", want: ""},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			got := zeroingMethod(test.writeZeroesMaxBytes, test.unmapMaxHardwareBytes)
			if got != test.want {
				t.Fatalf("zeroingMethod(%q, %q) = %q, want %q", test.writeZeroesMaxBytes, test.unmapMaxHardwareBytes, got, test.want)
			}
		})
	}
}

// TestDeallocatesOnWriteZeroes pins the kernel's rule for the Deallocate bit:
// it needs both halves of DLFEAT, a drive that reads deallocated blocks as
// zeros and one that takes the bit in a Write Zeroes command.
func TestDeallocatesOnWriteZeroes(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name               string
		deallocateFeatures uint8
		want               bool
	}{
		{name: "reads zeros and takes the bit (WD SN7100)", deallocateFeatures: 0x09, want: true},
		{name: "the guard-field bit does not matter", deallocateFeatures: 0x19, want: true},
		{name: "nothing reported (Optane M10)", deallocateFeatures: 0x00, want: false},
		{name: "reads zeros but does not take the bit", deallocateFeatures: 0x01, want: false},
		{name: "takes the bit but read values are not reported", deallocateFeatures: 0x08, want: false},
		{name: "takes the bit but reads 0xFF", deallocateFeatures: 0x0A, want: false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			got := deallocatesOnWriteZeroes(test.deallocateFeatures)
			if got != test.want {
				t.Fatalf("deallocatesOnWriteZeroes(%#x) = %v, want %v", test.deallocateFeatures, got, test.want)
			}
		})
	}
}

// Identify Namespace data as nvme-cli 2.16 prints it, shortened; the first is
// from a WD_BLACK SN7100, the second from an Intel Optane Memory M10.
const (
	testIdentifyDeallocating = `{"nsze":244190646,"ncap":244190646,"nuse":244190646,"nsfeat":146,"nlbaf":1,"flbas":1,"fpi":128,"dlfeat":9,"nawun":0,` +
		`"nguid":"e8238fa6bf530001001b448b40fe3f83","lbafs":[{"lbaf":0,"ms":0,"ds":9,"rp":2,"in_use":0},{"lbaf":1,"ms":0,"ds":12,"rp":1,"in_use":1}]}`
	testIdentifyPlain = `{"nsze":28131328,"ncap":28131328,"nuse":28131328,"nsfeat":0,"nlbaf":0,"flbas":0,"fpi":0,"dlfeat":0,"nawun":0,` +
		`"nguid":"00000000000000000000000000000000","lbafs":[{"lbaf":0,"ms":0,"ds":9,"rp":2,"in_use":1}],"vs":[]}`
)

// fakeIdentifyNamespace returns an exec.CommandContext double for `nvme id-ns
// /dev/nvme0n1 --output-format=json` that prints output and exits with
// exitCode; any other program or argument vector fails the test.
func fakeIdentifyNamespace(t *testing.T, output string, exitCode int) func(context.Context, string, ...string) *exec.Cmd {
	t.Helper()

	return func(_ context.Context, name string, args ...string) *exec.Cmd {
		wantArgs := []string{"id-ns", "/dev/nvme0n1", "--output-format=json"}
		if name != "nvme" || !reflect.DeepEqual(args, wantArgs) {
			t.Errorf("exec %s %v, want nvme %v", name, args, wantArgs)
		}

		return exec.Command("sh", "-c", fmt.Sprintf("printf '%%s' '%s'; exit %d", output, exitCode)) //nolint:gosec,noctx // test double; exec.CommandContext is the patched target
	}
}

// TestReadNVMeDeallocateFeatures reads DLFEAT out of what nvme-cli prints and
// reports a failed or garbled Identify as an error, never as "no features".
//
//nolint:paralleltest // gomonkey patches are process-global
func TestReadNVMeDeallocateFeatures(t *testing.T) {
	tests := []struct {
		name     string
		output   string
		exitCode int
		want     uint8
		wantErr  bool
	}{
		{name: "a drive that deallocates", output: testIdentifyDeallocating, want: 9},
		{name: "a drive that does not", output: testIdentifyPlain, want: 0},
		{name: "nvme-cli fails", output: "Usage: nvme id-ns <device> [OPTIONS]", exitCode: 1, wantErr: true},
		{name: "not JSON", output: "NVME Identify Namespace 1:", wantErr: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			patches := gomonkey.ApplyFunc(exec.CommandContext, fakeIdentifyNamespace(t, test.output, test.exitCode))
			defer patches.Reset()

			got, err := readNVMeDeallocateFeatures(context.Background(), "nvme0n1")
			if (err != nil) != test.wantErr {
				t.Fatalf("readNVMeDeallocateFeatures error = %v, want an error: %v", err, test.wantErr)
			}
			if got != test.want {
				t.Fatalf("readNVMeDeallocateFeatures = %d, want %d", got, test.want)
			}
		})
	}
}

// TestGetDeviceZeroingMethod_AsksTheDriveOnlyWhenTheKernelCannotTell pins when
// the drive is asked: only for an NVMe drive with Write Zeroes on a kernel
// that has no unmap limit. A kernel that reports the limit is believed, even
// when it reports 0, and a drive that cannot be asked counts as one that does
// not deallocate.
//
//nolint:paralleltest // gomonkey patches are process-global
func TestGetDeviceZeroingMethod_AsksTheDriveOnlyWhenTheKernelCannotTell(t *testing.T) {
	errIdentify := errors.New("nvme id-ns failed") //nolint:err113 // test error
	tests := []struct {
		name                  string
		deviceName            string
		writeZeroesMaxBytes   string
		unmapMaxHardwareBytes string
		deallocateFeatures    uint8
		identifyErr           error
		want                  string
		wantAsked             bool
	}{
		{name: "kernel reports unmap", deviceName: "nvme0n1", writeZeroesMaxBytes: "1048576", unmapMaxHardwareBytes: "1048576", want: ZeroingMethodUnmap},
		{name: "kernel reports no unmap", deviceName: "nvme0n1", writeZeroesMaxBytes: "1048576", unmapMaxHardwareBytes: "0", deallocateFeatures: 9, want: ZeroingMethodWriteZeroes},
		{
			name: "older kernel, drive deallocates", deviceName: "nvme0n1", writeZeroesMaxBytes: "1048576",
			deallocateFeatures: 9, want: ZeroingMethodUnmap, wantAsked: true,
		},
		{
			name: "older kernel, drive does not deallocate", deviceName: "nvme0n1", writeZeroesMaxBytes: "1048576",
			deallocateFeatures: 1, want: ZeroingMethodWriteZeroes, wantAsked: true,
		},
		{
			name: "older kernel, drive cannot be asked", deviceName: "nvme0n1", writeZeroesMaxBytes: "1048576",
			identifyErr: errIdentify, want: ZeroingMethodWriteZeroes, wantAsked: true,
		},
		{name: "older kernel, no Write Zeroes", deviceName: "nvme1n1", writeZeroesMaxBytes: "0", deallocateFeatures: 9, want: ZeroingMethodOverwrite},
		{name: "older kernel, not an NVMe drive", deviceName: "sda", writeZeroesMaxBytes: "1048576", deallocateFeatures: 9, want: ZeroingMethodWriteZeroes},
		{name: "unreadable limits", deviceName: "nvme0n1", deallocateFeatures: 9, want: ""},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			patches := gomonkey.NewPatches()
			defer patches.Reset()

			patches.ApplyFunc(readSysfsFile, func(path string) string {
				switch {
				case strings.HasSuffix(path, "/queue/write_zeroes_max_bytes"):
					return test.writeZeroesMaxBytes
				case strings.HasSuffix(path, "/queue/write_zeroes_unmap_max_hw_bytes"):
					return test.unmapMaxHardwareBytes
				default:
					return ""
				}
			})
			asked := false
			patches.ApplyFunc(readNVMeDeallocateFeatures, func(_ context.Context, _ string) (uint8, error) {
				asked = true

				return test.deallocateFeatures, test.identifyErr
			})

			got := GetDeviceZeroingMethod(context.Background(), test.deviceName)
			if got != test.want {
				t.Fatalf("GetDeviceZeroingMethod(%q) = %q, want %q", test.deviceName, got, test.want)
			}
			if asked != test.wantAsked {
				t.Fatalf("drive asked = %v, want %v", asked, test.wantAsked)
			}
		})
	}
}
