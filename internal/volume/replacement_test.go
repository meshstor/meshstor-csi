// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume //nolint:testpackage // tests unexported functions

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/mdraid"
	"github.com/meshstor/meshstor-csi/internal/nodeinfo"
	"github.com/meshstor/meshstor-csi/internal/nvmeof"
	"github.com/meshstor/meshstor-csi/internal/volumeid"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
	"github.com/meshstor/meshstor-csi/pkg/goparted"
)

// Node identifiers used by orphan-retirement tests.
const (
	testNodeA = "node-a"
	testNodeB = "node-b"
	testNodeC = "node-c"
	testNodeZ = "node-z"
)

const testRemoteNQN = "nqn.2025-12.io.meshstor:tcp:remote-node:local-node"

// Shared test fixture device names used by table-driven and integration
// tests in this file. Defined here to satisfy goconst.
const (
	testMDName       = "md0"
	testPartition0n1 = "nvme0n1p1"
	testPartition1n1 = "nvme1n1p1"
	testPartition2n1 = "nvme2n1p1"
	testPartition3n1 = "nvme3n1p1"
	testDevice2n1    = "nvme2n1"
)

// testHostOrphanUUID is the partition UUID of the workload host's stale local
// orphan used by the host-local revival tests.
const testOrphanBUUID = "uuid-b-orphan"

const testHostOrphanUUID = "77777701-c0c0-44a4-9b2a-07d927c803a7" // YY=1 (sw==1)

//nolint:funlen // table-driven test
func TestFindReplacingPartition(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		partitions []meshstorv1.MeshStorVolumePartition
		wantUUID   string
	}{
		{
			name:       "no_partitions",
			partitions: nil,
			wantUUID:   "",
		},
		{
			name: "no_replacing",
			partitions: []meshstorv1.MeshStorVolumePartition{
				{PartitionUUID: "uuid-1", State: k8s.StateSynced},
				{PartitionUUID: "uuid-2", State: k8s.StateSynced},
			},
			wantUUID: "",
		},
		{
			name: "one_replacing",
			partitions: []meshstorv1.MeshStorVolumePartition{
				{PartitionUUID: "uuid-1", State: k8s.StateSynced},
				{PartitionUUID: "uuid-2", State: k8s.StateReplacing},
			},
			wantUUID: "uuid-2",
		},
		{
			name: "deleting_not_matched",
			partitions: []meshstorv1.MeshStorVolumePartition{
				{PartitionUUID: "uuid-1", State: k8s.StateDeleting},
			},
			wantUUID: "",
		},
		{
			name: "first_replacing_returned",
			partitions: []meshstorv1.MeshStorVolumePartition{
				{PartitionUUID: "uuid-1", State: k8s.StateReplacing},
				{PartitionUUID: "uuid-2", State: k8s.StateReplacing},
			},
			wantUUID: "uuid-1",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := findReplacingPartition(tt.partitions)
			if tt.wantUUID == "" {
				if got != nil {
					t.Fatalf("findReplacingPartition() = %v, want nil", got)
				}
			} else {
				if got == nil {
					t.Fatal("findReplacingPartition() = nil, want non-nil")
				}
				if got.PartitionUUID != tt.wantUUID {
					t.Fatalf("findReplacingPartition().PartitionUUID = %q, want %q", got.PartitionUUID, tt.wantUUID)
				}
			}
		})
	}
}

//nolint:funlen // table-driven test
func TestFindMDMemberByUUIDMap(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		mdMembers     map[string]string
		deviceByName  map[string]blkid.DeviceInfo
		partitionUUID string
		wantName      string
		wantState     string
	}{
		{
			name:          "found",
			mdMembers:     map[string]string{"nvme0n1p1": "in_sync", "nvme1n1p1": "spare"},
			deviceByName:  map[string]blkid.DeviceInfo{"nvme0n1p1": {Name: "nvme0n1p1", PartitionUUID: "uuid-1"}, "nvme1n1p1": {Name: "nvme1n1p1", PartitionUUID: "uuid-2"}},
			partitionUUID: "uuid-2",
			wantName:      "nvme1n1p1",
			wantState:     "spare",
		},
		{
			name:          "not_found",
			mdMembers:     map[string]string{"nvme0n1p1": "in_sync"},
			deviceByName:  map[string]blkid.DeviceInfo{"nvme0n1p1": {Name: "nvme0n1p1", PartitionUUID: "uuid-1"}},
			partitionUUID: "uuid-99",
			wantName:      "",
			wantState:     "",
		},
		{
			name:          "empty_members",
			mdMembers:     map[string]string{},
			deviceByName:  map[string]blkid.DeviceInfo{},
			partitionUUID: "uuid-1",
			wantName:      "",
			wantState:     "",
		},
		{
			name:          "device_without_uuid_mapping",
			mdMembers:     map[string]string{"nvme0n1p1": "in_sync", "nvme1n1p1": "spare"},
			deviceByName:  map[string]blkid.DeviceInfo{"nvme0n1p1": {Name: "nvme0n1p1", PartitionUUID: "uuid-1"}},
			partitionUUID: "uuid-2",
			wantName:      "",
			wantState:     "",
		},
		{
			// A member whose identity could not be read this tick has a blank
			// PartitionUUID; a blank query must not "find" it.
			name:          "empty_uuid_never_matches_unidentified_member",
			mdMembers:     map[string]string{"nvme0n1p1": "in_sync"},
			deviceByName:  map[string]blkid.DeviceInfo{"nvme0n1p1": {Name: "nvme0n1p1", PartitionUUID: "", MediaUnreadable: true}},
			partitionUUID: "",
			wantName:      "",
			wantState:     "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			gotPartition, gotState := findMDMemberByUUIDMap(tt.mdMembers, tt.deviceByName, tt.partitionUUID)
			if tt.wantName == "" && gotPartition != nil {
				t.Fatalf("findMDMemberByUUIDMap() partition = %v, want nil", gotPartition)
			}
			if tt.wantName != "" && gotPartition == nil {
				t.Fatalf("findMDMemberByUUIDMap() partition = nil, want %q", tt.wantName)
			}
			if gotPartition != nil && gotPartition.Name != tt.wantName {
				t.Fatalf("findMDMemberByUUIDMap() name = %q, want %q", gotPartition.Name, tt.wantName)
			}
			if gotState != tt.wantState {
				t.Fatalf("findMDMemberByUUIDMap() state = %q, want %q", gotState, tt.wantState)
			}
		})
	}
}

func TestIsPartitionInArray(t *testing.T) {
	t.Parallel()

	mdMembers := map[string]string{
		"nvme0n1p1": "in_sync",
		"nvme1n1p1": "in_sync",
	}
	deviceByName := map[string]blkid.DeviceInfo{
		"nvme0n1p1": {Name: "nvme0n1p1", PartitionUUID: "uuid-A"},
		"nvme1n1p1": {Name: "nvme1n1p1", PartitionUUID: "uuid-B"},
		"nvme2n1p1": {Name: "nvme2n1p1", PartitionUUID: "uuid-C"},
	}

	tests := []struct {
		name          string
		partitionUUID string
		want          bool
	}{
		{name: "uuid_in_array", partitionUUID: "uuid-A", want: true},
		{name: "uuid_in_array_second", partitionUUID: "uuid-B", want: true},
		{name: "uuid_known_device_but_not_in_array", partitionUUID: "uuid-C", want: false},
		{name: "uuid_unknown", partitionUUID: "uuid-X", want: false},
		{name: "empty_uuid", partitionUUID: "", want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := isPartitionInArray(mdMembers, deviceByName, tt.partitionUUID)
			if got != tt.want {
				t.Fatalf("isPartitionInArray(%q) = %v, want %v", tt.partitionUUID, got, tt.want)
			}
		})
	}
}

//nolint:funlen,paralleltest // table-driven test; gomonkey patches global functions
func TestCompleteFailRemoveIdempotent(t *testing.T) {
	tests := []struct {
		name            string
		memberState     string
		failMemberErr   error
		removeMemberErr error
		wantStateUpdate bool
	}{
		{
			name:            "member_not_faulty_fail_then_remove",
			memberState:     "in_sync",
			wantStateUpdate: true,
		},
		{
			name:            "member_already_faulty_skip_fail_remove_succeeds",
			memberState:     "faulty",
			wantStateUpdate: true,
		},
		{
			name:            "member_missing_skip_fail_remove_succeeds",
			memberState:     "missing",
			wantStateUpdate: true,
		},
		{
			name:            "fail_member_error_returns_nil",
			memberState:     "in_sync",
			failMemberErr:   errors.New("mdadm fail failed"), //nolint:err113
			wantStateUpdate: false,
		},
		{
			// Deleting is recorded before the --remove.
			name:            "remove_member_error_returns_nil",
			memberState:     "in_sync",
			removeMemberErr: errors.New("mdadm remove failed"), //nolint:err113
			wantStateUpdate: true,
		},
		{
			name:            "already_faulty_remove_error_returns_nil",
			memberState:     "faulty",
			removeMemberErr: errors.New("mdadm remove failed"), //nolint:err113
			wantStateUpdate: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()

			volumeCR := &meshstorv1.MeshStorVolume{}
			volumeCR.Spec.ReplicaCount = 1
			volumeCR.Spec.StripeWidth = 1
			volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
				{PartitionUUID: "uuid-1", State: k8s.StateReplacing},
			}

			// 2 members in the ONE column = excess for replicaCount=1; the sibling
			// nvme1n1p1 is an in_sync survivor of that column, so failing the
			// candidate is safe.
			mdDevice := blkid.DeviceInfo{
				Name:      "md0",
				MDAction:  "idle",
				MDState:   "active",
				MDMembers: map[string]string{"nvme0n1p1": tt.memberState, "nvme1n1p1": "in_sync"},
			}
			deviceByName := map[string]blkid.DeviceInfo{
				"nvme0n1p1": {Name: "nvme0n1p1", PartitionUUID: "uuid-1", Slot: 0, Column: 1, MDState: tt.memberState},
				"nvme1n1p1": {Name: "nvme1n1p1", PartitionUUID: "uuid-2", Slot: 1, Column: 1, MDState: "in_sync"},
			}
			replacing := &volumeCR.Status.Partitions[0]

			failCalled := false
			stateUpdated := false

			patches := gomonkey.NewPatches()
			patches.ApplyFunc(mdraid.FailMember, func(_ context.Context, _ string, _ string) error {
				failCalled = true
				return tt.failMemberErr
			})
			patches.ApplyFunc(mdraid.RemoveMember, func(_ context.Context, _ string, _ string) error {
				return tt.removeMemberErr
			})
			patches.ApplyMethodFunc(&k8s.Client{}, "BumpObservedGenerations",
				func(_ context.Context, _ string, _ string, _ string, _ bool) error { return nil })
			patches.ApplyMethodFunc(&k8s.Client{}, "RequestVolumePartitionStateUpdate",
				func(_ context.Context, _ *meshstorv1.MeshStorVolume, _ string, state string) error {
					if state == k8s.StateDeleting {
						stateUpdated = true
					}

					return nil
				})
			t.Cleanup(patches.Reset)

			err := completeFailRemove(ctx, nil, volumeCR, mdDevice, deviceByName, "local-node", replacing)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			isFaulty := mdraid.IsMemberFaulty(tt.memberState)
			if isFaulty && failCalled {
				t.Error("FailMember should be skipped for already-faulty member")
			}
			if !isFaulty && !failCalled && tt.failMemberErr == nil {
				t.Error("FailMember should be called for non-faulty member")
			}
			if tt.wantStateUpdate && !stateUpdated {
				t.Error("expected state update to StateDeleting")
			}
			if !tt.wantStateUpdate && stateUpdated {
				t.Error("unexpected state update to StateDeleting")
			}
		})
	}
}

//nolint:paralleltest // gomonkey patches global functions
func TestCompleteReplaceMemberAlreadyRemoved(t *testing.T) {
	ctx := context.Background()

	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Spec.ReplicaCount = 2
	volumeCR.Spec.StripeWidth = 1
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{PartitionUUID: "77777701-0001-4845-ac4d-951d23573858", State: k8s.StateReplacing},
	}

	// The replacement completed: its spare holds the source's slot, the
	// source's column is fully redundant without it.
	mdDevice := blkid.DeviceInfo{
		Name:      "md0",
		MDAction:  "idle",
		MDState:   "active",
		MDMembers: map[string]string{"nvme0n1p1": "in_sync", "nvme1n1p1": "in_sync"},
	}
	// UUID map does NOT contain the replacing member — simulates already removed
	deviceByName := map[string]blkid.DeviceInfo{
		"nvme0n1p1": {Name: "nvme0n1p1", PartitionUUID: "77777701-0a0a-4845-ac4d-951d23573858", Column: 1},
		"nvme1n1p1": {Name: "nvme1n1p1", PartitionUUID: "77777701-0b0b-4845-ac4d-951d23573858", Column: 1},
	}
	replacing := &volumeCR.Status.Partitions[0]

	stateUpdated := false
	patches := gomonkey.NewPatches()
	patches.ApplyMethodFunc(&k8s.Client{}, "RequestVolumePartitionStateUpdate",
		func(_ context.Context, _ *meshstorv1.MeshStorVolume, _ string, state string) error {
			if state == k8s.StateDeleting {
				stateUpdated = true
			}

			return nil
		})
	t.Cleanup(patches.Reset)

	err := completeReplaceMember(ctx, nil, volumeCR, mdDevice, deviceByName, "local-node", replacing)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !stateUpdated {
		t.Error("expected transition to StateDeleting when member not found")
	}
}

func TestOverProvisionedColumns(t *testing.T) {
	t.Parallel()

	const (
		yy1a = "77777701-aaaa-44a4-9b2a-07d927c803a7"
		yy1b = "77777701-bbbb-44a4-9b2a-07d927c803a7"
		yy2a = "77777702-cccc-44a4-9b2a-07d927c803a7"
	)

	tests := []struct {
		name         string
		mdMembers    map[string]string
		deviceByName map[string]blkid.DeviceInfo
		replicaCount int
		want         map[int]bool
	}{
		{
			name:         "column_over_provisioned",
			mdMembers:    map[string]string{"m0": "in_sync", "m1": "in_sync", "m2": "in_sync"},
			deviceByName: map[string]blkid.DeviceInfo{"m0": {PartitionUUID: yy1a}, "m1": {PartitionUUID: yy1b}, "m2": {PartitionUUID: yy2a}},
			replicaCount: 1,
			want:         map[int]bool{1: true}, // YY=1 has 2 (>1); YY=2 has 1
		},
		{
			name:         "exactly_replica_count_excluded",
			mdMembers:    map[string]string{"m0": "in_sync", "m2": "in_sync"},
			deviceByName: map[string]blkid.DeviceInfo{"m0": {PartitionUUID: yy1a}, "m2": {PartitionUUID: yy2a}},
			replicaCount: 1,
			want:         map[int]bool{},
		},
		{
			name:         "undecodable_member_ignored",
			mdMembers:    map[string]string{"m0": "in_sync", "m1": "in_sync", "bad": "in_sync"},
			deviceByName: map[string]blkid.DeviceInfo{"m0": {PartitionUUID: yy1a}, "m1": {PartitionUUID: yy1b}, "bad": {PartitionUUID: "uuid-x"}},
			replicaCount: 1,
			want:         map[int]bool{1: true},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			mdDevice := blkid.DeviceInfo{MDMembers: tt.mdMembers}
			got := overProvisionedColumns(mdDevice, tt.deviceByName, tt.replicaCount)
			if len(got) != len(tt.want) {
				t.Fatalf("overProvisionedColumns() = %v, want %v", got, tt.want)
			}
			for yy := range tt.want {
				if !got[yy] {
					t.Fatalf("overProvisionedColumns() missing YY=%d; got %v", yy, got)
				}
			}
		})
	}
}

// A positioned member whose UUID decodes to the wrong column (physical=1, uuidYY=2)
// plus a normal column-1 member must count as TWO members in physical column 1
// (over-provisioned at replicaCount=1), not split across columns 1 and 2.
func TestOverProvisionedColumns_BucketsByPhysicalColumn(t *testing.T) {
	t.Parallel()
	mdDevice := blkid.DeviceInfo{
		MDMembers: map[string]string{"nvme0n1p1": "in_sync", "nvme1n1p1": "in_sync"},
	}
	deviceByName := map[string]blkid.DeviceInfo{
		"nvme0n1p1": {Name: "nvme0n1p1", PartitionUUID: "77777701-aaaa-44a4-9b2a-07d927c803a7", Column: 1},
		// diverged: physically column 1, but UUID says YY=2
		"nvme1n1p1": {Name: "nvme1n1p1", PartitionUUID: "77777702-bbbb-44a4-9b2a-07d927c803a7", Column: 1},
	}
	over := overProvisionedColumns(mdDevice, deviceByName, 1)
	if !over[1] {
		t.Fatalf("expected physical column 1 flagged over-provisioned, got %v", over)
	}
	if over[2] {
		t.Fatalf("column 2 must not be flagged (no physical member there), got %v", over)
	}
}

func TestInitiateReplaceMemberNoSpare(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	// A full array whose only entry names a member: no fresh copy to join.
	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{{NodeID: "local-node", PartitionUUID: testColumn1AUUID, State: k8s.StateSynced}}
	mdDevice := blkid.DeviceInfo{
		Name: "md0", MDRaidDisks: 1, MDCopies: 1,
		MDMembers:     map[string]string{"nvme0n1p1": "in_sync"},
		MDMemberSlots: map[string]int{"nvme0n1p1": 0},
	}

	acted, err := initiateReplaceMember(ctx, nil, volumeCR, mdDevice, map[string]blkid.DeviceInfo{}, "local-node", nil)
	if acted || err != nil {
		t.Fatalf("expected no action and nil when there is no fresh copy, got acted=%v err=%v", acted, err)
	}
}

