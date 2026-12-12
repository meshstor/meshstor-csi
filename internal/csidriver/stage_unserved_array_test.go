// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package csidriver //nolint:testpackage // it tests internal functions

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/container-storage-interface/spec/lib/go/csi"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/mdraid"
	"github.com/meshstor/meshstor-csi/internal/nodeinfo"
	"github.com/meshstor/meshstor-csi/internal/volume"
	"github.com/meshstor/meshstor-csi/internal/volumeid"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/pkg/goparted"
)

const (
	unservedNodeA     = "node-a"
	unservedNodeB     = "node-b"
	unservedUUIDNodeA = "77777701-aaaa-44a4-9b2a-07d927c803a7"
	unservedUUIDNodeB = "77777701-bbbb-44a4-9b2a-07d927c803a7"
	// unservedPodMountPath is a pod's bind mount of the array.
	unservedPodMountPath = "/var/lib/kubelet/pods/pod-a/volumes/kubernetes.io~csi/pvc/mount"
)

// errMountTableUnreadable stands in for a failed read of the mount table.
var errMountTableUnreadable = errors.New("mount table unreadable")

// patchStageRemoteOnlyRetry stubs an rc=2 stage retry on a node with no copy of
// its own, whose array of the node-a and node-b copies still runs; arrayState is
// "clean" or "broken" (md marked broken).
//
//nolint:funlen // one linear fixture: every stub of the stage pipeline, in call order
func patchStageRemoteOnlyRetry(t *testing.T, formattedAt *metav1.Time, mountPaths []string, mountErr error, arrayState string) *[]string {
	t.Helper()
	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Name = stageVolumeID
	volumeCR.Spec.ReplicaCount = 2
	volumeCR.Spec.StripeWidth = 1
	volumeCR.Spec.FormattedAt = formattedAt
	volumeCR.Status.NodeName = stageNodeID
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: unservedNodeA, NVMEoFNamespaceID: 1, State: k8s.StateSynced, PartitionUUID: unservedUUIDNodeA, Slot: stageColumn(0), Column: stageColumn(1)},
		{NodeID: unservedNodeB, NVMEoFNamespaceID: 2, State: k8s.StateSynced, PartitionUUID: unservedUUIDNodeB, Slot: stageColumn(1), Column: stageColumn(1)},
	}
	mdDeviceUUID := volumeid.GetMDDeviceUUID(stageVolumeID)
	remoteCopies := []blkid.DeviceInfo{
		{Name: "nvme3n1", DeviceType: blkid.TypeDisk, DeviceTransport: blkid.TransportNVMEoF, PartitionUUID: unservedUUIDNodeA, MDUUID: mdDeviceUUID, NVMEoFNamespaceID: 1},
		{Name: "nvme4n1", DeviceType: blkid.TypeDisk, DeviceTransport: blkid.TransportNVMEoF, PartitionUUID: unservedUUIDNodeB, MDUUID: mdDeviceUUID, NVMEoFNamespaceID: 2},
	}
	array := blkid.DeviceInfo{
		Name:        stageMDDevice,
		DeviceType:  blkid.TypeMD1,
		MDUUID:      mdDeviceUUID,
		MDState:     mdraid.MDArrayStateClean,
		MDMembers:   map[string]string{"nvme3n1": mdraid.MemberStateInSync, "nvme4n1": mdraid.MemberStateInSync},
		MDRaidDisks: 2, MDCopies: 2, MDMemberSlots: map[string]int{"nvme3n1": 0, "nvme4n1": 1},
	}
	if arrayState == "broken" {
		array.MDState = mdraid.MDArrayStateBroken
	}
	arrayRuns := true
	order := &[]string{}

	patches := gomonkey.ApplyMethodFunc(&k8s.Client{}, "GetVolume",
		func(_ context.Context, _ string) (*meshstorv1.MeshStorVolume, error) { return volumeCR, nil })
	patches.ApplyFunc(volume.FindMDDeviceByVolumeID,
		func(_ context.Context, _ string) (*blkid.DeviceInfo, error) {
			if !arrayRuns || arrayState == "broken" {
				return nil, errNotAssembled
			}

			return &array, nil
		})
	patches.ApplyFunc(devicecache.GetDevices,
		func(_ context.Context) ([]blkid.DeviceInfo, error) {
			if !arrayRuns {
				return nil, nil
			}

			return []blkid.DeviceInfo{array}, nil
		})
	patches.ApplyMethodFunc(&k8s.Client{}, "DemoteNotInSyncPartitions",
		func(_ context.Context, _ string, _ string, mdDeviceName string) error {
			if mdDeviceName != stageMDDevice {
				t.Errorf("demoted the partitions of %q, want the volume's array (%q)", mdDeviceName, stageMDDevice)
			}
			*order = append(*order, "demote")

			return nil
		})
	patches.ApplyFunc(volume.UnmountMDDevice, func(_ context.Context, _ string) error { return nil })
	patches.ApplyFunc(volume.MountPathsForDevice,
		func(mdDeviceName string) ([]string, error) {
			if mdDeviceName != stageMDDevice {
				t.Errorf("read the mounts of %q, want the volume's array (%q)", mdDeviceName, stageMDDevice)
			}

			return mountPaths, mountErr
		})
	patches.ApplyFunc(mdraid.Stop, func(_ context.Context, deviceName string) error {
		if deviceName != stageMDDevice {
			t.Errorf("stopped %q, want the volume's array (%q)", deviceName, stageMDDevice)
		}
		*order = append(*order, "stop")
		arrayRuns = false

		return nil
	})
	patches.ApplyFunc(nodeinfo.ListNodes,
		func(_ context.Context, _ *k8s.Client, _ string) (map[string]nodeinfo.NodeInfo, error) {
			return map[string]nodeinfo.NodeInfo{
				stageNodeID:   {NodeID: stageNodeID, Ready: true},
				unservedNodeA: {NodeID: unservedNodeA, Ready: true},
				unservedNodeB: {NodeID: unservedNodeB, Ready: true},
			}, nil
		})
	patches.ApplyFunc(volumeid.FindPartitionsByVolumeID,
		func(_ context.Context, _ string) ([]blkid.DeviceInfo, error) { return nil, nil })
	patches.ApplyFunc(volume.IsLocalPartitionsMDEventsCounterEmpty,
		func(_ context.Context, _ *meshstorv1.MeshStorVolume, _ []blkid.DeviceInfo) (bool, error) {
			return false, nil
		})
	patches.ApplyFunc(volume.WaitForPartitionsConnected,
		func(_ context.Context, _ volume.K8sVolumeGetter, _ string, _ string, _ map[string]nodeinfo.NodeInfo, _ types.NamespacedName, _ []blkid.DeviceInfo, _ time.Duration,
		) ([]blkid.DeviceInfo, []blkid.DeviceInfo, *meshstorv1.MeshStorVolume) {
			*order = append(*order, "wait")
			if arrayRuns {
				return nil, nil, volumeCR
			}

			return nil, remoteCopies, volumeCR
		})
	patches.ApplyFunc(volume.AssembleMDDevice,
		func(_ context.Context, _ *k8s.Client, _ string, _ string, _ string, _ string, _ []blkid.DeviceInfo, nonEmptyPartitions []blkid.DeviceInfo) (string, error) {
			names := make([]string, 0, len(nonEmptyPartitions))
			for _, partition := range nonEmptyPartitions {
				names = append(names, partition.Name)
			}
			if !slices.Equal(names, []string{"nvme3n1", "nvme4n1"}) {
				t.Errorf("assembled from %v, want both remote copies [nvme3n1 nvme4n1]", names)
			}
			*order = append(*order, "assemble")
			arrayRuns = true

			return stageMDDevice, nil
		})
	patches.ApplyFunc(volume.CreateLocalPartitions,
		func(_ context.Context, _ *meshstorv1.MeshStorVolume, _ nodeinfo.NodeInfo, localPartitions []blkid.DeviceInfo) ([]blkid.DeviceInfo, error) {
			return localPartitions, nil // no room on this node
		})
	patches.ApplyMethodFunc(&k8s.Client{}, "IsPodManagedByVolumeID",
		func(_ context.Context, _ string, _ string) (bool, error) { return true, nil })
	patches.ApplyMethodFunc(&k8s.Client{}, "RequestVolumePartitions",
		func(_ context.Context, _ *meshstorv1.MeshStorVolume, _ string, _ []string, _ []blkid.DeviceInfo, _ int, _ int) (int, error) {
			return 0, nil
		})
	patches.ApplyFunc(volume.AddPartitionsToMDDevice,
		func(_ context.Context, _ string, _ string, _ string, _ int, _ []blkid.DeviceInfo, _ []blkid.DeviceInfo) error {
			*order = append(*order, "add")

			return nil
		})
	patches.ApplyFunc(goparted.FormatXFS,
		func(_ context.Context, _ string, _ string, _ int) (bool, error) {
			*order = append(*order, "format")

			return false, nil // the earlier attempt's mkfs completed
		})
	patches.ApplyMethodFunc(&k8s.Client{}, "BumpObservedGenerations",
		func(_ context.Context, _ string, _ string, _ string, _ bool) error {
			*order = append(*order, "record")

			return nil
		})
	patches.ApplyMethodFunc(&k8s.Client{}, "UpdateVolumeFormattedAt",
		func(_ context.Context, _ *meshstorv1.MeshStorVolume) error {
			*order = append(*order, "arm")

			return nil
		})
	patches.ApplyFunc(volume.MountMDDevice,
		func(_ context.Context, _ string, _ string, _ string, _ bool, _ []string, _ bool) error {
			*order = append(*order, "mount")

			return nil
		})
	t.Cleanup(patches.Reset)

	return order
}

