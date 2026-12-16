// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package nodeinfo //nolint:testpackage // it tests internal functions

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/agiledragon/gomonkey/v2"

	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/pkg/csilog"
	"github.com/meshstor/meshstor-csi/pkg/goparted"
)

// useFakeDevDirs points ResolveDeviceAlias at a temporary /dev holding a file
// per device name and a /dev/disk/by-id holding the given links (link name →
// device name), for the rest of the test.
func useFakeDevDirs(t *testing.T, deviceNames []string, byIDLinks map[string]string) {
	t.Helper()

	devDir := t.TempDir()
	byIDDir := filepath.Join(devDir, "disk", "by-id")
	err := os.MkdirAll(byIDDir, 0o750)
	if err != nil {
		t.Fatalf("failed to create by-id directory: %v", err)
	}
	for _, deviceName := range deviceNames {
		err = os.WriteFile(filepath.Join(devDir, deviceName), []byte("device"), 0o600)
		if err != nil {
			t.Fatalf("failed to create device file: %v", err)
		}
	}
	for linkName, deviceName := range byIDLinks {
		err = os.Symlink(filepath.Join("..", "..", deviceName), filepath.Join(byIDDir, linkName))
		if err != nil {
			t.Fatalf("failed to create by-id link: %v", err)
		}
	}
	originalPrefixes := devicePathPrefixes
	devicePathPrefixes = []string{devDir, byIDDir}
	t.Cleanup(func() { devicePathPrefixes = originalPrefixes })
}

// `=any` offers only local PCIe NVMe drives: a namespace the node imported
// over NVMe/TCP from another storage system has a GPT with free space, but
// it is that system's disk, and a node sharing it reads the table through
// its page cache. It must get neither the read-only check nor a GPT read.
//
//nolint:paralleltest // gomonkey patches are process-global and we mutate devicePathPrefixes
func TestGetSelectedBlockDevices_AnySkipsNetworkNamespaces(t *testing.T) {
	useFakeDevDirs(t, []string{"nvme0n1", "nvme1n1", "nvme2n1"}, nil)

	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	var gapReads, readOnlyChecks []string
	patches.ApplyFunc(goparted.GetBiggestGap, func(deviceName string) (int64, error) {
		gapReads = append(gapReads, deviceName)

		return 100 << 30, nil
	})
	patches.ApplyFunc(blkid.GetDeviceReadOnlyReason, func(deviceName string) string {
		readOnlyChecks = append(readOnlyChecks, deviceName)

		return ""
	})

	ctx := devicecache.NewContext(context.Background())
	devicecache.Preload(ctx, []blkid.DeviceInfo{
		{
			Name: "nvme0n1", DeviceType: blkid.TypeDisk, DeviceTransport: blkid.TransportNVME, ControllerTransports: []string{"pcie"},
			Model: "INTEL SSDPE2KX040T8", NVMEoFQualifiedName: "nqn.2014.08.org.nvmexpress:80868086phlj9123456789",
		},
		{
			Name: "nvme1n1", DeviceType: blkid.TypeDisk, DeviceTransport: blkid.TransportNVME, ControllerTransports: []string{"tcp", "tcp"},
			Model: "Linux", NVMEoFQualifiedName: "nqn.2014-08.org.example:foreign",
		},
		{
			Name: "nvme2n1", DeviceType: blkid.TypeDisk, DeviceTransport: blkid.TransportNVME, ControllerTransports: []string{"pcie", "pcie"},
			Model: "QEMU NVMe Ctrl", NVMEoFQualifiedName: "nqn.2019-08.org.qemu:dualport0",
		},
	})

	selected, err := getSelectedBlockDevices(ctx, []string{"any"}, 1<<30)
	if err != nil {
		t.Fatalf("getSelectedBlockDevices: %v", err)
	}
	selectedNames := make([]string, 0, len(selected["any"]))
	for _, device := range selected["any"] {
		selectedNames = append(selectedNames, device.Name)
	}

	if !slices.Equal(selectedNames, []string{"nvme0n1", "nvme2n1"}) {
		t.Errorf("`=any` selected %v, want the plain and the dual-port PCIe drive [nvme0n1 nvme2n1]", selectedNames)
	}
	if slices.Contains(gapReads, "nvme1n1") || slices.Contains(readOnlyChecks, "nvme1n1") {
		t.Errorf("the foreign NVMe/TCP namespace nvme1n1 reached the read-only check %v or the GPT read %v", readOnlyChecks, gapReads)
	}
}

