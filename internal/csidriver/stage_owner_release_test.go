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
	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/nodeinfo"
	"github.com/meshstor/meshstor-csi/internal/volume"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

const stagePreviousOwner = "node-previous"

// errClaimed ends the Stage right after the claim: nodeinfo.ListNodes is the
// first step past it, so a Stage that fails with this error got through the
// owner-release wait, and one that fails any other way did not.
var errClaimed = errors.New("stopped after the claim")

// ownerWaitFixture drives the owner-release wait from outside: each GetVolume
// returns the next entry of owners as status.nodeName (the last one repeats)
// and GetNode answers from nodes (absent = the client's NotFound zero Node).
// The wait's durations are shrunk so a deferral takes milliseconds of wall
// time. One server takes every stage call of a test, the way one driver takes
// every kubelet retry. steps records the stop of this node's md arrays of an
// earlier ownership and the claim in call order; the stop answers stopErr.
// ownerNotReadyTimeout is the volume CR's spec value (0: the default).
type ownerWaitFixture struct {
	owners               []string
	nodes                map[string]corev1.Node
	ownerNotReadyTimeout int
	server               *nodeServer
	fetched              int
	claimed              bool
	steps                []string
	stopErr              error
}

// previousOwnerNode's Ready condition changed seven minutes ago: longer than
// Kubernetes waits before it force-detaches an unhealthy node's volumes, so a
// NotReady owner from here counts as given up.
func previousOwnerNode(conditionStatus corev1.ConditionStatus, taints ...corev1.Taint) corev1.Node {
	return corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: stagePreviousOwner},
		Spec:       corev1.NodeSpec{Taints: taints},
		Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{{
			Type: corev1.NodeReady, Status: conditionStatus, LastTransitionTime: metav1.NewTime(time.Now().Add(-7 * time.Minute)),
		}}},
	}
}

func patchOwnerWait(t *testing.T, fixture *ownerWaitFixture) {
	t.Helper()
	fixture.server = &nodeServer{k8sClient: &k8s.Client{}, nodeID: stageNodeID}

	savedTimeout, savedPollInterval := ownerReleaseTimeout, ownerReleasePollInterval
	ownerReleaseTimeout, ownerReleasePollInterval = 20*time.Millisecond, time.Millisecond
	t.Cleanup(func() { ownerReleaseTimeout, ownerReleasePollInterval = savedTimeout, savedPollInterval })

	patches := gomonkey.ApplyMethodFunc(&k8s.Client{}, "GetVolume",
		func(_ context.Context, _ string) (*meshstorv1.MeshStorVolume, error) {
			index := min(fixture.fetched, len(fixture.owners)-1)
			fixture.fetched++
			volumeCR := &meshstorv1.MeshStorVolume{}
			volumeCR.Name = stageVolumeID
			volumeCR.Spec.OwnerNotReadyTimeout = fixture.ownerNotReadyTimeout
			volumeCR.Status.NodeName = fixture.owners[index]

			return volumeCR, nil
		})
	patches.ApplyMethodFunc(&k8s.Client{}, "GetNode",
		func(_ context.Context, nodeID string) (corev1.Node, error) { return fixture.nodes[nodeID], nil })
	patches.ApplyMethodFunc(&k8s.Client{}, "UpdateVolumeNodeName",
		func(_ context.Context, _ string, _ string) error {
			fixture.claimed = true
			fixture.steps = append(fixture.steps, "claim")

			return nil
		})
	patches.ApplyFunc(volume.StopStaleMDDevicesForVolume,
		func(_ context.Context, _ *k8s.Client, _ string, _ string, _ string) error {
			fixture.steps = append(fixture.steps, "stop")

			return fixture.stopErr
		})
	patches.ApplyFunc(volume.FindMDDeviceByVolumeID,
		func(_ context.Context, _ string) (*blkid.DeviceInfo, error) { return nil, errNotAssembled })
	patches.ApplyFunc(volume.StopUnservedMDDevicesForVolume,
		func(_ context.Context, _ *k8s.Client, _ string, _ string) error { return nil })
	patches.ApplyFunc(nodeinfo.ListNodes,
		func(_ context.Context, _ *k8s.Client, _ string) (map[string]nodeinfo.NodeInfo, error) {
			return nil, errClaimed
		})
	t.Cleanup(patches.Reset)
}