//nolint:paralleltest // gomonkey patches global functions
func TestInitiateFailRemove_OnlyOverProvisionedColumn(t *testing.T) {
	ctx := context.Background()
	k8sClient := &k8s.Client{}
	const (
		yy1a = "77777701-aaaa-44a4-9b2a-07d927c803a7" // column 1, remote, in_sync
		yy1b = "77777701-bbbb-44a4-9b2a-07d927c803a7" // column 1, remote, in_sync (excess)
		yy2a = "77777702-cccc-44a4-9b2a-07d927c803a7" // column 2, the only column-2 member
	)

	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Spec.ReplicaCount = 1
	volumeCR.Spec.StripeWidth = 2

	// Column 1 has 2 members (over-provisioned at replicaCount=1); column 2 has 1
	// (correctly provisioned). Both a column-1 and the column-2 member are faulty,
	// so only the per-column gate (not faultiness) decides: removal must target a
	// column-1 member, never the lone column-2 member.
	mdDevice := blkid.DeviceInfo{
		Name:      "md0",
		MDAction:  "idle",
		MDState:   "active",
		MDMembers: map[string]string{"m1a": "in_sync", "m1b": "faulty", "m2a": "faulty"},
	}
	deviceByName := map[string]blkid.DeviceInfo{
		"m1a": {Name: "m1a", PartitionUUID: yy1a, Holders: []string{"md0"}, NVMEoFQualifiedName: "nqn.remote.node-a"},
		"m1b": {Name: "m1b", PartitionUUID: yy1b, MDState: "faulty", Holders: []string{"md0"}, NVMEoFQualifiedName: "nqn.remote.node-b"},
		"m2a": {Name: "m2a", PartitionUUID: yy2a, MDState: "faulty", Holders: []string{"md0"}, NVMEoFQualifiedName: "nqn.remote.node-c"},
	}

	var updatedUUID, updatedState string
	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	patches.ApplyFunc(devicecache.GetDevices,
		func(_ context.Context) ([]blkid.DeviceInfo, error) {
			return []blkid.DeviceInfo{deviceByName["m1a"], deviceByName["m1b"], deviceByName["m2a"]}, nil
		})
	patches.ApplyFunc(mdraid.AreDeviceMembersSynced,
		func(_ blkid.DeviceInfo, _ int, _ int) bool { return true })
	patches.ApplyMethodFunc(k8sClient, "UpdateVolumePhase",
		func(_ context.Context, _ string, _ string) error { return nil })
	patches.ApplyMethodFunc(k8sClient, "RequestVolumePartitionStateUpdate",
		func(_ context.Context, _ *meshstorv1.MeshStorVolume, partitionUUID string, state string) error {
			updatedUUID, updatedState = partitionUUID, state

			return nil
		})

	err := initiateFailRemove(ctx, k8sClient, volumeCR, mdDevice, deviceByName, "local-node", nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if updatedState != k8s.StateReplacing {
		t.Fatalf("expected a removal (StateReplacing), got state %q", updatedState)
	}
	if updatedUUID != yy1a && updatedUUID != yy1b {
		t.Fatalf("removal must target a column-1 member (%s/%s), got %q", yy1a, yy1b, updatedUUID)
	}
}

func TestInitiateFailRemoveNoExcessMembers(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Spec.ReplicaCount = 1
	volumeCR.Spec.StripeWidth = 1
	mdDevice := blkid.DeviceInfo{
		Name:      "md0",
		MDMembers: map[string]string{"nvme0n1p1": "in_sync"},
	}

	err := initiateFailRemove(ctx, nil, volumeCR, mdDevice, map[string]blkid.DeviceInfo{}, "local-node", nil)
	if err != nil {
		t.Fatalf("expected nil when no excess members, got: %v", err)
	}
}

func TestInitiateFailRemoveWaitsForSync(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Spec.ReplicaCount = 1
	volumeCR.Spec.StripeWidth = 1

	// 2 members = excess for replicaCount=1, but MDAction is "recover" (not synced)
	mdDevice := blkid.DeviceInfo{
		Name:      "md0",
		MDAction:  "recover",
		MDState:   "active",
		MDMembers: map[string]string{"nvme0n1p1": "in_sync", "nvme1n1p1": "spare"},
	}

	err := initiateFailRemove(ctx, nil, volumeCR, mdDevice, map[string]blkid.DeviceInfo{}, "local-node", nil)
	if err != nil {
		t.Fatalf("expected nil when sync in progress, got: %v", err)
	}
}

//nolint:paralleltest // gomonkey patches global functions
func TestInitiateReplaceMember_NoCrossColumnReplace(t *testing.T) {
	ctx := context.Background()
	k8sClient := &k8s.Client{}
	const (
		yy1member = "77777701-aaaa-44a4-9b2a-07d927c803a7" // in-array, column 1, local
		yy1second = "77777701-eeee-44a4-9b2a-07d927c803a7" // in-array, column 1, node-b
		yy2member = "77777702-cccc-44a4-9b2a-07d927c803a7" // doomed, column 2, node-b
		yy2local  = "77777702-ffff-44a4-9b2a-07d927c803a7" // in-array, column 2, local
		yy1spare  = "77777701-bbbb-44a4-9b2a-07d927c803a7" // fresh copy, column 1, node-d
	)

	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Spec.ReplicaCount = 2
	volumeCR.Spec.StripeWidth = 2
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: "local-node", PartitionUUID: yy1member, State: k8s.StateSynced},
		{NodeID: testNodeB, PartitionUUID: yy1second, State: k8s.StateSynced},
		{NodeID: testNodeB, PartitionUUID: yy2member, State: k8s.StateWantReplacement},
		{NodeID: "local-node", PartitionUUID: yy2local, State: k8s.StateSynced},
		{NodeID: "node-d", PartitionUUID: yy1spare, State: k8s.StateCreated},
		{NodeID: "node-d", PartitionUUID: "77777702-bbbb-44a4-9b2a-07d927c803a7", State: k8s.StateCreating},
	}

	// The fresh copy is for column 1. Both nodes hold a whole copy, so the only
	// member ranked above the latency tier is the doomed m2 of column 2 → it
	// must NOT go; the latency tier takes node-b's column-1 copy instead.
	mdDevice := blkid.DeviceInfo{
		Name: "md0", MDAction: "idle", MDState: "active", MDRaidDisks: 4, MDCopies: 2,
		MDMembers:     map[string]string{"m1": "in_sync", "m1b": "in_sync", "m2": "in_sync", "l2": "in_sync"},
		MDMemberSlots: map[string]int{"m1": 0, "m1b": 1, "m2": 2, "l2": 3},
	}
	deviceByName := map[string]blkid.DeviceInfo{
		"m1":     {Name: "m1", PartitionUUID: yy1member, Holders: []string{"md0"}, Slot: 0, Column: 1},
		"m1b":    {Name: "m1b", PartitionUUID: yy1second, Holders: []string{"md0"}, Slot: 1, Column: 1, NVMEoFQualifiedName: blkid.NVMEoFSubsystemPrefix + ":tcp:" + testNodeB + ":local-node"},
		"m2":     {Name: "m2", PartitionUUID: yy2member, Holders: []string{"md0"}, Slot: 2, Column: 2, NVMEoFQualifiedName: blkid.NVMEoFSubsystemPrefix + ":tcp:" + testNodeB + ":local-node"},
		"l2":     {Name: "l2", PartitionUUID: yy2local, Holders: []string{"md0"}, Slot: 3, Column: 2},
		"spare1": {Name: "spare1", PartitionUUID: yy1spare, NVMEoFQualifiedName: blkid.NVMEoFSubsystemPrefix + ":tcp:node-d:local-node"},
	}

	recorder := recordReplaceMember(t, deviceByName)
	patchJoinMedia(t, nil)
	patches := gomonkey.ApplyFunc(nvmeof.MeasureControllerLatency, func(_ context.Context, _ string) (time.Duration, error) { return time.Millisecond, nil })
	t.Cleanup(patches.Reset)

	acted, err := initiateReplaceMember(ctx, k8sClient, volumeCR, mdDevice, deviceByName, "local-node", nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !acted || recorder.oldMember != "m1b" || recorder.states[yy2member] != "" {
		t.Fatalf("acted=%v, --replace %q, states %v; want --replace m1b: a column-1 fresh copy must NOT --replace a column-2 member (cross-column replace)",
			acted, recorder.oldMember, recorder.states)
	}
}

//nolint:funlen,paralleltest // fixture with CR entries; gomonkey patches global functions
func TestInitiateReplaceMember_SameColumnReplaces(t *testing.T) {
	ctx := context.Background()
	k8sClient := &k8s.Client{}
	const (
		yy1good  = "77777701-aaaa-44a4-9b2a-07d927c803a7"
		yy1bad   = "77777701-dddd-44a4-9b2a-07d927c803a7" // doomed, column 1, remote
		yy1spare = "77777701-bbbb-44a4-9b2a-07d927c803a7" // fresh copy, column 1
	)

	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Spec.ReplicaCount = 2
	volumeCR.Spec.StripeWidth = 2
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: testNodeC, PartitionUUID: yy1good, State: k8s.StateSynced},
		{NodeID: testNodeB, PartitionUUID: yy1bad, State: k8s.StateWantReplacement},
		{NodeID: "local-node", PartitionUUID: yy1spare, State: k8s.StateCreated},
		{NodeID: "local-node", PartitionUUID: "77777702-bbbb-44a4-9b2a-07d927c803a7", State: k8s.StateCreating},
	}

	mdDevice := blkid.DeviceInfo{
		Name: "md0", MDAction: "idle", MDState: "active", MDRaidDisks: 4, MDCopies: 2,
		MDMembers:     map[string]string{"good": "in_sync", "bad": "in_sync"},
		MDMemberSlots: map[string]int{"good": 0, "bad": 1},
	}
	// "good" is a REMOTE column-1 copy (node-c) and "bad" a doomed remote one
	// (node-b): the local fresh copy may take bad's slot without co-locating
	// both column-1 copies on the local node.
	deviceByName := map[string]blkid.DeviceInfo{
		"good": {
			Name: "good", PartitionUUID: yy1good, Holders: []string{"md0"}, Slot: 0, Column: 1,
			NVMEoFQualifiedName: blkid.NVMEoFSubsystemPrefix + ":tcp:" + testNodeC + ":local-node",
		},
		"bad": {
			Name: "bad", PartitionUUID: yy1bad, MDState: "in_sync", Holders: []string{"md0"}, Slot: 1, Column: 1,
			NVMEoFQualifiedName: blkid.NVMEoFSubsystemPrefix + ":tcp:" + testNodeB + ":local-node",
		},
		"spare1": {Name: "spare1", PartitionUUID: yy1spare},
	}

	var replacedOld, replacedWith, updatedUUID, updatedState string
	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	patches.ApplyFunc(devicecache.GetDevices,
		func(_ context.Context) ([]blkid.DeviceInfo, error) {
			return []blkid.DeviceInfo{deviceByName["good"], deviceByName["bad"], deviceByName["spare1"]}, nil
		})
	patches.ApplyFunc(mdraid.ReplaceMember,
		func(_ context.Context, _ string, old string, with string) error {
			replacedOld, replacedWith = old, with

			return nil
		})
	patches.ApplyMethodFunc(k8sClient, "RequestVolumePartitionStateUpdate",
		func(_ context.Context, _ *meshstorv1.MeshStorVolume, partitionUUID string, state string) error {
			updatedUUID, updatedState = partitionUUID, state

			return nil
		})
	patchJoinMedia(t, nil)

	acted, err := initiateReplaceMember(ctx, k8sClient, volumeCR, mdDevice, deviceByName, "local-node", nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !acted || replacedOld != "bad" || replacedWith != "spare1" {
		t.Fatalf("expected --replace bad --with spare1, got acted=%v --replace %q --with %q", acted, replacedOld, replacedWith)
	}
	if updatedUUID != yy1bad || updatedState != k8s.StateReplacing {
		t.Fatalf("expected %s→StateReplacing, got %q→%q", yy1bad, updatedUUID, updatedState)
	}
}

//nolint:funlen,paralleltest // integration test with full setup; gomonkey patches global functions
func TestInitiateReplaceMemberFullFlow(t *testing.T) {
	ctx := context.Background()
	remoteNQN := testRemoteNQN

	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Spec.ReplicaCount = 2
	volumeCR.Spec.StripeWidth = 1
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: "remote-node", PartitionUUID: "77777701-aaaa-44a4-9b2a-07d927c803a7", State: k8s.StateSynced},
		{NodeID: "other-node", PartitionUUID: "77777701-cccc-44a4-9b2a-07d927c803a7", State: k8s.StateSynced},
		{NodeID: "local-node", PartitionUUID: "77777701-bbbb-44a4-9b2a-07d927c803a7", State: k8s.StateCreated},
	}

	// A full column of two remote copies; the local fresh copy nvme1n1p1 is not
	// a member yet.
	mdDevice := blkid.DeviceInfo{
		Name: "md0", MDRaidDisks: 2, MDCopies: 2,
		MDMembers: map[string]string{
			"nvme0n1p1": "in_sync",
			"nvme2n1p1": "in_sync",
		},
		MDMemberSlots: map[string]int{"nvme0n1p1": 0, "nvme2n1p1": 1},
	}

	patches := gomonkey.NewPatches()
	patches.ApplyFunc(devicecache.GetDevices, func(_ context.Context) ([]blkid.DeviceInfo, error) {
		return []blkid.DeviceInfo{
			{Name: "nvme0n1p1", Holders: []string{"md0"}, MDState: "in_sync", NVMEoFQualifiedName: remoteNQN, PartitionUUID: "77777701-aaaa-44a4-9b2a-07d927c803a7"},
			{
				Name: "nvme2n1p1", Holders: []string{"md0"}, MDState: "in_sync",
				NVMEoFQualifiedName: "nqn.2025-12.io.meshstor:tcp:other-node:local-node", PartitionUUID: "77777701-cccc-44a4-9b2a-07d927c803a7",
			},
			{Name: "nvme1n1p1", NVMEoFQualifiedName: "", PartitionUUID: "77777701-bbbb-44a4-9b2a-07d927c803a7"},
		}, nil
	})
	patches.ApplyFunc(volumeid.IsMeshstorRemotePartition, func(d blkid.DeviceInfo) bool {
		return d.NVMEoFQualifiedName != ""
	})
	patches.ApplyFunc(nvmeof.MeasureControllerLatency, func(_ context.Context, _ string) (time.Duration, error) {
		return 100 * time.Millisecond, nil
	})

	replaceCalled := false
	patches.ApplyFunc(mdraid.ReplaceMember, func(_ context.Context, _ string, oldMember string, newMember string) error {
		if oldMember != "nvme0n1p1" || newMember != "nvme1n1p1" {
			t.Errorf("unexpected replace args: old=%s new=%s", oldMember, newMember)
		}
		replaceCalled = true

		return nil
	})

	stateUpdated := false
	patches.ApplyMethodFunc(&k8s.Client{}, "RequestVolumePartitionStateUpdate",
		func(_ context.Context, _ *meshstorv1.MeshStorVolume, _ string, state string) error {
			if state == k8s.StateReplacing {
				stateUpdated = true
			}

			return nil
		})
	t.Cleanup(patches.Reset)
	patchJoinMedia(t, nil)

	deviceByName := map[string]blkid.DeviceInfo{
		"nvme0n1p1": {Name: "nvme0n1p1", PartitionUUID: "77777701-aaaa-44a4-9b2a-07d927c803a7", NVMEoFQualifiedName: remoteNQN, Slot: 0, Column: 1},
		"nvme2n1p1": {Name: "nvme2n1p1", PartitionUUID: "77777701-cccc-44a4-9b2a-07d927c803a7", NVMEoFQualifiedName: "nqn.2025-12.io.meshstor:tcp:other-node:local-node", Slot: 1, Column: 1},
		"nvme1n1p1": {Name: "nvme1n1p1", PartitionUUID: "77777701-bbbb-44a4-9b2a-07d927c803a7"},
	}
	nodes := map[string]nodeinfo.NodeInfo{"remote-node": {}}
	acted, err := initiateReplaceMember(ctx, nil, volumeCR, mdDevice, deviceByName, "local-node", nodes)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !acted || !replaceCalled {
		t.Errorf("expected mdraid.ReplaceMember to be called and the join to act, got acted=%v", acted)
	}
	if !stateUpdated {
		t.Error("expected partition state update to StateReplacing")
	}
}

//nolint:paralleltest // gomonkey patches global functions
func TestRecoverMissedCRUpdateDuringSync(t *testing.T) {
	ctx := context.Background()

	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Spec.ReplicaCount = 2
	volumeCR.Spec.StripeWidth = 1

	// Old member has want_replacement — replacement was initiated but CR update failed
	mdDevice := blkid.DeviceInfo{
		Name: "md0",
		MDMembers: map[string]string{
			"nvme0n1p1": "in_sync,want_replacement",
			"nvme1n1p1": "spare,replacement",
		},
		MDMemberSlots: map[string]int{"nvme0n1p1": 0, "nvme1n1p1": 0},
	}
	deviceByName := map[string]blkid.DeviceInfo{
		"nvme0n1p1": {Name: "nvme0n1p1", PartitionUUID: "uuid-old"},
		"nvme1n1p1": {Name: "nvme1n1p1", PartitionUUID: "uuid-new"},
	}

	stateUpdated := false
	updatedUUID := ""

	patches := gomonkey.NewPatches()
	patches.ApplyMethodFunc(&k8s.Client{}, "RequestVolumePartitionStateUpdate",
		func(_ context.Context, _ *meshstorv1.MeshStorVolume, partUUID string, state string) error {
			if state == k8s.StateReplacing {
				stateUpdated = true
				updatedUUID = partUUID
			}

			return nil
		})
	t.Cleanup(patches.Reset)

	recovered, err := recoverMissedCRUpdate(ctx, nil, volumeCR, mdDevice, deviceByName, "local-node")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !recovered {
		t.Error("expected recovery to return true")
	}
	if !stateUpdated {
		t.Error("expected CR update to StateReplacing for recovered member")
	}
	if updatedUUID != "uuid-old" { //nolint:goconst // test value, not worth a constant
		t.Errorf("expected recovered UUID = %q, got %q", "uuid-old", updatedUUID)
	}
	if volumeCR.Status.Phase != k8s.PhaseReplacing {
		t.Errorf("expected Phase = %q, got %q", k8s.PhaseReplacing, volumeCR.Status.Phase)
	}
}

