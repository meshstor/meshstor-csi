// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package csidriver //nolint:testpackage // it tests internal functions

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/volume"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

// errPublishHealStarted ends a publish at the self-heal's assembly.
var errPublishHealStarted = errors.New("self-heal assembly reached")

// publishOwnerFixture is a publish of a volume whose staging path holds a
// healthy, mounted md array until the stop runs, with owner as
// status.nodeName and nodes as the cluster's Nodes. steps records the stop of this node's md arrays of an
// earlier ownership, the claim, the self-heal's assembly and the bind, in
// call order; the stop answers stopErr. With published set, the target already
// holds a bind of the staging mount. With unstaged set, no md array runs and
// nothing is mounted at the staging path from the start. connectionTimeout is
// the wait for remote partitions the self-heal was given.
type publishOwnerFixture struct {
	owner     string
	nodes     map[string]corev1.Node
	published bool
	unstaged  bool
	stopErr   error
	steps     []string

	connectionTimeout time.Duration
}

//nolint:funlen // one flat list of patches
func (fixture *publishOwnerFixture) publish(t *testing.T) error {
	t.Helper()
	savedTimeout, savedPollInterval := ownerReleaseTimeout, ownerReleasePollInterval
	ownerReleaseTimeout, ownerReleasePollInterval = 20*time.Millisecond, time.Millisecond
	t.Cleanup(func() { ownerReleaseTimeout, ownerReleasePollInterval = savedTimeout, savedPollInterval })

	step := func(name string) { fixture.steps = append(fixture.steps, name) }
	patches := gomonkey.ApplyMethodFunc(&k8s.Client{}, "GetVolume",
		func(_ context.Context, _ string) (*meshstorv1.MeshStorVolume, error) {
			return &meshstorv1.MeshStorVolume{ObjectMeta: metav1.ObjectMeta{Name: stageVolumeID}, Status: meshstorv1.MeshStorVolumeStatus{NodeName: fixture.owner}}, nil
		})
	patches.ApplyMethodFunc(&k8s.Client{}, "GetNode",
		func(_ context.Context, nodeID string) (corev1.Node, error) { return fixture.nodes[nodeID], nil })
	patches.ApplyMethodFunc(&k8s.Client{}, "UpdateVolumeNodeName",
		func(_ context.Context, _ string, _ string) error {
			step("claim")

			return nil
		})
	patches.ApplyFunc(volume.StopStaleMDDevicesForVolume,
		func(_ context.Context, _ *k8s.Client, _ string, _ string, _ string) error {
			step("stop")

			return fixture.stopErr
		})
	patches.ApplyFunc(volume.IsBindMountedFromSource, func(string, string) (bool, error) { return fixture.published, nil })
	patches.ApplyFunc(volume.IsReadOnlyMountedTargetPath, func(string) (bool, error) { return false, nil })
	stopped := func() bool {
		return fixture.unstaged || slices.Contains(fixture.steps, "stop") && fixture.stopErr == nil
	}
	patches.ApplyFunc(volume.IsMountedTargetPath, func(string) (string, error) {
		if stopped() {
			return "", nil
		}

		return "/dev/md101", nil
	})
	patches.ApplyFunc(volume.FindMDDeviceByVolumeID, func(context.Context, string) (*blkid.DeviceInfo, error) {
		if stopped() {
			return nil, volume.ErrMDDeviceNotFound
		}

		return &blkid.DeviceInfo{Name: "md101"}, nil
	})
	patches.ApplyFunc(volume.CheckNoOtherPodStays, func(context.Context, *k8s.Client, string, string, string) error { return nil })
	patches.ApplyFunc(volume.ReassembleMDDevice, func(_ context.Context, _ *k8s.Client, _ string, _ string, _ types.NamespacedName, connectionTimeout time.Duration) (string, error) {
		step("assemble")
		fixture.connectionTimeout = connectionTimeout

		return "", errPublishHealStarted
	})
	patches.ApplyFunc(volume.BindMount, func(context.Context, string, string, bool) error {
		step("bind")

		return nil
	})
	t.Cleanup(patches.Reset)

	request := publishRequest(t, false)
	request.VolumeId = stageVolumeID
	_, err := (&nodeServer{k8sClient: &k8s.Client{}, nodeID: stageNodeID}).NodePublishVolume(context.Background(), request)

	return err
}

// The owner's staging mount holds the md array it assembled: it is bound.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestPublishBindsTheStagingMountOfAVolumeItOwns(t *testing.T) {
	fixture := &publishOwnerFixture{owner: stageNodeID}
	err := fixture.publish(t)
	if err != nil {
		t.Fatalf("publish failed: %v", err)
	}
	if !slices.Equal(fixture.steps, []string{"bind"}) {
		t.Fatalf("steps = %v, want the bind alone", fixture.steps)
	}
}

