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
	"github.com/meshstor/meshstor-csi/internal/mdraid"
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
	otherNQN := "nqn.2025-12.io.meshstor:tcp:other-node:local-node"

	tests := []struct {
		name             string
		devices          []blkid.DeviceInfo
		nodes            map[string]nodeinfo.NodeInfo
		slowAnswer       string // the partition whose controller answers slowest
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
				"remote-node":   {Ready: true, NetworkLatency: 500 * time.Millisecond},
				"draining-node": {Ready: true, Unschedulable: true, NetworkLatency: time.Millisecond},
			},
			wantName: "nvme1n1p1",
		},
		{
			name: "unhealthy_node_prioritized_over_slow",
			devices: []blkid.DeviceInfo{
				{Name: "nvme0n1p1", Holders: []string{"md0"}, MDState: "in_sync", NVMEoFQualifiedName: remoteNQN, PartitionUUID: "77777701-aaaa-44a4-9b2a-07d927c803a7"},
				{Name: "nvme1n1p1", Holders: []string{"md0"}, MDState: "in_sync", NVMEoFQualifiedName: unhealthyNQN, PartitionUUID: "77777702-cccc-44a4-9b2a-07d927c803a7"},
			},
			nodes: map[string]nodeinfo.NodeInfo{
				"remote-node":    {Ready: true, NetworkLatency: 500 * time.Millisecond},
				"unhealthy-node": {Ready: false, NetworkLatency: time.Millisecond},
			},
			wantName: "nvme1n1p1",
		},
		{
			name: "highest_latency_selected",
			devices: []blkid.DeviceInfo{
				{Name: "nvme0n1p1", Holders: []string{"md0"}, MDState: "in_sync", NVMEoFQualifiedName: remoteNQN, PartitionUUID: "77777701-aaaa-44a4-9b2a-07d927c803a7"},
				{Name: "nvme1n1p1", Holders: []string{"md0"}, MDState: "in_sync", NVMEoFQualifiedName: otherNQN, PartitionUUID: "77777702-cccc-44a4-9b2a-07d927c803a7"},
			},
			nodes: map[string]nodeinfo.NodeInfo{
				"remote-node": {Ready: true, NetworkLatency: 200 * time.Microsecond},
				"other-node":  {Ready: true, NetworkLatency: 500 * time.Microsecond},
			},
			slowAnswer: "nvme0n1p1", // how long one command took does not count
			wantName:   "nvme1n1p1",
		},
		{
			name: "highest_latency_selected_when_listed_first",
			devices: []blkid.DeviceInfo{
				{Name: "nvme0n1p1", Holders: []string{"md0"}, MDState: "in_sync", NVMEoFQualifiedName: remoteNQN, PartitionUUID: "77777701-aaaa-44a4-9b2a-07d927c803a7"},
				{Name: "nvme1n1p1", Holders: []string{"md0"}, MDState: "in_sync", NVMEoFQualifiedName: otherNQN, PartitionUUID: "77777702-cccc-44a4-9b2a-07d927c803a7"},
			},
			nodes: map[string]nodeinfo.NodeInfo{
				"remote-node": {Ready: true, NetworkLatency: 500 * time.Microsecond},
				"other-node":  {Ready: true, NetworkLatency: 200 * time.Microsecond},
			},
			slowAnswer: "nvme1n1p1",
			wantName:   "nvme0n1p1",
		},
		{
			name: "tcp_selected_over_slower_rdma",
			devices: []blkid.DeviceInfo{
				{Name: "nvme0n1p1", Holders: []string{"md0"}, MDState: "in_sync", NVMEoFQualifiedName: remoteNQN, PartitionUUID: "77777701-aaaa-44a4-9b2a-07d927c803a7"},
				{Name: "nvme1n1p1", Holders: []string{"md0"}, MDState: "in_sync", NVMEoFQualifiedName: otherNQN, PartitionUUID: "77777702-cccc-44a4-9b2a-07d927c803a7"},
			},
			nodes: map[string]nodeinfo.NodeInfo{
				"remote-node": {Ready: true, IsRDMAReachable: true, NetworkLatency: 2 * time.Millisecond},
				"other-node":  {Ready: true, NetworkLatency: 200 * time.Microsecond},
			},
			wantName: "nvme1n1p1",
		},
		{
			name: "tcp_selected_over_slower_rdma_when_listed_first",
			devices: []blkid.DeviceInfo{
				{Name: "nvme0n1p1", Holders: []string{"md0"}, MDState: "in_sync", NVMEoFQualifiedName: remoteNQN, PartitionUUID: "77777701-aaaa-44a4-9b2a-07d927c803a7"},
				{Name: "nvme1n1p1", Holders: []string{"md0"}, MDState: "in_sync", NVMEoFQualifiedName: otherNQN, PartitionUUID: "77777702-cccc-44a4-9b2a-07d927c803a7"},
			},
			nodes: map[string]nodeinfo.NodeInfo{
				"remote-node": {Ready: true, NetworkLatency: 200 * time.Microsecond},
				"other-node":  {Ready: true, IsRDMAReachable: true, NetworkLatency: 2 * time.Millisecond},
			},
			wantName: "nvme0n1p1",
		},
		{
			name: "slowest_rdma_selected_among_rdma",
			devices: []blkid.DeviceInfo{
				{Name: "nvme0n1p1", Holders: []string{"md0"}, MDState: "in_sync", NVMEoFQualifiedName: remoteNQN, PartitionUUID: "77777701-aaaa-44a4-9b2a-07d927c803a7"},
				{Name: "nvme1n1p1", Holders: []string{"md0"}, MDState: "in_sync", NVMEoFQualifiedName: otherNQN, PartitionUUID: "77777702-cccc-44a4-9b2a-07d927c803a7"},
			},
			nodes: map[string]nodeinfo.NodeInfo{
				"remote-node": {Ready: true, IsRDMAReachable: true, NetworkLatency: 200 * time.Microsecond},
				"other-node":  {Ready: true, IsRDMAReachable: true, NetworkLatency: 2 * time.Millisecond},
			},
			wantName: "nvme1n1p1",
		},
		{
			name: "unreachable_node_treated_as_slowest",
			devices: []blkid.DeviceInfo{
				{Name: "nvme0n1p1", Holders: []string{"md0"}, MDState: "in_sync", NVMEoFQualifiedName: remoteNQN, PartitionUUID: "77777701-aaaa-44a4-9b2a-07d927c803a7"},
				{Name: "nvme1n1p1", Holders: []string{"md0"}, MDState: "in_sync", NVMEoFQualifiedName: otherNQN, PartitionUUID: "77777702-cccc-44a4-9b2a-07d927c803a7"},
			},
			nodes: map[string]nodeinfo.NodeInfo{
				"remote-node": {Ready: true, NetworkLatency: 2 * time.Millisecond},
				"other-node":  {Ready: true},
			},
			wantName: "nvme1n1p1",
		},
		{
			name: "unreachable_node_treated_as_slowest_when_listed_first",
			devices: []blkid.DeviceInfo{
				{Name: "nvme0n1p1", Holders: []string{"md0"}, MDState: "in_sync", NVMEoFQualifiedName: remoteNQN, PartitionUUID: "77777701-aaaa-44a4-9b2a-07d927c803a7"},
				{Name: "nvme1n1p1", Holders: []string{"md0"}, MDState: "in_sync", NVMEoFQualifiedName: otherNQN, PartitionUUID: "77777702-cccc-44a4-9b2a-07d927c803a7"},
			},
			nodes: map[string]nodeinfo.NodeInfo{
				"remote-node": {Ready: true},
				"other-node":  {Ready: true, NetworkLatency: 2 * time.Millisecond},
			},
			wantName: "nvme0n1p1",
		},
		{
			name: "first_selected_when_no_node_is_reachable",
			devices: []blkid.DeviceInfo{
				{Name: "nvme0n1p1", Holders: []string{"md0"}, MDState: "in_sync", NVMEoFQualifiedName: remoteNQN, PartitionUUID: "77777701-aaaa-44a4-9b2a-07d927c803a7"},
				{Name: "nvme1n1p1", Holders: []string{"md0"}, MDState: "in_sync", NVMEoFQualifiedName: otherNQN, PartitionUUID: "77777702-cccc-44a4-9b2a-07d927c803a7"},
			},
			nodes: map[string]nodeinfo.NodeInfo{
				"remote-node": {Ready: true},
				"other-node":  {Ready: true},
			},
			wantName: "nvme0n1p1",
		},
		{
			name: "failing_node_treated_as_slowest",
			devices: []blkid.DeviceInfo{
				{Name: "nvme0n1p1", Holders: []string{"md0"}, MDState: "in_sync", NVMEoFQualifiedName: remoteNQN, PartitionUUID: "77777701-aaaa-44a4-9b2a-07d927c803a7"},
				{Name: "nvme1n1p1", Holders: []string{"md0"}, MDState: "in_sync", NVMEoFQualifiedName: otherNQN, PartitionUUID: "77777702-cccc-44a4-9b2a-07d927c803a7"},
			},
			nodes: map[string]nodeinfo.NodeInfo{
				"remote-node": {Ready: true, IsTCPReachable: true, NetworkLatency: 2 * time.Millisecond},
				"other-node":  {Ready: true, IsTCPReachable: true, NetworkLatency: -1},
			},
			wantName: "nvme1n1p1",
		},
		{
			name: "failing_node_treated_as_slowest_when_listed_first",
			devices: []blkid.DeviceInfo{
				{Name: "nvme0n1p1", Holders: []string{"md0"}, MDState: "in_sync", NVMEoFQualifiedName: remoteNQN, PartitionUUID: "77777701-aaaa-44a4-9b2a-07d927c803a7"},
				{Name: "nvme1n1p1", Holders: []string{"md0"}, MDState: "in_sync", NVMEoFQualifiedName: otherNQN, PartitionUUID: "77777702-cccc-44a4-9b2a-07d927c803a7"},
			},
			nodes: map[string]nodeinfo.NodeInfo{
				"remote-node": {Ready: true, IsTCPReachable: true, NetworkLatency: -1},
				"other-node":  {Ready: true, IsTCPReachable: true, NetworkLatency: 2 * time.Millisecond},
			},
			wantName: "nvme0n1p1",
		},
		{
			name: "waits_while_a_node_is_not_measured_yet",
			devices: []blkid.DeviceInfo{
				{Name: "nvme0n1p1", Holders: []string{"md0"}, MDState: "in_sync", NVMEoFQualifiedName: remoteNQN, PartitionUUID: "77777701-aaaa-44a4-9b2a-07d927c803a7"},
				{Name: "nvme1n1p1", Holders: []string{"md0"}, MDState: "in_sync", NVMEoFQualifiedName: otherNQN, PartitionUUID: "77777702-cccc-44a4-9b2a-07d927c803a7"},
			},
			nodes: map[string]nodeinfo.NodeInfo{
				"remote-node": {Ready: true, IsTCPReachable: true, NetworkLatency: 2 * time.Millisecond},
				"other-node":  {Ready: true, IsTCPReachable: true},
			},
			wantNil: true,
		},
		{
			name: "waits_while_a_node_listed_first_is_not_measured_yet",
			devices: []blkid.DeviceInfo{
				{Name: "nvme0n1p1", Holders: []string{"md0"}, MDState: "in_sync", NVMEoFQualifiedName: remoteNQN, PartitionUUID: "77777701-aaaa-44a4-9b2a-07d927c803a7"},
				{Name: "nvme1n1p1", Holders: []string{"md0"}, MDState: "in_sync", NVMEoFQualifiedName: otherNQN, PartitionUUID: "77777702-cccc-44a4-9b2a-07d927c803a7"},
			},
			nodes: map[string]nodeinfo.NodeInfo{
				"remote-node": {Ready: true, IsTCPReachable: true},
				"other-node":  {Ready: true, IsTCPReachable: true, NetworkLatency: 2 * time.Millisecond},
			},
			wantNil: true,
		},
		{
			name: "waits_while_an_rdma_node_is_not_measured_yet",
			devices: []blkid.DeviceInfo{
				{Name: "nvme0n1p1", Holders: []string{"md0"}, MDState: "in_sync", NVMEoFQualifiedName: remoteNQN, PartitionUUID: "77777701-aaaa-44a4-9b2a-07d927c803a7"},
				{Name: "nvme1n1p1", Holders: []string{"md0"}, MDState: "in_sync", NVMEoFQualifiedName: otherNQN, PartitionUUID: "77777702-cccc-44a4-9b2a-07d927c803a7"},
			},
			nodes: map[string]nodeinfo.NodeInfo{
				"remote-node": {Ready: true, IsTCPReachable: true, NetworkLatency: 2 * time.Millisecond},
				"other-node":  {Ready: true, IsRDMAReachable: true},
			},
			wantNil: true,
		},
		{
			name: "single_node_needs_no_measurement",
			devices: []blkid.DeviceInfo{
				{Name: "nvme0n1p1", Holders: []string{"md0"}, MDState: "in_sync", NVMEoFQualifiedName: remoteNQN, PartitionUUID: "77777701-aaaa-44a4-9b2a-07d927c803a7"},
				{Name: "nvme1n1p1", Holders: []string{"md0"}, MDState: "in_sync", NVMEoFQualifiedName: remoteNQN, PartitionUUID: "77777702-cccc-44a4-9b2a-07d927c803a7"},
			},
			nodes: map[string]nodeinfo.NodeInfo{
				"remote-node": {Ready: true, IsTCPReachable: true},
			},
			wantName: "nvme0n1p1",
		},
		{
			name: "silent_partition_selected_without_waiting",
			devices: []blkid.DeviceInfo{
				{Name: "nvme0n1p1", Holders: []string{"md0"}, MDState: "in_sync", NVMEoFQualifiedName: remoteNQN, PartitionUUID: "77777701-aaaa-44a4-9b2a-07d927c803a7"},
				{Name: "nvme1n1p1", Holders: []string{"md0"}, MDState: "in_sync", NVMEoFQualifiedName: otherNQN, PartitionUUID: "77777702-cccc-44a4-9b2a-07d927c803a7"},
			},
			nodes: map[string]nodeinfo.NodeInfo{
				"remote-node": {Ready: true, IsTCPReachable: true},
				"other-node":  {Ready: true, IsTCPReachable: true},
			},
			latencyErrs: map[string]error{"nvme1n1p1": errors.New("nvme timeout")}, //nolint:err113
			wantName:    "nvme1n1p1",
		},
		{
			name: "draining_node_selected_without_waiting",
			devices: []blkid.DeviceInfo{
				{Name: "nvme0n1p1", Holders: []string{"md0"}, MDState: "in_sync", NVMEoFQualifiedName: remoteNQN, PartitionUUID: "77777701-aaaa-44a4-9b2a-07d927c803a7"},
				{Name: "nvme1n1p1", Holders: []string{"md0"}, MDState: "in_sync", NVMEoFQualifiedName: otherNQN, PartitionUUID: "77777702-cccc-44a4-9b2a-07d927c803a7"},
			},
			nodes: map[string]nodeinfo.NodeInfo{
				"remote-node": {Ready: true, IsTCPReachable: true},
				"other-node":  {Ready: true, IsTCPReachable: true, Unschedulable: true},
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
				"remote-node": {Ready: true, IsRDMAReachable: true, NetworkLatency: time.Millisecond},
				"other-node":  {Ready: true, NetworkLatency: 100 * time.Millisecond},
			},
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
				"remote-node": {Ready: true, NetworkLatency: 100 * time.Millisecond},
				"other-node":  {Ready: true, NetworkLatency: 500 * time.Millisecond},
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
				"remote-node": {Ready: true, NetworkLatency: 100 * time.Millisecond},
				"other-node":  {Ready: true, NetworkLatency: 300 * time.Millisecond},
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
			nodes: map[string]nodeinfo.NodeInfo{"remote-node": {Ready: true, NetworkLatency: 100 * time.Millisecond}},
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
				if deviceName == tt.slowAnswer {
					return 50 * time.Millisecond, nil
				}

				return time.Millisecond, nil
			})
			t.Cleanup(patches.Reset)

			volumeCR := &meshstorv1.MeshStorVolume{
				Status: meshstorv1.MeshStorVolumeStatus{
					Partitions: tt.volumePartitions,
				},
			}
			got, err := FindFaultyOrSlowestPartition(ctx, localNodeID, blkid.DeviceInfo{Name: mdDeviceName}, tt.nodes, volumeCR, "", map[int]bool{1: true, 2: true})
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

	// Two faulty remote members, columns YY=1 and YY=2; allowedYY decides which is returned.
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

			got, err := FindFaultyOrSlowestPartition(ctx, "local-node", blkid.DeviceInfo{Name: "md0"}, nil, &meshstorv1.MeshStorVolume{}, "", tt.allowedYY)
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
		// physical column 1 (Column), but UUID says YY=2 — divergence.
		{
			Name: "m1", PartitionUUID: "77777702-cccc-44a4-9b2a-07d927c803a7", Column: 1,
			MDState: "faulty", Holders: []string{"md0"}, NVMEoFQualifiedName: "nqn.remote.node-a",
		},
	}
	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	patches.ApplyFunc(devicecache.GetDevices,
		func(_ context.Context) ([]blkid.DeviceInfo, error) { return devices, nil })

	got, err := FindFaultyOrSlowestPartition(ctx, "local-node", blkid.DeviceInfo{Name: "md0"}, nil,
		&meshstorv1.MeshStorVolume{}, "", map[int]bool{1: true})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got == nil || got.Name != "m1" {
		t.Fatalf("expected m1 selected by physical column 1, got %v", got)
	}
}