func remoteOnlyRetryRequest(t *testing.T) *csi.NodeStageVolumeRequest {
	t.Helper()
	request := stageRequest(t)
	request.VolumeContext[k8s.ReplicaCountContextKey] = "2"

	return request
}

// A stage that fails after building the array leaves it running and
// unmounted; on a node with no copy of its own, the retry finds the remote
// copies only through the connection wait, which skips a copy an array holds.
// The retry stops the array before the wait, so the copies are found and the
// array is assembled again from them, as on the first stage.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestStageFromRemoteCopiesStopsAnArrayNobodyServesFrom(t *testing.T) {
	formattedAt := metav1.Now()
	cases := []struct {
		name        string
		formattedAt *metav1.Time
		want        []string
	}{
		{name: "formatted volume", formattedAt: &formattedAt, want: []string{"stop", "wait", "assemble", "add", "record", "mount"}},
		{name: "never formatted, filesystem written", formattedAt: nil, want: []string{"stop", "wait", "assemble", "add", "format", "record", "arm", "mount"}},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			order := patchStageRemoteOnlyRetry(t, testCase.formattedAt, nil, nil, "clean")

			server := &nodeServer{k8sClient: &k8s.Client{}, nodeID: stageNodeID}
			_, err := server.NodeStageVolume(context.Background(), remoteOnlyRetryRequest(t))
			if err != nil {
				t.Fatalf("stage failed: %v (order %v)", err, *order)
			}
			if !slices.Equal(*order, testCase.want) {
				t.Fatalf("order = %v, want %v", *order, testCase.want)
			}
		})
	}
}

