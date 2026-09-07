// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume //nolint:testpackage // tests unexported helpers via public wrappers

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/nodeinfo"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

var errAPIUnavailable = errors.New("api unavailable")

const (
	tNodeLocal  = "node-local"
	tNodeRemote = "node-remote"
)

// fakeVolumeGetter implements K8sVolumeGetter against a single in-memory CR.
type fakeVolumeGetter struct {
	volume *meshstorv1.MeshStorVolume
}

func (f *fakeVolumeGetter) GetVolume(_ context.Context, _ string) (*meshstorv1.MeshStorVolume, error) {
	return f.volume, nil
}

// newRemoteCR builds a never-formatted CR with one local partition (on
// tNodeLocal) and one remote partition (on tNodeRemote), both Synced.
func newRemoteCR() *meshstorv1.MeshStorVolume {
	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Spec.ReplicaCount = 2
	volumeCR.Spec.StripeWidth = 1
	volumeCR.Status.NodeName = tNodeLocal
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: tNodeLocal, PartitionUUID: "uuid-local", State: k8s.StateSynced},
		{NodeID: tNodeRemote, PartitionUUID: "uuid-remote", State: k8s.StateSynced},
	}

	return volumeCR
}

// remoteDevice is the connected-partition stub returned by mocks. Tests
// only ever check PartitionUUID, so Name is a non-empty placeholder.
//
//nolint:gochecknoglobals // test fixture
var remoteDevice = blkid.DeviceInfo{Name: "nvme1n1", PartitionUUID: "uuid-remote"}

// shrinkTimeoutForTest temporarily reduces the partition-connect timeout and
// poll interval so timeout-path tests run in milliseconds instead of seconds.
// Restores the originals via t.Cleanup.
func shrinkTimeoutForTest(t *testing.T) {
	t.Helper()
	origTimeout := partitionConnectionTimeout
	origPoll := partitionConnectionPollInterval
	partitionConnectionTimeout = 50 * time.Millisecond
	partitionConnectionPollInterval = 10 * time.Millisecond
	t.Cleanup(func() {
		partitionConnectionTimeout = origTimeout
		partitionConnectionPollInterval = origPoll
	})
}

//nolint:paralleltest // gomonkey patches global functions
func TestWaitForPartitionsConnected_ReturnsAtTarget(t *testing.T) {
	ctx := context.Background()
	getter := &fakeVolumeGetter{volume: newRemoteCR()}

	patches := gomonkey.NewPatches()
	patches.ApplyFunc(devicecache.Invalidate, func(_ context.Context) {})
	patches.ApplyFunc(time.Sleep, func(_ time.Duration) {})
	connectCalls := 0
	patches.ApplyFunc(ConnectRemotePartitions,
		func(_ context.Context, _ []meshstorv1.MeshStorVolume, _ string, _ map[string]nodeinfo.NodeInfo,
		) ([]blkid.DeviceInfo, []blkid.DeviceInfo, error) {
			connectCalls++
			return nil, []blkid.DeviceInfo{remoteDevice}, nil
		})
	t.Cleanup(patches.Reset)

	empty, nonEmpty, gotCR := WaitForPartitionsConnected(ctx, getter, "vol", tNodeLocal, nil)
	if gotCR == nil {
		t.Fatal("expected non-nil CR")
	}
	if len(empty) != 0 || len(nonEmpty) != 1 {
		t.Fatalf("got empty=%d nonEmpty=%d, want 0 / 1", len(empty), len(nonEmpty))
	}
	if connectCalls < 1 {
		t.Errorf("expected at least one ConnectRemotePartitions call, got %d", connectCalls)
	}
}

//nolint:paralleltest // gomonkey patches global functions
func TestWaitForPartitionsConnected_PollsUntilTargetReached(t *testing.T) {
	ctx := context.Background()
	getter := &fakeVolumeGetter{volume: newRemoteCR()}

	patches := gomonkey.NewPatches()
	patches.ApplyFunc(devicecache.Invalidate, func(_ context.Context) {})
	patches.ApplyFunc(time.Sleep, func(_ time.Duration) {})

	connectCalls := 0
	patches.ApplyFunc(ConnectRemotePartitions,
		func(_ context.Context, _ []meshstorv1.MeshStorVolume, _ string, _ map[string]nodeinfo.NodeInfo,
		) ([]blkid.DeviceInfo, []blkid.DeviceInfo, error) {
			connectCalls++
			if connectCalls < 2 {
				return nil, nil, nil
			}

			return nil, []blkid.DeviceInfo{remoteDevice}, nil
		})
	t.Cleanup(patches.Reset)

	_, nonEmpty, gotCR := WaitForPartitionsConnected(ctx, getter, "vol", tNodeLocal, map[string]nodeinfo.NodeInfo{tNodeRemote: {Ready: true}})
	if gotCR == nil {
		t.Fatal("expected non-nil CR")
	}
	if len(nonEmpty) != 1 {
		t.Fatalf("got nonEmpty=%d, want 1", len(nonEmpty))
	}
	if connectCalls < 2 {
		t.Errorf("expected at least 2 ConnectRemotePartitions calls (polling), got %d", connectCalls)
	}
}