//nolint:paralleltest // gomonkey patches global functions
func TestRecoverMissedCRUpdateAfterCompletion(t *testing.T) {
	ctx := context.Background()

	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Spec.ReplicaCount = 2
	volumeCR.Spec.StripeWidth = 1

	// Replacement completed: old member is faulty (want_replacement cleared by kernel),
	// new member promoted to in_sync. Array has 3 members (excess) with 2 in_sync.
	mdDevice := blkid.DeviceInfo{
		Name:     "md0",
		MDAction: "idle",
		MDState:  "active",
		MDMembers: map[string]string{
			"nvme0n1p1": "faulty",
			"nvme1n1p1": "in_sync",
			"nvme2n1p1": "in_sync",
		},
	}
	deviceByName := map[string]blkid.DeviceInfo{
		"nvme0n1p1": {Name: "nvme0n1p1", PartitionUUID: "uuid-old"},
		"nvme1n1p1": {Name: "nvme1n1p1", PartitionUUID: "uuid-original"},
		"nvme2n1p1": {Name: "nvme2n1p1", PartitionUUID: "uuid-new"},
	}

	stateUpdated := false
	updatedUUID := ""

	patches := gomonkey.NewPatches()
	patches.ApplyMethodFunc(&k8s.Client{}, "RequestVolumePartitionStateUpdate",
		func(_ context.Context, _ *meshstorv1.MeshStorVolume, partUUID string, state string) error {
			if state == k8s.StateReplacing {
				stateUpdated = true
				updatedUUID = partUUID
			}

			return nil
		})
	t.Cleanup(patches.Reset)

	recovered, err := recoverMissedCRUpdate(ctx, nil, volumeCR, mdDevice, deviceByName, "local-node")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !recovered {
		t.Error("expected recovery to return true")
	}
	if !stateUpdated {
		t.Error("expected CR update to StateReplacing for faulty leftover member")
	}
	if updatedUUID != "uuid-old" { //nolint:goconst // test value, not worth a constant
		t.Errorf("expected recovered UUID = %q, got %q", "uuid-old", updatedUUID)
	}
	if volumeCR.Status.Phase != k8s.PhaseReplacing {
		t.Errorf("expected Phase = %q, got %q", k8s.PhaseReplacing, volumeCR.Status.Phase)
	}
}

//nolint:paralleltest // gomonkey patches global functions
func TestRecoverMissedCRUpdateDuringSync_PreservesExpanding(t *testing.T) {
	ctx := context.Background()

	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Spec.ReplicaCount = 2
	volumeCR.Spec.StripeWidth = 1
	volumeCR.Status.Phase = k8s.PhaseExpanding

	mdDevice := blkid.DeviceInfo{
		Name: "md0",
		MDMembers: map[string]string{
			"nvme0n1p1": "in_sync,want_replacement",
			"nvme1n1p1": "spare,replacement",
		},
		MDMemberSlots: map[string]int{"nvme0n1p1": 0, "nvme1n1p1": 0},
	}
	deviceByName := map[string]blkid.DeviceInfo{
		"nvme0n1p1": {Name: "nvme0n1p1", PartitionUUID: "uuid-old"},
		"nvme1n1p1": {Name: "nvme1n1p1", PartitionUUID: "uuid-new"},
	}

	patches := gomonkey.NewPatches()
	patches.ApplyMethodFunc(&k8s.Client{}, "RequestVolumePartitionStateUpdate",
		func(_ context.Context, _ *meshstorv1.MeshStorVolume, _ string, _ string) error {
			return nil
		})
	t.Cleanup(patches.Reset)

	recovered, err := recoverMissedCRUpdate(ctx, nil, volumeCR, mdDevice, deviceByName, "local-node")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !recovered {
		t.Error("expected recovery to return true")
	}
	if volumeCR.Status.Phase != k8s.PhaseExpanding {
		t.Errorf("expected Phase = %q (preserved), got %q", k8s.PhaseExpanding, volumeCR.Status.Phase)
	}
}

//nolint:paralleltest // gomonkey patches global functions
func TestRecoverMissedCRUpdateAfterCompletion_PreservesExpanding(t *testing.T) {
	ctx := context.Background()

	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Spec.ReplicaCount = 2
	volumeCR.Spec.StripeWidth = 1
	volumeCR.Status.Phase = k8s.PhaseExpanding

	mdDevice := blkid.DeviceInfo{
		Name:     "md0",
		MDAction: "idle",
		MDState:  "active",
		MDMembers: map[string]string{
			"nvme0n1p1": "faulty",
			"nvme1n1p1": "in_sync",
			"nvme2n1p1": "in_sync",
		},
	}
	deviceByName := map[string]blkid.DeviceInfo{
		"nvme0n1p1": {Name: "nvme0n1p1", PartitionUUID: "uuid-old"},
		"nvme1n1p1": {Name: "nvme1n1p1", PartitionUUID: "uuid-original"},
		"nvme2n1p1": {Name: "nvme2n1p1", PartitionUUID: "uuid-new"},
	}

	patches := gomonkey.NewPatches()
	patches.ApplyMethodFunc(&k8s.Client{}, "RequestVolumePartitionStateUpdate",
		func(_ context.Context, _ *meshstorv1.MeshStorVolume, _ string, _ string) error {
			return nil
		})
	t.Cleanup(patches.Reset)

	recovered, err := recoverMissedCRUpdate(ctx, nil, volumeCR, mdDevice, deviceByName, "local-node")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !recovered {
		t.Error("expected recovery to return true")
	}
	if volumeCR.Status.Phase != k8s.PhaseExpanding {
		t.Errorf("expected Phase = %q (preserved), got %q", k8s.PhaseExpanding, volumeCR.Status.Phase)
	}
}

//nolint:paralleltest // gomonkey patches global functions
func TestCancelReplacementIfObsolete(t *testing.T) {
	ctx := context.Background()

	// ReplicaCount was 1, replacement was initiated (fail+remove path).
	// Then ReplicaCount increased to 2 — the member is now needed.
	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Spec.ReplicaCount = 2
	volumeCR.Spec.StripeWidth = 1
	volumeCR.Status.Phase = k8s.PhaseReplacing
	replacing := &meshstorv1.MeshStorVolumePartition{
		PartitionUUID: "uuid-remote",
		NodeID:        "draining-node",
		State:         k8s.StateReplacing,
	}

	// 2 members, expected 2 — no excess
	mdDevice := blkid.DeviceInfo{
		Name: "md0",
		MDMembers: map[string]string{
			"nvme0n1p1": "in_sync",
			"nvme1n1p1": "in_sync",
		},
	}
	deviceByName := map[string]blkid.DeviceInfo{
		"nvme0n1p1": {Name: "nvme0n1p1", PartitionUUID: "uuid-local"},
		"nvme1n1p1": {Name: "nvme1n1p1", PartitionUUID: "uuid-remote"},
	}

	updatedState := ""
	patches := gomonkey.NewPatches()
	patches.ApplyMethodFunc(&k8s.Client{}, "RequestVolumePartitionStateUpdate",
		func(_ context.Context, _ *meshstorv1.MeshStorVolume, _ string, state string) error {
			updatedState = state

			return nil
		})
	t.Cleanup(patches.Reset)

	cancelled, err := cancelReplacementIfObsolete(ctx, nil, volumeCR, mdDevice, deviceByName, replacing)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !cancelled {
		t.Error("expected cancellation to return true")
	}
	if updatedState != k8s.StateSynced {
		t.Errorf("expected partition reverted to %q, got %q", k8s.StateSynced, updatedState)
	}
}

func TestCancelReplacementIfObsoleteSkipsActiveReplace(t *testing.T) {
	t.Parallel()

	// Member has want_replacement — kernel --replace in progress, don't cancel
	replacing := &meshstorv1.MeshStorVolumePartition{
		PartitionUUID: "uuid-old",
		State:         k8s.StateReplacing,
	}
	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Spec.ReplicaCount = 2
	volumeCR.Spec.StripeWidth = 1

	mdDevice := blkid.DeviceInfo{
		Name: "md0",
		MDMembers: map[string]string{
			"nvme0n1p1": "in_sync,want_replacement",
			"nvme1n1p1": "spare,replacement",
		},
		MDMemberSlots: map[string]int{"nvme0n1p1": 0, "nvme1n1p1": 0},
	}
	deviceByName := map[string]blkid.DeviceInfo{
		"nvme0n1p1": {Name: "nvme0n1p1", PartitionUUID: "uuid-old"},
		"nvme1n1p1": {Name: "nvme1n1p1", PartitionUUID: "uuid-new"},
	}

	cancelled, err := cancelReplacementIfObsolete(context.Background(), nil, volumeCR, mdDevice, deviceByName, replacing)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cancelled {
		t.Error("should NOT cancel when kernel --replace is in progress")
	}
}

func TestCancelReplacementIfObsoleteSkipsExcessMembers(t *testing.T) {
	t.Parallel()

	// Still has excess members — and the candidate's column keeps the local
	// in_sync copy without it — replacement is still needed
	replacing := &meshstorv1.MeshStorVolumePartition{
		PartitionUUID: "uuid-remote",
		State:         k8s.StateReplacing,
	}
	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Spec.ReplicaCount = 1
	volumeCR.Spec.StripeWidth = 1

	mdDevice := blkid.DeviceInfo{
		Name: "md0",
		MDMembers: map[string]string{
			"nvme0n1p1": "in_sync",
			"nvme1n1p1": "in_sync",
		},
	}
	deviceByName := map[string]blkid.DeviceInfo{
		"nvme0n1p1": {Name: "nvme0n1p1", PartitionUUID: "uuid-local", Slot: 0, Column: 1},
		"nvme1n1p1": {Name: "nvme1n1p1", PartitionUUID: "uuid-remote", Slot: 1, Column: 1},
	}

	cancelled, err := cancelReplacementIfObsolete(context.Background(), nil, volumeCR, mdDevice, deviceByName, replacing)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cancelled {
		t.Error("should NOT cancel when excess members still exist")
	}
}

func TestRecoverMissedCRUpdateNoRecoveryOnGenuineFailure(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Spec.ReplicaCount = 2
	volumeCR.Spec.StripeWidth = 1

	// Genuine disk failure: 2 members (expected count), 1 faulty, 1 in_sync.
	// No excess members — this is NOT a replacement leftover.
	mdDevice := blkid.DeviceInfo{
		Name: "md0",
		MDMembers: map[string]string{
			"nvme0n1p1": "faulty",
			"nvme1n1p1": "in_sync",
		},
	}
	deviceByName := map[string]blkid.DeviceInfo{
		"nvme0n1p1": {Name: "nvme0n1p1", PartitionUUID: "uuid-failed"},
		"nvme1n1p1": {Name: "nvme1n1p1", PartitionUUID: "uuid-healthy"},
	}

	recovered, err := recoverMissedCRUpdate(ctx, nil, volumeCR, mdDevice, deviceByName, "local-node")
	if err != nil {
		t.Fatalf("expected nil for genuine failure, got: %v", err)
	}
	if recovered {
		t.Error("expected no recovery for genuine failure")
	}
	if volumeCR.Status.Phase == k8s.PhaseReplacing {
		t.Error("Phase should NOT be set to Replacing for genuine failure")
	}
}

// TestRecoverMissedCRUpdateSkipsMissingDevice asserts that an MD slot whose
// underlying block device has disappeared (kernel slot persists in sysfs but
// the namespace is gone after an NVMe-oF disconnect) is skipped silently
// instead of triggering recovery. The slot has neither want_replacement nor
// the faulty+excess+synced shape that recovery handles, so any action would
// be a no-op at best — and the prior code logged it as an error every Probe.
func TestRecoverMissedCRUpdateSkipsMissingDevice(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Spec.ReplicaCount = 2
	volumeCR.Spec.StripeWidth = 1

	// One in_sync member and one slot whose backing device is gone — the
	// missing slot is in MDMembers but absent from deviceByName.
	mdDevice := blkid.DeviceInfo{
		Name: "md0",
		MDMembers: map[string]string{
			"nvme0n1p1": "in_sync",
			"nvme1n1p1": "missing",
		},
	}
	deviceByName := map[string]blkid.DeviceInfo{
		"nvme0n1p1": {Name: "nvme0n1p1", PartitionUUID: "uuid-healthy"},
	}

	recovered, err := recoverMissedCRUpdate(ctx, nil, volumeCR, mdDevice, deviceByName, "local-node")
	if err != nil {
		t.Fatalf("expected nil for missing slot, got: %v", err)
	}
	if recovered {
		t.Error("expected no recovery action for missing slot")
	}
	if volumeCR.Status.Phase == k8s.PhaseReplacing {
		t.Error("Phase should NOT be set to Replacing when the only candidate is a missing slot")
	}
}

//nolint:funlen // table-driven test
func TestFindExpansionReplacementPair(t *testing.T) { //nolint:paralleltest // gomonkey patches are process-global
	expansionSpare := testDevice2n1

	tests := []struct {
		name         string
		replicaCount int
		mdMembers    map[string]string
		partitions   []meshstorv1.MeshStorVolumePartition
		deviceByName map[string]blkid.DeviceInfo
		wantOldUUID  string
		wantSpare    string
		readings     map[string]blkid.MDSuperblock
	}{
		{
			name: "no_pair_ready",
			mdMembers: map[string]string{
				"nvme0n1p3": "in_sync",
				"nvme1n1":   "in_sync",
			},
			partitions: []meshstorv1.MeshStorVolumePartition{
				{NodeID: "node-a", PartitionUUID: "77777701-aaaa-44a4-9b2a-07d927c803a7", State: k8s.StateSynced, Size: *resource.NewQuantity(1<<30, resource.BinarySI)},
				{NodeID: "node-b", PartitionUUID: "77777702-cccc-44a4-9b2a-07d927c803a7", State: k8s.StateSynced, Size: *resource.NewQuantity(1<<30, resource.BinarySI)},
			},
			deviceByName: map[string]blkid.DeviceInfo{
				"nvme0n1p3": {Name: "nvme0n1p3", PartitionUUID: "77777701-aaaa-44a4-9b2a-07d927c803a7"},
				"nvme1n1":   {Name: "nvme1n1", PartitionUUID: "77777702-cccc-44a4-9b2a-07d927c803a7"},
			},
			wantOldUUID: "",
			wantSpare:   "",
		},
		{
			name:         "finds_pair_from_same_node",
			replicaCount: 2,
			mdMembers: map[string]string{
				"nvme0n1p3": "in_sync",
				"nvme1n1":   "in_sync",
			},
			partitions: []meshstorv1.MeshStorVolumePartition{
				{NodeID: "node-a", PartitionUUID: "77777701-aaaa-44a4-9b2a-07d927c803a7", State: k8s.StateSynced, Size: *resource.NewQuantity(1<<30, resource.BinarySI)},
				{NodeID: "node-b", PartitionUUID: "77777702-cccc-44a4-9b2a-07d927c803a7", State: k8s.StateSynced, Size: *resource.NewQuantity(1<<30, resource.BinarySI)},
				{NodeID: "node-a", PartitionUUID: "77777701-bbbb-44a4-9b2a-07d927c803a7", State: k8s.StateCreated, Size: *resource.NewQuantity(2<<30, resource.BinarySI)},
			},
			deviceByName: map[string]blkid.DeviceInfo{
				"nvme0n1p3":    {Name: "nvme0n1p3", PartitionUUID: "77777701-aaaa-44a4-9b2a-07d927c803a7"},
				"nvme1n1":      {Name: "nvme1n1", PartitionUUID: "77777702-cccc-44a4-9b2a-07d927c803a7"},
				expansionSpare: {Name: expansionSpare, PartitionUUID: "77777701-bbbb-44a4-9b2a-07d927c803a7"},
			},
			wantOldUUID: "77777701-aaaa-44a4-9b2a-07d927c803a7",
			wantSpare:   expansionSpare,
		},
		{
			name:         "respects_node_pairing",
			replicaCount: 2,
			mdMembers: map[string]string{
				"nvme0n1p3": "in_sync",
				"nvme1n1":   "in_sync",
			},
			partitions: []meshstorv1.MeshStorVolumePartition{
				{NodeID: "node-a", PartitionUUID: "77777701-aaaa-44a4-9b2a-07d927c803a7", State: k8s.StateSynced, Size: *resource.NewQuantity(1<<30, resource.BinarySI)},
				{NodeID: "node-b", PartitionUUID: "77777702-cccc-44a4-9b2a-07d927c803a7", State: k8s.StateSynced, Size: *resource.NewQuantity(1<<30, resource.BinarySI)},
				{NodeID: "node-b", PartitionUUID: "77777702-dddd-44a4-9b2a-07d927c803a7", State: k8s.StateCreated, Size: *resource.NewQuantity(2<<30, resource.BinarySI)},
			},
			deviceByName: map[string]blkid.DeviceInfo{
				"nvme0n1p3":    {Name: "nvme0n1p3", PartitionUUID: "77777701-aaaa-44a4-9b2a-07d927c803a7"},
				"nvme1n1":      {Name: "nvme1n1", PartitionUUID: "77777702-cccc-44a4-9b2a-07d927c803a7"},
				expansionSpare: {Name: expansionSpare, PartitionUUID: "77777702-dddd-44a4-9b2a-07d927c803a7"},
			},
			wantOldUUID: "77777702-cccc-44a4-9b2a-07d927c803a7",
			wantSpare:   expansionSpare,
		},
		{
			name:         "finds_in_sync_expansion_for_single_replica",
			replicaCount: 1,
			mdMembers: map[string]string{
				"nvme0n1p3":    "in_sync",
				expansionSpare: "in_sync",
			},
			partitions: []meshstorv1.MeshStorVolumePartition{
				{NodeID: "node-a", PartitionUUID: "77777701-aaaa-44a4-9b2a-07d927c803a7", State: k8s.StateSynced, Size: *resource.NewQuantity(1<<30, resource.BinarySI)},
				{NodeID: "node-a", PartitionUUID: "77777701-bbbb-44a4-9b2a-07d927c803a7", State: k8s.StateCreated, Size: *resource.NewQuantity(2<<30, resource.BinarySI)},
			},
			deviceByName: map[string]blkid.DeviceInfo{
				"nvme0n1p3":    {Name: "nvme0n1p3", PartitionUUID: "77777701-aaaa-44a4-9b2a-07d927c803a7"},
				expansionSpare: {Name: expansionSpare, PartitionUUID: "77777701-bbbb-44a4-9b2a-07d927c803a7"},
			},
			wantOldUUID: "77777701-aaaa-44a4-9b2a-07d927c803a7",
			wantSpare:   expansionSpare,
		},
		{
			name:         "skips_in_sync_expansion_for_multi_replica",
			replicaCount: 2,
			mdMembers: map[string]string{
				"nvme0n1p3":    "in_sync",
				"nvme1n1":      "in_sync",
				expansionSpare: "in_sync",
			},
			partitions: []meshstorv1.MeshStorVolumePartition{
				{NodeID: "node-a", PartitionUUID: "77777701-aaaa-44a4-9b2a-07d927c803a7", State: k8s.StateSynced, Size: *resource.NewQuantity(1<<30, resource.BinarySI)},
				{NodeID: "node-b", PartitionUUID: "77777702-cccc-44a4-9b2a-07d927c803a7", State: k8s.StateSynced, Size: *resource.NewQuantity(1<<30, resource.BinarySI)},
				{NodeID: "node-a", PartitionUUID: "77777701-bbbb-44a4-9b2a-07d927c803a7", State: k8s.StateCreated, Size: *resource.NewQuantity(2<<30, resource.BinarySI)},
			},
			deviceByName: map[string]blkid.DeviceInfo{
				"nvme0n1p3":    {Name: "nvme0n1p3", PartitionUUID: "77777701-aaaa-44a4-9b2a-07d927c803a7"},
				"nvme1n1":      {Name: "nvme1n1", PartitionUUID: "77777702-cccc-44a4-9b2a-07d927c803a7"},
				expansionSpare: {Name: expansionSpare, PartitionUUID: "77777701-bbbb-44a4-9b2a-07d927c803a7"},
			},
			wantOldUUID: "",
			wantSpare:   "",
		},
		{
			name:         "data_bearing_non_member_is_not_paired",
			replicaCount: 2,
			mdMembers: map[string]string{
				"nvme0n1p3": "in_sync",
				"nvme1n1":   "in_sync",
			},
			partitions: []meshstorv1.MeshStorVolumePartition{
				{NodeID: "node-a", PartitionUUID: "77777701-aaaa-44a4-9b2a-07d927c803a7", State: k8s.StateSynced, Size: *resource.NewQuantity(1<<30, resource.BinarySI)},
				{NodeID: "node-b", PartitionUUID: "77777702-cccc-44a4-9b2a-07d927c803a7", State: k8s.StateSynced, Size: *resource.NewQuantity(1<<30, resource.BinarySI)},
				{NodeID: "node-a", PartitionUUID: "77777701-bbbb-44a4-9b2a-07d927c803a7", State: k8s.StateCreated, Size: *resource.NewQuantity(2<<30, resource.BinarySI)},
			},
			deviceByName: map[string]blkid.DeviceInfo{
				"nvme0n1p3":    {Name: "nvme0n1p3", PartitionUUID: "77777701-aaaa-44a4-9b2a-07d927c803a7"},
				"nvme1n1":      {Name: "nvme1n1", PartitionUUID: "77777702-cccc-44a4-9b2a-07d927c803a7"},
				expansionSpare: {Name: expansionSpare, PartitionUUID: "77777701-bbbb-44a4-9b2a-07d927c803a7"},
			},
			readings: map[string]blkid.MDSuperblock{
				expansionSpare: {Events: 42, Role: "Active device 1", RaidDisks: 2, Copies: 2},
			},
			wantOldUUID: "",
			wantSpare:   "",
		},
		{
			name:         "idle_spare_member_is_not_paired",
			replicaCount: 2,
			mdMembers: map[string]string{
				"nvme0n1p3":    "in_sync",
				"nvme1n1":      "in_sync",
				expansionSpare: "spare,idle-spare",
			},
			partitions: []meshstorv1.MeshStorVolumePartition{
				{NodeID: "node-a", PartitionUUID: "77777701-aaaa-44a4-9b2a-07d927c803a7", State: k8s.StateSynced, Size: *resource.NewQuantity(1<<30, resource.BinarySI)},
				{NodeID: "node-b", PartitionUUID: "77777702-cccc-44a4-9b2a-07d927c803a7", State: k8s.StateSynced, Size: *resource.NewQuantity(1<<30, resource.BinarySI)},
				{NodeID: "node-a", PartitionUUID: "77777701-bbbb-44a4-9b2a-07d927c803a7", State: k8s.StateCreated, Size: *resource.NewQuantity(2<<30, resource.BinarySI)},
			},
			deviceByName: map[string]blkid.DeviceInfo{
				"nvme0n1p3":    {Name: "nvme0n1p3", PartitionUUID: "77777701-aaaa-44a4-9b2a-07d927c803a7"},
				"nvme1n1":      {Name: "nvme1n1", PartitionUUID: "77777702-cccc-44a4-9b2a-07d927c803a7"},
				expansionSpare: {Name: expansionSpare, PartitionUUID: "77777701-bbbb-44a4-9b2a-07d927c803a7"},
			},
			wantOldUUID: "",
			wantSpare:   "",
		},
	}

	for _, tt := range tests { //nolint:paralleltest // gomonkey patches are process-global
		t.Run(tt.name, func(t *testing.T) {
			patchJoinMedia(t, tt.readings)
			volumeCR := &meshstorv1.MeshStorVolume{}
			volumeCR.Spec.Capacity = *resource.NewQuantity(2<<30, resource.BinarySI)
			volumeCR.Spec.StripeWidth = 1
			if tt.replicaCount > 0 {
				volumeCR.Spec.ReplicaCount = tt.replicaCount
			}
			volumeCR.Status.Partitions = tt.partitions

			mdDevice := blkid.DeviceInfo{Name: "md0", MDMembers: tt.mdMembers}

			old, spare := findExpansionReplacementPair(context.Background(), volumeCR, mdDevice, tt.deviceByName, "local-node")
			if tt.wantOldUUID == "" {
				if old != nil || spare != "" {
					t.Fatalf("expected no pair, got old=%v spare=%s", old, spare)
				}

				return
			}
			if old == nil {
				t.Fatalf("expected old with UUID %s, got nil", tt.wantOldUUID)
			}
			if old.PartitionUUID != tt.wantOldUUID {
				t.Fatalf("old UUID=%s, want %s", old.PartitionUUID, tt.wantOldUUID)
			}
			if spare != tt.wantSpare {
				t.Fatalf("spare=%s, want %s", spare, tt.wantSpare)
			}
		})
	}
}

