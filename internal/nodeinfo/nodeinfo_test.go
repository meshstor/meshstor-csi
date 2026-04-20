// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package nodeinfo //nolint:testpackage // tests unexported helpers

import (
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
)

func TestDriverAlive(t *testing.T) {
	t.Parallel()
	now := time.Now()
	fresh := &metav1.Time{Time: now.Add(-5 * time.Second)}
	stale := &metav1.Time{Time: now.Add(-5 * time.Minute)}

	tests := []struct {
		name    string
		devices []meshstorv1.MeshStorNodeDevice
		want    bool
	}{
		{name: "no_devices", want: false},
		{
			name:    "nil_updated_at",
			devices: []meshstorv1.MeshStorNodeDevice{{Status: meshstorv1.MeshStorNodeDeviceStatus{UpdatedAt: nil}}},
			want:    false,
		},
		{
			name:    "stale_update",
			devices: []meshstorv1.MeshStorNodeDevice{{Status: meshstorv1.MeshStorNodeDeviceStatus{UpdatedAt: stale}}},
			want:    false,
		},
		{
			name:    "fresh_update",
			devices: []meshstorv1.MeshStorNodeDevice{{Status: meshstorv1.MeshStorNodeDeviceStatus{UpdatedAt: fresh}}},
			want:    true,
		},
		{
			name: "any_fresh_device_counts",
			devices: []meshstorv1.MeshStorNodeDevice{
				{Status: meshstorv1.MeshStorNodeDeviceStatus{UpdatedAt: stale}},
				{Status: meshstorv1.MeshStorNodeDeviceStatus{UpdatedAt: fresh}},
			},
			want: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := driverAlive(tt.devices, now)
			if got != tt.want {
				t.Fatalf("driverAlive = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestNodeInfo_CanHostNewPartitions(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		node NodeInfo
		want bool
	}{
		{"healthy_tcp", NodeInfo{Ready: true, IsTCPReachable: true}, true},
		{"healthy_rdma_only", NodeInfo{Ready: true, IsRDMAReachable: true}, true},
		{"cordoned_healthy", NodeInfo{Ready: true, Unschedulable: true, IsTCPReachable: true}, false},
		{"not_ready", NodeInfo{Ready: false, IsTCPReachable: true}, false},
		{"unreachable", NodeInfo{Ready: true}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := tt.node.CanHostNewPartitions(); got != tt.want {
				t.Fatalf("CanHostNewPartitions = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestNodeInfo_CanCleanupDeletions(t *testing.T) {
	t.Parallel()
	if !(NodeInfo{Ready: true}).CanCleanupDeletions() {
		t.Fatal("Ready=true should allow cleanup")
	}
	if (NodeInfo{Ready: false}).CanCleanupDeletions() {
		t.Fatal("Ready=false should block cleanup")
	}
}

func TestNodeInfo_PreferredDrainSource(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		node NodeInfo
		want bool
	}{
		{"healthy_schedulable", NodeInfo{Ready: true, Unschedulable: false}, false},
		{"cordoned_healthy", NodeInfo{Ready: true, Unschedulable: true}, true},
		{"unhealthy_schedulable", NodeInfo{Ready: false, Unschedulable: false}, true},
		{"unhealthy_cordoned", NodeInfo{Ready: false, Unschedulable: true}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := tt.node.PreferredDrainSource(); got != tt.want {
				t.Fatalf("PreferredDrainSource = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestNodeInfo_ShouldLogImportErrors(t *testing.T) {
	t.Parallel()
	if !(NodeInfo{Ready: true}).ShouldLogImportErrors() {
		t.Fatal("Ready=true should log")
	}
	if (NodeInfo{Ready: false}).ShouldLogImportErrors() {
		t.Fatal("Ready=false should suppress")
	}
}
