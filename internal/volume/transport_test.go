// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume //nolint:testpackage // tests unexported helpers via public wrappers

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/nodeinfo"
	"github.com/meshstor/meshstor-csi/internal/nvmeof"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/pkg/csilog"
)

var (
	errAPIUnavailable = errors.New("api unavailable")
	// errAlreadyConnected is nvme-cli's answer for a controller the kernel
	// still holds although sysfs no longer lists its subsystem.
	errAlreadyConnected = errors.New("nvme connect failed: already connected")
	// errRefused is a connect that reached no controller.
	errRefused = errors.New("nvme connect failed: connection refused")
)

const (
	tNodeLocal  = "node-local"
	tNodeRemote = "node-remote"
)

// tickKeys and rotatedKeys stand in for the authentication Secret's key pair
// before and after a rotation; the stubs never parse them.
// testAuthenticationSecret names the Secret the fakes answer for.
//
//nolint:gochecknoglobals // test fixture
var (
	tickKeys                 = nvmeof.AuthenticationKeys{HostKey: "DHHC-1:00:host-key-of-the-tick:", ControllerKey: "DHHC-1:00:controller-key-of-the-tick:"}
	rotatedKeys              = nvmeof.AuthenticationKeys{HostKey: "DHHC-1:00:host-key-after-rotation:", ControllerKey: "DHHC-1:00:controller-key-after-rotation:"}
	testAuthenticationSecret = types.NamespacedName{Namespace: "meshstor", Name: "meshstor-csi-nvmeof-auth"}
)

// fakeVolumeGetter implements K8sVolumeGetter against a single in-memory CR
// and an authentication Secret answering keys or keysErr; keyReads counts the
// Secret reads.
type fakeVolumeGetter struct {
	volume   *meshstorv1.MeshStorVolume
	keys     nvmeof.AuthenticationKeys
	keysErr  error
	keyReads int
}

func (f *fakeVolumeGetter) GetVolume(_ context.Context, _ string) (*meshstorv1.MeshStorVolume, error) {
	return f.volume, nil
}

func (f *fakeVolumeGetter) GetNVMeoFAuthenticationKeys(_ context.Context, _ types.NamespacedName) (nvmeof.AuthenticationKeys, error) {
	f.keyReads++

	return f.keys, f.keysErr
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
	origTimeout := PartitionConnectionTimeout
	origPoll := partitionConnectionPollInterval
	PartitionConnectionTimeout = 50 * time.Millisecond
	partitionConnectionPollInterval = 10 * time.Millisecond
	t.Cleanup(func() {
		PartitionConnectionTimeout = origTimeout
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
		func(_ context.Context, _ []meshstorv1.MeshStorVolume, _ string, _ map[string]nodeinfo.NodeInfo, _ nvmeof.AuthenticationKeys,
		) ([]blkid.DeviceInfo, []blkid.DeviceInfo, error) {
			connectCalls++
			return nil, []blkid.DeviceInfo{remoteDevice}, nil
		})
	t.Cleanup(patches.Reset)

	empty, nonEmpty, gotCR := WaitForPartitionsConnected(ctx, getter, "vol", tNodeLocal, nil, testAuthenticationSecret, nil, PartitionConnectionTimeout)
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
		func(_ context.Context, _ []meshstorv1.MeshStorVolume, _ string, _ map[string]nodeinfo.NodeInfo, _ nvmeof.AuthenticationKeys,
		) ([]blkid.DeviceInfo, []blkid.DeviceInfo, error) {
			connectCalls++
			if connectCalls < 2 {
				return nil, nil, nil
			}

			return nil, []blkid.DeviceInfo{remoteDevice}, nil
		})
	t.Cleanup(patches.Reset)

	_, nonEmpty, gotCR := WaitForPartitionsConnected(ctx, getter, "vol", tNodeLocal, map[string]nodeinfo.NodeInfo{tNodeRemote: {Ready: true}},
		testAuthenticationSecret, nil, PartitionConnectionTimeout)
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
		func(_ context.Context, _ []meshstorv1.MeshStorVolume, _ string, _ map[string]nodeinfo.NodeInfo, _ nvmeof.AuthenticationKeys,
		) ([]blkid.DeviceInfo, []blkid.DeviceInfo, error) {
			return nil, nil, nil
		})
	t.Cleanup(patches.Reset)

	empty, nonEmpty, gotCR := WaitForPartitionsConnected(ctx, getter, "vol", tNodeLocal, map[string]nodeinfo.NodeInfo{tNodeRemote: {Ready: true}},
		testAuthenticationSecret, nil, PartitionConnectionTimeout)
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

func (erroringGetter) GetNVMeoFAuthenticationKeys(_ context.Context, _ types.NamespacedName) (nvmeof.AuthenticationKeys, error) {
	return nvmeof.AuthenticationKeys{}, errAPIUnavailable
}