func TestProcessPartitionReplacement_ExpansionReplace(t *testing.T) { //nolint:paralleltest,funlen // gomonkey, test setup
	ctx := context.Background()
	k8sClient := &k8s.Client{}

	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Name = "pvc-expand-replace"
	volumeCR.Spec.Capacity = *resource.NewQuantity(2<<30, resource.BinarySI)
	volumeCR.Spec.ReplicaCount = 2
	volumeCR.Spec.StripeWidth = 1
	volumeCR.Status.Phase = k8s.PhaseExpanding
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: "node-a", PartitionUUID: "77777701-aaaa-44a4-9b2a-07d927c803a7", State: k8s.StateSynced, Size: *resource.NewQuantity(1<<30, resource.BinarySI)},
		{NodeID: "node-b", PartitionUUID: "77777702-cccc-44a4-9b2a-07d927c803a7", State: k8s.StateSynced, Size: *resource.NewQuantity(1<<30, resource.BinarySI)},
		{NodeID: "node-a", PartitionUUID: "77777701-bbbb-44a4-9b2a-07d927c803a7", State: k8s.StateCreated, Size: *resource.NewQuantity(2<<30, resource.BinarySI)},
	}

	mdDevice := blkid.DeviceInfo{
		Name:     "md0",
		MDAction: "idle",
		MDState:  "active",
		MDMembers: map[string]string{
			"nvme0n1p3": "in_sync",
			"nvme1n1":   "in_sync",
		},
	}

	patchJoinMedia(t, nil)
	patches := gomonkey.NewPatches()
	patches.ApplyFunc(devicecache.GetDevices,
		func(_ context.Context) ([]blkid.DeviceInfo, error) {
			return []blkid.DeviceInfo{
				{Name: "nvme0n1p3", PartitionUUID: "77777701-aaaa-44a4-9b2a-07d927c803a7"},
				{Name: "nvme1n1", PartitionUUID: "77777702-cccc-44a4-9b2a-07d927c803a7"},
				{Name: testDevice2n1, PartitionUUID: "77777701-bbbb-44a4-9b2a-07d927c803a7"},
			}, nil
		})

	var replacedOld string
	var replacedWith string
	patches.ApplyFunc(mdraid.ReplaceMember,
		func(_ context.Context, _ string, old string, with string) error {
			replacedOld = old
			replacedWith = with

			return nil
		})

	var updatedUUID string
	var updatedState string
	patches.ApplyMethodFunc(k8sClient, "RequestVolumePartitionStateUpdate",
		func(_ context.Context, _ *meshstorv1.MeshStorVolume, partitionUUID string, state string) error {
			updatedUUID = partitionUUID
			updatedState = state

			return nil
		})

	t.Cleanup(patches.Reset)

	err := ProcessPartitionReplacement(ctx, k8sClient, volumeCR, mdDevice, "local-node", nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if replacedOld != "nvme0n1p3" {
		t.Fatalf("expected --replace nvme0n1p3, got %s", replacedOld)
	}
	if replacedWith != testDevice2n1 {
		t.Fatalf("expected --with nvme2n1, got %s", replacedWith)
	}
	if updatedUUID != "77777701-aaaa-44a4-9b2a-07d927c803a7" { //nolint:goconst // test fixture UUID
		t.Fatalf("expected CR update for uuid-old-a, got %s", updatedUUID)
	}
	if updatedState != k8s.StateReplacing {
		t.Fatalf("expected state %s, got %s", k8s.StateReplacing, updatedState)
	}
	if volumeCR.Status.Phase != k8s.PhaseExpanding {
		t.Errorf("expected Phase = %q (preserved), got %q", k8s.PhaseExpanding, volumeCR.Status.Phase)
	}
}

func TestProcessPartitionReplacement_ExpansionFailRemove(t *testing.T) { //nolint:paralleltest,funlen // gomonkey, test setup
	ctx := context.Background()
	k8sClient := &k8s.Client{}

	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Name = "pvc-expand-failremove"
	volumeCR.Spec.Capacity = *resource.NewQuantity(2<<30, resource.BinarySI)
	volumeCR.Spec.ReplicaCount = 1
	volumeCR.Spec.StripeWidth = 1
	volumeCR.Status.Phase = k8s.PhaseExpanding
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: "node-a", PartitionUUID: "77777701-aaaa-44a4-9b2a-07d927c803a7", State: k8s.StateSynced, Size: *resource.NewQuantity(1<<30, resource.BinarySI)},
		{NodeID: "node-a", PartitionUUID: "77777701-bbbb-44a4-9b2a-07d927c803a7", State: k8s.StateCreated, Size: *resource.NewQuantity(2<<30, resource.BinarySI)},
	}

	mdDevice := blkid.DeviceInfo{
		Name:     "md0",
		MDAction: "idle",
		MDState:  "active",
		MDMembers: map[string]string{
			"nvme0n1p3":   "in_sync", // old (1 GiB)
			testDevice2n1: "in_sync", // expansion, synced
		},
	}

	patches := gomonkey.NewPatches()
	patches.ApplyFunc(devicecache.GetDevices,
		func(_ context.Context) ([]blkid.DeviceInfo, error) {
			// both positioned in_sync in the single mirror column
			return []blkid.DeviceInfo{
				{Name: "nvme0n1p3", PartitionUUID: "77777701-aaaa-44a4-9b2a-07d927c803a7", Slot: 0, Column: 1},
				{Name: testDevice2n1, PartitionUUID: "77777701-bbbb-44a4-9b2a-07d927c803a7", Slot: 1, Column: 1},
			}, nil
		})

	var updatedUUID string
	var updatedState string
	patches.ApplyMethodFunc(k8sClient, "RequestVolumePartitionStateUpdate",
		func(_ context.Context, _ *meshstorv1.MeshStorVolume, partitionUUID string, state string) error {
			updatedUUID = partitionUUID
			updatedState = state

			return nil
		})

	t.Cleanup(patches.Reset)

	err := ProcessPartitionReplacement(ctx, k8sClient, volumeCR, mdDevice, "local-node", nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if updatedUUID != "77777701-aaaa-44a4-9b2a-07d927c803a7" { //nolint:goconst // test fixture UUID
		t.Fatalf("expected CR update for uuid-small, got %s", updatedUUID)
	}
	if updatedState != k8s.StateReplacing {
		t.Fatalf("expected state %s, got %s", k8s.StateReplacing, updatedState)
	}
	if volumeCR.Status.Phase != k8s.PhaseExpanding {
		t.Errorf("expected Phase = %q (preserved), got %q", k8s.PhaseExpanding, volumeCR.Status.Phase)
	}
}

//nolint:paralleltest // gomonkey patches global functions
func TestInitiateRetireOrphan_RetiresMissingOrphan(t *testing.T) {
	ctx := context.Background()
	k8sClient := &k8s.Client{}

	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Name = "pvc-orphan-1"
	volumeCR.Spec.ReplicaCount = 2
	volumeCR.Spec.StripeWidth = 1
	volumeCR.Status.NodeName = testNodeC // workload host
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: testNodeA, PartitionUUID: "uuid-a", State: k8s.StateSynced},
		{NodeID: testNodeB, PartitionUUID: testOrphanBUUID, State: k8s.StateMissing},
		{NodeID: testNodeC, PartitionUUID: "uuid-c", State: k8s.StateSynced},
	}

	// Kernel array has node-a's and node-c's partitions; node-b's is the orphan.
	mdDevice := blkid.DeviceInfo{
		Name:      "md0",
		MDAction:  "idle",
		MDState:   "active",
		MDMembers: map[string]string{"nvme0n1p1": "in_sync", "nvme1n1p1": "in_sync"},
	}
	deviceByName := map[string]blkid.DeviceInfo{
		"nvme0n1p1": {Name: "nvme0n1p1", PartitionUUID: "uuid-a"},
		"nvme1n1p1": {Name: "nvme1n1p1", PartitionUUID: "uuid-c"},
	}

	var updatedUUID, updatedState string
	patches := gomonkey.NewPatches()
	patches.ApplyMethodFunc(k8sClient, "RequestVolumePartitionStateUpdate",
		func(_ context.Context, _ *meshstorv1.MeshStorVolume, partitionUUID string, state string) error {
			updatedUUID = partitionUUID
			updatedState = state

			return nil
		})
	t.Cleanup(patches.Reset)

	acted, err := initiateRetireOrphan(ctx, k8sClient, volumeCR, mdDevice, deviceByName, volumeCR.Status.NodeName)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !acted {
		t.Fatal("expected acted=true when an orphan exists")
	}
	if updatedUUID != testOrphanBUUID {
		t.Fatalf("expected uuid-b-orphan retired, got %q", updatedUUID)
	}
	if updatedState != k8s.StateDeleting {
		t.Fatalf("expected state=%q, got %q", k8s.StateDeleting, updatedState)
	}
}

//nolint:paralleltest // gomonkey patches global functions
func TestInitiateRetireOrphan_RefusesDuringSync(t *testing.T) {
	ctx := context.Background()
	k8sClient := &k8s.Client{}

	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Spec.ReplicaCount = 2
	volumeCR.Spec.StripeWidth = 1
	volumeCR.Status.NodeName = testNodeC
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: testNodeA, PartitionUUID: "uuid-a", State: k8s.StateSynced},
		{NodeID: testNodeB, PartitionUUID: testOrphanBUUID, State: k8s.StateMissing},
		{NodeID: testNodeC, PartitionUUID: "uuid-c", State: k8s.StateSyncing},
	}

	// MDAction is "recover" — sync in progress.
	mdDevice := blkid.DeviceInfo{
		Name:      "md0",
		MDAction:  "recover",
		MDState:   "active",
		MDMembers: map[string]string{"nvme0n1p1": "in_sync", "nvme1n1p1": "spare"},
	}
	deviceByName := map[string]blkid.DeviceInfo{
		"nvme0n1p1": {Name: "nvme0n1p1", PartitionUUID: "uuid-a"},
		"nvme1n1p1": {Name: "nvme1n1p1", PartitionUUID: "uuid-c"},
	}

	called := false
	patches := gomonkey.NewPatches()
	patches.ApplyMethodFunc(k8sClient, "RequestVolumePartitionStateUpdate",
		func(_ context.Context, _ *meshstorv1.MeshStorVolume, _ string, _ string) error {
			called = true
			return nil
		})
	t.Cleanup(patches.Reset)

	acted, err := initiateRetireOrphan(ctx, k8sClient, volumeCR, mdDevice, deviceByName, volumeCR.Status.NodeName)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if acted {
		t.Fatal("expected acted=false while sync is in progress")
	}
	if called {
		t.Fatal("RequestVolumePartitionStateUpdate must not be called mid-sync")
	}
}

//nolint:paralleltest // gomonkey patches global functions
func TestInitiateRetireOrphan_NoSurplusNoAction(t *testing.T) {
	ctx := context.Background()
	k8sClient := &k8s.Client{}

	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Spec.ReplicaCount = 2
	volumeCR.Spec.StripeWidth = 1
	volumeCR.Status.NodeName = testNodeA
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: testNodeA, PartitionUUID: "uuid-a", State: k8s.StateSynced},
		{NodeID: testNodeB, PartitionUUID: "uuid-b", State: k8s.StateSynced},
	}

	mdDevice := blkid.DeviceInfo{
		Name:      "md0",
		MDAction:  "idle",
		MDState:   "active",
		MDMembers: map[string]string{"nvme0n1p1": "in_sync", "nvme1n1p1": "in_sync"},
	}
	deviceByName := map[string]blkid.DeviceInfo{
		"nvme0n1p1": {Name: "nvme0n1p1", PartitionUUID: "uuid-a"},
		"nvme1n1p1": {Name: "nvme1n1p1", PartitionUUID: "uuid-b"},
	}

	called := false
	patches := gomonkey.NewPatches()
	patches.ApplyMethodFunc(k8sClient, "RequestVolumePartitionStateUpdate",
		func(_ context.Context, _ *meshstorv1.MeshStorVolume, _ string, _ string) error {
			called = true
			return nil
		})
	t.Cleanup(patches.Reset)

	acted, err := initiateRetireOrphan(ctx, k8sClient, volumeCR, mdDevice, deviceByName, volumeCR.Status.NodeName)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if acted || called {
		t.Fatalf("expected no action when CR has exactly replicaCount partitions, got acted=%v called=%v", acted, called)
	}
}

//nolint:paralleltest // gomonkey patches global functions
func TestInitiateRetireOrphan_NeverRetiresHostOrphanToDeleting(t *testing.T) {
	ctx := context.Background()
	k8sClient := &k8s.Client{}

	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Name = "pvc-host-no-disk"
	volumeCR.Spec.ReplicaCount = 2
	volumeCR.Spec.StripeWidth = 1
	volumeCR.Status.NodeName = testNodeC
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: testNodeA, NVMEoFNamespaceID: 1, PartitionUUID: "uuid-a", State: k8s.StateSynced},
		{NodeID: testNodeB, NVMEoFNamespaceID: 1, PartitionUUID: "uuid-b", State: k8s.StateSynced},
		{NodeID: testNodeC, NVMEoFNamespaceID: 1, PartitionUUID: "uuid-c-not-in-kernel", State: k8s.StateMissing},
	}

	mdDevice := blkid.DeviceInfo{
		Name:      testMDName,
		MDAction:  "idle",
		MDState:   "active",
		MDMembers: map[string]string{"nvme0n1p1": "in_sync", "nvme1n1p1": "in_sync"},
	}
	deviceByName := map[string]blkid.DeviceInfo{
		"nvme0n1p1": {Name: "nvme0n1p1", PartitionUUID: "uuid-a"},
		"nvme1n1p1": {Name: "nvme1n1p1", PartitionUUID: "uuid-b"},
	}

	// The host orphan has no on-disk partition, so revival cannot proceed. It
	// must still never be retired to Deleting (the data-safety invariant): the
	// host's entry is reused, not deleted. Such an orphan is left to the
	// member-missing timeout, not retired here. The one host orphan that is
	// retired is a fresh partition on disk that is smaller than the array and
	// so can never join.
	retiredToDeleting := false
	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	patches.ApplyFunc(volumeid.FindPartitionsByVolumeID,
		func(_ context.Context, _ string) ([]blkid.DeviceInfo, error) {
			return nil, nil
		})
	patches.ApplyMethodFunc(k8sClient, "RequestVolumePartitionStateUpdate",
		func(_ context.Context, _ *meshstorv1.MeshStorVolume, _ string, state string) error {
			if state == k8s.StateDeleting {
				retiredToDeleting = true
			}

			return nil
		})

	acted, err := initiateRetireOrphan(ctx, k8sClient, volumeCR, mdDevice, deviceByName, volumeCR.Status.NodeName)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if acted {
		t.Fatal("expected no action: a host orphan without disk backing is neither revived nor retired")
	}
	if retiredToDeleting {
		t.Fatal("must never retire the workload host's CR entry to Deleting")
	}
}