// An array mounted anywhere may serve a pod, and one whose mount state cannot
// be read may too: the stage never stops either.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestStageNeverStopsAnArrayThatMayServeAPod(t *testing.T) {
	cases := []struct {
		name       string
		mountPaths []string
		mountErr   error
	}{
		{name: "mounted outside the staging path", mountPaths: []string{unservedPodMountPath}},
		{name: "mount table unreadable", mountErr: errMountTableUnreadable},
	}
	formattedAt := metav1.Now()
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			order := patchStageRemoteOnlyRetry(t, &formattedAt, testCase.mountPaths, testCase.mountErr, "clean")

			server := &nodeServer{k8sClient: &k8s.Client{}, nodeID: stageNodeID}
			_, err := server.NodeStageVolume(context.Background(), remoteOnlyRetryRequest(t))
			if err == nil {
				t.Fatalf("stage succeeded, want a refusal while the array holds the remote copies (order %v)", *order)
			}
			if slices.Contains(*order, "stop") {
				t.Fatalf("the stage stopped an array that may serve a pod (order %v)", *order)
			}
		})
	}
}

// A staged array is mounted at the staging path and bind-mounted into each pod
// it serves, and the mount table need not list the staging mount first: the
// stage answers at once when any of the array's mounts is the staging path.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestStageReturnsAtOnceWhenTheArrayIsMountedAtTheStagingPath(t *testing.T) {
	request := remoteOnlyRetryRequest(t)
	formattedAt := metav1.Now()
	order := patchStageRemoteOnlyRetry(t, &formattedAt, []string{unservedPodMountPath, request.GetStagingTargetPath()}, nil, "clean")

	server := &nodeServer{k8sClient: &k8s.Client{}, nodeID: stageNodeID}
	_, err := server.NodeStageVolume(context.Background(), request)
	if err != nil {
		t.Fatalf("stage failed: %v (order %v)", err, *order)
	}
	if len(*order) != 0 {
		t.Fatalf("order = %v, want no step on a staged volume", *order)
	}
}

// A broken array the lookup skips still holds both remote copies, and the
// connection wait skips a held copy. The stage demotes the array's failed
// partitions and stops it before the wait, so the copies are listed.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestStageStopsABrokenArrayBeforeTheConnectionWait(t *testing.T) {
	formattedAt := metav1.Now()
	order := patchStageRemoteOnlyRetry(t, &formattedAt, nil, nil, "broken")

	server := &nodeServer{k8sClient: &k8s.Client{}, nodeID: stageNodeID}
	_, err := server.NodeStageVolume(context.Background(), remoteOnlyRetryRequest(t))
	if err != nil {
		t.Fatalf("stage failed: %v (order %v)", err, *order)
	}
	want := []string{"demote", "stop", "wait", "assemble", "add", "record", "mount"}
	if !slices.Equal(*order, want) {
		t.Fatalf("order = %v, want %v", *order, want)
	}
}
