// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

const (
	applyLocalNode  = "node-a"
	applyOtherNode  = "node-b"
	applyVolumeName = "pvc-00b37c01-6223-44a4-9b2a-07d927c803a7"
	applyRecordUUID = "77777701-1111-44a4-9b2a-07d927c803a7"
	applyThirdUUID  = "77777703-3333-44a4-9b2a-07d927c803a7"
	applyLabel      = "meshstor-01-1111-pvc-00b37c01-6223"
)

var (
	errFakeTeardown      = errors.New("teardown failed")
	errFakeRecordRemoval = errors.New("record removal failed")
)

// removalCall is one RemoveVolumeQuarantinedPartition call a test saw.
type removalCall struct {
	volumeName    string
	nodeID        string
	partitionUUID string
}

// patchRecordRemoval records every RemoveVolumeQuarantinedPartition call;
// the n-th call returns removalErrors[n], and nil past the list.
func patchRecordRemoval(patches *gomonkey.Patches, removalErrors ...error) *[]removalCall {
	calls := &[]removalCall{}
	patches.ApplyMethod(reflect.TypeFor[*k8s.Client](), "RemoveVolumeQuarantinedPartition",
		func(_ *k8s.Client, _ context.Context, name string, nodeID string, partitionUUID string) error {
			*calls = append(*calls, removalCall{volumeName: name, nodeID: nodeID, partitionUUID: partitionUUID})
			if len(*calls) > len(removalErrors) {
				return nil
			}

			return removalErrors[len(*calls)-1]
		})

	return calls
}

func patchListVolumes(patches *gomonkey.Patches, volumes []meshstorv1.MeshStorVolume) {
	patches.ApplyMethod(reflect.TypeFor[*k8s.Client](), "ListVolumes", func(*k8s.Client, context.Context) ([]meshstorv1.MeshStorVolume, error) {
		return volumes, nil
	})
}

// patchRunInputs stands in for the kube client, the msnd list, the msvol
// list that run reads.
func patchRunInputs(
	t *testing.T,
	patches *gomonkey.Patches,
	nodeDevices map[string]meshstorv1.MeshStorNodeDevice,
	volumes []meshstorv1.MeshStorVolume,
) {
	t.Helper()
	t.Setenv("NODE_NAME", applyLocalNode)
	patches.ApplyFunc(newKubeClient, func() (*k8s.Client, error) { return &k8s.Client{}, nil })
	patches.ApplyMethod(reflect.TypeFor[*k8s.Client](), "ListNodeDevices", func(*k8s.Client, context.Context) (map[string]meshstorv1.MeshStorNodeDevice, error) {
		return nodeDevices, nil
	})
	patchListVolumes(patches, volumes)
	patches.ApplyFunc(teardownAndRetire, func(_ context.Context, partition blkid.DeviceInfo) error {
		t.Errorf("teardownAndRetire(%s) must not run", partition.PartitionUUID)

		return nil
	})
}

// quarantineVolume is an msvol with one entry on another node (status.partitions
// never empties while records exist) and the given records.
func quarantineVolume(records ...meshstorv1.MeshStorVolumePartition) meshstorv1.MeshStorVolume {
	return meshstorv1.MeshStorVolume{
		ObjectMeta: metav1.ObjectMeta{Name: applyVolumeName},
		Status: meshstorv1.MeshStorVolumeStatus{
			Partitions: []meshstorv1.MeshStorVolumePartition{
				{NodeID: applyOtherNode, PartitionUUID: "77777709-9999-44a4-9b2a-07d927c803a7"},
			},
			QuarantinedPartitions: records,
		},
	}
}

func splitBrainRecord(nodeID string, partitionUUID string) meshstorv1.MeshStorVolumePartition {
	return meshstorv1.MeshStorVolumePartition{NodeID: nodeID, PartitionUUID: partitionUUID, State: k8s.StateSplitBrain}
}

func localPartition() blkid.DeviceInfo {
	return blkid.DeviceInfo{
		Name:            "nvme0n1p1",
		ParentName:      "nvme0n1",
		DeviceType:      blkid.TypePartition,
		DeviceTransport: blkid.TransportNVME,
		PartitionUUID:   applyRecordUUID,
		PartitionLabel:  applyLabel,
	}
}

// wantRecordRemoved checks that the only removal took applyRecordUUID's
// record of this node out of applyVolumeName.
func wantRecordRemoved(t *testing.T, calls []removalCall) {
	t.Helper()
	want := []removalCall{{volumeName: applyVolumeName, nodeID: applyLocalNode, partitionUUID: applyRecordUUID}}
	if !reflect.DeepEqual(calls, want) {
		t.Fatalf("record removals=%+v, want %+v", calls, want)
	}
}

