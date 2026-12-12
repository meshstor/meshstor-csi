// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package csidriver //nolint:testpackage // it tests internal functions

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/samber/lo"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/nodeinfo"
	"github.com/meshstor/meshstor-csi/internal/volume"
	"github.com/meshstor/meshstor-csi/internal/volumeid"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

const (
	stageRemoteNodeID   = "node-remote"
	stageRemotePartUUID = "77777701-bbbb-44a4-9b2a-07d927c803a7"
	stageReadyPartUUID  = "77777702-aaaa-44a4-9b2a-07d927c803a7"
	stageRemoteMDDevice = "md127"
	stageLinuxRAIDType  = "a19d880f-05fc-4d3b-a006-743f0f84911e" // GPT type GUID of a zeroed, ready partition, as blkid prints it
)

// stageZeroingCalls is what the zeroing start and RequestVolumePartitions
// were handed during one Stage, one list per call, and how often the Stage
// waited for the members to connect or finish zeroing. readyAfterWait is
// what the refresh after that wait finds on disk; nil leaves the partitions
// as they were.
type stageZeroingCalls struct {
	zeroed         [][]blkid.DeviceInfo
	recorded       [][]blkid.DeviceInfo
	waited         int
	readyAfterWait []blkid.DeviceInfo
}

func stageLocalPartition(partitionName string, partitionUUID string, partitionType string) blkid.DeviceInfo {
	return blkid.DeviceInfo{Name: partitionName, DeviceType: blkid.TypePartition, PartitionUUID: partitionUUID, PartitionType: partitionType}
}

func stageLocalSlot(partitionUUID string, namespaceID uint32, state string) meshstorv1.MeshStorVolumePartition {
	return meshstorv1.MeshStorVolumePartition{NodeID: stageNodeID, NVMEoFNamespaceID: namespaceID, State: state, PartitionUUID: partitionUUID}
}

// stageZeroedLocalSlot is this node's slot of a partition zeroed age ago.
func stageZeroedLocalSlot(partitionUUID string, namespaceID uint32, age time.Duration) meshstorv1.MeshStorVolumePartition {
	slot := stageLocalSlot(partitionUUID, namespaceID, k8s.StateCreated)
	slot.UpdatedAt = &metav1.Time{Time: time.Now().Add(-age)}

	return slot
}

// stageRemoteSlot is the remote node's slot in state, last written age ago.
func stageRemoteSlot(namespaceID uint32, state string, age time.Duration) meshstorv1.MeshStorVolumePartition {
	return meshstorv1.MeshStorVolumePartition{
		NodeID:            stageRemoteNodeID,
		NVMEoFNamespaceID: namespaceID,
		State:             state,
		PartitionUUID:     stageRemotePartUUID,
		UpdatedAt:         &metav1.Time{Time: time.Now().Add(-age)},
	}
}

// stageZeroingCR is an rc=2 sw=1 volume this node owns.
func stageZeroingCR(slots ...meshstorv1.MeshStorVolumePartition) *meshstorv1.MeshStorVolume {
	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Name = stageVolumeID
	volumeCR.Spec.ReplicaCount = 2
	volumeCR.Spec.StripeWidth = 1
	volumeCR.Status.NodeName = stageNodeID
	volumeCR.Status.Partitions = slots

	return volumeCR
}

func stageZeroingRequest(t *testing.T, stripeWidth string) *csi.NodeStageVolumeRequest {
	t.Helper()
	req := stageRequest(t)
	req.VolumeContext[k8s.ReplicaCountContextKey] = "2"
	req.VolumeContext[k8s.StripeWidthContextKey] = stripeWidth

	return req
}

