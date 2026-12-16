// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volumeid_test

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/internal/volumeid"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

func preloadedContext(devices []blkid.DeviceInfo) context.Context {
	ctx := devicecache.NewContext(context.Background())
	devicecache.Preload(ctx, devices)

	return ctx
}

func TestIsMeshstorPartition(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		device blkid.DeviceInfo
		want   bool
	}{
		{
			name: "meshstor_partition",
			device: blkid.DeviceInfo{
				DeviceType:    blkid.TypePartition,
				PartitionUUID: volumeid.PartitionPrefix + "01-abcd-44a4-9b2a-07d927c803a7",
			},
			want: true,
		},
		{
			name: "disk_not_partition",
			device: blkid.DeviceInfo{
				DeviceType:    blkid.TypeDisk,
				PartitionUUID: volumeid.PartitionPrefix + "01-abcd-44a4-9b2a-07d927c803a7",
			},
			want: false,
		},
		{
			name: "partition_wrong_prefix",
			device: blkid.DeviceInfo{
				DeviceType:    blkid.TypePartition,
				PartitionUUID: "12345678-abcd-44a4-9b2a-07d927c803a7",
			},
			want: false,
		},
		{
			name: "partition_empty_uuid",
			device: blkid.DeviceInfo{
				DeviceType:    blkid.TypePartition,
				PartitionUUID: "",
			},
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := volumeid.IsMeshstorPartition(tt.device)
			if got != tt.want {
				t.Fatalf("IsMeshstorPartition()=%v, want %v", got, tt.want)
			}
		})
	}
}

//nolint:funlen // it is just many test cases here
func TestFindPartitionsByVolumeID(t *testing.T) {
	t.Parallel()

	// Volume ID: pvc-00b37c01-6223-44a4-9b2a-07d927c803a7
	// Suffix (from offset 18): 44a4-9b2a-07d927c803a7
	// PartitionUUID: 777777YY-XXXX-44a4-9b2a-07d927c803a7
	theVolumeID := "pvc-00b37c01-6223-44a4-9b2a-07d927c803a7"
	matchingPartUUID := volumeid.PartitionPrefix + "01-ab73-44a4-9b2a-07d927c803a7"

	t.Run("found_single", func(t *testing.T) {
		t.Parallel()
		ctx := preloadedContext([]blkid.DeviceInfo{
			{Name: "nvme0n1", DeviceType: blkid.TypeDisk},
			{
				Name:          "nvme0n1p1",
				DeviceType:    blkid.TypePartition,
				PartitionUUID: matchingPartUUID,
			},
			{Name: "nvme1n1", DeviceType: blkid.TypeDisk},
		})

		partitions, err := volumeid.FindPartitionsByVolumeID(ctx, theVolumeID)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(partitions) != 1 {
			t.Fatalf("expected 1 partition, got %d", len(partitions))
		}
		if partitions[0].Name != "nvme0n1p1" {
			t.Fatalf("got partition %q, want nvme0n1p1", partitions[0].Name)
		}
	})

	t.Run("not_found", func(t *testing.T) {
		t.Parallel()
		ctx := preloadedContext([]blkid.DeviceInfo{
			{Name: "nvme0n1", DeviceType: blkid.TypeDisk},
			{
				Name:          "nvme0n1p1",
				DeviceType:    blkid.TypePartition,
				PartitionUUID: "12345678-0000-0000-0000-000000000000",
			},
		})

		partitions, err := volumeid.FindPartitionsByVolumeID(ctx, theVolumeID)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(partitions) != 0 {
			t.Fatalf("expected 0 partitions, got %d", len(partitions))
		}
	})

	t.Run("multiple_partitions_on_different_drives", func(t *testing.T) {
		t.Parallel()
		ctx := preloadedContext([]blkid.DeviceInfo{
			{
				Name:          "nvme0n1p1",
				DeviceType:    blkid.TypePartition,
				PartitionUUID: matchingPartUUID,
			},
			{
				Name:          "nvme1n1p1",
				DeviceType:    blkid.TypePartition,
				PartitionUUID: volumeid.PartitionPrefix + "02-ff99-44a4-9b2a-07d927c803a7",
			},
		})

		partitions, err := volumeid.FindPartitionsByVolumeID(ctx, theVolumeID)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(partitions) != 2 {
			t.Fatalf("expected 2 partitions, got %d", len(partitions))
		}
		if partitions[0].Name != "nvme0n1p1" {
			t.Fatalf("got partition[0] %q, want nvme0n1p1", partitions[0].Name)
		}
		if partitions[1].Name != "nvme1n1p1" {
			t.Fatalf("got partition[1] %q, want nvme1n1p1", partitions[1].Name)
		}
	})

	t.Run("empty_device_list", func(t *testing.T) {
		t.Parallel()
		ctx := preloadedContext([]blkid.DeviceInfo{})

		partitions, err := volumeid.FindPartitionsByVolumeID(ctx, theVolumeID)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(partitions) != 0 {
			t.Fatalf("expected 0 partitions, got %d", len(partitions))
		}
	})
}

