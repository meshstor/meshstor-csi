package csi //nolint:testpackage // it tests internal functions

import (
	"errors"
	"testing"

	"bou.ke/monkey"

	"github.com/meshstor/meshstor-csi/pkg/blkidprobe"
)

func TestFindPartitionByVolumeID_PropagatesProbeError(t *testing.T) { //nolint:paralleltest // uses monkey patching (global state)
	t.Cleanup(monkey.UnpatchAll)

	wantErr := errors.New("boom") //nolint:err113 // it is just a test
	monkey.Patch(blkidprobe.ProcessAllDevices, func() ([]blkidprobe.DeviceInfo, error) {
		return nil, wantErr
	})

	_, err := findPartitionByVolumeID("pvc-0e315a98-ac7e-4640-9faf-4283f0bc70cb")
	if !errors.Is(err, wantErr) {
		t.Fatalf("expected error %v, got %v", wantErr, err)
	}
}

func TestFindPartitionByVolumeID_NoMatchReturnsEmptyString(t *testing.T) { //nolint:paralleltest // uses monkey patching (global state)
	t.Cleanup(monkey.UnpatchAll)

	monkey.Patch(blkidprobe.ProcessAllDevices, func() ([]blkidprobe.DeviceInfo, error) {
		return []blkidprobe.DeviceInfo{
			{DevType: blkidprobe.TypePartition, PartUUID: "77777770-abcd-1111-2222-333333333333"},
			{DevType: blkidprobe.TypeDisk, PartUUID: "77777770-abcd-4640-9faf-4283f0bc70cb"},      // ignored: not a partition
			{DevType: blkidprobe.TypePartition, PartUUID: "88888880-abcd-4640-9faf-4283f0bc70cb"}, // ignored: wrong prefix
			{DevType: blkidprobe.TypePartition, PartUUID: ""},                                     // ignored: empty
		}, nil
	})

	got, err := findPartitionByVolumeID("pvc-0e315a98-ac7e-4640-9faf-4283f0bc70cb")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != "" {
		t.Fatalf("expected empty string, got %q", got)
	}
}

func TestFindPartitionByVolumeID_FindsSingleMatch(t *testing.T) { //nolint:paralleltest // uses monkey patching (global state)
	t.Cleanup(monkey.UnpatchAll)

	want := "77777770-abcd-4640-9faf-4283f0bc70cb"
	monkey.Patch(blkidprobe.ProcessAllDevices, func() ([]blkidprobe.DeviceInfo, error) {
		return []blkidprobe.DeviceInfo{
			{DevType: blkidprobe.TypePartition, PartUUID: "77777770-0000-dead-beef-ffffffffffff"}, // wrong suffix
			{DevType: blkidprobe.TypePartition, PartUUID: want},                                   // match
			{DevType: blkidprobe.TypePartition, PartUUID: "77777770-1111-aaaa-bbbb-cccccccccccc"}, // wrong suffix
		}, nil
	})

	got, err := findPartitionByVolumeID("pvc-0e315a98-ac7e-4640-9faf-4283f0bc70cb")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestFindPartitionByVolumeID_MultipleMatchesReturnsError(t *testing.T) { //nolint:paralleltest // uses monkey patching (global state)
	t.Cleanup(monkey.UnpatchAll)

	volumeID := "pvc-0e315a98-ac7e-4640-9faf-4283f0bc70cb"
	monkey.Patch(blkidprobe.ProcessAllDevices, func() ([]blkidprobe.DeviceInfo, error) {
		return []blkidprobe.DeviceInfo{
			{DevType: blkidprobe.TypePartition, PartUUID: "77777770-114d-4640-9faf-4283f0bc70cb"},
			{DevType: blkidprobe.TypePartition, PartUUID: "77777770-c3d8-4640-9faf-4283f0bc70cb"},
		}, nil
	})

	_, err := findPartitionByVolumeID(volumeID)
	if !errors.Is(err, ErrMultiplePartitionsFound) {
		t.Fatalf("expected ErrMultiplePartitionsFound, got %v", err)
	}
}