// stage runs one NodeStage call as one kubelet attempt: the per-call counters
// start from zero so every call is judged on its own.
func (fixture *ownerWaitFixture) stage(t *testing.T) error {
	t.Helper()
	fixture.fetched, fixture.claimed, fixture.steps = 0, false, nil
	_, err := fixture.server.NodeStageVolume(context.Background(), stageRequest(t))

	return err
}

// A live previous owner still has the array assembled on the members this
// node and the other providers export to it. Its NodeUnstage stops that array
// BEFORE it clears status.nodeName, so an empty NodeName is the release; a
// claim written any earlier makes every exporter drop the old owner's
// namespaces on its next Probe tick, under a running array.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestStageWaitsForALiveOwnerToReleaseBeforeClaiming(t *testing.T) {
	fixture := &ownerWaitFixture{
		owners: []string{stagePreviousOwner, stagePreviousOwner, ""},
		nodes:  map[string]corev1.Node{stagePreviousOwner: previousOwnerNode(corev1.ConditionTrue)},
	}
	patchOwnerWait(t, fixture)

	err := fixture.stage(t)
	if err == nil || !strings.Contains(err.Error(), errClaimed.Error()) {
		t.Fatalf("stage did not reach the claim after the release; err = %v", err)
	}
	if fixture.fetched != 3 {
		t.Fatalf("the CR was fetched %d times, want 3: the claim must follow the release, not precede it", fixture.fetched)
	}
	if !fixture.claimed {
		t.Fatal("the volume was never claimed after the previous owner released it")
	}
}

// Only kubelet on the owner can release the volume. While the owner Node is
// Ready that release is coming, so the Stage fails closed with Unavailable
// and kubelet retries; it never claims over a Ready owner, however many
// retries it takes, the way the attach-detach controller holds a
// Multi-Attach.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestStageDefersWhileALiveOwnerStillHoldsTheVolume(t *testing.T) {
	fixture := &ownerWaitFixture{
		owners: []string{stagePreviousOwner},
		nodes:  map[string]corev1.Node{stagePreviousOwner: previousOwnerNode(corev1.ConditionTrue)},
	}
	patchOwnerWait(t, fixture)

	for call := 1; call <= 3; call++ {
		err := fixture.stage(t)
		if status.Code(err) != codes.Unavailable || !strings.Contains(err.Error(), stagePreviousOwner) {
			t.Fatalf("call %d: want Unavailable naming %s, got %v", call, stagePreviousOwner, err)
		}
		if fixture.claimed {
			t.Fatalf("call %d claimed the volume over a Ready owner", call)
		}
		if fixture.fetched < 2 {
			t.Fatalf("call %d fetched the CR %d times, want it polled until the deadline", call, fixture.fetched)
		}
	}
}

// A kubelet that stopped reporting a minute ago may be rebooting or briefly
// partitioned and may yet run NodeUnstage. Kubernetes gives such a node six
// minutes before it force-detaches its volumes; the Stage defers behind it
// for the same six minutes, exactly as behind a Ready owner.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestStageDefersWhileTheOwnerIsNotReadyForLessThanTheTimeout(t *testing.T) {
	owner := previousOwnerNode(corev1.ConditionUnknown)
	owner.Status.Conditions[0].LastTransitionTime = metav1.NewTime(time.Now().Add(-time.Minute))
	fixture := &ownerWaitFixture{
		owners: []string{stagePreviousOwner},
		nodes:  map[string]corev1.Node{stagePreviousOwner: owner},
	}
	patchOwnerWait(t, fixture)

	err := fixture.stage(t)
	if status.Code(err) != codes.Unavailable || !strings.Contains(err.Error(), stagePreviousOwner) {
		t.Fatalf("want Unavailable naming %s, got %v", stagePreviousOwner, err)
	}
	if fixture.claimed {
		t.Fatal("claimed the volume over an owner NotReady for only a minute")
	}
}