// patchStageZeroing layers a zeroing scenario over patchStageCreatePath: the
// n-th GetVolume returns volumeCRs[n] (the last repeats), the disk holds
// localPartitions, this node and the remote node are Ready, and the zeroing
// wait returns its input unchanged, so a CREATING partition still reads
// CREATING after the wait.
func patchStageZeroing(t *testing.T, volumeCRs []*meshstorv1.MeshStorVolume, localPartitions []blkid.DeviceInfo) (*[]string, *stageZeroingCalls) {
	t.Helper()
	order := patchStageCreatePath(t, rankColumn)
	calls := &stageZeroingCalls{}
	fetched := 0

	patches := gomonkey.ApplyMethodFunc(&k8s.Client{}, "GetVolume",
		func(_ context.Context, _ string) (*meshstorv1.MeshStorVolume, error) {
			volumeCR := volumeCRs[min(fetched, len(volumeCRs)-1)]
			fetched++

			return volumeCR.DeepCopy(), nil
		})
	patches.ApplyFunc(nodeinfo.ListNodes,
		func(_ context.Context, _ *k8s.Client, _ string) (map[string]nodeinfo.NodeInfo, error) {
			return map[string]nodeinfo.NodeInfo{
				stageNodeID:       {NodeID: stageNodeID, Ready: true},
				stageRemoteNodeID: {NodeID: stageRemoteNodeID, Ready: true},
			}, nil
		})
	patches.ApplyFunc(volumeid.FindPartitionsByVolumeID,
		func(_ context.Context, _ string) ([]blkid.DeviceInfo, error) {
			return slices.Clone(localPartitions), nil
		})
	patches.ApplyFunc(volume.ZeroLocalPartitions,
		func(_ context.Context, _ volume.ZeroingClient, _ string, _ string, partitions []blkid.DeviceInfo) []blkid.DeviceInfo {
			calls.zeroed = append(calls.zeroed, slices.Clone(partitions))

			return partitions
		})
	patches.ApplyFunc(volume.RefreshLocalPartitions,
		func(_ context.Context, partitions []blkid.DeviceInfo) []blkid.DeviceInfo {
			if calls.readyAfterWait != nil {
				return slices.Clone(calls.readyAfterWait)
			}

			return partitions
		})
	patches.ApplyMethodFunc(&k8s.Client{}, "RequestVolumePartitions",
		func(_ context.Context, _ *meshstorv1.MeshStorVolume, _ string, _ []string, partitions []blkid.DeviceInfo, _ int, _ int) (int, error) {
			calls.recorded = append(calls.recorded, slices.Clone(partitions))

			return 0, nil
		})
	t.Cleanup(patches.Reset)

	return order, calls
}

// patchStageConnectionWait stands in for the connection wait of a volume
// that is not formatted: it reads the next CR as the real wait does, hands
// back connected as the empty remote partitions, and counts the waits.
func patchStageConnectionWait(t *testing.T, calls *stageZeroingCalls, connected []blkid.DeviceInfo) {
	t.Helper()
	patches := gomonkey.ApplyFunc(volume.WaitForPartitionsConnected,
		func(ctx context.Context, k8sClient volume.K8sVolumeGetter, volumeID string, _ string, _ map[string]nodeinfo.NodeInfo, _ types.NamespacedName, _ []blkid.DeviceInfo, _ time.Duration,
		) ([]blkid.DeviceInfo, []blkid.DeviceInfo, *meshstorv1.MeshStorVolume) {
			calls.waited++
			volumeCR, err := k8sClient.GetVolume(ctx, volumeID)
			if err != nil {
				t.Errorf("the connection wait could not read the volume CR: %v", err)

				return nil, nil, nil
			}

			return slices.Clone(connected), nil, volumeCR
		})
	t.Cleanup(patches.Reset)
}

