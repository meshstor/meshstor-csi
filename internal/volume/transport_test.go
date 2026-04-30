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

// newRemoteCR builds a CR with one local partition (on tNodeLocal) and one
// remote partition (on tNodeRemote) in the supplied state.
func newRemoteCR(remoteState string) *meshstorv1.MeshStorVolume {
	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Spec.ReplicaCount = 2
	volumeCR.Spec.StripeWidth = 1
	volumeCR.Status.NodeName = tNodeLocal
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: tNodeLocal, PartitionUUID: "uuid-local", State: k8s.StateSynced},
		{NodeID: tNodeRemote, PartitionUUID: "uuid-remote", State: remoteState},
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
	getter := &fakeVolumeGetter{volume: newRemoteCR(k8s.StateSynced)}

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
	getter := &fakeVolumeGetter{volume: newRemoteCR(k8s.StateSynced)}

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

	_, nonEmpty, gotCR := WaitForPartitionsConnected(ctx, getter, "vol", tNodeLocal, nil)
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
	getter := &fakeVolumeGetter{volume: newRemoteCR(k8s.StateSynced)}

	shrinkTimeoutForTest(t)

	patches := gomonkey.NewPatches()
	patches.ApplyFunc(devicecache.Invalidate, func(_ context.Context) {})
	patches.ApplyFunc(ConnectRemotePartitions,
		func(_ context.Context, _ []meshstorv1.MeshStorVolume, _ string, _ map[string]nodeinfo.NodeInfo,
		) ([]blkid.DeviceInfo, []blkid.DeviceInfo, error) {
			return nil, nil, nil
		})
	t.Cleanup(patches.Reset)

	empty, nonEmpty, gotCR := WaitForPartitionsConnected(ctx, getter, "vol", tNodeLocal, nil)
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