func TestPlanAction(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		retire bool
		bucket bucket
		apply  bool
		want   string
	}{
		{name: "stale_without_force", retire: false, bucket: bucketStale, apply: false, want: "skipped (use --force)"},
		{name: "split_brain_dry_run_without_force", retire: false, bucket: bucketSplitBrain, apply: false, want: "skipped (use --force)"},
		{name: "split_brain_apply_without_force", retire: false, bucket: bucketSplitBrain, apply: true, want: "skipped (use --force)"},
		{name: "split_brain_dry_run_with_force", retire: true, bucket: bucketSplitBrain, apply: false, want: "will-remove"},
		{name: "split_brain_apply_with_force", retire: true, bucket: bucketSplitBrain, apply: true, want: "remove (pending)"},
		{name: "claimed", retire: false, bucket: bucketClaimed, apply: false, want: "leave"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := planAction(tt.retire, tt.bucket, tt.apply)
			if got != tt.want {
				t.Fatalf("planAction(%v, %v, %v)=%q, want %q", tt.retire, tt.bucket, tt.apply, got, tt.want)
			}
		})
	}
}

// TestApplyRetire_SplitBrainErasesThenRemovesRecord: the erase runs first,
// then the record goes; the reverse would leave a partition no scan drops.
//
//nolint:paralleltest // gomonkey patches package globals
func TestApplyRetire_SplitBrainErasesThenRemovesRecord(t *testing.T) {
	patches := gomonkey.NewPatches()
	defer patches.Reset()

	volumes := []meshstorv1.MeshStorVolume{quarantineVolume(splitBrainRecord(applyLocalNode, applyRecordUUID))}
	partition := localPartition()
	patchListVolumes(patches, volumes)

	var order []string
	patches.ApplyFunc(teardownAndRetire, func(_ context.Context, retired blkid.DeviceInfo) error {
		order = append(order, "teardown:"+retired.PartitionUUID)

		return nil
	})
	var removals []removalCall
	patches.ApplyMethod(reflect.TypeFor[*k8s.Client](), "RemoveVolumeQuarantinedPartition",
		func(_ *k8s.Client, _ context.Context, name string, nodeID string, partitionUUID string) error {
			order = append(order, "remove-record:"+name)
			removals = append(removals, removalCall{volumeName: name, nodeID: nodeID, partitionUUID: partitionUUID})

			return nil
		})

	queue := []plannedRetire{{drive: "nvme0n1", partition: partition}}
	got := applyRetire(context.Background(), &k8s.Client{}, applyLocalNode, runOptions{apply: true, force: true}, queue)
	if got != exitOK {
		t.Fatalf("applyRetire exit=%d, want %d", got, exitOK)
	}
	wantOrder := []string{"teardown:" + applyRecordUUID, "remove-record:" + applyVolumeName}
	if !reflect.DeepEqual(order, wantOrder) {
		t.Fatalf("order=%v, want %v", order, wantOrder)
	}
	wantRecordRemoved(t, removals)
}

//nolint:paralleltest // gomonkey patches package globals
func TestApplyRetire_SplitBrainTeardownFailsKeepsRecord(t *testing.T) {
	patches := gomonkey.NewPatches()
	defer patches.Reset()

	volumes := []meshstorv1.MeshStorVolume{quarantineVolume(splitBrainRecord(applyLocalNode, applyRecordUUID))}
	partition := localPartition()
	patchListVolumes(patches, volumes)
	patches.ApplyFunc(teardownAndRetire, func(context.Context, blkid.DeviceInfo) error { return errFakeTeardown })
	removals := patchRecordRemoval(patches)

	queue := []plannedRetire{{drive: "nvme0n1", partition: partition}}
	got := applyRetire(context.Background(), &k8s.Client{}, applyLocalNode, runOptions{apply: true, force: true}, queue)
	if got != exitPartialFail {
		t.Fatalf("applyRetire exit=%d, want %d", got, exitPartialFail)
	}
	if len(*removals) != 0 {
		t.Fatalf("record removals=%+v, want none: the partition is still on disk", *removals)
	}
}

// TestApplyRetire_SplitBrainWithoutForceIsSkipped: a partition queued as
// unknown that a fresh msvol list shows quarantined is left without --force.
//
//nolint:paralleltest // gomonkey patches package globals
func TestApplyRetire_SplitBrainWithoutForceIsSkipped(t *testing.T) {
	patches := gomonkey.NewPatches()
	defer patches.Reset()

	volumes := []meshstorv1.MeshStorVolume{quarantineVolume(splitBrainRecord(applyLocalNode, applyRecordUUID))}
	partition := localPartition()
	patchListVolumes(patches, volumes)
	teardownCalled := false
	patches.ApplyFunc(teardownAndRetire, func(context.Context, blkid.DeviceInfo) error {
		teardownCalled = true

		return nil
	})
	removals := patchRecordRemoval(patches)

	queue := []plannedRetire{{drive: "nvme0n1", partition: partition}}
	got := applyRetire(context.Background(), &k8s.Client{}, applyLocalNode, runOptions{apply: true}, queue)
	if got != exitOK {
		t.Fatalf("applyRetire exit=%d, want %d", got, exitOK)
	}
	if teardownCalled || len(*removals) != 0 {
		t.Fatalf("teardown=%v removals=%+v, want neither without --force", teardownCalled, *removals)
	}
}