//nolint:paralleltest // mutates package-level timeout
func TestWaitForPartitionsConnected_GetterErrorReturnsNilCR(t *testing.T) {
	ctx := context.Background()

	shrinkTimeoutForTest(t)

	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)

	empty, nonEmpty, gotCR := WaitForPartitionsConnected(ctx, erroringGetter{}, "vol", tNodeLocal, nil, testAuthenticationSecret, nil, PartitionConnectionTimeout)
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
		func(_ context.Context, _ []meshstorv1.MeshStorVolume, _ string, _ map[string]nodeinfo.NodeInfo, _ nvmeof.AuthenticationKeys,
		) ([]blkid.DeviceInfo, []blkid.DeviceInfo, error) {
			connectCalls++
			if connectCalls < 3 {
				return nil, nil, nil
			}

			return nil, []blkid.DeviceInfo{candidateWithUUID(uuidB)}, nil
		})
	t.Cleanup(patches.Reset)

	_, nonEmpty, gotCR := WaitForPartitionsConnected(context.Background(), &fakeVolumeGetter{volume: volumeCR}, volumeCR.Name, "node-this",
		map[string]nodeinfo.NodeInfo{"node-other": {Ready: true}}, testAuthenticationSecret, nil, PartitionConnectionTimeout)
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
		func(_ context.Context, _ []meshstorv1.MeshStorVolume, _ string, _ map[string]nodeinfo.NodeInfo, _ nvmeof.AuthenticationKeys,
		) ([]blkid.DeviceInfo, []blkid.DeviceInfo, error) {
			connectCalls++

			return nil, nil, nil
		})
	t.Cleanup(patches.Reset)

	_, _, gotCR := WaitForPartitionsConnected(context.Background(), &fakeVolumeGetter{volume: volumeCR}, volumeCR.Name, "node-this",
		map[string]nodeinfo.NodeInfo{"node-other": {Ready: true}}, testAuthenticationSecret, nil, PartitionConnectionTimeout)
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
		func(_ context.Context, _ []meshstorv1.MeshStorVolume, _ string, _ map[string]nodeinfo.NodeInfo, _ nvmeof.AuthenticationKeys,
		) ([]blkid.DeviceInfo, []blkid.DeviceInfo, error) {
			connectCalls++

			return nil, nil, nil
		})
	t.Cleanup(patches.Reset)

	_, _, gotCR := WaitForPartitionsConnected(context.Background(), &fakeVolumeGetter{volume: volumeCR}, volumeCR.Name, "node-this",
		map[string]nodeinfo.NodeInfo{"node-other": {Ready: false}}, testAuthenticationSecret, nil, PartitionConnectionTimeout)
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
		func(_ context.Context, _ []meshstorv1.MeshStorVolume, _ string, _ map[string]nodeinfo.NodeInfo, _ nvmeof.AuthenticationKeys,
		) ([]blkid.DeviceInfo, []blkid.DeviceInfo, error) {
			connectCalls++
			if connectCalls < 3 {
				return nil, nil, nil
			}

			return []blkid.DeviceInfo{remoteDevice}, nil, nil
		})
	t.Cleanup(patches.Reset)

	empty, _, gotCR := WaitForPartitionsConnected(context.Background(), &fakeVolumeGetter{volume: volumeCR}, "vol", tNodeLocal,
		map[string]nodeinfo.NodeInfo{tNodeRemote: {Ready: true}}, testAuthenticationSecret, nil, PartitionConnectionTimeout)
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

// A remote member still zeroing connects once its node has zeroed and
// exported it: the wait holds for it while its node keeps stamping it, so a
// zero that ends within the wait joins this Stage. One the node stopped
// stamping is not coming, and the wait does not stall on it.
//
//nolint:paralleltest // gomonkey patches global functions
func TestWaitForPartitionsConnected_WaitsForACreatingMemberItsNodeStamps(t *testing.T) {
	cases := []struct {
		name             string
		stampedAgo       time.Duration
		localZeroedAgo   time.Duration
		formatted        bool
		wantConnectCalls int
	}{
		{name: "stamped a minute ago", stampedAgo: time.Minute, wantConnectCalls: 3},
		{name: "stamped a minute ago, local copy zeroed 10 s ago", stampedAgo: time.Minute, localZeroedAgo: 10 * time.Second, wantConnectCalls: 3},
		{name: "not stamped for the member timeout", stampedAgo: k8s.MemberRequestedTimeoutDefaultValue*time.Second + time.Minute, wantConnectCalls: 1},
		{name: "stamped a minute ago, formatted volume", stampedAgo: time.Minute, formatted: true, wantConnectCalls: 1},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			volumeCR := newRemoteCR()
			volumeCR.Status.Partitions[1].State = k8s.StateCreating
			volumeCR.Status.Partitions[1].UpdatedAt = &metav1.Time{Time: time.Now().Add(-testCase.stampedAgo)}
			if testCase.localZeroedAgo > 0 {
				volumeCR.Status.Partitions[0].State = k8s.StateCreated
				volumeCR.Status.Partitions[0].UpdatedAt = &metav1.Time{Time: time.Now().Add(-testCase.localZeroedAgo)}
			}
			if testCase.formatted {
				volumeCR.Spec.FormattedAt = &metav1.Time{Time: time.Now().Add(-time.Hour)}
			}
			patches := gomonkey.NewPatches()
			patches.ApplyFunc(devicecache.Invalidate, func(_ context.Context) {})
			patches.ApplyFunc(time.Sleep, func(_ time.Duration) {})
			connectCalls := 0
			patches.ApplyFunc(ConnectRemotePartitions,
				func(_ context.Context, _ []meshstorv1.MeshStorVolume, _ string, _ map[string]nodeinfo.NodeInfo, _ nvmeof.AuthenticationKeys,
				) ([]blkid.DeviceInfo, []blkid.DeviceInfo, error) {
					connectCalls++
					if connectCalls < 3 {
						return nil, nil, nil
					}

					return []blkid.DeviceInfo{remoteDevice}, nil, nil
				})
			t.Cleanup(patches.Reset)

			_, _, gotCR := WaitForPartitionsConnected(context.Background(), &fakeVolumeGetter{volume: volumeCR}, "vol", tNodeLocal,
				map[string]nodeinfo.NodeInfo{tNodeRemote: {Ready: true}}, testAuthenticationSecret, nil, PartitionConnectionTimeout)
			if gotCR == nil {
				t.Fatal("expected non-nil CR")
			}
			if connectCalls != testCase.wantConnectCalls {
				t.Errorf("ConnectRemotePartitions calls = %d, want %d", connectCalls, testCase.wantConnectCalls)
			}
		})
	}
}