//nolint:paralleltest // mutates package-level timeout
func TestWaitForPartitionsConnected_TimeoutReturnsDegraded(t *testing.T) {
	ctx := context.Background()
	getter := &fakeVolumeGetter{volume: newRemoteCR()}

	shrinkTimeoutForTest(t)

	patches := gomonkey.NewPatches()
	patches.ApplyFunc(devicecache.Invalidate, func(_ context.Context) {})
	patches.ApplyFunc(ConnectRemotePartitions,
		func(_ context.Context, _ []meshstorv1.MeshStorVolume, _ string, _ map[string]nodeinfo.NodeInfo,
		) ([]blkid.DeviceInfo, []blkid.DeviceInfo, error) {
			return nil, nil, nil
		})
	t.Cleanup(patches.Reset)

	empty, nonEmpty, gotCR := WaitForPartitionsConnected(ctx, getter, "vol", tNodeLocal, map[string]nodeinfo.NodeInfo{tNodeRemote: {Ready: true}})
	if gotCR == nil {
		t.Fatal("expected non-nil CR even on timeout")
	}
	if len(empty) != 0 || len(nonEmpty) != 0 {
		t.Errorf("got empty=%d nonEmpty=%d, want 0 / 0", len(empty), len(nonEmpty))
	}
}

type erroringGetter struct{}

func (erroringGetter) GetVolume(_ context.Context, _ string) (*meshstorv1.MeshStorVolume, error) {
	return nil, errAPIUnavailable
}

//nolint:paralleltest // mutates package-level timeout
func TestWaitForPartitionsConnected_GetterErrorReturnsNilCR(t *testing.T) {
	ctx := context.Background()

	shrinkTimeoutForTest(t)

	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)

	empty, nonEmpty, gotCR := WaitForPartitionsConnected(ctx, erroringGetter{}, "vol", tNodeLocal, nil)
	if gotCR != nil || empty != nil || nonEmpty != nil {
		t.Fatalf("expected (nil, nil, nil) when GetVolume always errors, got (%v, %v, %v)", empty, nonEmpty, gotCR)
	}
}

// THE 1c1d-pod-recycle fork window at the wait: a single-replica volume left
// two Synced copies behind (2 members / 1 desired), one local, one remote.
// The wait must hold for the remote copy — the old count net of local members
// reached zero here and let NodeStage assemble the local copy alone.
//
//nolint:paralleltest // gomonkey patches global functions
func TestWaitForPartitionsConnected_WaitsForEveryCountedRemote(t *testing.T) {
	volumeCR := gateVolumeCR(1, 1)
	patches := gomonkey.NewPatches()
	patches.ApplyFunc(devicecache.Invalidate, func(_ context.Context) {})
	patches.ApplyFunc(time.Sleep, func(_ time.Duration) {})
	connectCalls := 0
	patches.ApplyFunc(ConnectRemotePartitions,
		func(_ context.Context, _ []meshstorv1.MeshStorVolume, _ string, _ map[string]nodeinfo.NodeInfo,
		) ([]blkid.DeviceInfo, []blkid.DeviceInfo, error) {
			connectCalls++
			if connectCalls < 3 {
				return nil, nil, nil
			}

			return nil, []blkid.DeviceInfo{candidateWithUUID(uuidB)}, nil
		})
	t.Cleanup(patches.Reset)

	_, nonEmpty, gotCR := WaitForPartitionsConnected(context.Background(), &fakeVolumeGetter{volume: volumeCR}, volumeCR.Name, "node-this", map[string]nodeinfo.NodeInfo{"node-other": {Ready: true}})
	if gotCR == nil {
		t.Fatal("expected non-nil CR")
	}
	if len(nonEmpty) != 1 || nonEmpty[0].PartitionUUID != uuidB {
		t.Fatalf("nonEmpty = %v, want the Synced remote copy: the wait returned before it connected", nonEmpty)
	}
	if connectCalls != 3 {
		t.Errorf("ConnectRemotePartitions calls = %d, want 3", connectCalls)
	}
}