// A list may name a disk by kernel name, by-id name, serial or maj:min. Every
// whole NVMe disk it names must be a local PCIe drive: another system's
// namespace and a remote partition MeshStor imported are refused, with an
// error naming the transports found, before the read-only check and the GPT
// read, so they get no sgdisk advice. A disk that is not NVMe is not checked,
// and a refused entry does not stop the rest of the list.
//
//nolint:paralleltest,funlen,gocognit // gomonkey patches are process-global and we mutate devicePathPrefixes; it is a table
func TestGetSelectedBlockDevices_NamedListRefusesNetworkNamespaces(t *testing.T) {
	devices := []blkid.DeviceInfo{
		{
			Name: "nvme0n1", DeviceType: blkid.TypeDisk, DeviceTransport: blkid.TransportNVME, ControllerTransports: []string{"pcie"},
			Serial: "LOCAL01", MajMin: "259:0",
		},
		{
			Name: "nvme1n1", DeviceType: blkid.TypeDisk, DeviceTransport: blkid.TransportNVME, ControllerTransports: []string{"tcp", "tcp"},
			Serial: "FOREIGN01", MajMin: "259:3", NVMEoFQualifiedName: "nqn.2014-08.org.example:foreign",
		},
		{
			Name: "nvme2n1", DeviceType: blkid.TypeDisk, DeviceTransport: blkid.TransportNVME, ControllerTransports: []string{"pcie", "pcie"},
			Serial: "DUAL01", MajMin: "259:6",
		},
		{
			Name: "nvme3n1", DeviceType: blkid.TypeDisk, DeviceTransport: blkid.TransportNVMEoF, ControllerTransports: []string{"tcp"},
			Serial: "IMPORT01", MajMin: "259:9", NVMEoFQualifiedName: blkid.NVMEoFSubsystemPrefix + ":vol-001",
		},
		{Name: "sda", DeviceType: blkid.TypeDisk, Serial: "SATA01", MajMin: "8:0"},
	}
	tests := []struct {
		name       string
		list       []string
		wantKey    string // the list entry the selected disk is filed under; "" when nothing is selected
		wantDevice string
		refused    string // the disk refused as not a local PCIe drive; "" when none is
	}{
		{name: "foreign namespace by kernel name", list: []string{"nvme1n1"}, refused: "nvme1n1"},
		{name: "foreign namespace by by-id name", list: []string{"nvme-FOREIGN01"}, refused: "nvme1n1"},
		{name: "foreign namespace by serial", list: []string{"FOREIGN01"}, refused: "nvme1n1"},
		{name: "foreign namespace by maj:min", list: []string{"259:3"}, refused: "nvme1n1"},
		{name: "MeshStor import by kernel name", list: []string{"nvme3n1"}, refused: "nvme3n1"},
		{name: "local drive by kernel name", list: []string{"nvme0n1"}, wantKey: "nvme0n1", wantDevice: "nvme0n1"},
		{name: "local drive by by-id name", list: []string{"nvme-LOCAL01"}, wantKey: "nvme-LOCAL01", wantDevice: "nvme0n1"},
		{name: "local drive by serial", list: []string{"LOCAL01"}, wantKey: "LOCAL01", wantDevice: "nvme0n1"},
		{name: "dual-port drive by kernel name", list: []string{"nvme2n1"}, wantKey: "nvme2n1", wantDevice: "nvme2n1"},
		{name: "dual-port drive by serial", list: []string{"DUAL01"}, wantKey: "DUAL01", wantDevice: "nvme2n1"},
		{name: "SATA disk by kernel name", list: []string{"sda"}, wantKey: "sda", wantDevice: "sda"},
		{name: "SATA disk by serial", list: []string{"SATA01"}, wantKey: "SATA01", wantDevice: "sda"},
		{name: "local drive beside a refused one", list: []string{"nvme1n1", "nvme0n1"}, wantKey: "nvme0n1", wantDevice: "nvme0n1", refused: "nvme1n1"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			useFakeDevDirs(t, []string{"nvme0n1", "nvme1n1", "nvme2n1", "nvme3n1", "sda"},
				map[string]string{"nvme-FOREIGN01": "nvme1n1", "nvme-LOCAL01": "nvme0n1"})

			patches := gomonkey.NewPatches()
			t.Cleanup(patches.Reset)
			var gapReads, readOnlyChecks, warnings []string
			var refusals [][]any
			patches.ApplyFunc(goparted.GetBiggestGap, func(deviceName string) (int64, error) {
				gapReads = append(gapReads, deviceName)
				if deviceName == "nvme3n1" {
					return 0, goparted.ErrDiskNotGPT
				}

				return 8 << 30, nil
			})
			patches.ApplyFunc(blkid.GetDeviceReadOnlyReason, func(deviceName string) string {
				readOnlyChecks = append(readOnlyChecks, deviceName)

				return ""
			})
			patches.ApplyFunc(csilog.LogWarningS, func(_ context.Context, message string, _ ...any) {
				warnings = append(warnings, message)
			})
			patches.ApplyFunc(csilog.LogErrorS, func(_ context.Context, _ error, message string, keysAndValues ...any) {
				if strings.Contains(message, "not a local PCIe NVMe drive") {
					refusals = append(refusals, keysAndValues)
				}
			})

			ctx := devicecache.NewContext(context.Background())
			devicecache.Preload(ctx, devices)

			selected, err := getSelectedBlockDevices(ctx, test.list, 512<<20)
			if err != nil {
				t.Fatalf("getSelectedBlockDevices: %v", err)
			}

			wantSelected := map[string][]string{}
			if test.wantKey != "" {
				wantSelected[test.wantKey] = []string{test.wantDevice}
			}
			gotSelected := map[string][]string{}
			for key, keyDevices := range selected {
				for _, device := range keyDevices {
					gotSelected[key] = append(gotSelected[key], device.Name)
				}
			}
			if !reflect.DeepEqual(gotSelected, wantSelected) {
				t.Errorf("selected %v, want %v", gotSelected, wantSelected)
			}
			if slices.ContainsFunc(warnings, func(warning string) bool { return strings.Contains(warning, "sgdisk -o") }) {
				t.Errorf("a refused disk got table advice: %v", warnings)
			}
			if test.refused == "" {
				if len(refusals) != 0 {
					t.Errorf("got %d not-local errors, want none: %v", len(refusals), refusals)
				}

				return
			}
			if slices.Contains(gapReads, test.refused) || slices.Contains(readOnlyChecks, test.refused) {
				t.Errorf("refused disk %s reached the read-only check %v or the GPT read %v", test.refused, readOnlyChecks, gapReads)
			}
			refusedIndex := slices.IndexFunc(devices, func(device blkid.DeviceInfo) bool { return device.Name == test.refused })
			wantTransports := devices[refusedIndex].ControllerTransports
			if len(refusals) != 1 {
				t.Fatalf("got %d not-local errors, want 1 for %s", len(refusals), test.refused)
			}
			if !slices.Contains(refusals[0], any(test.refused)) || !slices.ContainsFunc(refusals[0], func(value any) bool { return reflect.DeepEqual(value, wantTransports) }) {
				t.Errorf("not-local error for %s should name it and its transports %q, got: %v", test.refused, wantTransports, refusals[0])
			}
		})
	}
}