// A new array gives a remote copy that is still requested or zeroing the
// connection timeout counted from the moment this node's copy was zeroed. Once
// that has passed, the wait returns what is connected after one more attempt,
// so a late copy never holds the create for longer; the stamps its node keeps
// writing do not buy it more. A copy that is zeroed only has to be exported
// and connected, so it keeps the whole timeout, as do a formatted volume, a
// node that holds no copy, and a node whose copy still has a partition zeroing.
//
//nolint:funlen,paralleltest // table-driven test; gomonkey patches global functions
func TestWaitForPartitionsConnected_StopsOnceTheLocalCopyWasZeroedATimeoutAgo(t *testing.T) {
	const thirdNodeID = "node-third"
	zeroingRemote := meshstorv1.MeshStorVolumePartition{NodeID: tNodeRemote, PartitionUUID: "uuid-remote", State: k8s.StateCreating}
	zeroedRemote := meshstorv1.MeshStorVolumePartition{NodeID: tNodeRemote, PartitionUUID: "uuid-remote", State: k8s.StateCreated}
	syncedRemote := meshstorv1.MeshStorVolumePartition{NodeID: tNodeRemote, PartitionUUID: "uuid-remote", State: k8s.StateSynced}
	requestedLongAgo := meshstorv1.MeshStorVolumePartition{NodeID: tNodeRemote, State: k8s.StateRequested, UpdatedAt: &metav1.Time{Time: time.Now().Add(-2 * time.Minute)}}
	zeroedThird := meshstorv1.MeshStorVolumePartition{NodeID: thirdNodeID, PartitionUUID: "uuid-third", State: k8s.StateCreated}
	thirdDevice := blkid.DeviceInfo{Name: "nvme2n1", PartitionUUID: "uuid-third"}
	zeroedLocal := blkid.DeviceInfo{Name: "nvme0n1p1", PartitionUUID: "uuid-local", PartitionType: zeroingLinuxRAIDType}
	zeroingLocal := blkid.DeviceInfo{Name: "nvme1n1p1", PartitionUUID: "uuid-local-2", PartitionType: blkid.CreatingPartitionType}
	zeroingLocalSlot := meshstorv1.MeshStorVolumePartition{NodeID: tNodeLocal, PartitionUUID: zeroingLocal.PartitionUUID, State: k8s.StateCreating}
	cases := []struct {
		name             string
		remotes          []meshstorv1.MeshStorVolumePartition
		connected        []blkid.DeviceInfo
		withoutLocalCopy bool
		// moreLocalSlots follow this node's slot zeroed two minutes ago.
		moreLocalSlots   []meshstorv1.MeshStorVolumePartition
		localPartitions  []blkid.DeviceInfo
		formatted        bool
		wantWholeTimeout bool
	}{
		{name: "remote copy still zeroing", remotes: []meshstorv1.MeshStorVolumePartition{zeroingRemote}},
		{name: "remote copy requested long ago", remotes: []meshstorv1.MeshStorVolumePartition{requestedLongAgo}},
		{
			name:      "one remote copy connected, the other still zeroing",
			remotes:   []meshstorv1.MeshStorVolumePartition{zeroingRemote, zeroedThird},
			connected: []blkid.DeviceInfo{thirdDevice},
		},
		{name: "remote copy zeroed but not connected", remotes: []meshstorv1.MeshStorVolumePartition{zeroedRemote}, wantWholeTimeout: true},
		{name: "formatted volume", remotes: []meshstorv1.MeshStorVolumePartition{syncedRemote}, formatted: true, wantWholeTimeout: true},
		{name: "formatted volume, remote copy requested long ago", remotes: []meshstorv1.MeshStorVolumePartition{requestedLongAgo}, formatted: true, wantWholeTimeout: true},
		{name: "node without a local copy", remotes: []meshstorv1.MeshStorVolumePartition{zeroingRemote}, withoutLocalCopy: true, wantWholeTimeout: true},
		{
			name:             "second local column still zeroing",
			remotes:          []meshstorv1.MeshStorVolumePartition{zeroingRemote},
			moreLocalSlots:   []meshstorv1.MeshStorVolumePartition{zeroingLocalSlot},
			localPartitions:  []blkid.DeviceInfo{zeroedLocal, zeroingLocal},
			wantWholeTimeout: true,
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			shrinkTimeoutForTest(t)
			volumeCR := newRemoteCR()
			volumeCR.Status.Partitions[0].State = k8s.StateCreated
			volumeCR.Status.Partitions[0].UpdatedAt = &metav1.Time{Time: time.Now().Add(-2 * time.Minute)}
			volumeCR.Status.Partitions = volumeCR.Status.Partitions[:1]
			if testCase.withoutLocalCopy {
				volumeCR.Status.Partitions = nil
			}
			volumeCR.Status.Partitions = append(volumeCR.Status.Partitions, testCase.moreLocalSlots...)
			for _, remote := range testCase.remotes {
				if remote.UpdatedAt == nil {
					// Stamped within the timeout: a node zeroing its copy stamps it all the time.
					remote.UpdatedAt = &metav1.Time{Time: time.Now()}
				}
				volumeCR.Status.Partitions = append(volumeCR.Status.Partitions, remote)
			}
			if testCase.formatted {
				volumeCR.Spec.FormattedAt = &metav1.Time{Time: time.Now().Add(-time.Hour)}
			}
			patches := gomonkey.NewPatches()
			patches.ApplyFunc(devicecache.Invalidate, func(_ context.Context) {})
			patches.ApplyFunc(time.Sleep, func(_ time.Duration) {})
			connectCalls := 0
			patches.ApplyFunc(ConnectRemotePartitions,
				func(_ context.Context, _ []meshstorv1.MeshStorVolume, _ string, _ map[string]nodeinfo.NodeInfo, _ nvmeof.AuthenticationKeys,
				) ([]blkid.DeviceInfo, []blkid.DeviceInfo, error) {
					connectCalls++

					return testCase.connected, nil, nil
				})
			t.Cleanup(patches.Reset)

			started := time.Now()
			empty, _, gotCR := WaitForPartitionsConnected(context.Background(), &fakeVolumeGetter{volume: volumeCR}, "vol", tNodeLocal,
				map[string]nodeinfo.NodeInfo{tNodeRemote: {Ready: true}, thirdNodeID: {Ready: true}}, testAuthenticationSecret, testCase.localPartitions, PartitionConnectionTimeout)
			waited := time.Since(started)
			if gotCR == nil {
				t.Fatal("expected non-nil CR")
			}
			if len(empty) != len(testCase.connected) {
				t.Errorf("the wait returned %d connected copies, want %d", len(empty), len(testCase.connected))
			}
			if testCase.wantWholeTimeout && waited < PartitionConnectionTimeout {
				t.Errorf("the wait returned after %v, want the whole timeout (%v)", waited, PartitionConnectionTimeout)
			}
			if !testCase.wantWholeTimeout && connectCalls != 1 {
				t.Errorf("ConnectRemotePartitions calls = %d, want 1: the copy's time ran out before the wait began", connectCalls)
			}
		})
	}
}