// patchStageRemoteCopies makes the remote copies of a formatted volume
// connect and assemble into stageRemoteMDDevice, the array NodeStage then
// ranks, and counts the waits. The split-brain check lets every local
// partition through. It returns the local partitions AssembleMDDevice and
// AddPartitionsToMDDevice were handed, one list per call.
//
//nolint:funlen // one linear fixture: every stub from the wait to the bump, in call order
func patchStageRemoteCopies(t *testing.T, calls *stageZeroingCalls, volumeCR *meshstorv1.MeshStorVolume) (*[][]blkid.DeviceInfo, *[][]blkid.DeviceInfo) {
	t.Helper()
	assembled := &[][]blkid.DeviceInfo{}
	added := &[][]blkid.DeviceInfo{}
	remoteCopy := blkid.DeviceInfo{Name: "nvme5n1", PartitionUUID: stageRemotePartUUID}

	patches := gomonkey.ApplyFunc(volume.WaitForPartitionsConnected,
		func(_ context.Context, _ volume.K8sVolumeGetter, _ string, _ string, _ map[string]nodeinfo.NodeInfo, _ types.NamespacedName, _ []blkid.DeviceInfo, _ time.Duration,
		) ([]blkid.DeviceInfo, []blkid.DeviceInfo, *meshstorv1.MeshStorVolume) {
			calls.waited++

			return nil, []blkid.DeviceInfo{remoteCopy}, volumeCR.DeepCopy()
		})
	patches.ApplyFunc(volume.AssembleMDDevice,
		func(_ context.Context, _ *k8s.Client, _ string, _ string, _ string, _ string, localPartitions []blkid.DeviceInfo, _ []blkid.DeviceInfo) (string, error) {
			*assembled = append(*assembled, slices.Clone(localPartitions))

			return stageRemoteMDDevice, nil
		})
	patches.ApplyFunc(volume.HoldSplitBrainCopy,
		func(_ context.Context, _ volume.SplitBrainClient, _ string, _ string, _ *blkid.DeviceInfo) bool {
			return false
		})
	patches.ApplyFunc(volume.AddPartitionsToMDDevice,
		func(_ context.Context, _ string, _ string, mdDeviceName string, _ int, localPartitions []blkid.DeviceInfo, _ []blkid.DeviceInfo) error {
			if mdDeviceName != stageRemoteMDDevice {
				t.Errorf("partitions were added to %q, want the assembled array %q", mdDeviceName, stageRemoteMDDevice)
			}
			*added = append(*added, slices.Clone(localPartitions))

			return nil
		})
	patches.ApplyMethodFunc(&k8s.Client{}, "BumpObservedGenerations",
		func(_ context.Context, _ string, _ string, mdDeviceName string, _ bool) error {
			if mdDeviceName != stageRemoteMDDevice {
				t.Errorf("the bump ran against %q, want the assembled array %q", mdDeviceName, stageRemoteMDDevice)
			}

			return nil
		})
	t.Cleanup(patches.Reset)

	return assembled, added
}

func hasCreating(partitions []blkid.DeviceInfo) bool {
	return slices.ContainsFunc(partitions, func(partition blkid.DeviceInfo) bool { return partition.IsCreating() })
}

func partitionUUIDs(partitions []blkid.DeviceInfo) []string {
	return lo.Map(partitions, func(partition blkid.DeviceInfo, _ int) string { return partition.PartitionUUID })
}

// A new array waits for its local partition to be zeroed, and with it for a
// remote copy still zeroing. The refusal comes after the remote slots are
// requested, so every member zeroes at the same time, and it tells kubelet's
// FailedMount event how many members are left.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestStageWaitsForZeroingBeforeCreatingTheArray(t *testing.T) {
	creating := stageLocalPartition("nvme0n1p1", stagePartUUID, blkid.CreatingPartitionType)
	// A third copy, ready on another node: the wait before the assemble runs
	// for it and covers the zeroing members too, so nothing waits twice.
	readyCopy := meshstorv1.MeshStorVolumePartition{NodeID: "node-third", NVMEoFNamespaceID: 3, State: k8s.StateCreated, PartitionUUID: "33333333-0000-437d-a954-8235423f6c49"}
	volumeCR := stageZeroingCR(stageLocalSlot(stagePartUUID, 1, k8s.StateCreating), stageRemoteSlot(2, k8s.StateCreating, time.Minute), readyCopy)
	volumeCR.Spec.ReplicaCount = 3
	order, calls := patchStageZeroing(t, []*meshstorv1.MeshStorVolume{volumeCR}, []blkid.DeviceInfo{creating})
	patchStageConnectionWait(t, calls, nil)

	server := &nodeServer{k8sClient: &k8s.Client{}, nodeID: stageNodeID}
	_, err := server.NodeStageVolume(context.Background(), stageZeroingRequest(t, "1"))
	if status.Code(err) != codes.Unavailable {
		t.Fatalf("want Unavailable while members are zeroing, got %v", err)
	}
	if status.Convert(err).Message() != "waiting for 2 partitions to finish zeroing or connect" {
		t.Fatalf("error = %v, want the count of zeroing members: the local partition and the remote copy", err)
	}
	if calls.waited != 1 {
		t.Fatalf("the Stage waited %d times, want once, before the assemble, for every member at a time", calls.waited)
	}
	if slices.Contains(*order, "create") {
		t.Fatalf("the array was created while members were zeroing; order = %v", *order)
	}
	if len(calls.recorded) == 0 {
		t.Fatal("the Stage returned before it requested the remote slots")
	}
}