func TestGetNvmeDevices(t *testing.T) {
	t.Parallel()

	t.Run("filters_nvme_disks", func(t *testing.T) {
		t.Parallel()
		ctx := preloadedContext([]blkid.DeviceInfo{
			{Name: "nvme0n1", DeviceType: blkid.TypeDisk, DeviceTransport: blkid.TransportNVME, ControllerTransports: []string{"pcie"}},
			{Name: "nvme0n1p1", DeviceType: blkid.TypePartition, DeviceTransport: blkid.TransportNVME},
			{Name: "nvme1n1", DeviceType: blkid.TypeDisk, DeviceTransport: blkid.TransportNVME, ControllerTransports: []string{"pcie"}},
			{Name: "sda", DeviceType: blkid.TypeDisk, DeviceTransport: ""},
		})

		devices, err := volumeid.GetNvmeDevices(ctx)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(devices) != 2 {
			t.Fatalf("got %d devices, want 2", len(devices))
		}
		if devices[0] != "nvme0n1" || devices[1] != "nvme1n1" {
			t.Fatalf("got %v, want [nvme0n1 nvme1n1]", devices)
		}
	})

	t.Run("excludes_nvmeof_subsystem", func(t *testing.T) {
		t.Parallel()
		ctx := preloadedContext([]blkid.DeviceInfo{
			{Name: "nvme0n1", DeviceType: blkid.TypeDisk, DeviceTransport: blkid.TransportNVME, ControllerTransports: []string{"pcie"}},
			{
				Name:                "nvme2n1",
				DeviceType:          blkid.TypeDisk,
				DeviceTransport:     blkid.TransportNVME,
				NVMEoFQualifiedName: blkid.NVMEoFSubsystemPrefix + ":vol-001",
				// pcie, so the NQN filter alone leaves nvme2n1 out
				ControllerTransports: []string{"pcie"},
			},
		})

		devices, err := volumeid.GetNvmeDevices(ctx)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(devices) != 1 || devices[0] != "nvme0n1" {
			t.Fatalf("got %v, want [nvme0n1]", devices)
		}
	})

	t.Run("empty_list", func(t *testing.T) {
		t.Parallel()
		ctx := preloadedContext([]blkid.DeviceInfo{})

		devices, err := volumeid.GetNvmeDevices(ctx)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(devices) != 0 {
			t.Fatalf("got %d devices, want 0", len(devices))
		}
	})
}