// A zeroed remote copy connects once its node has exported it to this node,
// which takes that node's next reconcile pass after this node claimed the
// volume. The wait polls for it however long ago this node's copy was zeroed.
//
//nolint:paralleltest // gomonkey patches global functions
func TestWaitForPartitionsConnected_WaitsForAZeroedCopyToConnect(t *testing.T) {
	volumeCR := newRemoteCR()
	volumeCR.Status.Partitions[0].State = k8s.StateCreated
	volumeCR.Status.Partitions[0].UpdatedAt = &metav1.Time{Time: time.Now().Add(-20 * time.Minute)}
	volumeCR.Status.Partitions[1].State = k8s.StateCreated
	volumeCR.Status.Partitions[1].UpdatedAt = &metav1.Time{Time: time.Now().Add(-20 * time.Minute)}
	patches := gomonkey.NewPatches()
	patches.ApplyFunc(devicecache.Invalidate, func(_ context.Context) {})
	patches.ApplyFunc(time.Sleep, func(_ time.Duration) {})
	connectCalls := 0
	patches.ApplyFunc(ConnectRemotePartitions,
		func(_ context.Context, _ []meshstorv1.MeshStorVolume, _ string, _ map[string]nodeinfo.NodeInfo, _ nvmeof.AuthenticationKeys,
		) ([]blkid.DeviceInfo, []blkid.DeviceInfo, error) {
			connectCalls++
			if connectCalls < 3 {
				return nil, nil, nil
			}

			return []blkid.DeviceInfo{remoteDevice}, nil, nil
		})
	t.Cleanup(patches.Reset)

	empty, _, gotCR := WaitForPartitionsConnected(context.Background(), &fakeVolumeGetter{volume: volumeCR}, "vol", tNodeLocal,
		map[string]nodeinfo.NodeInfo{tNodeRemote: {Ready: true}}, testAuthenticationSecret, nil, PartitionConnectionTimeout)
	if gotCR == nil {
		t.Fatal("expected non-nil CR")
	}
	if connectCalls != 3 || len(empty) != 1 {
		t.Errorf("ConnectRemotePartitions calls = %d with %d copies connected, want 3 calls and the copy", connectCalls, len(empty))
	}
}

// A copy requested after this node's copy was zeroed gets the timeout from
// its request, and keeps it once its node has carved the partition and the
// slot reads Creating, stamped by that node.
//
//nolint:paralleltest // gomonkey patches global functions
func TestWaitForPartitionsConnected_GivesACopyRequestedAfterTheLocalZeroItsTimeout(t *testing.T) {
	shrinkTimeoutForTest(t)
	volumeCR := newRemoteCR()
	volumeCR.Status.Partitions[0].State = k8s.StateCreated
	volumeCR.Status.Partitions[0].UpdatedAt = &metav1.Time{Time: time.Now().Add(-2 * time.Minute)}
	volumeCR.Status.Partitions[1] = meshstorv1.MeshStorVolumePartition{NodeID: tNodeRemote, State: k8s.StateRequested}
	getter := &fakeVolumeGetter{volume: volumeCR}
	patches := gomonkey.NewPatches()
	patches.ApplyFunc(devicecache.Invalidate, func(_ context.Context) {})
	patches.ApplyFunc(time.Sleep, func(_ time.Duration) {})
	connectCalls := 0
	patches.ApplyFunc(ConnectRemotePartitions,
		func(_ context.Context, _ []meshstorv1.MeshStorVolume, _ string, _ map[string]nodeinfo.NodeInfo, _ nvmeof.AuthenticationKeys,
		) ([]blkid.DeviceInfo, []blkid.DeviceInfo, error) {
			connectCalls++
			if connectCalls == 1 {
				// The remote node carved the partition and started its zero:
				// every later poll reads the slot Creating.
				carvedCR := volumeCR.DeepCopy()
				carvedCR.Status.Partitions[1].State = k8s.StateCreating
				carvedCR.Status.Partitions[1].PartitionUUID = "uuid-remote"
				carvedCR.Status.Partitions[1].UpdatedAt = &metav1.Time{Time: time.Now()}
				getter.volume = carvedCR
			}

			return nil, nil, nil
		})
	t.Cleanup(patches.Reset)

	volumeCR.Status.Partitions[1].UpdatedAt = &metav1.Time{Time: time.Now()}
	_, _, gotCR := WaitForPartitionsConnected(context.Background(), getter, "vol", tNodeLocal,
		map[string]nodeinfo.NodeInfo{tNodeRemote: {Ready: true}}, testAuthenticationSecret, nil, PartitionConnectionTimeout)
	if gotCR == nil {
		t.Fatal("expected non-nil CR")
	}
	// The second poll is the first to read the slot Creating: a wait that
	// forgot the request would return there.
	if connectCalls <= 2 {
		t.Errorf("the wait returned after %d connect attempts, want it to poll on for the copy's timeout (%v) from its request", connectCalls, PartitionConnectionTimeout)
	}
}