// A --replace pins the spare into OLD's slot, so with a spare named only a
// member holding a slot in the column is OLD, and a member on a node that
// holds fewer than stripeWidth members goes before the WantReplacement one, so
// a move ends with a whole copy on every node. Without a spare (fail+remove)
// an unpositioned faulty member is still returned, and the slot map is not
// consulted.
//
//nolint:funlen,paralleltest // table-driven test; gomonkey patches global functions
func TestFindFaultyOrSlowestPartition_ReplaceRules(t *testing.T) {
	spare := remoteMember("s1", "node-z", testJoinColumn1DUUID, -1, blkid.ColumnNone, "")
	spare.Holders = nil // a non-member
	unseatedFaulty := remoteMember("f1", "node-f", testColumn1SpareBUUID, -1, blkid.ColumnNone, mdraid.MemberStateFaulty)
	oneColumn := blkid.DeviceInfo{
		Name: testMDName, MDRaidDisks: 2, MDCopies: 2,
		MDMembers:     map[string]string{"f1": mdraid.MemberStateFaulty, "x1": mdraid.MemberStateInSync, "y1": mdraid.MemberStateInSync},
		MDMemberSlots: map[string]int{"x1": 0, "y1": 1},
	}
	twoColumns := blkid.DeviceInfo{
		Name: testMDName, MDRaidDisks: 4, MDCopies: 2,
		MDMembers: map[string]string{
			"x1": mdraid.MemberStateInSync, "y1": mdraid.MemberStateInSync, "x2": mdraid.MemberStateInSync, "w2": mdraid.MemberStateInSync,
		},
		MDMemberSlots: map[string]int{"x1": 0, "y1": 1, "x2": 2, "w2": 3},
	}
	memberX1 := remoteMember("x1", "node-x", testColumn1BUUID, 0, 1, mdraid.MemberStateInSync)
	memberY1 := remoteMember("y1", "node-y", testColumn1CUUID, 1, 1, mdraid.MemberStateInSync)
	memberX2 := remoteMember("x2", "node-x", testColumn2BUUID, 2, 2, mdraid.MemberStateInSync)
	memberW2 := remoteMember("w2", "node-w", testJoinColumn2CUUID, 3, 2, mdraid.MemberStateInSync)
	wantX1 := []meshstorv1.MeshStorVolumePartition{{NodeID: "node-x", PartitionUUID: testColumn1BUUID, State: k8s.StateWantReplacement}}

	tests := []struct {
		name      string
		mdDevice  blkid.DeviceInfo
		devices   []blkid.DeviceInfo
		entries   []meshstorv1.MeshStorVolumePartition
		spareName string
		wantName  string
		wantErr   bool
	}{
		{
			name:     "spare named: an unpositioned faulty member is never OLD, the slowest positioned one is",
			mdDevice: oneColumn, devices: []blkid.DeviceInfo{spare, unseatedFaulty, memberX1, memberY1}, spareName: "s1", wantName: "x1",
		},
		{
			name:     "no spare: the unpositioned faulty member is the fail+remove candidate",
			mdDevice: oneColumn, devices: []blkid.DeviceInfo{unseatedFaulty, memberX1, memberY1}, wantName: "f1",
		},
		{
			name:     "spare named: a member on a partial node goes before the WantReplacement one",
			mdDevice: twoColumns, devices: []blkid.DeviceInfo{spare, memberX1, memberY1, memberX2, memberW2}, entries: wantX1, spareName: "s1", wantName: "y1",
		},
		{
			name:     "no spare: the WantReplacement member wins, the slot map is not consulted",
			mdDevice: twoColumns, devices: []blkid.DeviceInfo{memberX1, memberY1, memberX2, memberW2}, entries: wantX1, wantName: "x1",
		},
		{
			name:     "spare named: a positioned member missing from the scan defers the choice",
			mdDevice: twoColumns, devices: []blkid.DeviceInfo{spare, memberX1, memberY1, memberX2}, entries: wantX1, spareName: "s1", wantErr: true,
		},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) { //nolint:paralleltest // shares gomonkey patches
			patches := gomonkey.ApplyFunc(devicecache.GetDevices, func(_ context.Context) ([]blkid.DeviceInfo, error) { return testCase.devices, nil })
			t.Cleanup(patches.Reset)
			patches.ApplyFunc(nvmeof.MeasureControllerLatency, func(_ context.Context, _ string) (time.Duration, error) { return time.Millisecond, nil })
			nodes := map[string]nodeinfo.NodeInfo{
				"node-x": {Ready: true, NetworkLatency: 50 * time.Millisecond},
				"node-y": {Ready: true, NetworkLatency: 10 * time.Millisecond},
				"node-w": {Ready: true, NetworkLatency: 10 * time.Millisecond},
			}
			volumeCR := &meshstorv1.MeshStorVolume{}
			volumeCR.Status.Partitions = testCase.entries

			got, err := FindFaultyOrSlowestPartition(context.Background(), testNodeA, testCase.mdDevice, nodes, volumeCR, testCase.spareName, map[int]bool{1: true})
			if testCase.wantErr {
				if err == nil {
					t.Fatalf("FindFaultyOrSlowestPartition() = %v, want an error", got)
				}

				return
			}
			if err != nil {
				t.Fatalf("FindFaultyOrSlowestPartition() err = %v", err)
			}
			if got == nil || got.Name != testCase.wantName {
				t.Fatalf("FindFaultyOrSlowestPartition() = %v, want %s", got, testCase.wantName)
			}
		})
	}
}
