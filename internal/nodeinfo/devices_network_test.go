// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package nodeinfo //nolint:testpackage // it tests internal functions

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/agiledragon/gomonkey/v2"

	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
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