// A local partition of a new array whose zeroing worker is still registered
// is a member to come: the wait polls until the worker is gone, as it does
// for a remote member still zeroing. A formatted volume starts without it.
//
//nolint:paralleltest // gomonkey patches global functions
func TestWaitForPartitionsConnected_WaitsForALocalZeroingWorker(t *testing.T) {
	cases := []struct {
		name             string
		formatted        bool
		wantConnectCalls int
	}{
		{name: "new array", wantConnectCalls: 3},
		{name: "formatted volume", formatted: true, wantConnectCalls: 1},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			volumeCR := newRemoteCR()
			if testCase.formatted {
				volumeCR.Spec.FormattedAt = &metav1.Time{Time: time.Now().Add(-time.Hour)}
			}
			local := blkid.DeviceInfo{Name: "nvme0n1p1", ParentName: "nvme0n1", PartitionUUID: "uuid-local", PartitionType: blkid.CreatingPartitionType}
			zeroingJobsMutex.Lock()
			zeroingJobs[local.PartitionUUID] = &zeroingJob{done: make(chan struct{})}
			zeroingJobsMutex.Unlock()
			t.Cleanup(func() {
				zeroingJobsMutex.Lock()
				delete(zeroingJobs, local.PartitionUUID)
				zeroingJobsMutex.Unlock()
			})
			patches := gomonkey.NewPatches()
			patches.ApplyFunc(devicecache.Invalidate, func(_ context.Context) {})
			patches.ApplyFunc(time.Sleep, func(_ time.Duration) {})
			connectCalls := 0
			patches.ApplyFunc(ConnectRemotePartitions,
				func(_ context.Context, _ []meshstorv1.MeshStorVolume, _ string, _ map[string]nodeinfo.NodeInfo, _ nvmeof.AuthenticationKeys,
				) ([]blkid.DeviceInfo, []blkid.DeviceInfo, error) {
					connectCalls++
					if connectCalls == 3 {
						// The worker finished: it unregistered itself.
						zeroingJobsMutex.Lock()
						delete(zeroingJobs, local.PartitionUUID)
						zeroingJobsMutex.Unlock()
					}

					return nil, []blkid.DeviceInfo{remoteDevice}, nil
				})
			t.Cleanup(patches.Reset)

			_, _, gotCR := WaitForPartitionsConnected(context.Background(), &fakeVolumeGetter{volume: volumeCR}, "vol", tNodeLocal,
				map[string]nodeinfo.NodeInfo{tNodeRemote: {Ready: true}}, testAuthenticationSecret, []blkid.DeviceInfo{local}, PartitionConnectionTimeout)
			if gotCR == nil {
				t.Fatal("expected non-nil CR")
			}
			if connectCalls != testCase.wantConnectCalls {
				t.Errorf("ConnectRemotePartitions calls = %d, want %d", connectCalls, testCase.wantConnectCalls)
			}
		})
	}
}

// The wait's log lines name remote partitions only when the wait ran out on
// them. A wait that ran out on this node's own partitions still zeroing says
// so: such a volume may have no remote partition at all.
//
//nolint:funlen,paralleltest // table-driven test; gomonkey patches global functions, and the timeout is package-level
func TestWaitForPartitionsConnected_LogNamesWhatItWaitedFor(t *testing.T) {
	const (
		localZeroingTimeout = "timed out waiting for local partitions to finish zeroing"
		remoteTimeout       = "timed out waiting for remote partitions, proceeding with available partitions"
	)
	cases := []struct {
		name      string
		cancelled bool
		// hasRemote gives the volume a remote partition. It is connected in the
		// first connectedPolls polls and gone in the later ones.
		hasRemote       bool
		connectedPolls  int
		wantWarning     string
		wantRemoteNamed bool
	}{
		{name: "no remote partition, local partition zeroing", wantWarning: localZeroingTimeout},
		{name: "remote partition never connected", hasRemote: true, wantWarning: remoteTimeout, wantRemoteNamed: true},
		{name: "remote partition lost during the local zero", hasRemote: true, connectedPolls: 1, wantWarning: remoteTimeout, wantRemoteNamed: true},
		{name: "call cancelled", cancelled: true, wantWarning: "context cancelled during partition connection wait"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			shrinkTimeoutForTest(t)
			volumeCR := newRemoteCR()
			volumeCR.Status.Partitions[0].State = k8s.StateCreating
			if !testCase.hasRemote {
				volumeCR.Status.Partitions = volumeCR.Status.Partitions[:1]
			}
			local := blkid.DeviceInfo{Name: "nvme0n1p1", ParentName: "nvme0n1", PartitionUUID: "uuid-local", PartitionType: blkid.CreatingPartitionType}
			zeroingJobsMutex.Lock()
			zeroingJobs[local.PartitionUUID] = &zeroingJob{done: make(chan struct{})}
			zeroingJobsMutex.Unlock()
			t.Cleanup(func() {
				zeroingJobsMutex.Lock()
				delete(zeroingJobs, local.PartitionUUID)
				zeroingJobsMutex.Unlock()
			})
			var logged []string
			record := func(_ context.Context, message string, _ ...any) {
				logged = append(logged, message)
			}
			patches := gomonkey.NewPatches()
			patches.ApplyFunc(csilog.LogInfoS, record)
			patches.ApplyFunc(csilog.LogWarningS, record)
			patches.ApplyFunc(devicecache.Invalidate, func(_ context.Context) {})
			connectCalls := 0
			patches.ApplyFunc(ConnectRemotePartitions,
				func(_ context.Context, _ []meshstorv1.MeshStorVolume, _ string, _ map[string]nodeinfo.NodeInfo, _ nvmeof.AuthenticationKeys,
				) ([]blkid.DeviceInfo, []blkid.DeviceInfo, error) {
					connectCalls++
					if connectCalls > testCase.connectedPolls {
						return nil, nil, nil
					}

					return nil, []blkid.DeviceInfo{remoteDevice}, nil
				})
			t.Cleanup(patches.Reset)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if testCase.cancelled {
				cancel()
			}

			WaitForPartitionsConnected(ctx, &fakeVolumeGetter{volume: volumeCR}, "vol", tNodeLocal,
				map[string]nodeinfo.NodeInfo{tNodeRemote: {Ready: true}}, testAuthenticationSecret, []blkid.DeviceInfo{local}, PartitionConnectionTimeout)

			if !slices.Contains(logged, testCase.wantWarning) {
				t.Errorf("logged %q, want the line %q", logged, testCase.wantWarning)
			}
			remoteNamed := slices.ContainsFunc(logged, func(line string) bool {
				return strings.Contains(line, "remote partitions")
			})
			if remoteNamed != testCase.wantRemoteNamed {
				t.Errorf("logged %q: remote partitions named = %t, want %t", logged, remoteNamed, testCase.wantRemoteNamed)
			}
		})
	}
}