// The wait behind a NotReady owner is the volume's own ownerNotReadyTimeout:
// an owner NotReady for two minutes is given up under a one-minute value and
// still waited for under the default six minutes.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestStageWaitsOutTheVolumesOwnerNotReadyTimeout(t *testing.T) {
	cases := []struct {
		name                 string
		ownerNotReadyTimeout int
		wantClaim            bool
	}{
		{name: "one minute", ownerNotReadyTimeout: 60, wantClaim: true},
		{name: "default", ownerNotReadyTimeout: 0, wantClaim: false},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			owner := previousOwnerNode(corev1.ConditionUnknown)
			owner.Status.Conditions[0].LastTransitionTime = metav1.NewTime(time.Now().Add(-2 * time.Minute))
			fixture := &ownerWaitFixture{
				owners:               []string{stagePreviousOwner},
				nodes:                map[string]corev1.Node{stagePreviousOwner: owner},
				ownerNotReadyTimeout: testCase.ownerNotReadyTimeout,
			}
			patchOwnerWait(t, fixture)

			err := fixture.stage(t)
			if fixture.claimed != testCase.wantClaim {
				t.Fatalf("claimed = %v, want %v; err = %v", fixture.claimed, testCase.wantClaim, err)
			}
			if !testCase.wantClaim && (status.Code(err) != codes.Unavailable || !strings.Contains(err.Error(), stagePreviousOwner)) {
				t.Fatalf("want Unavailable naming %s, got %v", stagePreviousOwner, err)
			}
		})
	}
}

// Without a live owner there is nothing to wait for: an unowned volume, one
// this node already owns, and one held by a Node that is absent, NotReady for
// longer than Kubernetes waits before it force-detaches, or tainted
// out-of-service (kubelet there will never call NodeUnstage, so the claim's
// unexport is the fence) are all claimed at once, right after this node's md
// arrays of the volume, assembled under an earlier ownership, are stopped.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestStageClaimsAtOnceWhenNoLiveOwnerHoldsTheVolume(t *testing.T) {
	outOfServiceOwner := previousOwnerNode(corev1.ConditionTrue,
		corev1.Taint{Key: corev1.TaintNodeOutOfService, Effect: corev1.TaintEffectNoExecute})
	cases := []struct {
		name      string
		owner     string
		nodes     map[string]corev1.Node
		wantClaim bool
	}{
		{name: "unowned", owner: "", wantClaim: true},
		{name: "owned by this node", owner: stageNodeID, wantClaim: false},
		{name: "owner NotReady", owner: stagePreviousOwner, nodes: map[string]corev1.Node{stagePreviousOwner: previousOwnerNode(corev1.ConditionFalse)}, wantClaim: true},
		{name: "owner absent", owner: stagePreviousOwner, nodes: map[string]corev1.Node{}, wantClaim: true},
		{name: "owner tainted out-of-service", owner: stagePreviousOwner, nodes: map[string]corev1.Node{stagePreviousOwner: outOfServiceOwner}, wantClaim: true},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			fixture := &ownerWaitFixture{owners: []string{testCase.owner}, nodes: testCase.nodes}
			patchOwnerWait(t, fixture)

			err := fixture.stage(t)
			if err == nil || !strings.Contains(err.Error(), errClaimed.Error()) {
				t.Fatalf("stage did not reach the claim; err = %v", err)
			}
			if fixture.fetched != 1 {
				t.Fatalf("the CR was fetched %d times, want 1: nothing to wait for", fixture.fetched)
			}
			if fixture.claimed != testCase.wantClaim {
				t.Fatalf("claimed = %v, want %v", fixture.claimed, testCase.wantClaim)
			}
			wantSteps := []string(nil)
			if testCase.wantClaim {
				wantSteps = []string{"stop", "claim"}
			}
			if !slices.Equal(fixture.steps, wantSteps) {
				t.Fatalf("steps = %v, want %v", fixture.steps, wantSteps)
			}
		})
	}
}