// The first Stage of a new volume carves its local partition CREATING and
// waits for its zero once, although nothing remote was requested. Its UUID
// reaches the CR before the Stage refuses, so a PVC deleted while it zeroes
// still finds the partition to delete.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestStageRecordsCreatingLocalBeforeReturning(t *testing.T) {
	creating := stageLocalPartition("nvme0n1p1", stagePartUUID, blkid.CreatingPartitionType)
	order, calls := patchStageZeroing(t, []*meshstorv1.MeshStorVolume{stageZeroingCR()}, nil)
	patchStageConnectionWait(t, calls, nil)
	patches := gomonkey.ApplyFunc(volume.CreateLocalPartitions,
		func(_ context.Context, _ *meshstorv1.MeshStorVolume, _ nodeinfo.NodeInfo, _ []blkid.DeviceInfo) ([]blkid.DeviceInfo, error) {
			return []blkid.DeviceInfo{creating}, nil
		})
	t.Cleanup(patches.Reset)

	server := &nodeServer{k8sClient: &k8s.Client{}, nodeID: stageNodeID}
	_, err := server.NodeStageVolume(context.Background(), stageZeroingRequest(t, "1"))
	if status.Code(err) != codes.Unavailable {
		t.Fatalf("want Unavailable while the local partition is zeroing, got %v", err)
	}
	carvedZeroed := slices.ContainsFunc(calls.zeroed, func(partitions []blkid.DeviceInfo) bool {
		return slices.Contains(partitionUUIDs(partitions), stagePartUUID)
	})
	if !carvedZeroed {
		t.Fatalf("the zeroing of the partition just carved was never started; zeroed = %v", calls.zeroed)
	}
	if calls.waited != 1 {
		t.Fatalf("the Stage waited %d times for the zero it started, want once", calls.waited)
	}
	if len(calls.recorded) != 1 || !slices.Equal(partitionUUIDs(calls.recorded[0]), []string{stagePartUUID}) || !hasCreating(calls.recorded[0]) {
		t.Fatalf("recorded = %v, want the local partition recorded once, still CREATING", calls.recorded)
	}
	if slices.Contains(*order, "create") {
		t.Fatalf("the array was created on a CREATING partition; order = %v", *order)
	}
}

// A formatted volume that relocates to a node without a copy starts its pod
// on the remote copies now. The local partition is carved and recorded, but
// joins the array only once it is zeroed, through the join step.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestStageStartsOnRemoteCopiesWhileLocalZeroes(t *testing.T) {
	creating := stageLocalPartition("nvme0n1p1", stagePartUUID, blkid.CreatingPartitionType)
	volumeCR := stageZeroingCR(stageRemoteSlot(2, k8s.StateSynced, time.Hour))
	volumeCR.Spec.FormattedAt = &metav1.Time{Time: time.Now().Add(-time.Hour)}
	volumeCR.Spec.StableWrites = true
	order, calls := patchStageZeroing(t, []*meshstorv1.MeshStorVolume{volumeCR}, nil)
	assembled, added := patchStageRemoteCopies(t, calls, volumeCR)
	mounted := ""
	patches := gomonkey.ApplyFunc(volume.CreateLocalPartitions,
		func(_ context.Context, _ *meshstorv1.MeshStorVolume, _ nodeinfo.NodeInfo, _ []blkid.DeviceInfo) ([]blkid.DeviceInfo, error) {
			return []blkid.DeviceInfo{creating}, nil
		})
	patches.ApplyFunc(volume.MountMDDevice,
		func(_ context.Context, mdDeviceName string, _ string, _ string, _ bool, _ []string, stableWrites bool) error {
			if !stableWrites {
				t.Error("the stage mount dropped the volume's stableWrites")
			}
			mounted = mdDeviceName

			return nil
		})
	t.Cleanup(patches.Reset)

	server := &nodeServer{k8sClient: &k8s.Client{}, nodeID: stageNodeID}
	_, err := server.NodeStageVolume(context.Background(), stageZeroingRequest(t, "1"))
	if err != nil {
		t.Fatalf("stage failed while the local copy zeroes: %v", err)
	}
	if mounted != stageRemoteMDDevice {
		t.Fatalf("mounted %q, want the array assembled from the remote copies (%q)", mounted, stageRemoteMDDevice)
	}
	if len(*assembled) != 1 {
		t.Fatalf("assembled %d times, want once", len(*assembled))
	}
	if len(*added) != 1 || hasCreating((*added)[0]) {
		t.Fatalf("added = %v, want one add without the CREATING partition", *added)
	}
	if len(calls.recorded) != 1 || !hasCreating(calls.recorded[0]) {
		t.Fatalf("recorded = %v, want the CREATING local partition recorded", calls.recorded)
	}
	if calls.waited != 1 {
		t.Fatalf("the Stage waited %d times, want once, for the remote copies and not for the local zero", calls.waited)
	}
	if slices.Contains(*order, "format") {
		t.Fatalf("a formatted volume was formatted again; order = %v", *order)
	}
}