//nolint:paralleltest // gomonkey patches global functions
func TestInitiateRetireOrphan_UsesLocalNodeIDNotStatusNodeName(t *testing.T) {
	ctx := context.Background()
	k8sClient := &k8s.Client{}

	// Status.NodeName is stale — clobbered to a different node by a round-trip
	// migration race (the relocation-wedge failure mode). The real local node,
	// passed explicitly from the gRPC layer, is node-c. Host-orphan classification
	// MUST key on the explicit localNodeID, never Status.NodeName; otherwise the
	// host's own CR entry is mistaken for a remote orphan and retired to Deleting,
	// destroying the in-place locality recovery.
	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Name = "pvc-stale-nodename"
	volumeCR.Spec.ReplicaCount = 2
	volumeCR.Spec.StripeWidth = 1
	volumeCR.Status.NodeName = testNodeA // stale/clobbered, NOT the real local node
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: testNodeA, NVMEoFNamespaceID: 1, PartitionUUID: "uuid-a", State: k8s.StateSynced},
		{NodeID: testNodeB, NVMEoFNamespaceID: 1, PartitionUUID: "uuid-b", State: k8s.StateSynced},
		{NodeID: testNodeC, NVMEoFNamespaceID: 1, PartitionUUID: testHostOrphanUUID, State: k8s.StateMissing},
	}

	mdDevice := blkid.DeviceInfo{
		Name:      testMDName,
		MDAction:  "idle",
		MDState:   "active",
		MDMembers: map[string]string{"nvme0n1p1": "in_sync", "nvme1n1p1": "in_sync"},
	}
	deviceByName := map[string]blkid.DeviceInfo{
		"nvme0n1p1": {Name: "nvme0n1p1", PartitionUUID: "uuid-a"},
		"nvme1n1p1": {Name: "nvme1n1p1", PartitionUUID: "uuid-b"},
	}

	retiredToDeleting := false
	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	// No on-disk partition for the orphan, so revival cannot proceed; the only
	// remaining path is the remote-retire loop, which must skip it as host-local.
	patches.ApplyFunc(volumeid.FindPartitionsByVolumeID,
		func(_ context.Context, _ string) ([]blkid.DeviceInfo, error) {
			return nil, nil
		})
	patches.ApplyMethodFunc(k8sClient, "RequestVolumePartitionStateUpdate",
		func(_ context.Context, _ *meshstorv1.MeshStorVolume, _ string, state string) error {
			if state == k8s.StateDeleting {
				retiredToDeleting = true
			}

			return nil
		})

	// Pass the real local node (node-c) explicitly, as the gRPC layer does.
	acted, err := initiateRetireOrphan(ctx, k8sClient, volumeCR, mdDevice, deviceByName, testNodeC)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if acted {
		t.Fatal("expected no action: the host orphan (node-c) must be skipped via localNodeID, not the stale Status.NodeName (node-a)")
	}
	if retiredToDeleting {
		t.Fatal("regression: host-local orphan retired to Deleting because classification used Status.NodeName instead of localNodeID")
	}
}

//nolint:paralleltest // gomonkey patches global functions
func TestInitiateRetireOrphan_PrefersMissingThenLowestNodeID(t *testing.T) {
	ctx := context.Background()
	k8sClient := &k8s.Client{}

	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Spec.ReplicaCount = 1
	volumeCR.Spec.StripeWidth = 1
	volumeCR.Status.NodeName = testNodeC
	// Two orphans (neither in kernel): node-z is Faulty, node-b is Missing.
	// Missing wins regardless of NodeID order.
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: testNodeC, PartitionUUID: "uuid-c", State: k8s.StateSynced},
		{NodeID: testNodeZ, PartitionUUID: "uuid-z", State: k8s.StateFaulty},
		{NodeID: testNodeB, PartitionUUID: "uuid-b", State: k8s.StateMissing},
	}

	mdDevice := blkid.DeviceInfo{
		Name:      "md0",
		MDAction:  "idle",
		MDState:   "active",
		MDMembers: map[string]string{"nvme0n1p1": "in_sync"},
	}
	deviceByName := map[string]blkid.DeviceInfo{
		"nvme0n1p1": {Name: "nvme0n1p1", PartitionUUID: "uuid-c"},
	}

	var updatedUUID string
	patches := gomonkey.NewPatches()
	patches.ApplyMethodFunc(k8sClient, "RequestVolumePartitionStateUpdate",
		func(_ context.Context, _ *meshstorv1.MeshStorVolume, partitionUUID string, _ string) error {
			updatedUUID = partitionUUID
			return nil
		})
	t.Cleanup(patches.Reset)

	acted, err := initiateRetireOrphan(ctx, k8sClient, volumeCR, mdDevice, deviceByName, volumeCR.Status.NodeName)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !acted || updatedUUID != "uuid-b" {
		t.Fatalf("expected uuid-b (Missing) retired first; got acted=%v uuid=%q", acted, updatedUUID)
	}
}

//nolint:paralleltest // gomonkey patches global functions
func TestProcessPartitionReplacement_RetiresOrphanInPreference(t *testing.T) {
	ctx := context.Background()
	k8sClient := &k8s.Client{}

	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Name = "pvc-orphan-flow"
	volumeCR.Spec.ReplicaCount = 2
	volumeCR.Spec.StripeWidth = 1
	volumeCR.Status.NodeName = testNodeC
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: testNodeA, PartitionUUID: "uuid-a", State: k8s.StateSynced},
		{NodeID: testNodeB, PartitionUUID: testOrphanBUUID, State: k8s.StateMissing},
		{NodeID: testNodeC, PartitionUUID: "uuid-c", State: k8s.StateSynced},
	}

	mdDevice := blkid.DeviceInfo{
		Name:      "md0",
		MDAction:  "idle",
		MDState:   "active",
		MDMembers: map[string]string{"nvme0n1p1": "in_sync", "nvme1n1p1": "in_sync"},
	}

	patches := gomonkey.NewPatches()
	patches.ApplyFunc(devicecache.GetDevices,
		func(_ context.Context) ([]blkid.DeviceInfo, error) {
			return []blkid.DeviceInfo{
				{Name: "nvme0n1p1", PartitionUUID: "uuid-a"},
				{Name: "nvme1n1p1", PartitionUUID: "uuid-c"},
			}, nil
		})

	var updatedUUID, updatedState string
	patches.ApplyMethodFunc(k8sClient, "RequestVolumePartitionStateUpdate",
		func(_ context.Context, _ *meshstorv1.MeshStorVolume, partitionUUID string, state string) error {
			updatedUUID = partitionUUID
			updatedState = state

			return nil
		})

	t.Cleanup(patches.Reset)

	err := ProcessPartitionReplacement(ctx, k8sClient, volumeCR, mdDevice, "local-node", nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if updatedUUID != testOrphanBUUID {
		t.Fatalf("expected uuid-b-orphan retired, got %q", updatedUUID)
	}
	if updatedState != k8s.StateDeleting {
		t.Fatalf("expected state=%q, got %q", k8s.StateDeleting, updatedState)
	}
}

//nolint:paralleltest // gomonkey patches global functions
func TestProcessPartitionReplacement_ReplicaCount1OverReplicated(t *testing.T) {
	ctx := context.Background()
	k8sClient := &k8s.Client{}

	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Name = "pvc-rc1-overreplicated"
	volumeCR.Spec.ReplicaCount = 1
	volumeCR.Spec.StripeWidth = 1
	volumeCR.Status.NodeName = testNodeB // new workload host
	// 2 partitions, BOTH in kernel — kernel auto-filled the missing slot during
	// migration; expected steady state is HasExcessMembers=true → initiateFailRemove.
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: testNodeA, PartitionUUID: "77777701-aaaa-44a4-9b2a-07d927c803a7", State: k8s.StateSynced},
		{NodeID: testNodeB, PartitionUUID: "77777701-bbbb-44a4-9b2a-07d927c803a7", State: k8s.StateSynced},
	}

	mdDevice := blkid.DeviceInfo{
		Name:      "md0",
		MDAction:  "idle",
		MDState:   "active",
		MDMembers: map[string]string{"nvme0n1p1": "in_sync", "nvme1n1p1": "in_sync"},
	}

	patches := gomonkey.NewPatches()
	patches.ApplyFunc(devicecache.GetDevices,
		func(_ context.Context) ([]blkid.DeviceInfo, error) {
			// both positioned in_sync in the single mirror column
			return []blkid.DeviceInfo{
				{Name: "nvme0n1p1", PartitionUUID: "77777701-aaaa-44a4-9b2a-07d927c803a7", Slot: 0, Column: 1},
				{Name: "nvme1n1p1", PartitionUUID: "77777701-bbbb-44a4-9b2a-07d927c803a7", Slot: 1, Column: 1},
			}, nil
		})

	var updatedUUID, updatedState string
	patches.ApplyMethodFunc(k8sClient, "RequestVolumePartitionStateUpdate",
		func(_ context.Context, _ *meshstorv1.MeshStorVolume, partitionUUID string, state string) error {
			updatedUUID = partitionUUID
			updatedState = state

			return nil
		})
	patches.ApplyMethodFunc(k8sClient, "UpdateVolumePhase",
		func(_ context.Context, _ string, _ string) error { return nil })

	// Stub the slowest-finder to deterministically pick uuid-a (the remote).
	patches.ApplyFunc(FindFaultyOrSlowestPartition,
		func(_ context.Context, _ string, _ blkid.DeviceInfo, _ map[string]nodeinfo.NodeInfo, _ *meshstorv1.MeshStorVolume, _ string, _ map[int]bool) (*blkid.DeviceInfo, error) {
			return &blkid.DeviceInfo{Name: "nvme0n1p1", PartitionUUID: "77777701-aaaa-44a4-9b2a-07d927c803a7"}, nil
		})
	t.Cleanup(patches.Reset)

	err := ProcessPartitionReplacement(ctx, k8sClient, volumeCR, mdDevice, "local-node", nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// Expect fail+remove (StateReplacing), NOT orphan retire (StateDeleting).
	if updatedUUID != "77777701-aaaa-44a4-9b2a-07d927c803a7" {
		t.Fatalf("expected uuid-a marked, got %q", updatedUUID)
	}
	if updatedState != k8s.StateReplacing {
		t.Fatalf("expected StateReplacing (fail+remove path), got %q — orphan retire fired by mistake", updatedState)
	}
}

//nolint:paralleltest // gomonkey patches global functions
func TestProcessPartitionReplacement_ReplicaCount1OrphanRetired(t *testing.T) {
	ctx := context.Background()
	k8sClient := &k8s.Client{}

	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Name = "pvc-rc1-orphan"
	volumeCR.Spec.ReplicaCount = 1
	volumeCR.Spec.StripeWidth = 1
	volumeCR.Status.NodeName = testNodeB // workload host
	// 2 CR entries, but kernel only has 1 (uuid-b on node-b).
	// uuid-a is a Missing orphan (e.g., previous host disconnected
	// after migration completed but before fail+remove ran).
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: testNodeA, PartitionUUID: "uuid-a", State: k8s.StateMissing},
		{NodeID: testNodeB, PartitionUUID: "uuid-b", State: k8s.StateSynced},
	}

	mdDevice := blkid.DeviceInfo{
		Name:      "md0",
		MDAction:  "idle",
		MDState:   "active",
		MDMembers: map[string]string{"nvme0n1p1": "in_sync"},
	}

	patches := gomonkey.NewPatches()
	patches.ApplyFunc(devicecache.GetDevices,
		func(_ context.Context) ([]blkid.DeviceInfo, error) {
			return []blkid.DeviceInfo{{Name: "nvme0n1p1", PartitionUUID: "uuid-b"}}, nil
		})

	var updatedUUID, updatedState string
	patches.ApplyMethodFunc(k8sClient, "RequestVolumePartitionStateUpdate",
		func(_ context.Context, _ *meshstorv1.MeshStorVolume, partitionUUID string, state string) error {
			updatedUUID = partitionUUID
			updatedState = state

			return nil
		})
	t.Cleanup(patches.Reset)

	err := ProcessPartitionReplacement(ctx, k8sClient, volumeCR, mdDevice, "local-node", nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if updatedUUID != "uuid-a" {
		t.Fatalf("expected uuid-a (orphan) retired, got %q", updatedUUID)
	}
	if updatedState != k8s.StateDeleting {
		t.Fatalf("expected StateDeleting (orphan retire), got %q", updatedState)
	}
}

//nolint:paralleltest // gomonkey patches global functions
func TestInitiateRetireOrphan_RefusesIncompleteDeviceCache(t *testing.T) {
	ctx := context.Background()
	k8sClient := &k8s.Client{}

	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Spec.ReplicaCount = 2
	volumeCR.Spec.StripeWidth = 1
	volumeCR.Status.NodeName = testNodeC
	// Real surplus: 3 CR entries, kernel has 2.
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: testNodeA, PartitionUUID: "uuid-a", State: k8s.StateSynced},
		{NodeID: testNodeB, PartitionUUID: testOrphanBUUID, State: k8s.StateMissing},
		{NodeID: testNodeC, PartitionUUID: "uuid-c", State: k8s.StateSynced},
	}

	mdDevice := blkid.DeviceInfo{
		Name:      "md0",
		MDAction:  "idle",
		MDState:   "active",
		MDMembers: map[string]string{"nvme0n1p1": "in_sync", "nvme1n1p1": "in_sync"},
	}
	// Simulate broken device cache: nvme1n1p1 is unresolvable. Without the
	// guard, isPartitionInArray would return false for uuid-c, and Guard 3
	// would happily pick uuid-c (a real kernel member) as the orphan to
	// retire — that is the data-loss path this guard prevents.
	deviceByName := map[string]blkid.DeviceInfo{
		"nvme0n1p1": {Name: "nvme0n1p1", PartitionUUID: "uuid-a"},
	}

	called := false
	patches := gomonkey.NewPatches()
	patches.ApplyMethodFunc(k8sClient, "RequestVolumePartitionStateUpdate",
		func(_ context.Context, _ *meshstorv1.MeshStorVolume, _ string, _ string) error {
			called = true

			return nil
		})
	t.Cleanup(patches.Reset)

	acted, err := initiateRetireOrphan(ctx, k8sClient, volumeCR, mdDevice, deviceByName, volumeCR.Status.NodeName)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if acted || called {
		t.Fatal("expected no action when device cache cannot resolve every kernel member")
	}
}

//nolint:paralleltest,dupl // gomonkey patches global functions; same shape as SkipsWorkloadHost but tests a different guard
func TestInitiateRetireOrphan_SkipsSyncedOrphan(t *testing.T) {
	ctx := context.Background()
	k8sClient := &k8s.Client{}

	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Spec.ReplicaCount = 2
	volumeCR.Spec.StripeWidth = 1
	volumeCR.Status.NodeName = testNodeC
	// uuid-b's CR state is Synced even though it is not in the kernel array.
	// This is a transient mismatch that the next observation pass will
	// reconcile (typically to Missing). Guard 3 must NOT retire it; doing
	// so risks deleting a partition that's about to be re-observed as in
	// the array.
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: testNodeA, PartitionUUID: "uuid-a", State: k8s.StateSynced},
		{NodeID: testNodeB, PartitionUUID: "uuid-b", State: k8s.StateSynced},
		{NodeID: testNodeC, PartitionUUID: "uuid-c", State: k8s.StateSynced},
	}

	mdDevice := blkid.DeviceInfo{
		Name:      "md0",
		MDAction:  "idle",
		MDState:   "active",
		MDMembers: map[string]string{"nvme0n1p1": "in_sync", "nvme1n1p1": "in_sync"},
	}
	deviceByName := map[string]blkid.DeviceInfo{
		"nvme0n1p1": {Name: "nvme0n1p1", PartitionUUID: "uuid-a"},
		"nvme1n1p1": {Name: "nvme1n1p1", PartitionUUID: "uuid-c"},
	}

	called := false
	patches := gomonkey.NewPatches()
	patches.ApplyMethodFunc(k8sClient, "RequestVolumePartitionStateUpdate",
		func(_ context.Context, _ *meshstorv1.MeshStorVolume, _ string, _ string) error {
			called = true

			return nil
		})
	t.Cleanup(patches.Reset)

	acted, err := initiateRetireOrphan(ctx, k8sClient, volumeCR, mdDevice, deviceByName, volumeCR.Status.NodeName)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if acted || called {
		t.Fatal("expected no action — a Synced (not Missing/Faulty) CR entry not in array is a transient mismatch, not an orphan")
	}
}