// A decommission leftover on an unreachable node must not stall every stage:
// a Replacing remote is not waited for; whether it holds the only fresh
// copy is the assemble's gate to judge.
//
//nolint:paralleltest // mutates package-level timeout
func TestWaitForPartitionsConnected_DoesNotStallOnReplacingLeftover(t *testing.T) {
	volumeCR := gateVolumeCR(1, 1)
	volumeCR.Status.Partitions[1].State = k8s.StateReplacing
	shrinkTimeoutForTest(t)
	patches := gomonkey.NewPatches()
	patches.ApplyFunc(devicecache.Invalidate, func(_ context.Context) {})
	connectCalls := 0
	patches.ApplyFunc(ConnectRemotePartitions,
		func(_ context.Context, _ []meshstorv1.MeshStorVolume, _ string, _ map[string]nodeinfo.NodeInfo,
		) ([]blkid.DeviceInfo, []blkid.DeviceInfo, error) {
			connectCalls++

			return nil, nil, nil
		})
	t.Cleanup(patches.Reset)

	_, _, gotCR := WaitForPartitionsConnected(context.Background(), &fakeVolumeGetter{volume: volumeCR}, volumeCR.Name, "node-this", map[string]nodeinfo.NodeInfo{"node-other": {Ready: true}})
	if gotCR == nil {
		t.Fatal("expected non-nil CR")
	}
	if connectCalls != 1 {
		t.Fatalf("ConnectRemotePartitions calls = %d, want 1: the wait stalled on a Replacing leftover", connectCalls)
	}
}

// A member on a node that is not Ready (k8s NotReady, driver heartbeat stale,
// or gone from the cluster) cannot connect during the wait: at a tie the
// reachable copy serves at once, degraded, and the reconciler re-adds the
// member when its node returns. Waiting for it would stall every stage of
// every volume that lost a node for the full timeout.
//
//nolint:paralleltest // mutates package-level timeout
func TestWaitForPartitionsConnected_DoesNotStallOnADeadNode(t *testing.T) {
	volumeCR := gateVolumeCR(1, 1)
	shrinkTimeoutForTest(t)
	patches := gomonkey.NewPatches()
	patches.ApplyFunc(devicecache.Invalidate, func(_ context.Context) {})
	connectCalls := 0
	patches.ApplyFunc(ConnectRemotePartitions,
		func(_ context.Context, _ []meshstorv1.MeshStorVolume, _ string, _ map[string]nodeinfo.NodeInfo,
		) ([]blkid.DeviceInfo, []blkid.DeviceInfo, error) {
			connectCalls++

			return nil, nil, nil
		})
	t.Cleanup(patches.Reset)

	_, _, gotCR := WaitForPartitionsConnected(context.Background(), &fakeVolumeGetter{volume: volumeCR}, volumeCR.Name, "node-this", map[string]nodeinfo.NodeInfo{"node-other": {Ready: false}})
	if gotCR == nil {
		t.Fatal("expected non-nil CR")
	}
	if connectCalls != 1 {
		t.Fatalf("ConnectRemotePartitions calls = %d, want 1: the wait stalled on a member whose node is not Ready", connectCalls)
	}
}

// A brand-new volume: the remote entries are still Requested, so nothing can
// connect until the remote node creates and exports its partition. The wait
// holds for them (a Requested entry counts like a mountable one) and returns
// as soon as they come up as empty partitions.
//
//nolint:paralleltest // gomonkey patches global functions
func TestWaitForPartitionsConnected_WaitsForRequestedPartitions(t *testing.T) {
	volumeCR := newRemoteCR()
	volumeCR.Status.Partitions[1].State = k8s.StateRequested
	patches := gomonkey.NewPatches()
	patches.ApplyFunc(devicecache.Invalidate, func(_ context.Context) {})
	patches.ApplyFunc(time.Sleep, func(_ time.Duration) {})
	connectCalls := 0
	patches.ApplyFunc(ConnectRemotePartitions,
		func(_ context.Context, _ []meshstorv1.MeshStorVolume, _ string, _ map[string]nodeinfo.NodeInfo,
		) ([]blkid.DeviceInfo, []blkid.DeviceInfo, error) {
			connectCalls++
			if connectCalls < 3 {
				return nil, nil, nil
			}

			return []blkid.DeviceInfo{remoteDevice}, nil, nil
		})
	t.Cleanup(patches.Reset)

	empty, _, gotCR := WaitForPartitionsConnected(context.Background(), &fakeVolumeGetter{volume: volumeCR}, "vol", tNodeLocal,
		map[string]nodeinfo.NodeInfo{tNodeRemote: {Ready: true}})
	if gotCR == nil {
		t.Fatal("expected non-nil CR")
	}
	if len(empty) != 1 {
		t.Fatalf("got empty=%d, want 1: the wait returned before the requested partition came up", len(empty))
	}
	if connectCalls != 3 {
		t.Errorf("ConnectRemotePartitions calls = %d, want 3", connectCalls)
	}
}