// Only a disk whose every controller is PCIe is a local drive; a namespace
// reached over a network is another node's or another system's disk,
// whatever its NQN.
func TestGetNvmeDevices_KeepsOnlyDisksWhoseControllersAreAllPCIe(t *testing.T) {
	t.Parallel()
	ctx := preloadedContext([]blkid.DeviceInfo{
		{Name: "nvme0n1", DeviceType: blkid.TypeDisk, DeviceTransport: blkid.TransportNVME, ControllerTransports: []string{"pcie"}},
		{Name: "nvme1n1", DeviceType: blkid.TypeDisk, DeviceTransport: blkid.TransportNVME, ControllerTransports: []string{"pcie", "pcie"}},
		{
			Name: "nvme2n1", DeviceType: blkid.TypeDisk, DeviceTransport: blkid.TransportNVME, ControllerTransports: []string{"tcp", "tcp"},
			NVMEoFQualifiedName: "nqn.2014-08.org.example:foreign",
		},
		{Name: "nvme3n1", DeviceType: blkid.TypeDisk, DeviceTransport: blkid.TransportNVME, ControllerTransports: []string{"loop"}},
		{Name: "nvme4n1", DeviceType: blkid.TypeDisk, DeviceTransport: blkid.TransportNVME, ControllerTransports: []string{"pcie", "tcp"}},
		{Name: "nvme5n1", DeviceType: blkid.TypeDisk, DeviceTransport: blkid.TransportNVME},
		{Name: "nvme6n1", DeviceType: blkid.TypeDisk, DeviceTransport: blkid.TransportNVME, ControllerTransports: []string{"pcie", ""}},
		{
			Name: "nvme7n1", DeviceType: blkid.TypeDisk, DeviceTransport: blkid.TransportNVMEoF, ControllerTransports: []string{"tcp"},
			NVMEoFQualifiedName: blkid.NVMEoFSubsystemPrefix + ":vol-001",
		},
	})

	devices, err := volumeid.GetNvmeDevices(ctx)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !slices.Equal(devices, []string{"nvme0n1", "nvme1n1"}) {
		t.Fatalf("got %v, want [nvme0n1 nvme1n1]", devices)
	}
}

//nolint:funlen // it is just many test cases here
func TestFindDeviceByField(t *testing.T) {
	t.Parallel()

	type findFunc func(ctx context.Context, key string) (string, error)

	tests := []struct {
		name     string
		devices  []blkid.DeviceInfo
		fn       findFunc
		queryKey string
		wantName string
		wantErr  error
	}{
		{
			name: "serial_found",
			devices: []blkid.DeviceInfo{
				{Name: "nvme0n1", Serial: "SERIAL-001"},
				{Name: "nvme1n1", Serial: "SERIAL-002"},
			},
			fn:       volumeid.FindDeviceBySerial,
			queryKey: "SERIAL-002",
			wantName: "nvme1n1",
		},
		{
			name: "serial_not_found",
			devices: []blkid.DeviceInfo{
				{Name: "nvme0n1", Serial: "SERIAL-001"},
			},
			fn:       volumeid.FindDeviceBySerial,
			queryKey: "NONEXISTENT",
			wantErr:  volumeid.ErrDeviceNotFound,
		},
		{
			name: "majmin_found",
			devices: []blkid.DeviceInfo{
				{Name: "nvme0n1", MajMin: "259:0"},
				{Name: "sda", MajMin: "8:0"},
			},
			fn:       volumeid.FindDeviceByMajMin,
			queryKey: "8:0",
			wantName: "sda",
		},
		{
			name: "majmin_not_found",
			devices: []blkid.DeviceInfo{
				{Name: "nvme0n1", MajMin: "259:0"},
			},
			fn:       volumeid.FindDeviceByMajMin,
			queryKey: "999:999",
			wantErr:  volumeid.ErrDeviceNotFound,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx := preloadedContext(tt.devices)

			name, err := tt.fn(ctx, tt.queryKey)
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("got err=%v, want %v", err, tt.wantErr)
				}

				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if name != tt.wantName {
				t.Fatalf("got %q, want %q", name, tt.wantName)
			}
		})
	}
}