// TestInitiateRetireOrphan_RetiresStaleCreatedRemoteOrphan pins the fix for the
// StateCreated black hole reproduced live. StateCreated is written
// by NodeStageVolume, the reconciler and the expansion paths, and nothing ever
// transitions a partition out of it: buildObservedSnapshot only converts an
// array-absent entry to Missing when its state is in MountedPartitionStates,
// which StateCreated is not, so the entry is carried forward verbatim forever
// while every reclamation path waits for Missing/Faulty. The CR then holds more
// partitions than replicaCount*stripeWidth permanently.
//
// A create intent that is still unconsummated after memberMissingTimeout, with
// the array already at its full in-sync complement (guard 1), is surplus: the
// same reasoning and the same clock the Missing path already uses.
//
//nolint:paralleltest // gomonkey patches global functions
func TestInitiateRetireOrphan_RetiresStaleCreatedRemoteOrphan(t *testing.T) {
	ctx := context.Background()
	k8sClient := &k8s.Client{}

	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Name = "pvc-orphan-created"
	volumeCR.Spec.ReplicaCount = 2
	volumeCR.Spec.StripeWidth = 1
	volumeCR.Spec.MemberMissingTimeout = 60
	volumeCR.Status.NodeName = testNodeC
	stale := metav1.Time{Time: time.Now().Add(-2 * time.Minute)}
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: testNodeA, PartitionUUID: "uuid-a", State: k8s.StateSynced},
		{NodeID: testNodeB, PartitionUUID: testOrphanBUUID, State: k8s.StateCreated, UpdatedAt: &stale},
		{NodeID: testNodeC, PartitionUUID: "uuid-c", State: k8s.StateSynced},
	}

	mdDevice := blkid.DeviceInfo{
		Name:      "md0",
		MDAction:  "idle",
		MDState:   "active",
		MDMembers: map[string]string{"nvme0n1p1": "in_sync", "nvme1n1p1": "in_sync"},
	}
	deviceByName := map[string]blkid.DeviceInfo{
		"nvme0n1p1": {Name: "nvme0n1p1", PartitionUUID: "uuid-a"},
		"nvme1n1p1": {Name: "nvme1n1p1", PartitionUUID: "uuid-c"},
	}

	var updatedUUID, updatedState string
	patches := gomonkey.NewPatches()
	patches.ApplyMethodFunc(k8sClient, "RequestVolumePartitionStateUpdate",
		func(_ context.Context, _ *meshstorv1.MeshStorVolume, partitionUUID string, state string) error {
			updatedUUID, updatedState = partitionUUID, state

			return nil
		})
	t.Cleanup(patches.Reset)

	acted, err := initiateRetireOrphan(ctx, k8sClient, volumeCR, mdDevice, deviceByName, volumeCR.Status.NodeName)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !acted {
		t.Fatal("expected acted=true for a stale, array-absent Created orphan")
	}
	if updatedUUID != testOrphanBUUID || updatedState != k8s.StateDeleting {
		t.Fatalf("expected uuid-b-orphan -> %q, got %q -> %q", k8s.StateDeleting, updatedUUID, updatedState)
	}
}

// TestInitiateRetireOrphan_SkipsUnripeCreatedOrphan is the companion that must
// keep passing. A partition is legitimately Created and array-absent between its
// creation and its `mdadm --add`, and an entry with no UpdatedAt carries no clock
// at all — neither may be retired.
//
//nolint:paralleltest // gomonkey patches global functions
func TestInitiateRetireOrphan_SkipsUnripeCreatedOrphan(t *testing.T) {
	fresh := metav1.Time{Time: time.Now()}
	for name, updatedAt := range map[string]*metav1.Time{"fresh": &fresh, "noClock": nil} {
		ctx := context.Background()
		k8sClient := &k8s.Client{}

		volumeCR := &meshstorv1.MeshStorVolume{}
		volumeCR.Spec.ReplicaCount = 2
		volumeCR.Spec.StripeWidth = 1
		volumeCR.Spec.MemberMissingTimeout = 60
		volumeCR.Status.NodeName = testNodeC
		volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
			{NodeID: testNodeA, PartitionUUID: "uuid-a", State: k8s.StateSynced},
			{NodeID: testNodeB, PartitionUUID: "uuid-b", State: k8s.StateCreated, UpdatedAt: updatedAt},
			{NodeID: testNodeC, PartitionUUID: "uuid-c", State: k8s.StateSynced},
		}

		mdDevice := blkid.DeviceInfo{
			Name:      "md0",
			MDAction:  "idle",
			MDState:   "active",
			MDMembers: map[string]string{"nvme0n1p1": "in_sync", "nvme1n1p1": "in_sync"},
		}
		deviceByName := map[string]blkid.DeviceInfo{
			"nvme0n1p1": {Name: "nvme0n1p1", PartitionUUID: "uuid-a"},
			"nvme1n1p1": {Name: "nvme1n1p1", PartitionUUID: "uuid-c"},
		}

		called := false
		patches := gomonkey.NewPatches()
		patches.ApplyMethodFunc(k8sClient, "RequestVolumePartitionStateUpdate",
			func(_ context.Context, _ *meshstorv1.MeshStorVolume, _ string, _ string) error {
				called = true

				return nil
			})

		acted, err := initiateRetireOrphan(ctx, k8sClient, volumeCR, mdDevice, deviceByName, volumeCR.Status.NodeName)
		patches.Reset()
		if err != nil {
			t.Fatalf("%s: unexpected error: %v", name, err)
		}
		if acted || called {
			t.Fatalf("%s: expected no action — an unripe Created entry may still be about to join the array", name)
		}
	}
}

//nolint:paralleltest // gomonkey patches global functions
//nolint:paralleltest // gomonkey patches global functions
func TestInitiateRetireOrphan_RetiresFaultyOrphan(t *testing.T) {
	ctx := context.Background()
	k8sClient := &k8s.Client{}

	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Spec.ReplicaCount = 2
	volumeCR.Spec.StripeWidth = 1
	volumeCR.Status.NodeName = testNodeC
	// Only one orphan and it is StateFaulty (kernel marked it bad and
	// dropped it from the array). Should be retired.
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: testNodeA, PartitionUUID: "uuid-a", State: k8s.StateSynced},
		{NodeID: testNodeB, PartitionUUID: "uuid-b-faulty", State: k8s.StateFaulty},
		{NodeID: testNodeC, PartitionUUID: "uuid-c", State: k8s.StateSynced},
	}

	mdDevice := blkid.DeviceInfo{
		Name:      "md0",
		MDAction:  "idle",
		MDState:   "active",
		MDMembers: map[string]string{"nvme0n1p1": "in_sync", "nvme1n1p1": "in_sync"},
	}
	deviceByName := map[string]blkid.DeviceInfo{
		"nvme0n1p1": {Name: "nvme0n1p1", PartitionUUID: "uuid-a"},
		"nvme1n1p1": {Name: "nvme1n1p1", PartitionUUID: "uuid-c"},
	}

	var updatedUUID, updatedState string
	patches := gomonkey.NewPatches()
	patches.ApplyMethodFunc(k8sClient, "RequestVolumePartitionStateUpdate",
		func(_ context.Context, _ *meshstorv1.MeshStorVolume, partitionUUID string, state string) error {
			updatedUUID = partitionUUID
			updatedState = state

			return nil
		})
	t.Cleanup(patches.Reset)

	acted, err := initiateRetireOrphan(ctx, k8sClient, volumeCR, mdDevice, deviceByName, volumeCR.Status.NodeName)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !acted || updatedUUID != "uuid-b-faulty" || updatedState != k8s.StateDeleting {
		t.Fatalf("expected uuid-b-faulty retired to StateDeleting, got acted=%v uuid=%q state=%q",
			acted, updatedUUID, updatedState)
	}
}

//nolint:funlen,paralleltest // gomonkey patches global functions
func TestInitiateReplaceMember_PrefersWantReplacementOverLatency(t *testing.T) {
	ctx := context.Background()

	// Arrange: one full three-way mirror column of remote-ish members + one
	// fresh non-member copy. uuid-want is StateWantReplacement; uuid-slow would
	// otherwise win on latency. Expect mdadm --replace to target uuid-want
	// (nvme1n1p1).
	mdDevice := blkid.DeviceInfo{
		Name: testMDName, MDRaidDisks: 3, MDCopies: 3,
		MDMembers: map[string]string{
			testPartition0n1: "in_sync",
			testPartition1n1: "in_sync",
			testPartition2n1: "in_sync",
		},
		MDMemberSlots: map[string]int{testPartition0n1: 0, testPartition1n1: 1, testPartition2n1: 2},
	}

	devices := []blkid.DeviceInfo{
		{Name: testPartition0n1, Holders: []string{testMDName}, MDState: "in_sync", PartitionUUID: "77777701-1111-44a4-9b2a-07d927c803a7"},
		{
			Name:                testPartition1n1,
			Holders:             []string{testMDName},
			MDState:             "in_sync",
			PartitionUUID:       "77777701-2222-44a4-9b2a-07d927c803a7",
			NVMEoFQualifiedName: "nqn.2025-12.io.meshstor:tcp:node-want:local-node",
		},
		{
			Name:                testPartition2n1,
			Holders:             []string{testMDName},
			MDState:             "in_sync",
			PartitionUUID:       "77777701-3333-44a4-9b2a-07d927c803a7",
			NVMEoFQualifiedName: "nqn.2025-12.io.meshstor:tcp:node-slow:local-node",
		},
		{
			Name:                testPartition3n1,
			PartitionUUID:       "77777701-4444-44a4-9b2a-07d927c803a7",
			NVMEoFQualifiedName: "nqn.2025-12.io.meshstor:tcp:node-spare:local-node",
		},
	}

	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Spec.ReplicaCount = 2
	volumeCR.Spec.StripeWidth = 1
	volumeCR.Status.Phase = k8s.PhaseSynced
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: "local-node", PartitionUUID: "77777701-1111-44a4-9b2a-07d927c803a7", State: k8s.StateSynced},
		{NodeID: "node-want", PartitionUUID: "77777701-2222-44a4-9b2a-07d927c803a7", State: k8s.StateWantReplacement},
		{NodeID: "node-slow", PartitionUUID: "77777701-3333-44a4-9b2a-07d927c803a7", State: k8s.StateSynced},
		{NodeID: "node-spare", PartitionUUID: "77777701-4444-44a4-9b2a-07d927c803a7", State: k8s.StateIdleSpare},
	}

	patches := gomonkey.NewPatches()
	patches.ApplyFunc(devicecache.GetDevices, func(_ context.Context) ([]blkid.DeviceInfo, error) {
		return devices, nil
	})
	patches.ApplyFunc(volumeid.IsMeshstorRemotePartition, func(d blkid.DeviceInfo) bool {
		return d.NVMEoFQualifiedName != ""
	})
	patches.ApplyFunc(nvmeof.MeasureControllerLatency, func(_ context.Context, deviceName string) (time.Duration, error) {
		switch deviceName {
		case testPartition1n1:
			return 10 * time.Millisecond, nil
		case testPartition2n1:
			return 500 * time.Millisecond, nil
		}

		return 0, nil
	})

	var capturedOld, capturedNew string
	patches.ApplyFunc(mdraid.ReplaceMember, func(_ context.Context, _ string, oldMember string, newMember string) error {
		capturedOld = oldMember
		capturedNew = newMember

		return nil
	})

	var capturedUpdateUUID, capturedUpdateState string
	patches.ApplyMethodFunc(&k8s.Client{}, "RequestVolumePartitionStateUpdate",
		func(_ context.Context, _ *meshstorv1.MeshStorVolume, partitionUUID string, newState string) error {
			capturedUpdateUUID = partitionUUID
			capturedUpdateState = newState

			return nil
		})
	t.Cleanup(patches.Reset)
	patchJoinMedia(t, nil)

	deviceByName := map[string]blkid.DeviceInfo{
		testPartition0n1: devices[0],
		testPartition1n1: devices[1],
		testPartition2n1: devices[2],
		testPartition3n1: devices[3],
	}
	nodes := map[string]nodeinfo.NodeInfo{
		"node-want":  {Ready: true},
		"node-slow":  {Ready: true},
		"node-spare": {Ready: true},
	}

	acted, err := initiateReplaceMember(ctx, nil, volumeCR, mdDevice, deviceByName, "local-node", nodes)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !acted || capturedOld != testPartition1n1 {
		t.Fatalf("expected --replace candidate %s (uuid-want), got acted=%v %q", testPartition1n1, acted, capturedOld)
	}
	if capturedNew != testPartition3n1 {
		t.Fatalf("expected --with spare %s, got %q", testPartition3n1, capturedNew)
	}
	if capturedUpdateUUID != "77777701-2222-44a4-9b2a-07d927c803a7" {
		t.Fatalf("expected CR update for uuid-want, got %q", capturedUpdateUUID)
	}
	if capturedUpdateState != k8s.StateReplacing {
		t.Fatalf("expected CR transition to Replacing, got %q", capturedUpdateState)
	}
	if volumeCR.Status.Phase != k8s.PhaseReplacing {
		t.Fatalf("expected volume Phase=Replacing, got %q", volumeCR.Status.Phase)
	}
}

//nolint:funlen,paralleltest // gomonkey patches global functions
func TestInitiateFailRemove_PrefersWantReplacementOverLatency(t *testing.T) {
	ctx := context.Background()

	// Arrange: replicaCount=1, three members (1 local + 2 remote in_sync).
	// HasExcessMembers and AreDeviceMembersSynced are stubbed true. uuid-want
	// is StateWantReplacement; uuid-slow would otherwise win on latency.
	mdDevice := blkid.DeviceInfo{
		Name: testMDName,
		MDMembers: map[string]string{
			testPartition0n1: "in_sync",
			testPartition1n1: "in_sync",
			testPartition2n1: "in_sync",
		},
	}

	// all three positioned in_sync in the single mirror column
	devices := []blkid.DeviceInfo{
		{Name: testPartition0n1, Holders: []string{testMDName}, MDState: "in_sync", Slot: 0, Column: 1, PartitionUUID: "77777701-1111-44a4-9b2a-07d927c803a7"},
		{
			Name:                testPartition1n1,
			Holders:             []string{testMDName},
			MDState:             "in_sync",
			Slot:                1,
			Column:              1,
			PartitionUUID:       "77777701-2222-44a4-9b2a-07d927c803a7",
			NVMEoFQualifiedName: "nqn.2025-12.io.meshstor:tcp:node-want:local-node",
		},
		{
			Name:                testPartition2n1,
			Holders:             []string{testMDName},
			MDState:             "in_sync",
			Slot:                2,
			Column:              1,
			PartitionUUID:       "77777701-3333-44a4-9b2a-07d927c803a7",
			NVMEoFQualifiedName: "nqn.2025-12.io.meshstor:tcp:node-slow:local-node",
		},
	}

	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Spec.ReplicaCount = 1
	volumeCR.Spec.StripeWidth = 1
	volumeCR.Status.Phase = k8s.PhaseSynced
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: "local-node", PartitionUUID: "77777701-1111-44a4-9b2a-07d927c803a7", State: k8s.StateSynced},
		{NodeID: "node-want", PartitionUUID: "77777701-2222-44a4-9b2a-07d927c803a7", State: k8s.StateWantReplacement},
		{NodeID: "node-slow", PartitionUUID: "77777701-3333-44a4-9b2a-07d927c803a7", State: k8s.StateSynced},
	}

	patches := gomonkey.NewPatches()
	patches.ApplyFunc(devicecache.GetDevices, func(_ context.Context) ([]blkid.DeviceInfo, error) {
		return devices, nil
	})
	patches.ApplyFunc(volumeid.IsMeshstorRemotePartition, func(d blkid.DeviceInfo) bool {
		return d.NVMEoFQualifiedName != ""
	})
	patches.ApplyFunc(nvmeof.MeasureControllerLatency, func(_ context.Context, deviceName string) (time.Duration, error) {
		switch deviceName {
		case testPartition1n1:
			return 10 * time.Millisecond, nil
		case testPartition2n1:
			return 500 * time.Millisecond, nil
		}

		return 0, nil
	})
	patches.ApplyFunc(mdraid.HasExcessMembers, func(_ blkid.DeviceInfo, _ int, _ int) bool {
		return true
	})
	patches.ApplyFunc(mdraid.AreDeviceMembersSynced, func(_ blkid.DeviceInfo, _ int, _ int) bool {
		return true
	})

	var capturedUpdateUUID, capturedUpdateState string
	patches.ApplyMethodFunc(&k8s.Client{}, "RequestVolumePartitionStateUpdate",
		func(_ context.Context, _ *meshstorv1.MeshStorVolume, partitionUUID string, newState string) error {
			capturedUpdateUUID = partitionUUID
			capturedUpdateState = newState

			return nil
		})
	var capturedPhase string
	patches.ApplyMethodFunc(&k8s.Client{}, "UpdateVolumePhase",
		func(_ context.Context, _ string, phase string) error {
			capturedPhase = phase

			return nil
		})
	t.Cleanup(patches.Reset)

	nodes := map[string]nodeinfo.NodeInfo{
		"node-want": {Ready: true},
		"node-slow": {Ready: true},
	}

	// All three members are column YY=1; at replicaCount=1 that column is
	// over-provisioned, so the per-column gate admits a removal.
	deviceByName := map[string]blkid.DeviceInfo{
		testPartition0n1: devices[0],
		testPartition1n1: devices[1],
		testPartition2n1: devices[2],
	}

	err := initiateFailRemove(ctx, nil, volumeCR, mdDevice, deviceByName, "local-node", nodes)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if capturedUpdateUUID != "77777701-2222-44a4-9b2a-07d927c803a7" {
		t.Fatalf("expected CR update for uuid-want, got %q", capturedUpdateUUID)
	}
	if capturedUpdateState != k8s.StateReplacing {
		t.Fatalf("expected CR transition to Replacing, got %q", capturedUpdateState)
	}
	if capturedPhase != k8s.PhaseReplacing {
		t.Fatalf("expected UpdateVolumePhase(%q), got %q", k8s.PhaseReplacing, capturedPhase)
	}
	if volumeCR.Status.Phase != k8s.PhaseReplacing {
		t.Fatalf("expected volume Phase=Replacing, got %q", volumeCR.Status.Phase)
	}
}

func TestNodeHoldsMemberInColumn(t *testing.T) {
	t.Parallel()
	// A remote member owned by node-a (NQN encodes source node-a).
	const remoteNQN = "nqn.2025-12.io.meshstor:tcp:" + testNodeA + ":" + testNodeC

	mdDevice := blkid.DeviceInfo{
		Name:      testMDName,
		MDMembers: map[string]string{"nvme0n1p1": "in_sync", "nvme1n1p1": "in_sync"},
	}
	deviceByName := map[string]blkid.DeviceInfo{
		// Host-local member physically in column 1 whose GPT UUID is CORRUPT
		// (undecodable). The physical guard must still detect it.
		"nvme0n1p1": {Name: "nvme0n1p1", PartitionUUID: "corrupt-not-a-meshstor-uuid", Column: 1},
		// Remote member (owner node-a), physically column 1 — must NOT count for node-c.
		"nvme1n1p1": {
			Name: "nvme1n1p1", PartitionUUID: "77777701-bbbb-44a4-9b2a-07d927c803a7",
			Column: 1, NVMEoFQualifiedName: remoteNQN,
		},
	}

	// Column 1: host node-c physically holds a member (despite its corrupt UUID) → true.
	if !nodeHoldsMemberInColumn(mdDevice, deviceByName, testNodeC, testNodeC, 1, "", "") {
		t.Fatal("expected true for column 1 (host holds a physical member with a corrupt UUID)")
	}
	// Column 2: host node-c has no live member there → false (revival would be safe).
	if nodeHoldsMemberInColumn(mdDevice, deviceByName, testNodeC, testNodeC, 2, "", "") {
		t.Fatal("expected false for column 2 (host has no member there)")
	}
}

