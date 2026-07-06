// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume //nolint:testpackage // tests unexported functions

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
	"github.com/meshstor/meshstor-csi/internal/nvmeof"
	"github.com/meshstor/meshstor-csi/internal/volumeid"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

//nolint:funlen,gocognit,maintidx,paralleltest // table-driven test; gomonkey patches global functions
func TestFindFaultyOrSlowestPartition(t *testing.T) {
	localNodeID := "local-node"
	mdDeviceName := "md0"
	remoteNQN := "nqn.2025-12.io.meshstor:tcp:remote-node:local-node"
	drainingNQN := "nqn.2025-12.io.meshstor:tcp:draining-node:local-node"
	unhealthyNQN := "nqn.2025-12.io.meshstor:tcp:unhealthy-node:local-node"

	tests := []struct {
		name             string
		devices          []blkid.DeviceInfo
		nodes            map[string]nodeinfo.NodeInfo
		latencies        map[string]time.Duration
		latencyErrs      map[string]error
		volumePartitions []meshstorv1.MeshStorVolumePartition
		wantName         string
		wantNil          bool
	}{
		{
			name: "faulty_member_returned_first",
			devices: []blkid.DeviceInfo{
				{Name: "nvme0n1p1", Holders: []string{"md0"}, MDState: "in_sync", NVMEoFQualifiedName: remoteNQN, PartitionUUID: "77777701-aaaa-44a4-9b2a-07d927c803a7"},
				{Name: "nvme1n1p1", Holders: []string{"md0"}, MDState: "faulty", NVMEoFQualifiedName: remoteNQN, PartitionUUID: "77777702-cccc-44a4-9b2a-07d927c803a7"},
			},
			nodes:    map[string]nodeinfo.NodeInfo{"remote-node": {Ready: true}},
			wantName: "nvme1n1p1",
		},
		{
			name: "draining_node_prioritized_over_slow",
			devices: []blkid.DeviceInfo{
				{Name: "nvme0n1p1", Holders: []string{"md0"}, MDState: "in_sync", NVMEoFQualifiedName: remoteNQN, PartitionUUID: "77777701-aaaa-44a4-9b2a-07d927c803a7"},
				{Name: "nvme1n1p1", Holders: []string{"md0"}, MDState: "in_sync", NVMEoFQualifiedName: drainingNQN, PartitionUUID: "77777702-cccc-44a4-9b2a-07d927c803a7"},
			},
			nodes: map[string]nodeinfo.NodeInfo{
				"remote-node":   {Ready: true},
				"draining-node": {Ready: true, Unschedulable: true},
			},
			latencies: map[string]time.Duration{"nvme0n1p1": 500 * time.Millisecond},
			wantName:  "nvme1n1p1",
		},
		{
			name: "unhealthy_node_prioritized_over_slow",
			devices: []blkid.DeviceInfo{
				{Name: "nvme0n1p1", Holders: []string{"md0"}, MDState: "in_sync", NVMEoFQualifiedName: remoteNQN, PartitionUUID: "77777701-aaaa-44a4-9b2a-07d927c803a7"},
				{Name: "nvme1n1p1", Holders: []string{"md0"}, MDState: "in_sync", NVMEoFQualifiedName: unhealthyNQN, PartitionUUID: "77777702-cccc-44a4-9b2a-07d927c803a7"},
			},
			nodes: map[string]nodeinfo.NodeInfo{
				"remote-node":    {Ready: true},
				"unhealthy-node": {Ready: false},
			},
			latencies: map[string]time.Duration{"nvme0n1p1": 500 * time.Millisecond},
			wantName:  "nvme1n1p1",
		},
		{
			name: "highest_latency_selected",
			devices: []blkid.DeviceInfo{
				{Name: "nvme0n1p1", Holders: []string{"md0"}, MDState: "in_sync", NVMEoFQualifiedName: remoteNQN, PartitionUUID: "77777701-aaaa-44a4-9b2a-07d927c803a7"},
				{
					Name:                "nvme1n1p1",
					Holders:             []string{"md0"},
					MDState:             "in_sync",
					NVMEoFQualifiedName: "nqn.2025-12.io.meshstor:tcp:other-node:local-node",
					PartitionUUID:       "77777702-cccc-44a4-9b2a-07d927c803a7",
				},
			},
			nodes: map[string]nodeinfo.NodeInfo{
				"remote-node": {Ready: true},
				"other-node":  {Ready: true},
			},
			latencies: map[string]time.Duration{
				"nvme0n1p1": 100 * time.Millisecond,
				"nvme1n1p1": 300 * time.Millisecond,
			},
			wantName: "nvme1n1p1",
		},
		{
			name: "latency_error_treated_as_slowest",
			devices: []blkid.DeviceInfo{
				{Name: "nvme0n1p1", Holders: []string{"md0"}, MDState: "in_sync", NVMEoFQualifiedName: remoteNQN, PartitionUUID: "77777701-aaaa-44a4-9b2a-07d927c803a7"},
				{
					Name:                "nvme1n1p1",
					Holders:             []string{"md0"},
					MDState:             "in_sync",
					NVMEoFQualifiedName: "nqn.2025-12.io.meshstor:tcp:other-node:local-node",
					PartitionUUID:       "77777702-cccc-44a4-9b2a-07d927c803a7",
				},
			},
			nodes: map[string]nodeinfo.NodeInfo{
				"remote-node": {Ready: true},
				"other-node":  {Ready: true},
			},
			latencies:   map[string]time.Duration{"nvme1n1p1": 100 * time.Millisecond},
			latencyErrs: map[string]error{"nvme0n1p1": errors.New("nvme timeout")}, //nolint:err113
			wantName:    "nvme0n1p1",
		},
		{
			name: "local_partitions_excluded",
			devices: []blkid.DeviceInfo{
				{Name: "nvme0n1p1", Holders: []string{"md0"}, MDState: "in_sync", NVMEoFQualifiedName: "", PartitionUUID: "77777701-aaaa-44a4-9b2a-07d927c803a7"},
			},
			nodes:   map[string]nodeinfo.NodeInfo{},
			wantNil: true,
		},
		{
			name: "no_members_in_md_device",
			devices: []blkid.DeviceInfo{
				{Name: "nvme0n1p1", Holders: []string{"md1"}, MDState: "in_sync", NVMEoFQualifiedName: remoteNQN, PartitionUUID: "77777701-aaaa-44a4-9b2a-07d927c803a7"},
			},
			nodes:   map[string]nodeinfo.NodeInfo{"remote-node": {Ready: true}},
			wantNil: true,
		},
		{
			name: "latency_error_returns_that_partition",
			devices: []blkid.DeviceInfo{
				{Name: "nvme0n1p1", Holders: []string{"md0"}, MDState: "in_sync", NVMEoFQualifiedName: remoteNQN, PartitionUUID: "77777701-aaaa-44a4-9b2a-07d927c803a7"},
			},
			nodes:       map[string]nodeinfo.NodeInfo{"remote-node": {Ready: true}},
			latencyErrs: map[string]error{"nvme0n1p1": errors.New("nvme timeout")}, //nolint:err113
			wantName:    "nvme0n1p1",
		},
		{
			name: "want_replacement_returned_over_slowness",
			devices: []blkid.DeviceInfo{
				{Name: "nvme0n1p1", Holders: []string{"md0"}, MDState: "in_sync", NVMEoFQualifiedName: remoteNQN, PartitionUUID: "77777701-aaaa-44a4-9b2a-07d927c803a7"},
				{
					Name:                "nvme1n1p1",
					Holders:             []string{"md0"},
					MDState:             "in_sync",
					NVMEoFQualifiedName: "nqn.2025-12.io.meshstor:tcp:other-node:local-node",
					PartitionUUID:       "77777702-cccc-44a4-9b2a-07d927c803a7",
				},
			},
			nodes: map[string]nodeinfo.NodeInfo{
				"remote-node": {Ready: true},
				"other-node":  {Ready: true},
			},
			latencies: map[string]time.Duration{
				"nvme0n1p1": 100 * time.Millisecond,
				"nvme1n1p1": 500 * time.Millisecond,
			},
			volumePartitions: []meshstorv1.MeshStorVolumePartition{
				{NodeID: "remote-node", PartitionUUID: "77777701-aaaa-44a4-9b2a-07d927c803a7", State: k8s.StateWantReplacement},
				{NodeID: "other-node", PartitionUUID: "77777702-cccc-44a4-9b2a-07d927c803a7", State: k8s.StateSynced},
			},
			wantName: "nvme0n1p1",
		},
		{
			name: "want_replacement_loses_to_faulty",
			devices: []blkid.DeviceInfo{
				{Name: "nvme0n1p1", Holders: []string{"md0"}, MDState: "in_sync", NVMEoFQualifiedName: remoteNQN, PartitionUUID: "77777701-aaaa-44a4-9b2a-07d927c803a7"},
				{
					Name:                "nvme1n1p1",
					Holders:             []string{"md0"},
					MDState:             "faulty",
					NVMEoFQualifiedName: "nqn.2025-12.io.meshstor:tcp:other-node:local-node",
					PartitionUUID:       "77777702-cccc-44a4-9b2a-07d927c803a7",
				},
			},
			nodes: map[string]nodeinfo.NodeInfo{
				"remote-node": {Ready: true},
				"other-node":  {Ready: true},
			},
			volumePartitions: []meshstorv1.MeshStorVolumePartition{
				{NodeID: "remote-node", PartitionUUID: "77777701-aaaa-44a4-9b2a-07d927c803a7", State: k8s.StateWantReplacement},
				{NodeID: "other-node", PartitionUUID: "77777702-cccc-44a4-9b2a-07d927c803a7", State: k8s.StateSynced},
			},
			wantName: "nvme1n1p1",
		},
		{
			name: "want_replacement_no_matching_kernel_member_falls_through",
			devices: []blkid.DeviceInfo{
				{Name: "nvme0n1p1", Holders: []string{"md0"}, MDState: "in_sync", NVMEoFQualifiedName: remoteNQN, PartitionUUID: "77777701-aaaa-44a4-9b2a-07d927c803a7"},
				{
					Name:                "nvme1n1p1",
					Holders:             []string{"md0"},
					MDState:             "in_sync",
					NVMEoFQualifiedName: "nqn.2025-12.io.meshstor:tcp:other-node:local-node",
					PartitionUUID:       "77777702-cccc-44a4-9b2a-07d927c803a7",
				},
			},
			nodes: map[string]nodeinfo.NodeInfo{
				"remote-node": {Ready: true},
				"other-node":  {Ready: true},
			},
			latencies: map[string]time.Duration{
				"nvme0n1p1": 100 * time.Millisecond,
				"nvme1n1p1": 300 * time.Millisecond,
			},
			volumePartitions: []meshstorv1.MeshStorVolumePartition{
				{NodeID: "ghost-node", PartitionUUID: "uuid-ghost", State: k8s.StateWantReplacement},
				{NodeID: "remote-node", PartitionUUID: "77777701-aaaa-44a4-9b2a-07d927c803a7", State: k8s.StateSynced},
				{NodeID: "other-node", PartitionUUID: "77777702-cccc-44a4-9b2a-07d927c803a7", State: k8s.StateSynced},
			},
			wantName: "nvme1n1p1",
		},
		{
			name: "want_replacement_two_candidates_deterministic_tiebreak",
			devices: []blkid.DeviceInfo{
				{Name: "nvme0n1p1", Holders: []string{"md0"}, MDState: "in_sync", NVMEoFQualifiedName: remoteNQN, PartitionUUID: "77777702-bbbb-44a4-9b2a-07d927c803a7"},
				{
					Name:                "nvme1n1p1",
					Holders:             []string{"md0"},
					MDState:             "in_sync",
					NVMEoFQualifiedName: "nqn.2025-12.io.meshstor:tcp:other-node:local-node",
					PartitionUUID:       "77777701-aaaa-44a4-9b2a-07d927c803a7",
				},
			},
			nodes: map[string]nodeinfo.NodeInfo{
				"remote-node": {Ready: true},
				"other-node":  {Ready: true},
			},
			volumePartitions: []meshstorv1.MeshStorVolumePartition{
				{NodeID: "remote-node", PartitionUUID: "77777702-bbbb-44a4-9b2a-07d927c803a7", State: k8s.StateWantReplacement},
				{NodeID: "other-node", PartitionUUID: "77777701-aaaa-44a4-9b2a-07d927c803a7", State: k8s.StateWantReplacement},
			},
			// Tiebreak: NodeID asc → "other-node" < "remote-node" → uuid-aaa wins.
			wantName: "nvme1n1p1",
		},
		{
			name: "want_replacement_local_partition_ignored",
			devices: []blkid.DeviceInfo{
				{Name: "nvme0n1p1", Holders: []string{"md0"}, MDState: "in_sync", NVMEoFQualifiedName: "", PartitionUUID: "uuid-local"},
				{Name: "nvme1n1p1", Holders: []string{"md0"}, MDState: "in_sync", NVMEoFQualifiedName: remoteNQN, PartitionUUID: "77777701-aaaa-44a4-9b2a-07d927c803a7"},
			},
			nodes: map[string]nodeinfo.NodeInfo{"remote-node": {Ready: true}},
			latencies: map[string]time.Duration{
				"nvme1n1p1": 100 * time.Millisecond,
			},
			volumePartitions: []meshstorv1.MeshStorVolumePartition{
				{NodeID: localNodeID, PartitionUUID: "uuid-local", State: k8s.StateWantReplacement},
				{NodeID: "remote-node", PartitionUUID: "77777701-aaaa-44a4-9b2a-07d927c803a7", State: k8s.StateSynced},
			},
			wantName: "nvme1n1p1",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()

			patches := gomonkey.NewPatches()
			patches.ApplyFunc(devicecache.GetDevices, func(_ context.Context) ([]blkid.DeviceInfo, error) {
				return tt.devices, nil
			})
			patches.ApplyFunc(volumeid.IsMeshstorRemotePartition, func(d blkid.DeviceInfo) bool {
				return d.NVMEoFQualifiedName != "" && len(d.NVMEoFQualifiedName) > len(blkid.NVMEoFSubsystemPrefix)
			})
			patches.ApplyFunc(nvmeof.MeasureControllerLatency, func(_ context.Context, deviceName string) (time.Duration, error) {
				if tt.latencyErrs != nil {
					if err, hasErr := tt.latencyErrs[deviceName]; hasErr {
						return 0, err
					}
				}
				if tt.latencies != nil {
					if lat, hasLat := tt.latencies[deviceName]; hasLat {
						return lat, nil
					}
				}

				return 0, nil
			})
			t.Cleanup(patches.Reset)

			volumeCR := &meshstorv1.MeshStorVolume{
				Status: meshstorv1.MeshStorVolumeStatus{
					Partitions: tt.volumePartitions,
				},
			}
			got, err := FindFaultyOrSlowestPartition(ctx, localNodeID, mdDeviceName, tt.nodes, volumeCR, "", map[int]bool{1: true, 2: true})
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tt.wantNil {
				if got != nil {
					t.Fatalf("expected nil, got %v", got.Name)
				}

				return
			}
			if got == nil {
				t.Fatalf("expected %q, got nil", tt.wantName)
			}
			if got.Name != tt.wantName {
				t.Fatalf("expected %q, got %q", tt.wantName, got.Name)
			}
		})
	}
}