// A Secret rotated while NodeStage waits must not leave the remaining polls
// connecting with the old key: every poll reads the keys afresh.
//
//nolint:paralleltest // gomonkey patches global functions
func TestWaitForPartitionsConnected_ReadsKeysEveryPoll(t *testing.T) {
	getter := &fakeVolumeGetter{volume: newRemoteCR(), keys: tickKeys}
	patches := gomonkey.NewPatches()
	patches.ApplyFunc(devicecache.Invalidate, func(_ context.Context) {})
	patches.ApplyFunc(time.Sleep, func(_ time.Duration) {})
	var connectedWith []nvmeof.AuthenticationKeys
	patches.ApplyFunc(ConnectRemotePartitions,
		func(_ context.Context, _ []meshstorv1.MeshStorVolume, _ string, _ map[string]nodeinfo.NodeInfo, keys nvmeof.AuthenticationKeys,
		) ([]blkid.DeviceInfo, []blkid.DeviceInfo, error) {
			connectedWith = append(connectedWith, keys)
			if len(connectedWith) < 2 {
				getter.keys = rotatedKeys

				return nil, nil, nil
			}

			return nil, []blkid.DeviceInfo{remoteDevice}, nil
		})
	t.Cleanup(patches.Reset)

	_, nonEmpty, gotCR := WaitForPartitionsConnected(context.Background(), getter, "vol", tNodeLocal,
		map[string]nodeinfo.NodeInfo{tNodeRemote: {Ready: true}}, testAuthenticationSecret, nil, PartitionConnectionTimeout)
	if gotCR == nil || len(nonEmpty) != 1 {
		t.Fatalf("got CR %v, nonEmpty=%d; want the CR and the remote copy", gotCR, len(nonEmpty))
	}
	if getter.keyReads != 2 {
		t.Errorf("Secret reads = %d, want one per poll (2)", getter.keyReads)
	}
	if !slices.Equal(connectedWith, []nvmeof.AuthenticationKeys{tickKeys, rotatedKeys}) {
		t.Errorf("polls connected with %v, want the keys current at each poll", connectedWith)
	}
}

// Without readable keys no connect is attempted, neither while polling nor
// after the deadline, and NodeStage gets no CR to assemble from.
//
//nolint:paralleltest // mutates package-level timeout
func TestWaitForPartitionsConnected_NoConnectWithoutKeys(t *testing.T) {
	getter := &fakeVolumeGetter{volume: newRemoteCR(), keysErr: errAPIUnavailable}
	shrinkTimeoutForTest(t)
	patches := gomonkey.NewPatches()
	patches.ApplyFunc(devicecache.Invalidate, func(_ context.Context) {})
	patches.ApplyFunc(ConnectRemotePartitions,
		func(_ context.Context, _ []meshstorv1.MeshStorVolume, _ string, _ map[string]nodeinfo.NodeInfo, _ nvmeof.AuthenticationKeys,
		) ([]blkid.DeviceInfo, []blkid.DeviceInfo, error) {
			t.Fatal("connected remote partitions without readable keys")

			return nil, nil, nil
		})
	t.Cleanup(patches.Reset)

	empty, nonEmpty, gotCR := WaitForPartitionsConnected(context.Background(), getter, "vol", tNodeLocal,
		map[string]nodeinfo.NodeInfo{tNodeRemote: {Ready: true}}, testAuthenticationSecret, nil, PartitionConnectionTimeout)
	if gotCR != nil || empty != nil || nonEmpty != nil {
		t.Fatalf("expected (nil, nil, nil) without keys, got (%v, %v, %v)", empty, nonEmpty, gotCR)
	}
	if getter.keyReads < 2 {
		t.Errorf("Secret reads = %d, want the polls and the deadline attempt to read it", getter.keyReads)
	}
}

// importNodes places tNodeLocal and tNodeRemote on one TCP network, so the
// remote member of newRemoteCR has a path to connect over.
func importNodes() map[string]nodeinfo.NodeInfo {
	return map[string]nodeinfo.NodeInfo{
		tNodeLocal:  {NodeID: tNodeLocal, TCPAddresses: "10.0.0.1", Ready: true},
		tNodeRemote: {NodeID: tNodeRemote, TCPAddresses: "10.0.0.2", Ready: true},
	}
}

// patchImportScan stubs the scans ImportPartitions starts from: nothing is
// connected yet and no NVMe-oF device is present.
func patchImportScan(t *testing.T) *gomonkey.Patches {
	t.Helper()
	patches := gomonkey.ApplyFunc(nvmeof.ListConnectedSubsystems, func() (map[string]string, error) { return map[string]string{}, nil })
	patches.ApplyFunc(devicecache.GetDevices, func(_ context.Context) ([]blkid.DeviceInfo, error) { return nil, nil })
	t.Cleanup(patches.Reset)

	return patches
}

// A tick without keys leaves unconnected remotes alone: a connect could not
// authenticate, and the next tick with keys connects them.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestImportPartitions_SkipsConnectWithoutKeys(t *testing.T) {
	patches := patchImportScan(t)
	patches.ApplyFunc(nvmeof.Connect, func(_ context.Context, _, _, _, _, _ string, _ nvmeof.AuthenticationKeys) error {
		t.Fatal("connected without keys")

		return nil
	})

	err := ImportPartitions(context.Background(), []meshstorv1.MeshStorVolume{*newRemoteCR()}, tNodeLocal, importNodes(), nvmeof.AuthenticationKeys{})
	if err != nil {
		t.Fatalf("ImportPartitions() err = %v", err)
	}
}