// stagedArray is an md array of the volume mounted at the staging path of
// request until the fixture's stop ran.
func patchStagedArray(t *testing.T, fixture *ownerWaitFixture, request *csi.NodeStageVolumeRequest) {
	t.Helper()
	array := blkid.DeviceInfo{
		Name: stageMDDevice, MDRaidDisks: 2, MDCopies: 2,
		MDMembers: map[string]string{"nvme3n1": "in_sync"}, MDMemberSlots: map[string]int{"nvme3n1": 0},
	}
	patches := gomonkey.ApplyFunc(volume.FindMDDeviceByVolumeID,
		func(_ context.Context, _ string) (*blkid.DeviceInfo, error) {
			if slices.Contains(fixture.steps, "stop") {
				return nil, errNotAssembled
			}

			return &array, nil
		})
	patches.ApplyFunc(volume.MountPathsForDevice, func(_ string) ([]string, error) { return []string{request.GetStagingTargetPath()}, nil })
	t.Cleanup(patches.Reset)
}

// A volume staged here whose owner is empty (or another node, given up on)
// holds an md array assembled under an earlier ownership: another node may
// have taken the volume over and written it since. The stage stops that md
// array before it claims, then goes on to assemble anew; it never answers
// "already staged" from it, so the claim never adopts its old view.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestStageStopsAnMDArrayOfAnEarlierOwnershipBeforeTheClaim(t *testing.T) {
	fixture := &ownerWaitFixture{owners: []string{""}}
	patchOwnerWait(t, fixture)
	request := stageRequest(t)
	patchStagedArray(t, fixture, request)

	_, err := fixture.server.NodeStageVolume(context.Background(), request)
	if err == nil || !strings.Contains(err.Error(), errClaimed.Error()) {
		t.Fatalf("stage did not go on to a new assembly after the claim; err = %v", err)
	}
	if !slices.Equal(fixture.steps, []string{"stop", "claim"}) {
		t.Fatalf("steps = %v, want the stop before the claim", fixture.steps)
	}
}

// While a pod still uses the md array of an earlier ownership (the old pod
// kubelet is still ending), the stage claims nothing and answers Unavailable;
// kubelet retries once the pod is gone.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestStageRefusesWhileAnMDArrayOfAnEarlierOwnershipServesAPod(t *testing.T) {
	fixture := &ownerWaitFixture{owners: []string{""}, stopErr: volume.ErrStaleMDDeviceServesPod}
	patchOwnerWait(t, fixture)
	request := stageRequest(t)
	patchStagedArray(t, fixture, request)

	_, err := fixture.server.NodeStageVolume(context.Background(), request)
	want := "Volume cannot be mounted yet: " + volume.ErrStaleMDDeviceServesPod.Error()
	if status.Code(err) != codes.Unavailable || status.Convert(err).Message() != want {
		t.Fatalf("want Unavailable with %q, got %v", want, err)
	}
	if fixture.claimed {
		t.Fatal("claimed the volume while an md array of an earlier ownership serves a pod")
	}
}

// An md array this node assembled while it owns the volume is the volume: a
// stage retried on it answers "already staged" without a stop or a claim.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestStageAnswersAnAlreadyStagedVolumeItOwns(t *testing.T) {
	fixture := &ownerWaitFixture{owners: []string{stageNodeID}}
	patchOwnerWait(t, fixture)
	request := stageRequest(t)
	patchStagedArray(t, fixture, request)

	_, err := fixture.server.NodeStageVolume(context.Background(), request)
	if err != nil {
		t.Fatalf("stage of a volume staged here by its owner failed: %v", err)
	}
	if len(fixture.steps) != 0 {
		t.Fatalf("steps = %v, want neither a stop nor a claim", fixture.steps)
	}
}