//nolint:paralleltest // gomonkey patches global functions
func TestFindFaultyOrSlowestPartition_AllowedYYFilter(t *testing.T) {
	ctx := context.Background()
	const (
		yy1 = "77777701-aaaa-44a4-9b2a-07d927c803a7"
		yy2 = "77777702-cccc-44a4-9b2a-07d927c803a7"
	)

	// Two faulty remote members, stripes YY=1 and YY=2; allowedYY decides which is returned.
	devices := []blkid.DeviceInfo{
		{Name: "m1", PartitionUUID: yy1, MDState: "faulty", Holders: []string{"md0"}, NVMEoFQualifiedName: "nqn.remote.node-a"},
		{Name: "m2", PartitionUUID: yy2, MDState: "faulty", Holders: []string{"md0"}, NVMEoFQualifiedName: "nqn.remote.node-b"},
		{Name: "bad", PartitionUUID: "uuid-x", MDState: "faulty", Holders: []string{"md0"}, NVMEoFQualifiedName: "nqn.remote.node-c"},
	}

	tests := []struct {
		name      string
		allowedYY map[int]bool
		wantName  string // "" => nil
	}{
		{name: "only_yy2_allowed", allowedYY: map[int]bool{2: true}, wantName: "m2"},
		{name: "only_yy1_allowed", allowedYY: map[int]bool{1: true}, wantName: "m1"},
		{name: "empty_set_selects_nothing", allowedYY: map[int]bool{}, wantName: ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) { //nolint:paralleltest // shares gomonkey patch
			patches := gomonkey.NewPatches()
			t.Cleanup(patches.Reset)
			patches.ApplyFunc(devicecache.GetDevices,
				func(_ context.Context) ([]blkid.DeviceInfo, error) { return devices, nil })

			got, err := FindFaultyOrSlowestPartition(ctx, "local-node", "md0", nil, &meshstorv1.MeshStorVolume{}, "", tt.allowedYY)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tt.wantName == "" {
				if got != nil {
					t.Fatalf("expected nil, got %q", got.Name)
				}

				return
			}
			if got == nil || got.Name != tt.wantName {
				t.Fatalf("got %v, want %s", got, tt.wantName)
			}
		})
	}
}

// A positioned member whose GPT UUID decodes to the WRONG column (physical=1,
// uuidYY=2) must be selected by its PHYSICAL column: with allowedYY={1} it is
// eligible (old UUID keying would have skipped it as yy=2).
//
//nolint:paralleltest // gomonkey patches global functions
func TestFindFaultyOrSlowestPartition_PhysicalColumnWins(t *testing.T) {
	ctx := context.Background()
	devices := []blkid.DeviceInfo{
		// physical column 1 (Stripe), but UUID says YY=2 — divergence.
		{
			Name: "m1", PartitionUUID: "77777702-cccc-44a4-9b2a-07d927c803a7", Stripe: 1,
			MDState: "faulty", Holders: []string{"md0"}, NVMEoFQualifiedName: "nqn.remote.node-a",
		},
	}
	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	patches.ApplyFunc(devicecache.GetDevices,
		func(_ context.Context) ([]blkid.DeviceInfo, error) { return devices, nil })

	got, err := FindFaultyOrSlowestPartition(ctx, "local-node", "md0", nil,
		&meshstorv1.MeshStorVolume{}, "", map[int]bool{1: true})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got == nil || got.Name != "m1" {
		t.Fatalf("expected m1 selected by physical column 1, got %v", got)
	}
}