// The stale-controller path disconnects and connects again; that second
// connect must authenticate with the tick's keys too.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestImportPartitions_StaleReconnectCarriesKeys(t *testing.T) {
	patches := patchImportScan(t)
	var connectedWith []nvmeof.AuthenticationKeys
	patches.ApplyFunc(nvmeof.Connect, func(_ context.Context, _, _, _, _, _ string, keys nvmeof.AuthenticationKeys) error {
		connectedWith = append(connectedWith, keys)
		if len(connectedWith) == 1 {
			return errAlreadyConnected
		}

		return nil
	})
	patches.ApplyFunc(nvmeof.Disconnect, func(_ context.Context, _ string) error { return nil })
	patches.ApplyFunc(time.Sleep, func(_ time.Duration) {})

	err := ImportPartitions(context.Background(), []meshstorv1.MeshStorVolume{*newRemoteCR()}, tNodeLocal, importNodes(), tickKeys)
	if err != nil {
		t.Fatalf("ImportPartitions() err = %v", err)
	}
	if !slices.Equal(connectedWith, []nvmeof.AuthenticationKeys{tickKeys, tickKeys}) {
		t.Fatalf("connects carried %v, want the tick's keys on the first connect and on the reconnect", connectedWith)
	}
}

// The device scan is taken again after the import step only when a connect
// or a reconnect may have added NVMe-oF block devices; with every remote
// already connected, or after a connect that failed, the scan the import step
// started from still lists every device.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestConnectRemotePartitions_ScansAgainOnlyAfterAConnect(t *testing.T) {
	testCases := []struct {
		name        string
		subsystems  map[string]string
		connectErrs []error
		wantScans   int
	}{
		{name: "remote_already_connected", subsystems: map[string]string{nvmeof.SubsystemQualifiedName("tcp", tNodeRemote, tNodeLocal): "nvme1"}, wantScans: 1},
		{name: "connect_failed", subsystems: map[string]string{}, connectErrs: []error{errRefused}, wantScans: 1},
		{name: "connected", subsystems: map[string]string{}, connectErrs: []error{nil}, wantScans: 2},
		{name: "stale_controller_reconnected", subsystems: map[string]string{}, connectErrs: []error{errAlreadyConnected, nil}, wantScans: 2},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			scans := 0
			connects := 0
			patches := gomonkey.ApplyFunc(blkid.ProcessAllDevices, func(_ context.Context) ([]blkid.DeviceInfo, error) {
				scans++

				return nil, nil
			})
			t.Cleanup(patches.Reset)
			patches.ApplyFunc(nvmeof.ListConnectedSubsystems, func() (map[string]string, error) { return testCase.subsystems, nil })
			patches.ApplyFunc(nvmeof.Connect, func(_ context.Context, _, _, _, _, _ string, _ nvmeof.AuthenticationKeys) error {
				if connects == len(testCase.connectErrs) {
					t.Fatalf("connect %d, want %d", connects+1, len(testCase.connectErrs))
				}
				connects++

				return testCase.connectErrs[connects-1]
			})
			patches.ApplyFunc(nvmeof.Disconnect, func(_ context.Context, _ string) error { return nil })
			patches.ApplyFunc(time.Sleep, func(_ time.Duration) {})

			ctx := devicecache.NewContext(context.Background())
			_, _, err := ConnectRemotePartitions(ctx, []meshstorv1.MeshStorVolume{*newRemoteCR()}, tNodeLocal, importNodes(), tickKeys)
			if err != nil {
				t.Fatalf("ConnectRemotePartitions() err = %v", err)
			}
			if connects != len(testCase.connectErrs) {
				t.Fatalf("connects = %d, want %d", connects, len(testCase.connectErrs))
			}
			if scans != testCase.wantScans {
				t.Fatalf("device scans = %d, want %d", scans, testCase.wantScans)
			}
		})
	}
}

func TestIsAwaitedRemotePartition(t *testing.T) {
	t.Parallel()

	nodes := map[string]nodeinfo.NodeInfo{
		tNodeLocal:      {NodeID: tNodeLocal, Ready: true},
		tNodeRemote:     {NodeID: tNodeRemote, Ready: true},
		"node-notready": {NodeID: "node-notready"},
	}
	tests := []struct {
		name      string
		partition meshstorv1.MeshStorVolumePartition
		want      bool
	}{
		{name: "this node's own partition", partition: meshstorv1.MeshStorVolumePartition{NodeID: tNodeLocal, State: k8s.StateCreated}},
		{name: "Replacing partition on a Ready node", partition: meshstorv1.MeshStorVolumePartition{NodeID: tNodeRemote, State: k8s.StateReplacing}},
		{name: "Deleting partition on a Ready node", partition: meshstorv1.MeshStorVolumePartition{NodeID: tNodeRemote, State: k8s.StateDeleting}},
		{name: "Unknown partition on a Ready node", partition: meshstorv1.MeshStorVolumePartition{NodeID: tNodeRemote, State: k8s.StateUnknown}},
		{name: "partition on a NotReady node", partition: meshstorv1.MeshStorVolumePartition{NodeID: "node-notready", State: k8s.StateCreated}},
		{name: "partition on an unknown node", partition: meshstorv1.MeshStorVolumePartition{NodeID: "node-gone", State: k8s.StateCreated}},
		{name: "partition on a Ready remote node", partition: meshstorv1.MeshStorVolumePartition{NodeID: tNodeRemote, State: k8s.StateCreated}, want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got := isAwaitedRemotePartition(tt.partition, tNodeLocal, nodes)
			if got != tt.want {
				t.Fatalf("isAwaitedRemotePartition() = %v, want %v", got, tt.want)
			}
		})
	}
}