// A partition still zeroing holds no data of this volume: an assemble that
// counted it could pick it as a member.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestStageNeverPassesCreatingToAssemble(t *testing.T) {
	ready := stageLocalPartition("nvme0n1p1", stageReadyPartUUID, stageLinuxRAIDType)
	creating := stageLocalPartition("nvme1n1p1", stagePartUUID, blkid.CreatingPartitionType)
	volumeCR := stageZeroingCR(
		stageLocalSlot(stageReadyPartUUID, 1, k8s.StateSynced),
		stageLocalSlot(stagePartUUID, 2, k8s.StateCreating),
		stageRemoteSlot(3, k8s.StateSynced, time.Hour),
	)
	volumeCR.Spec.StripeWidth = 2
	volumeCR.Spec.FormattedAt = &metav1.Time{Time: time.Now().Add(-time.Hour)}
	_, calls := patchStageZeroing(t, []*meshstorv1.MeshStorVolume{volumeCR}, []blkid.DeviceInfo{ready, creating})
	assembled, added := patchStageRemoteCopies(t, calls, volumeCR)

	server := &nodeServer{k8sClient: &k8s.Client{}, nodeID: stageNodeID}
	_, err := server.NodeStageVolume(context.Background(), stageZeroingRequest(t, "2"))
	if err != nil {
		t.Fatalf("stage failed: %v", err)
	}
	if len(*assembled) != 1 || !slices.Equal(partitionUUIDs((*assembled)[0]), []string{stageReadyPartUUID}) {
		t.Fatalf("assembled with local partitions %v, want only the ready one", *assembled)
	}
	if len(*added) != 1 || hasCreating((*added)[0]) {
		t.Fatalf("added = %v, want one add without the CREATING partition", *added)
	}
}

// A remote copy on its way holds the create while this node's copy was zeroed
// less than the connection timeout ago, whether it is still zeroing or zeroed
// and not connected yet: the Stage polls for it in the connection wait and
// then refuses, so the array is not created without a copy that is seconds
// away.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestStageWaitsForRemoteCopiesAfterTheLocalCopyIsZeroed(t *testing.T) {
	cases := []struct {
		name        string
		remoteState string
	}{
		{name: "remote copy still zeroing", remoteState: k8s.StateCreating},
		{name: "remote copy zeroed but not connected", remoteState: k8s.StateCreated},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			ready := stageLocalPartition("nvme0n1p1", stagePartUUID, stageLinuxRAIDType)
			volumeCR := stageZeroingCR(stageZeroedLocalSlot(stagePartUUID, 1, 10*time.Second), stageRemoteSlot(2, testCase.remoteState, 5*time.Second))
			order, calls := patchStageZeroing(t, []*meshstorv1.MeshStorVolume{volumeCR}, []blkid.DeviceInfo{ready})
			patchStageConnectionWait(t, calls, nil)

			server := &nodeServer{k8sClient: &k8s.Client{}, nodeID: stageNodeID}
			_, err := server.NodeStageVolume(context.Background(), stageZeroingRequest(t, "1"))
			if status.Code(err) != codes.Unavailable {
				t.Fatalf("want Unavailable while the remote copy is on its way, got %v", err)
			}
			if status.Convert(err).Message() != "waiting for 1 partitions to finish zeroing or connect" {
				t.Fatalf("error = %v, want the remote copy counted", err)
			}
			if calls.waited != 1 {
				t.Fatalf("the Stage waited %d times, want once: it polls for the copy before it refuses", calls.waited)
			}
			if slices.Contains(*order, "create") {
				t.Fatalf("the array was created without the remote copy on its way; order = %v", *order)
			}
		})
	}
}