// kubelet still counts the volume staged on a node that lost it (it never
// restarted, so it publishes without a new stage). The staging mount there
// holds an md array of an earlier ownership and is never bound: the publish
// stops it, claims the volume and heals the staging like a stage, which
// assembles anew under the assembly rule.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestPublishStopsAndClaimsBeforeHealingAVolumeItDoesNotOwn(t *testing.T) {
	cases := []struct {
		name  string
		owner string
		nodes map[string]corev1.Node
	}{
		{name: "unowned", owner: ""},
		{name: "owner NotReady", owner: stagePreviousOwner, nodes: map[string]corev1.Node{stagePreviousOwner: previousOwnerNode(corev1.ConditionFalse)}},
		{name: "owner absent", owner: stagePreviousOwner, nodes: map[string]corev1.Node{}},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			fixture := &publishOwnerFixture{owner: testCase.owner, nodes: testCase.nodes}
			err := fixture.publish(t)
			if !errors.Is(err, errPublishHealStarted) {
				t.Fatalf("publish did not go on to the self-heal; err = %v", err)
			}
			if !slices.Equal(fixture.steps, []string{"stop", "claim", "assemble"}) {
				t.Fatalf("steps = %v, want stop, claim, assemble and no bind", fixture.steps)
			}
		})
	}
}

// A publish that claims the volume waits for remote partitions as long as a
// stage does: their nodes take them away from the previous owner only after the
// claim, and one that comes too late is quarantined. On the node that owned the
// volume already they are exported to it, so a partition that never comes holds
// the pod for the shorter time.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestPublishWaitsForAHandOverOnlyWhenItClaimsTheVolume(t *testing.T) {
	cases := []struct {
		name  string
		owner string
		nodes map[string]corev1.Node
		want  time.Duration
	}{
		{name: "owned by this node", owner: stageNodeID, want: 30 * time.Second},
		{name: "unowned", owner: "", want: 90 * time.Second},
		{name: "owner NotReady", owner: stagePreviousOwner, nodes: map[string]corev1.Node{stagePreviousOwner: previousOwnerNode(corev1.ConditionFalse)}, want: 90 * time.Second},
		{name: "owner absent", owner: stagePreviousOwner, nodes: map[string]corev1.Node{}, want: 90 * time.Second},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			fixture := &publishOwnerFixture{owner: testCase.owner, nodes: testCase.nodes, unstaged: true}
			err := fixture.publish(t)
			if !errors.Is(err, errPublishHealStarted) {
				t.Fatalf("publish did not go on to the self-heal; err = %v", err)
			}
			if fixture.connectionTimeout != testCase.want {
				t.Fatalf("the self-heal waits %v for remote partitions, want %v", fixture.connectionTimeout, testCase.want)
			}
		})
	}
}

// While a pod still uses the md array of an earlier ownership, the publish
// claims and binds nothing and answers Unavailable; kubelet retries.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestPublishRefusesWhileAnMDArrayOfAnEarlierOwnershipServesAPod(t *testing.T) {
	fixture := &publishOwnerFixture{owner: "", stopErr: volume.ErrStaleMDDeviceServesPod}
	err := fixture.publish(t)
	want := "Volume cannot be mounted yet: " + volume.ErrStaleMDDeviceServesPod.Error()
	if status.Code(err) != codes.Unavailable || status.Convert(err).Message() != want {
		t.Fatalf("want Unavailable with %q, got %v", want, err)
	}
	if !slices.Equal(fixture.steps, []string{"stop"}) {
		t.Fatalf("steps = %v, want the refused stop alone", fixture.steps)
	}
}

// kubelet repeats a publish whose answer it lost. When the node lost the volume
// in between, the bind at the target shows an md array of the earlier
// ownership: "already published" would start the pod on old data, so the
// publish answers Unavailable and claims nothing.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestPublishRefusesATargetBoundUnderAnEarlierOwnership(t *testing.T) {
	cases := []struct {
		name  string
		owner string
		nodes map[string]corev1.Node
	}{
		{name: "unowned", owner: ""},
		{name: "owner NotReady", owner: stagePreviousOwner, nodes: map[string]corev1.Node{stagePreviousOwner: previousOwnerNode(corev1.ConditionFalse)}},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			fixture := &publishOwnerFixture{owner: testCase.owner, nodes: testCase.nodes, published: true, stopErr: volume.ErrStaleMDDeviceServesPod}
			err := fixture.publish(t)
			if status.Code(err) != codes.Unavailable {
				t.Fatalf("want Unavailable, got %v", err)
			}
			if !slices.Equal(fixture.steps, []string{"stop"}) {
				t.Fatalf("steps = %v, want the refused stop alone", fixture.steps)
			}
		})
	}
}

// A Ready node that owns the volume is never overridden: the publish waits for
// its release like a stage, then answers Unavailable, and binds nothing.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestPublishDefersWhileALiveOwnerHoldsTheVolume(t *testing.T) {
	fixture := &publishOwnerFixture{
		owner: stagePreviousOwner,
		nodes: map[string]corev1.Node{stagePreviousOwner: previousOwnerNode(corev1.ConditionTrue)},
	}
	err := fixture.publish(t)
	if status.Code(err) != codes.Unavailable || !strings.Contains(err.Error(), stagePreviousOwner) {
		t.Fatalf("want Unavailable naming %s, got %v", stagePreviousOwner, err)
	}
	if len(fixture.steps) != 0 {
		t.Fatalf("steps = %v, want nothing done", fixture.steps)
	}
}