//nolint:funlen,paralleltest // exhaustive assertions; gomonkey patches global functions
func TestReviveHostLocalOrphan_RevivesEligibleOrphan(t *testing.T) {
	ctx := context.Background()
	k8sClient := &k8s.Client{}

	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Name = "pvc-revive-1"
	volumeCR.Spec.ReplicaCount = 2
	volumeCR.Spec.StripeWidth = 1
	volumeCR.Status.NodeName = testNodeC // workload host
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: testNodeA, NVMEoFNamespaceID: 1, PartitionUUID: "uuid-a", State: k8s.StateSynced},
		{NodeID: testNodeB, NVMEoFNamespaceID: 1, PartitionUUID: "uuid-b", State: k8s.StateSynced},
		{NodeID: testNodeC, NVMEoFNamespaceID: 1, PartitionUUID: testHostOrphanUUID, State: k8s.StateMissing},
	}

	// Array healed (full) on the two remote members; the host's local partition is the orphan.
	mdDevice, deviceByName := fullHealthyArray(2, "uuid-a", "uuid-b")

	var zeroedName, zeroedParent string
	var addedUUIDs []string
	var updatedUUID, updatedState string

	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	patches.ApplyFunc(volumeid.FindPartitionsByVolumeID,
		func(_ context.Context, _ string) ([]blkid.DeviceInfo, error) {
			return []blkid.DeviceInfo{
				{Name: "nvme2n1p3", ParentName: testDevice2n1, PartitionUUID: testHostOrphanUUID},
			}, nil
		})
	patchSplitBrainHold(t, nil, false)
	patches.ApplyFunc(goparted.ZeroSuperblock,
		func(_ context.Context, partitionName string, parentName string) error {
			zeroedName, zeroedParent = partitionName, parentName
			return nil
		})
	patches.ApplyFunc(devicecache.Invalidate, func(_ context.Context) {})
	patchJoinMedia(t, map[string]blkid.MDSuperblock{"nvme2n1p3": dataBearingOrphan})
	patches.ApplyFunc(AddPartitionsToMDDevice,
		func(_ context.Context, _ string, _ string, _ string, _ int, localPartitions []blkid.DeviceInfo, _ []blkid.DeviceInfo) error {
			for _, p := range localPartitions {
				addedUUIDs = append(addedUUIDs, p.PartitionUUID)
			}

			return nil
		})
	patches.ApplyMethodFunc(k8sClient, "RequestVolumePartitionStateUpdate",
		func(_ context.Context, _ *meshstorv1.MeshStorVolume, partitionUUID string, state string) error {
			updatedUUID, updatedState = partitionUUID, state
			return nil
		})

	acted, err := reviveHostLocalOrphan(ctx, k8sClient, volumeCR, mdDevice, deviceByName, volumeCR.Status.NodeName)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !acted {
		t.Fatal("expected acted=true for an eligible host orphan")
	}
	if zeroedName != "nvme2n1p3" || zeroedParent != testDevice2n1 { //nolint:goconst // test device name
		t.Fatalf("expected ZeroSuperblock(nvme2n1p3, nvme2n1), got (%q, %q)", zeroedName, zeroedParent)
	}
	if len(addedUUIDs) != 1 || addedUUIDs[0] != testHostOrphanUUID {
		t.Fatalf("expected uuid-c-orphan added as local partition, got %v", addedUUIDs)
	}
	if updatedUUID != testHostOrphanUUID || updatedState != k8s.StateCreated {
		t.Fatalf("expected uuid-c-orphan → %q, got %q → %q", k8s.StateCreated, updatedUUID, updatedState)
	}
}

// TestReviveHostLocalOrphan_RevivesStaleCreatedHostOrphan covers the shape the
// live reproduction actually produced: the orphan sits on the
// workload host itself, which is exactly what reviveHostLocalOrphan exists for,
// and was still refused purely because its state was Created rather than
// Missing/Faulty. Reviving beats retiring here — it re-establishes the host's
// local replica in place instead of deleting it and re-carving a partition.
//
//nolint:paralleltest // gomonkey patches global functions
func TestReviveHostLocalOrphan_RevivesStaleCreatedHostOrphan(t *testing.T) {
	ctx := context.Background()
	k8sClient := &k8s.Client{}

	volumeCR, mdDevice, deviceByName := reviveScenario(1)
	volumeCR.Spec.MemberMissingTimeout = 60
	stale := metav1.Time{Time: time.Now().Add(-2 * time.Minute)}
	hostOrphan := &volumeCR.Status.Partitions[2]
	hostOrphan.State, hostOrphan.UpdatedAt = k8s.StateCreated, &stale

	var addedUUIDs []string
	var updatedUUID, updatedState string
	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	patches.ApplyFunc(volumeid.FindPartitionsByVolumeID,
		func(_ context.Context, _ string) ([]blkid.DeviceInfo, error) {
			return []blkid.DeviceInfo{
				{Name: "nvme2n1p3", ParentName: testDevice2n1, PartitionUUID: testHostOrphanUUID},
			}, nil
		})
	patchSplitBrainHold(t, nil, false)
	patches.ApplyFunc(goparted.ZeroSuperblock, func(_ context.Context, _ string, _ string) error { return nil })
	patches.ApplyFunc(devicecache.Invalidate, func(_ context.Context) {})
	patchJoinMedia(t, map[string]blkid.MDSuperblock{"nvme2n1p3": dataBearingOrphan})
	patches.ApplyFunc(AddPartitionsToMDDevice,
		func(_ context.Context, _ string, _ string, _ string, _ int, localPartitions []blkid.DeviceInfo, _ []blkid.DeviceInfo) error {
			for _, partition := range localPartitions {
				addedUUIDs = append(addedUUIDs, partition.PartitionUUID)
			}

			return nil
		})
	patches.ApplyMethodFunc(k8sClient, "RequestVolumePartitionStateUpdate",
		func(_ context.Context, _ *meshstorv1.MeshStorVolume, partitionUUID string, state string) error {
			updatedUUID, updatedState = partitionUUID, state

			return nil
		})

	acted, err := reviveHostLocalOrphan(ctx, k8sClient, volumeCR, mdDevice, deviceByName, volumeCR.Status.NodeName)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if acted {
		t.Fatal("expected acted=false: neither the array nor the CR changed, the join takes the blank partition next Probe")
	}
	if len(addedUUIDs) != 1 || addedUUIDs[0] != testHostOrphanUUID {
		t.Fatalf("expected the host orphan offered to the add, got %v", addedUUIDs)
	}
	if updatedUUID != "" || updatedState != "" {
		t.Fatalf("expected no CR write for an already Created orphan, got %q -> %q", updatedUUID, updatedState)
	}
}

//nolint:paralleltest // gomonkey patches global functions
func TestReviveHostLocalOrphan_SkipsWhenNoDiskBacking(t *testing.T) {
	ctx := context.Background()
	k8sClient := &k8s.Client{}

	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Name = "pvc-revive-2"
	volumeCR.Spec.ReplicaCount = 2
	volumeCR.Spec.StripeWidth = 1
	volumeCR.Status.NodeName = testNodeC
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: testNodeA, NVMEoFNamespaceID: 1, PartitionUUID: "uuid-a", State: k8s.StateSynced},
		{NodeID: testNodeB, NVMEoFNamespaceID: 1, PartitionUUID: "uuid-b", State: k8s.StateSynced},
		{NodeID: testNodeC, NVMEoFNamespaceID: 1, PartitionUUID: testHostOrphanUUID, State: k8s.StateMissing},
	}
	mdDevice := blkid.DeviceInfo{
		Name:      testMDName,
		MDMembers: map[string]string{"nvme0n1p1": "in_sync", "nvme1n1p1": "in_sync"},
	}
	deviceByName := map[string]blkid.DeviceInfo{
		"nvme0n1p1": {Name: "nvme0n1p1", PartitionUUID: "uuid-a"},
		"nvme1n1p1": {Name: "nvme1n1p1", PartitionUUID: "uuid-b"},
	}

	zeroed := false
	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	// No on-disk partition matches the orphan UUID.
	patches.ApplyFunc(volumeid.FindPartitionsByVolumeID,
		func(_ context.Context, _ string) ([]blkid.DeviceInfo, error) {
			return []blkid.DeviceInfo{{Name: "nvme0n1p1", PartitionUUID: "uuid-a"}}, nil
		})
	patches.ApplyFunc(goparted.ZeroSuperblock,
		func(_ context.Context, _ string, _ string) error { zeroed = true; return nil })

	acted, err := reviveHostLocalOrphan(ctx, k8sClient, volumeCR, mdDevice, deviceByName, volumeCR.Status.NodeName)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if acted {
		t.Fatal("expected acted=false when the orphan has no on-disk partition")
	}
	if zeroed {
		t.Fatal("must not zero a superblock when there is no disk backing")
	}
}

//nolint:paralleltest // gomonkey patches global functions
func TestReviveHostLocalOrphan_SkipsWhenHostHasColumnMember(t *testing.T) {
	ctx := context.Background()
	k8sClient := &k8s.Client{}

	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Name = "pvc-revive-3"
	volumeCR.Spec.ReplicaCount = 2
	volumeCR.Spec.StripeWidth = 1
	volumeCR.Status.NodeName = testNodeC
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: testNodeC, NVMEoFNamespaceID: 1, PartitionUUID: "77777701-1111-44a4-9b2a-07d927c803a7", State: k8s.StateSynced},
		{NodeID: testNodeA, NVMEoFNamespaceID: 1, PartitionUUID: "uuid-a", State: k8s.StateSynced},
		{NodeID: testNodeC, NVMEoFNamespaceID: 1, PartitionUUID: testHostOrphanUUID, State: k8s.StateMissing},
	}
	// Host node-c already has a live array member (YY=1) for the orphan's column.
	mdDevice := blkid.DeviceInfo{
		Name:      testMDName,
		MDMembers: map[string]string{"nvme0n1p1": "in_sync", "nvme1n1p1": "in_sync"},
	}
	deviceByName := map[string]blkid.DeviceInfo{
		"nvme0n1p1": {Name: "nvme0n1p1", PartitionUUID: "77777701-1111-44a4-9b2a-07d927c803a7"},
		"nvme1n1p1": {Name: "nvme1n1p1", PartitionUUID: "uuid-a"},
	}

	called := false
	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	patches.ApplyFunc(goparted.ZeroSuperblock,
		func(_ context.Context, _ string, _ string) error { called = true; return nil })

	acted, err := reviveHostLocalOrphan(ctx, k8sClient, volumeCR, mdDevice, deviceByName, volumeCR.Status.NodeName)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if acted {
		t.Fatal("expected acted=false when the host already has a live member for the column")
	}
	if called {
		t.Fatal("must not revive when fault isolation would be violated")
	}
}

//nolint:funlen,paralleltest // exhaustive assertions; gomonkey patches global functions
func TestInitiateRetireOrphan_RevivesHostOrphan(t *testing.T) {
	ctx := context.Background()
	k8sClient := &k8s.Client{}

	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Name = "pvc-roundtrip"
	volumeCR.Spec.ReplicaCount = 2
	volumeCR.Spec.StripeWidth = 1
	volumeCR.Status.NodeName = testNodeC // workload back on its original node
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: testNodeA, NVMEoFNamespaceID: 1, PartitionUUID: "uuid-a", State: k8s.StateSynced},
		{NodeID: testNodeB, NVMEoFNamespaceID: 1, PartitionUUID: "uuid-b", State: k8s.StateSynced},
		{NodeID: testNodeC, NVMEoFNamespaceID: 1, PartitionUUID: testHostOrphanUUID, State: k8s.StateMissing},
	}
	// Synced, full array on the two remote members; host orphan is not a member.
	mdDevice, deviceByName := fullHealthyArray(2, "uuid-a", "uuid-b")

	addCalled := false
	var updatedUUID, updatedState string
	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	patches.ApplyFunc(volumeid.FindPartitionsByVolumeID,
		func(_ context.Context, _ string) ([]blkid.DeviceInfo, error) {
			return []blkid.DeviceInfo{
				{Name: "nvme2n1p3", ParentName: testDevice2n1, PartitionUUID: testHostOrphanUUID},
			}, nil
		})
	patchSplitBrainHold(t, nil, false)
	patches.ApplyFunc(goparted.ZeroSuperblock,
		func(_ context.Context, _ string, _ string) error { return nil })
	patches.ApplyFunc(devicecache.Invalidate, func(_ context.Context) {})
	patchJoinMedia(t, map[string]blkid.MDSuperblock{"nvme2n1p3": dataBearingOrphan})
	patches.ApplyFunc(AddPartitionsToMDDevice,
		func(_ context.Context, _ string, _ string, _ string, _ int, _ []blkid.DeviceInfo, _ []blkid.DeviceInfo) error {
			addCalled = true
			return nil
		})
	patches.ApplyMethodFunc(k8sClient, "RequestVolumePartitionStateUpdate",
		func(_ context.Context, _ *meshstorv1.MeshStorVolume, partitionUUID string, state string) error {
			updatedUUID, updatedState = partitionUUID, state
			return nil
		})

	acted, err := initiateRetireOrphan(ctx, k8sClient, volumeCR, mdDevice, deviceByName, volumeCR.Status.NodeName)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !acted {
		t.Fatal("expected acted=true (host orphan revived)")
	}
	if !addCalled {
		t.Fatal("expected the host orphan to be offered to AddPartitionsToMDDevice")
	}
	// Revived (→ Created for the join), NOT retired (→ Deleting).
	if updatedUUID != testHostOrphanUUID || updatedState != k8s.StateCreated {
		t.Fatalf("expected uuid-c-orphan → %q, got %q → %q", k8s.StateCreated, updatedUUID, updatedState)
	}
}

// dataBearingOrphan is the reading of a stale host orphan that still carries
// an old member superblock, so the join step does not own it.
var dataBearingOrphan = blkid.MDSuperblock{Events: 42, Role: "Active device 0", RaidDisks: 2, Copies: 2} //nolint:gochecknoglobals // test fixture

// reviveScenario builds the common round-trip fixture: workload host node-c, two
// remote in-sync members, and a host-local orphan (uuid-c-orphan, not in array).
func reviveScenario(stripeWidth int) (*meshstorv1.MeshStorVolume, blkid.DeviceInfo, map[string]blkid.DeviceInfo) {
	volumeCR := &meshstorv1.MeshStorVolume{}
	volumeCR.Name = "pvc-revive-scenario"
	volumeCR.Spec.ReplicaCount = 2
	volumeCR.Spec.StripeWidth = stripeWidth
	volumeCR.Status.NodeName = testNodeC
	volumeCR.Status.Partitions = []meshstorv1.MeshStorVolumePartition{
		{NodeID: testNodeA, NVMEoFNamespaceID: 1, PartitionUUID: "uuid-a", State: k8s.StateSynced},
		{NodeID: testNodeB, NVMEoFNamespaceID: 1, PartitionUUID: "uuid-b", State: k8s.StateSynced},
		{NodeID: testNodeC, NVMEoFNamespaceID: 1, PartitionUUID: testHostOrphanUUID, State: k8s.StateMissing},
	}
	// The host holds a partition of every other column, so it holds a full copy.
	for column := 2; column <= stripeWidth; column++ {
		volumeCR.Status.Partitions = append(volumeCR.Status.Partitions, meshstorv1.MeshStorVolumePartition{
			NodeID: testNodeC, PartitionUUID: fmt.Sprintf("777777%02d-c0c0-44a4-9b2a-07d927c803a7", column), State: k8s.StateSynced,
		})
	}
	// A FULL, healthy array (every kernel slot positioned by a REMOTE member):
	// the revived orphan is added as an idle spare for the follow-on --replace.
	mdDevice, deviceByName := fullHealthyArray(2*stripeWidth, "uuid-a", "uuid-b")

	return volumeCR, mdDevice, deviceByName
}

// fullHealthyArray returns an n2 array with raidDisks slots ALL positioned by
// in_sync members "m0".."m<raidDisks-1>" (the first two carry the given UUIDs)
// plus the matching device map. Every member is REMOTE (exported by testNodeA),
// so the workload host testNodeC holds none of them: the revive anti-affinity
// guard must not see the host occupying the orphan's mirror column.
func fullHealthyArray(raidDisks int, uuidA, uuidB string) (blkid.DeviceInfo, map[string]blkid.DeviceInfo) {
	states := make(map[string]string, raidDisks)
	slots := make(map[string]int, raidDisks)
	deviceByName := make(map[string]blkid.DeviceInfo, raidDisks)
	uuids := map[int]string{0: uuidA, 1: uuidB}
	for slot := range raidDisks {
		name := fmt.Sprintf("m%d", slot)
		states[name] = mdraid.MemberStateInSync
		slots[name] = slot
		deviceByName[name] = blkid.DeviceInfo{
			Name: name, PartitionUUID: uuids[slot], Slot: slot, Column: slot/2 + 1, MDState: mdraid.MemberStateInSync,
			NVMEoFQualifiedName: blkid.NVMEoFSubsystemPrefix + ":tcp:" + testNodeA + ":" + testNodeC,
		}
	}

	return blkid.DeviceInfo{
		Name: testMDName, MDAction: "idle", MDState: "active",
		MDRaidDisks: raidDisks, MDCopies: 2,
		MDMembers: states, MDMemberSlots: slots,
	}, deviceByName
}