// TestApplyRetire_RemovalFailsExitsPartialFail: the erase succeeded but the
// record removal failed; the run exits 1 and the record stays for the PVC.
//
//nolint:paralleltest // gomonkey patches package globals
func TestApplyRetire_RemovalFailsExitsPartialFail(t *testing.T) {
	patches := gomonkey.NewPatches()
	defer patches.Reset()

	volumes := []meshstorv1.MeshStorVolume{quarantineVolume(splitBrainRecord(applyLocalNode, applyRecordUUID))}
	partition := localPartition()
	patchListVolumes(patches, volumes)
	teardowns := 0
	patches.ApplyFunc(teardownAndRetire, func(context.Context, blkid.DeviceInfo) error {
		teardowns++

		return nil
	})
	removals := patchRecordRemoval(patches, errFakeRecordRemoval)
	opts := runOptions{apply: true, force: true}

	queue := []plannedRetire{{drive: "nvme0n1", partition: partition}}
	got := applyRetire(context.Background(), &k8s.Client{}, applyLocalNode, opts, queue)
	if got != exitPartialFail {
		t.Fatalf("applyRetire exit=%d, want %d", got, exitPartialFail)
	}
	if teardowns != 1 {
		t.Fatalf("teardowns=%d, want 1: the erase runs before the failed removal", teardowns)
	}
	wantRecordRemoved(t, *removals)
}

// TestRun_ListsRecordWithoutPartition: a record of this node whose partition
// is on none of the scanned drives is listed in a dry run and in --apply;
// no mode removes it, all exit 0. A record of another node is not listed,
// nor one whose partition the scan found.
//
//nolint:paralleltest // gomonkey patches package globals; swaps os.Stdout
func TestRun_ListsRecordWithoutPartition(t *testing.T) {
	nodeDevices := map[string]meshstorv1.MeshStorNodeDevice{
		applyLocalNode + "-nvme0n1": {Spec: meshstorv1.MeshStorNodeDeviceSpec{Node: applyLocalNode, Device: "nvme0n1"}},
	}
	tests := []struct {
		opts       runOptions
		partitions []blkid.DeviceInfo
		wantListed int
	}{
		{opts: runOptions{force: true}, wantListed: 1},
		{opts: runOptions{apply: true, force: true}, wantListed: 1},
		{opts: runOptions{apply: true}, wantListed: 1},
		{opts: runOptions{force: true}, partitions: []blkid.DeviceInfo{localPartition()}, wantListed: 0},
	}
	for _, tt := range tests {
		t.Run(fmt.Sprintf("apply=%v_force=%v_partitions=%d", tt.opts.apply, tt.opts.force, len(tt.partitions)), func(t *testing.T) {
			patches := gomonkey.NewPatches()
			defer patches.Reset()

			volumes := []meshstorv1.MeshStorVolume{quarantineVolume(
				splitBrainRecord(applyLocalNode, applyRecordUUID),
				splitBrainRecord(applyOtherNode, applyThirdUUID))}
			patchRunInputs(t, patches, nodeDevices, volumes)
			patches.ApplyFunc(listMeshstorPartitions, func(context.Context, string) []blkid.DeviceInfo { return tt.partitions })
			removals := patchRecordRemoval(patches)

			stdoutFile, err := os.CreateTemp(t.TempDir(), "stdout")
			if err != nil {
				t.Fatalf("create stdout file: %v", err)
			}
			defer func() { _ = stdoutFile.Close() }()
			originalStdout := os.Stdout
			os.Stdout = stdoutFile
			got := run(tt.opts)
			os.Stdout = originalStdout

			if got != exitOK {
				t.Fatalf("run exit=%d, want %d", got, exitOK)
			}
			if len(*removals) != 0 {
				t.Fatalf("record removals=%+v, want none", *removals)
			}
			_, err = stdoutFile.Seek(0, io.SeekStart)
			if err != nil {
				t.Fatalf("rewind stdout file: %v", err)
			}
			output, err := io.ReadAll(stdoutFile)
			if err != nil {
				t.Fatalf("read stdout file: %v", err)
			}
			const listing = "record without partition (removed with the PVC)"
			if strings.Count(string(output), listing) != tt.wantListed || strings.Count(string(output), "record uuid="+applyRecordUUID) != tt.wantListed {
				t.Fatalf("output must list %s as %q %d time(s):\n%s", applyRecordUUID, listing, tt.wantListed, output)
			}
		})
	}
}