// A remote copy gets the connection timeout from this node's copy being
// zeroed and no more: one still Creating after it is left out, and the new
// array is created on the copies that are ready.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestStageCreatesWithoutARemoteStillZeroingAfterTheWait(t *testing.T) {
	ready := stageLocalPartition("nvme0n1p1", stagePartUUID, stageLinuxRAIDType)
	// A third copy, ready on another node, is mountable, so the wait runs.
	readyCopy := meshstorv1.MeshStorVolumePartition{NodeID: "node-third", NVMEoFNamespaceID: 3, State: k8s.StateCreated, PartitionUUID: "33333333-0000-437d-a954-8235423f6c49"}
	volumeCR := stageZeroingCR(stageZeroedLocalSlot(stagePartUUID, 1, 91*time.Second), stageRemoteSlot(2, k8s.StateCreating, time.Minute), readyCopy)
	volumeCR.Spec.ReplicaCount = 3
	order, calls := patchStageZeroing(t, []*meshstorv1.MeshStorVolume{volumeCR}, []blkid.DeviceInfo{ready})
	patchStageConnectionWait(t, calls, []blkid.DeviceInfo{{Name: "nvme6n1", PartitionUUID: readyCopy.PartitionUUID}})

	server := &nodeServer{k8sClient: &k8s.Client{}, nodeID: stageNodeID}
	_, err := server.NodeStageVolume(context.Background(), stageZeroingRequest(t, "1"))
	if err != nil {
		t.Fatalf("stage failed although only a remote copy is still zeroing: %v", err)
	}
	if calls.waited != 1 {
		t.Fatalf("the Stage waited %d times, want once, for the connection wait's time", calls.waited)
	}
	if !slices.Contains(*order, "create") {
		t.Fatalf("the array was not created without the remote copy still zeroing; order = %v", *order)
	}
}

// A local partition whose zero ends during the connection wait is ready when
// the wait returns, although it was read CREATING before it: the Stage reads
// it again and builds the array with it now, not on the next retry.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestStageCreatesWithALocalThatZeroedDuringTheWait(t *testing.T) {
	creating := stageLocalPartition("nvme0n1p1", stagePartUUID, blkid.CreatingPartitionType)
	ready := stageLocalPartition("nvme0n1p1", stagePartUUID, stageLinuxRAIDType)
	remoteCopy := blkid.DeviceInfo{Name: "nvme5n1", PartitionUUID: stageRemotePartUUID}
	waitedCR := stageZeroingCR(stageLocalSlot(stagePartUUID, 1, k8s.StateCreating), stageRemoteSlot(2, k8s.StateCreating, time.Minute))
	connectedCR := stageZeroingCR(stageLocalSlot(stagePartUUID, 1, k8s.StateCreating), stageRemoteSlot(2, k8s.StateCreated, 0))
	order, calls := patchStageZeroing(t, []*meshstorv1.MeshStorVolume{waitedCR, connectedCR}, []blkid.DeviceInfo{creating})
	calls.readyAfterWait = []blkid.DeviceInfo{ready}
	patchStageConnectionWait(t, calls, []blkid.DeviceInfo{remoteCopy})

	server := &nodeServer{k8sClient: &k8s.Client{}, nodeID: stageNodeID}
	_, err := server.NodeStageVolume(context.Background(), stageZeroingRequest(t, "1"))
	if err != nil {
		t.Fatalf("stage failed although every member was zeroed after the wait: %v", err)
	}
	if calls.waited != 1 {
		t.Fatalf("the Stage waited %d times for the remote member to connect, want once", calls.waited)
	}
	if !slices.Contains(*order, "create") {
		t.Fatalf("the array was not created; order = %v", *order)
	}
}

// A remote slot still Requested 91 s after it was asked for belongs to a
// node that is not working on it: the array is created without it, as before
// zeroing existed.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestStageCreatesWithoutARequestedSlotPastTheTimeout(t *testing.T) {
	ready := stageLocalPartition("nvme0n1p1", stagePartUUID, stageLinuxRAIDType)
	requested := stageRemoteSlot(2, k8s.StateRequested, 91*time.Second)
	requested.PartitionUUID = ""
	volumeCR := stageZeroingCR(stageLocalSlot(stagePartUUID, 1, k8s.StateCreated), requested)
	order, _ := patchStageZeroing(t, []*meshstorv1.MeshStorVolume{volumeCR}, []blkid.DeviceInfo{ready})

	server := &nodeServer{k8sClient: &k8s.Client{}, nodeID: stageNodeID}
	_, err := server.NodeStageVolume(context.Background(), stageZeroingRequest(t, "1"))
	if err != nil {
		t.Fatalf("stage failed: %v", err)
	}
	if !slices.Contains(*order, "create") {
		t.Fatalf("the array was not created past the Requested timeout; order = %v", *order)
	}
}