//nolint:paralleltest // gomonkey patches global functions
func TestReviveHostLocalOrphan_RevivesWideStripeOrphan(t *testing.T) {
	ctx := context.Background()
	k8sClient := &k8s.Client{}
	volumeCR, mdDevice, deviceByName := reviveScenario(2) // StripeWidth>1 now allowed

	var zeroedName string
	var addedUUIDs []string
	var updatedUUID, updatedState string

	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	patches.ApplyFunc(volumeid.FindPartitionsByVolumeID,
		func(_ context.Context, _ string) ([]blkid.DeviceInfo, error) {
			return []blkid.DeviceInfo{
				{Name: "nvme2n1p3", ParentName: testDevice2n1, PartitionUUID: testHostOrphanUUID},
			}, nil
		})
	patchSplitBrainHold(t, nil, false)
	patches.ApplyFunc(goparted.ZeroSuperblock,
		func(_ context.Context, partitionName string, _ string) error { zeroedName = partitionName; return nil })
	patches.ApplyFunc(devicecache.Invalidate, func(_ context.Context) {})
	patchJoinMedia(t, map[string]blkid.MDSuperblock{"nvme2n1p3": dataBearingOrphan})
	patches.ApplyFunc(AddPartitionsToMDDevice,
		func(_ context.Context, _ string, _ string, _ string, _ int, localPartitions []blkid.DeviceInfo, _ []blkid.DeviceInfo) error {
			for _, p := range localPartitions {
				addedUUIDs = append(addedUUIDs, p.PartitionUUID)
			}

			return nil
		})
	patches.ApplyMethodFunc(k8sClient, "RequestVolumePartitionStateUpdate",
		func(_ context.Context, _ *meshstorv1.MeshStorVolume, partitionUUID string, state string) error {
			updatedUUID, updatedState = partitionUUID, state

			return nil
		})

	acted, err := reviveHostLocalOrphan(ctx, k8sClient, volumeCR, mdDevice, deviceByName, volumeCR.Status.NodeName)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !acted {
		t.Fatal("expected revival to proceed at StripeWidth>1 after gate removal")
	}
	if zeroedName != "nvme2n1p3" {
		t.Fatalf("expected ZeroSuperblock(nvme2n1p3), got %q", zeroedName)
	}
	if len(addedUUIDs) != 1 || addedUUIDs[0] != testHostOrphanUUID {
		t.Fatalf("expected the orphan re-added as a fresh idle spare, got uuids=%v", addedUUIDs)
	}
	if updatedUUID != testHostOrphanUUID || updatedState != k8s.StateCreated {
		t.Fatalf("expected %s→%s, got %q→%q", testHostOrphanUUID, k8s.StateCreated, updatedUUID, updatedState)
	}
}

// The revival wipes a stale local partition so that the join can --replace a
// member with it. On a host lacking a column that --replace would evict a
// member of a node holding every column, so nothing is wiped, pinned or
// written: the orphan's entry stays as it is.
//
//nolint:funlen,paralleltest // table of host entries; gomonkey patches global functions
func TestReviveHostLocalOrphan_SkipsWhileTheHostLacksAColumn(t *testing.T) {
	// column2State is the host's column-2 entry's state; empty drops the entry.
	testCases := []struct {
		name         string
		column2State string
	}{
		{name: "column 2 deleting", column2State: k8s.StateDeleting},
		{name: "column 2 want replacement", column2State: k8s.StateWantReplacement},
		{name: "column 2 gone"},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			ctx := context.Background()
			k8sClient := &k8s.Client{}
			volumeCR, mdDevice, deviceByName := reviveScenario(2)
			volumeCR.Status.Partitions = volumeCR.Status.Partitions[:3]
			if testCase.column2State != "" {
				volumeCR.Status.Partitions = append(volumeCR.Status.Partitions, meshstorv1.MeshStorVolumePartition{
					NodeID: testNodeC, PartitionUUID: "77777702-c0c0-44a4-9b2a-07d927c803a7", State: testCase.column2State,
				})
			}

			var calls []string
			patches := gomonkey.NewPatches()
			t.Cleanup(patches.Reset)
			patches.ApplyFunc(volumeid.FindPartitionsByVolumeID,
				func(_ context.Context, _ string) ([]blkid.DeviceInfo, error) {
					return []blkid.DeviceInfo{
						{Name: "nvme2n1p3", ParentName: testDevice2n1, PartitionUUID: testHostOrphanUUID},
					}, nil
				})
			patchSplitBrainHold(t, nil, false)
			patches.ApplyFunc(goparted.ZeroSuperblock,
				func(_ context.Context, partitionName string, _ string) error {
					calls = append(calls, "zero "+partitionName)

					return nil
				})
			patches.ApplyFunc(devicecache.Invalidate, func(_ context.Context) {})
			patchJoinMedia(t, map[string]blkid.MDSuperblock{"nvme2n1p3": dataBearingOrphan})
			patches.ApplyFunc(AddPartitionsToMDDevice,
				func(_ context.Context, _ string, _ string, _ string, _ int, _ []blkid.DeviceInfo, _ []blkid.DeviceInfo) error {
					calls = append(calls, "add")

					return nil
				})
			patches.ApplyMethodFunc(k8sClient, "RequestVolumePartitionStateUpdate",
				func(_ context.Context, _ *meshstorv1.MeshStorVolume, partitionUUID string, state string) error {
					calls = append(calls, partitionUUID+"="+state)

					return nil
				})

			orphan := findRevivableHostOrphan(volumeCR, mdDevice, deviceByName, testNodeC)
			if orphan != nil {
				t.Fatalf("findRevivableHostOrphan() = %s; want none while the host holds no partition of column 2", orphan.PartitionUUID)
			}
			acted, err := reviveHostLocalOrphan(ctx, k8sClient, volumeCR, mdDevice, deviceByName, testNodeC)
			if acted || err != nil || len(calls) != 0 {
				t.Fatalf("reviveHostLocalOrphan() = %v, %v, calls %v; want nothing wiped, pinned or written", acted, err, calls)
			}
		})
	}
}

//nolint:paralleltest // gomonkey patches global functions
func TestReviveHostLocalOrphan_SkipsPartitionWithHolders(t *testing.T) {
	ctx := context.Background()
	volumeCR, mdDevice, deviceByName := reviveScenario(1)

	zeroed := false
	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	// The on-disk orphan still reports a holder — must never be wiped.
	patches.ApplyFunc(volumeid.FindPartitionsByVolumeID,
		func(_ context.Context, _ string) ([]blkid.DeviceInfo, error) {
			return []blkid.DeviceInfo{
				{Name: "nvme2n1p3", ParentName: testDevice2n1, PartitionUUID: testHostOrphanUUID, Holders: []string{"md9"}},
			}, nil
		})
	patches.ApplyFunc(goparted.ZeroSuperblock,
		func(_ context.Context, _ string, _ string) error { zeroed = true; return nil })

	acted, err := reviveHostLocalOrphan(ctx, &k8s.Client{}, volumeCR, mdDevice, deviceByName, volumeCR.Status.NodeName)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if acted {
		t.Fatal("expected acted=false when the orphan still has holders")
	}
	if zeroed {
		t.Fatal("must never wipe a partition that still has a holder")
	}
}

// reviveCalls counts the zeroings, the adds and the CR writes of one revive.
type reviveCalls struct {
	zeroed  int
	added   int
	updates []string
}

func patchReviveCalls(t *testing.T, k8sClient *k8s.Client, addErr error, holders []string) *reviveCalls {
	t.Helper()
	calls := &reviveCalls{}
	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	patches.ApplyFunc(volumeid.FindPartitionsByVolumeID,
		func(_ context.Context, _ string) ([]blkid.DeviceInfo, error) {
			return []blkid.DeviceInfo{
				{Name: "nvme2n1p3", ParentName: testDevice2n1, PartitionUUID: testHostOrphanUUID},
			}, nil
		})
	patchSplitBrainHold(t, nil, false)
	patches.ApplyFunc(goparted.ZeroSuperblock,
		func(_ context.Context, _ string, _ string) error { calls.zeroed++; return nil })
	patches.ApplyFunc(devicecache.Invalidate, func(_ context.Context) {})
	patches.ApplyFunc(blkid.GetDeviceHolders, func(_ string, _ bool) []string { return holders })
	patches.ApplyFunc(AddPartitionsToMDDevice,
		func(_ context.Context, _ string, _ string, _ string, _ int, _ []blkid.DeviceInfo, _ []blkid.DeviceInfo) error {
			calls.added++
			return addErr
		})
	patches.ApplyMethodFunc(k8sClient, "RequestVolumePartitionStateUpdate",
		func(_ context.Context, _ *meshstorv1.MeshStorVolume, partitionUUID string, state string) error {
			calls.updates = append(calls.updates, partitionUUID+"="+state)
			return nil
		})

	return calls
}

func patchOrphanReading(t *testing.T, reading blkid.MDSuperblock) {
	t.Helper()
	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	patches.ApplyMethod(reflect.TypeFor[*blkid.DeviceInfo](), "ExamineMDSuperblock",
		func(_ *blkid.DeviceInfo, _ context.Context) (blkid.MDSuperblock, error) { return reading, nil })
}

// A full column: the add pins nothing and returns nil, no holder appears. The
// zeroed partition is recorded Created so the join step takes it.
//
//nolint:paralleltest // gomonkey patches global functions
func TestReviveHostLocalOrphan_RecordsCreatedWhenTheAddPinsNothing(t *testing.T) {
	k8sClient := &k8s.Client{}
	volumeCR, mdDevice, deviceByName := reviveScenario(1)
	calls := patchReviveCalls(t, k8sClient, nil, nil)
	patchOrphanReading(t, dataBearingOrphan)

	acted, err := reviveHostLocalOrphan(context.Background(), k8sClient, volumeCR, mdDevice, deviceByName, volumeCR.Status.NodeName)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !acted {
		t.Fatal("expected acted=true: the entry moved from Missing to Created")
	}
	if len(calls.updates) != 1 || calls.updates[0] != testHostOrphanUUID+"="+k8s.StateCreated {
		t.Fatalf("expected a single update to Created, got %v", calls.updates)
	}
}

// A fresh (blank) orphan on rc>=2 belongs to the join step: no zeroing, no add,
// no write.
//
//nolint:paralleltest // gomonkey patches global functions
func TestReviveHostLocalOrphan_LeavesAFreshOrphanToTheJoin(t *testing.T) {
	k8sClient := &k8s.Client{}
	volumeCR, mdDevice, deviceByName := reviveScenario(1)
	calls := patchReviveCalls(t, k8sClient, nil, nil)
	patchOrphanReading(t, blkid.MDSuperblock{})

	acted, err := reviveHostLocalOrphan(context.Background(), k8sClient, volumeCR, mdDevice, deviceByName, volumeCR.Status.NodeName)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if acted {
		t.Fatal("expected acted=false for an orphan the join step owns")
	}
	if calls.zeroed != 0 || calls.added != 0 || len(calls.updates) != 0 {
		t.Fatalf("expected no zeroing, add or write, got zeroed=%d added=%d updates=%v", calls.zeroed, calls.added, calls.updates)
	}
}

// patchOrphanPartitionSize makes the host orphan's on-disk partition report
// size bytes. Called after patchReviveCalls, whose partition list it replaces;
// the cleanups unwind in reverse order.
func patchOrphanPartitionSize(t *testing.T, size uint64) {
	t.Helper()
	patches := gomonkey.ApplyFunc(volumeid.FindPartitionsByVolumeID,
		func(_ context.Context, _ string) ([]blkid.DeviceInfo, error) {
			return []blkid.DeviceInfo{
				{Name: "nvme2n1p3", ParentName: testDevice2n1, PartitionUUID: testHostOrphanUUID, Size: size},
			}, nil
		})
	t.Cleanup(patches.Reset)
}

// A resize during a relocation grows the array while the new owner's local
// partition still zeroes at the old size. Once zeroed it can never join: the
// kernel refuses a member smaller than the array. A fresh orphan too small for
// the array is retired at every replicaCount so the next NodeStage carves one
// at the current size; one that fits, one whose size did not read and one
// still holding data keep their paths, and a young Created entry is not reached.
//
//nolint:paralleltest,funlen // gomonkey patches global functions; one table of the orphan's paths
func TestReviveHostLocalOrphan_RetiresAFreshOrphanTooSmallForTheArray(t *testing.T) {
	retired := []string{testHostOrphanUUID + "=" + k8s.StateDeleting}
	revived := []string{testHostOrphanUUID + "=" + k8s.StateCreated}
	cases := []struct {
		name          string
		adjust        func(volumeCR *meshstorv1.MeshStorVolume)
		partitionSize uint64
		reading       blkid.MDSuperblock
		wantActed     bool
		wantUpdates   []string
		wantZeroed    int
		wantAdded     int
	}{
		{name: "missing, too small", partitionSize: 1073741824, wantActed: true, wantUpdates: retired},
		{
			name: "stale created, too small",
			adjust: func(volumeCR *meshstorv1.MeshStorVolume) {
				volumeCR.Spec.MemberMissingTimeout = 60
				volumeCR.Status.Partitions[2].State = k8s.StateCreated
				volumeCR.Status.Partitions[2].UpdatedAt = &metav1.Time{Time: time.Now().Add(-2 * time.Minute)}
			},
			partitionSize: 1073741824, wantActed: true, wantUpdates: retired,
		},
		{name: "fits", partitionSize: 2145386496},
		{name: "size unread", partitionSize: 0},
		{
			name: "unripe created",
			adjust: func(volumeCR *meshstorv1.MeshStorVolume) {
				volumeCR.Spec.MemberMissingTimeout = 900
				volumeCR.Status.Partitions[2].State = k8s.StateCreated
				volumeCR.Status.Partitions[2].UpdatedAt = &metav1.Time{Time: time.Now()}
			},
			partitionSize: 1073741824,
		},
		{name: "data-bearing", partitionSize: 1073741824, reading: dataBearingOrphan, wantActed: true, wantUpdates: revived, wantZeroed: 1, wantAdded: 1},
		{
			name:          "replicaCount 1, too small",
			adjust:        func(volumeCR *meshstorv1.MeshStorVolume) { volumeCR.Spec.ReplicaCount = 1 },
			partitionSize: 1073741824, wantActed: true, wantUpdates: retired,
		},
		{
			name:          "replicaCount 1, fits",
			adjust:        func(volumeCR *meshstorv1.MeshStorVolume) { volumeCR.Spec.ReplicaCount = 1 },
			partitionSize: 2145386496, wantActed: true, wantUpdates: revived, wantZeroed: 1, wantAdded: 1,
		},
		{
			name:          "replicaCount 1, data-bearing",
			adjust:        func(volumeCR *meshstorv1.MeshStorVolume) { volumeCR.Spec.ReplicaCount = 1 },
			partitionSize: 1073741824, reading: dataBearingOrphan, wantActed: true, wantUpdates: revived, wantZeroed: 1, wantAdded: 1,
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			k8sClient := &k8s.Client{}
			volumeCR, mdDevice, deviceByName := reviveScenario(1)
			mdDevice.Size = 2145386496
			if testCase.adjust != nil {
				testCase.adjust(volumeCR)
			}
			calls := patchReviveCalls(t, k8sClient, nil, nil)
			patchOrphanPartitionSize(t, testCase.partitionSize)
			patchOrphanReading(t, testCase.reading)

			acted, err := reviveHostLocalOrphan(context.Background(), k8sClient, volumeCR, mdDevice, deviceByName, volumeCR.Status.NodeName)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if acted != testCase.wantActed {
				t.Fatalf("acted = %v, want %v", acted, testCase.wantActed)
			}
			if !slices.Equal(calls.updates, testCase.wantUpdates) {
				t.Fatalf("updates = %v, want %v", calls.updates, testCase.wantUpdates)
			}
			if calls.zeroed != testCase.wantZeroed || calls.added != testCase.wantAdded {
				t.Fatalf("zeroed=%d added=%d, want zeroed=%d added=%d", calls.zeroed, calls.added, testCase.wantZeroed, testCase.wantAdded)
			}
		})
	}
}

// rc=1: the add pins the partition into its column, so the array changed and
// revive reports it even though a Created-over-Created write is a no-op.
//
//nolint:paralleltest // gomonkey patches global functions
func TestReviveHostLocalOrphan_PinnedStaleCreatedOrphanActs(t *testing.T) {
	k8sClient := &k8s.Client{}
	volumeCR, mdDevice, deviceByName := reviveScenario(1)
	volumeCR.Spec.ReplicaCount = 1
	volumeCR.Spec.MemberMissingTimeout = 60
	stale := metav1.Time{Time: time.Now().Add(-2 * time.Minute)}
	hostOrphan := &volumeCR.Status.Partitions[2]
	hostOrphan.State, hostOrphan.UpdatedAt = k8s.StateCreated, &stale
	calls := patchReviveCalls(t, k8sClient, nil, []string{mdDevice.Name})
	patchOrphanReading(t, dataBearingOrphan)

	acted, err := reviveHostLocalOrphan(context.Background(), k8sClient, volumeCR, mdDevice, deviceByName, volumeCR.Status.NodeName)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !acted {
		t.Fatal("expected acted=true: the partition now holds the array")
	}
	if calls.added != 1 {
		t.Fatalf("expected one add, got %d", calls.added)
	}
}

// rc=1: the join pins a blank copy first, but one it does not consider (an
// entry past Created, or a pin it could not make) is still zeroed and pinned
// by the revive, or it would never be re-pinned. The orphan has no holder
// until the add seats it.
//
//nolint:paralleltest // gomonkey patches global functions
func TestReviveHostLocalOrphan_PinsABlankOrphanAtReplicaCountOne(t *testing.T) {
	k8sClient := &k8s.Client{}
	volumeCR, mdDevice, deviceByName := reviveScenario(1)
	volumeCR.Spec.ReplicaCount = 1
	volumeCR.Spec.MemberMissingTimeout = 60
	stale := metav1.Time{Time: time.Now().Add(-2 * time.Minute)}
	hostOrphan := &volumeCR.Status.Partitions[2]
	hostOrphan.State, hostOrphan.UpdatedAt = k8s.StateCreated, &stale
	calls := patchReviveCalls(t, k8sClient, nil, nil)
	patchOrphanReading(t, blkid.MDSuperblock{})
	patches := gomonkey.ApplyFunc(blkid.GetDeviceHolders, func(deviceName string, _ bool) []string {
		if calls.added > 0 && deviceName == "nvme2n1p3" {
			return []string{mdDevice.Name}
		}

		return nil
	})
	t.Cleanup(patches.Reset)

	acted, err := reviveHostLocalOrphan(context.Background(), k8sClient, volumeCR, mdDevice, deviceByName, volumeCR.Status.NodeName)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !acted || calls.zeroed != 1 || calls.added != 1 {
		t.Fatalf("acted=%v zeroed=%d added=%d; want the blank rc=1 orphan zeroed once, pinned once and reported", acted, calls.zeroed, calls.added)
	}
}

//nolint:paralleltest // gomonkey patches global functions
func TestReviveHostLocalOrphan_SkipsWhenTheAddFails(t *testing.T) {
	k8sClient := &k8s.Client{}
	volumeCR, mdDevice, deviceByName := reviveScenario(1)
	calls := patchReviveCalls(t, k8sClient, errors.New("add failed"), nil) //nolint:err113 // test error-injection sentinel
	patchOrphanReading(t, dataBearingOrphan)

	acted, err := reviveHostLocalOrphan(context.Background(), k8sClient, volumeCR, mdDevice, deviceByName, volumeCR.Status.NodeName)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if acted {
		t.Fatal("expected acted=false when the add fails")
	}
	if len(calls.updates) != 0 {
		t.Fatalf("expected no CR write, got %v", calls.updates)
	}
}
