// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume //nolint:testpackage // tests unexported functions

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"

	"github.com/meshstor/meshstor-csi/internal/devicecache"
	"github.com/meshstor/meshstor-csi/internal/nodeinfo"
	"github.com/meshstor/meshstor-csi/internal/nvmeof"
	"github.com/meshstor/meshstor-csi/internal/volumeid"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

//nolint:funlen,gocognit,paralleltest // table-driven test; gomonkey patches global functions
func TestFindFaultyOrSlowestPartition(t *testing.T) {
	localNodeID := "local-node"
	mdDeviceName := "md0"
	remoteNQN := "nqn.2025-12.io.meshstor:tcp:remote-node:local-node"
	drainingNQN := "nqn.2025-12.io.meshstor:tcp:draining-node:local-node"
	unhealthyNQN := "nqn.2025-12.io.meshstor:tcp:unhealthy-node:local-node"

	tests := []struct {
		name        string
		devices     []blkid.DeviceInfo
		nodes       map[string]nodeinfo.NodeInfo
		latencies   map[string]time.Duration
		latencyErrs map[string]error
		wantName    string
		wantNil     bool
	}{
		{
			name: "faulty_member_returned_first",
			devices: []blkid.DeviceInfo{
				{Name: "nvme0n1p1", Holders: []string{"md0"}, MDState: "in_sync", NVMEoFQualifiedName: remoteNQN, PartitionUUID: "uuid-1"},
				{Name: "nvme1n1p1", Holders: []string{"md0"}, MDState: "faulty", NVMEoFQualifiedName: remoteNQN, PartitionUUID: "uuid-2"},
			},
			nodes:    map[string]nodeinfo.NodeInfo{"remote-node": {Ready: true}},
			wantName: "nvme1n1p1",
		},
		{
			name: "draining_node_prioritized_over_slow",
			devices: []blkid.DeviceInfo{
				{Name: "nvme0n1p1", Holders: []string{"md0"}, MDState: "in_sync", NVMEoFQualifiedName: remoteNQN, PartitionUUID: "uuid-1"},
				{Name: "nvme1n1p1", Holders: []string{"md0"}, MDState: "in_sync", NVMEoFQualifiedName: drainingNQN, PartitionUUID: "uuid-2"},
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
				{Name: "nvme0n1p1", Holders: []string{"md0"}, MDState: "in_sync", NVMEoFQualifiedName: remoteNQN, PartitionUUID: "uuid-1"},
				{Name: "nvme1n1p1", Holders: []string{"md0"}, MDState: "in_sync", NVMEoFQualifiedName: unhealthyNQN, PartitionUUID: "uuid-2"},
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
				{Name: "nvme0n1p1", Holders: []string{"md0"}, MDState: "in_sync", NVMEoFQualifiedName: remoteNQN, PartitionUUID: "uuid-1"},
				{Name: "nvme1n1p1", Holders: []string{"md0"}, MDState: "in_sync", NVMEoFQualifiedName: "nqn.2025-12.io.meshstor:tcp:other-node:local-node", PartitionUUID: "uuid-2"},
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
				{Name: "nvme0n1p1", Holders: []string{"md0"}, MDState: "in_sync", NVMEoFQualifiedName: remoteNQN, PartitionUUID: "uuid-1"},
				{Name: "nvme1n1p1", Holders: []string{"md0"}, MDState: "in_sync", NVMEoFQualifiedName: "nqn.2025-12.io.meshstor:tcp:other-node:local-node", PartitionUUID: "uuid-2"},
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
				{Name: "nvme0n1p1", Holders: []string{"md0"}, MDState: "in_sync", NVMEoFQualifiedName: "", PartitionUUID: "uuid-1"},
			},
			nodes:   map[string]nodeinfo.NodeInfo{},
			wantNil: true,
		},
		{
			name: "no_members_in_md_device",
			devices: []blkid.DeviceInfo{
				{Name: "nvme0n1p1", Holders: []string{"md1"}, MDState: "in_sync", NVMEoFQualifiedName: remoteNQN, PartitionUUID: "uuid-1"},
			},
			nodes:   map[string]nodeinfo.NodeInfo{"remote-node": {Ready: true}},
			wantNil: true,
		},
		{
			name: "latency_error_returns_that_partition",
			devices: []blkid.DeviceInfo{
				{Name: "nvme0n1p1", Holders: []string{"md0"}, MDState: "in_sync", NVMEoFQualifiedName: remoteNQN, PartitionUUID: "uuid-1"},
			},
			nodes:       map[string]nodeinfo.NodeInfo{"remote-node": {Ready: true}},
			latencyErrs: map[string]error{"nvme0n1p1": errors.New("nvme timeout")}, //nolint:err113
			wantName:    "nvme0n1p1",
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

			got, err := FindFaultyOrSlowestPartition(ctx, localNodeID, mdDeviceName, tt.nodes)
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
