// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package csidriver //nolint:testpackage // it tests internal functions

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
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
// every kubelet retry.
type ownerWaitFixture struct {
	owners  []string
	nodes   map[string]corev1.Node
	server  *nodeServer
	fetched int
	claimed bool
}

func previousOwnerNode(conditionStatus corev1.ConditionStatus) corev1.Node {
	return corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: stagePreviousOwner},
		Status:     corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: conditionStatus}}},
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
			volumeCR.Status.NodeName = fixture.owners[index]

			return volumeCR, nil
		})
	patches.ApplyMethodFunc(&k8s.Client{}, "GetNode",
		func(_ context.Context, nodeID string) (corev1.Node, error) { return fixture.nodes[nodeID], nil })
	patches.ApplyMethodFunc(&k8s.Client{}, "UpdateVolumeNodeName",
		func(_ context.Context, _ string, _ string) error {
			fixture.claimed = true

			return nil
		})
	patches.ApplyFunc(volume.FindMDDeviceByVolumeID,
		func(_ context.Context, _ string) (*blkid.DeviceInfo, error) { return nil, errNotAssembled })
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
	fixture.fetched, fixture.claimed = 0, false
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

// Without a live owner there is nothing to wait for: an unowned volume, one
// this node already owns, and one held by a Node that is absent or NotReady
// (kubelet there will never call NodeUnstage, so the claim's unexport is the
// fence) are all claimed at once, exactly as before.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestStageClaimsAtOnceWhenNoLiveOwnerHoldsTheVolume(t *testing.T) {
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
		})
	}
}