// A connected partition the wait does not wait for (a Replacing leftover, or
// one on a node that is not Ready) must not stand in for an awaited partition
// still missing: the wait matches partitions, it does not count them.
//
//nolint:paralleltest // gomonkey patches global functions
func TestWaitForPartitionsConnected_AnUnawaitedPartitionDoesNotStandInForAMissingOne(t *testing.T) {
	const uuidLeftover = "77777701-eeee-44a4-9b2a-07d927c803a7"
	testCases := []struct {
		name          string
		leftoverState string
		leftoverReady bool
	}{
		{name: "replacing leftover on a Ready node", leftoverState: k8s.StateReplacing, leftoverReady: true},
		{name: "synced partition on a node that is not Ready", leftoverState: k8s.StateSynced, leftoverReady: false},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			volumeCR := gateVolumeCR(1, 1)
			volumeCR.Status.Partitions = append(volumeCR.Status.Partitions, meshstorv1.MeshStorVolumePartition{
				NodeID: "node-leftover", NVMEoFNamespaceID: 3, State: testCase.leftoverState, PartitionUUID: uuidLeftover,
			})
			leftover := candidateWithUUID(uuidLeftover)
			patches := gomonkey.NewPatches()
			patches.ApplyFunc(devicecache.Invalidate, func(_ context.Context) {})
			patches.ApplyFunc(time.Sleep, func(_ time.Duration) {})
			connectCalls := 0
			patches.ApplyFunc(ConnectRemotePartitions,
				func(_ context.Context, _ []meshstorv1.MeshStorVolume, _ string, _ map[string]nodeinfo.NodeInfo, _ nvmeof.AuthenticationKeys,
				) ([]blkid.DeviceInfo, []blkid.DeviceInfo, error) {
					connectCalls++
					if connectCalls < 3 {
						return nil, []blkid.DeviceInfo{leftover}, nil
					}

					return nil, []blkid.DeviceInfo{leftover, candidateWithUUID(uuidB)}, nil
				})
			t.Cleanup(patches.Reset)

			nodes := map[string]nodeinfo.NodeInfo{"node-other": {Ready: true}, "node-leftover": {Ready: testCase.leftoverReady}}
			_, nonEmpty, gotCR := WaitForPartitionsConnected(context.Background(), &fakeVolumeGetter{volume: volumeCR}, volumeCR.Name, "node-this",
				nodes, testAuthenticationSecret, nil, PartitionConnectionTimeout)
			if gotCR == nil {
				t.Fatal("expected non-nil CR")
			}
			if !slices.ContainsFunc(nonEmpty, func(device blkid.DeviceInfo) bool { return device.PartitionUUID == uuidB }) {
				t.Fatalf("nonEmpty = %v, want the awaited remote partition: the wait returned after %d polls, counting the leftover in its place", nonEmpty, connectCalls)
			}
		})
	}
}

// A connect to a node that does not answer takes about 3 s, so ten partitions
// there would use up a repair pass before a healthy node listed after them gets
// its turn: such a node is tried once. A node that answers is connected again for
// its next partition, as the rescan that follows gives the kernel time to list
// its partitions before the device scan.
//
//nolint:paralleltest,funlen // gomonkey patches process-global state; two cases with their stubs
func TestImportPartitions_TriesASilentNodeOnce(t *testing.T) {
	const nodeHealthy = "node-healthy"
	nodes := importNodes()
	nodes[nodeHealthy] = nodeinfo.NodeInfo{NodeID: nodeHealthy, Ready: true, TCPAddresses: "10.0.0.3"}
	silentAddress, healthyAddress := nodes[tNodeRemote].TCPAddresses, nodes[nodeHealthy].TCPAddresses
	testCases := []struct {
		stripeWidth   int
		wantAddresses []string
		wantRescans   int
	}{
		{stripeWidth: 1, wantAddresses: []string{silentAddress, healthyAddress}},
		{stripeWidth: 2, wantAddresses: []string{silentAddress, healthyAddress, healthyAddress}, wantRescans: 1},
	}
	for _, testCase := range testCases {
		t.Run(fmt.Sprintf("stripeWidth %d", testCase.stripeWidth), func(t *testing.T) {
			volumeCRs := make([]meshstorv1.MeshStorVolume, 0, 11)
			for index := range 11 {
				volumeCR := meshstorv1.MeshStorVolume{}
				volumeCR.Name = fmt.Sprintf("pvc-%d", index)
				volumeCR.Status.NodeName = tNodeLocal
				remoteNodeID := tNodeRemote
				if index == 10 {
					remoteNodeID = nodeHealthy
				}
				for column := range testCase.stripeWidth {
					volumeCR.Status.Partitions = append(volumeCR.Status.Partitions, meshstorv1.MeshStorVolumePartition{
						NodeID: remoteNodeID, PartitionUUID: fmt.Sprintf("uuid-%d-%d", index, column), State: k8s.StateMissing,
					})
				}
				volumeCRs = append(volumeCRs, volumeCR)
			}
			var connectedAddresses []string
			rescans := 0
			subsystems := map[string]string{}
			patches := patchImportScan(t)
			patches.ApplyFunc(nvmeof.ListConnectedSubsystems, func() (map[string]string, error) { return maps.Clone(subsystems), nil })
			patches.ApplyFunc(nvmeof.RescanSubsystem, func(_ string) error {
				rescans++

				return nil
			})
			patches.ApplyFunc(nvmeof.Connect, func(_ context.Context, _, subsystemNQN, _, remoteAddress, _ string, _ nvmeof.AuthenticationKeys) error {
				connectedAddresses = append(connectedAddresses, remoteAddress)
				if remoteAddress == silentAddress {
					return errRefused
				}
				if len(subsystems) > 0 {
					return errAlreadyConnected
				}
				subsystems[subsystemNQN] = "nvme7"

				return nil
			})

			err := ImportPartitions(context.Background(), volumeCRs, tNodeLocal, nodes, tickKeys)
			if err != nil {
				t.Fatalf("ImportPartitions() err = %v", err)
			}
			if !slices.Equal(connectedAddresses, testCase.wantAddresses) {
				t.Fatalf("connects went to %v, want %v", connectedAddresses, testCase.wantAddresses)
			}
			if rescans != testCase.wantRescans {
				t.Fatalf("rescans = %d, want %d", rescans, testCase.wantRescans)
			}
		})
	}
}
