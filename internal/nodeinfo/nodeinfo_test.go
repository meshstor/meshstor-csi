// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package nodeinfo //nolint:testpackage // tests unexported helpers

import (
	"context"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/k8s"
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

//nolint:funlen // table-driven tests
func TestResolveRelocationReservePercent(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		annotations    map[string]string
		clusterDefault uint8
		want           uint8
	}{
		{name: "annotation_absent_falls_back_to_default", annotations: nil, clusterDefault: 10, want: 10},
		{name: "empty_annotations_falls_back_to_default", annotations: map[string]string{}, clusterDefault: 25, want: 25},
		{
			name:           "annotation_overrides_default",
			annotations:    map[string]string{"meshstor.io/relocation-reserve-percent": "30"},
			clusterDefault: 10,
			want:           30,
		},
		{
			name:           "annotation_zero_disables_for_this_node",
			annotations:    map[string]string{"meshstor.io/relocation-reserve-percent": "0"},
			clusterDefault: 10,
			want:           0,
		},
		{
			name:           "annotation_at_max_accepted",
			annotations:    map[string]string{"meshstor.io/relocation-reserve-percent": "100"},
			clusterDefault: 10,
			want:           100,
		},
		{
			name:           "annotation_above_max_falls_back_to_default",
			annotations:    map[string]string{"meshstor.io/relocation-reserve-percent": "150"},
			clusterDefault: 10,
			want:           10,
		},
		{
			name:           "annotation_negative_falls_back_to_default",
			annotations:    map[string]string{"meshstor.io/relocation-reserve-percent": "-5"},
			clusterDefault: 10,
			want:           10,
		},
		{
			name:           "annotation_garbage_falls_back_to_default",
			annotations:    map[string]string{"meshstor.io/relocation-reserve-percent": "abc"},
			clusterDefault: 10,
			want:           10,
		},
		{
			name:           "annotation_empty_string_falls_back_to_default",
			annotations:    map[string]string{"meshstor.io/relocation-reserve-percent": ""},
			clusterDefault: 10,
			want:           10,
		},
	}

	ctx := context.Background()

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := resolveRelocationReservePercent(ctx, tt.annotations, tt.clusterDefault, "test-node")
			if got != tt.want {
				t.Fatalf("resolveRelocationReservePercent = %d, want %d", got, tt.want)
			}
		})
	}
}

//nolint:paralleltest // mutates package-level state, must run sequentially
func TestSetDefaultRelocationReservePercent(t *testing.T) {
	original := defaultRelocationReservePercent
	t.Cleanup(func() { defaultRelocationReservePercent = original })

	SetDefaultRelocationReservePercent(0)
	if defaultRelocationReservePercent != 0 {
		t.Fatalf("after SetDefaultRelocationReservePercent(0): got %d, want 0", defaultRelocationReservePercent)
	}

	SetDefaultRelocationReservePercent(50)
	if defaultRelocationReservePercent != 50 {
		t.Fatalf("after SetDefaultRelocationReservePercent(50): got %d, want 50", defaultRelocationReservePercent)
	}

	SetDefaultRelocationReservePercent(200)
	if defaultRelocationReservePercent != MaxRelocationReservePercent {
		t.Fatalf("after SetDefaultRelocationReservePercent(200): got %d, want clamp to %d",
			defaultRelocationReservePercent, MaxRelocationReservePercent)
	}
}

func TestParseRebuildSpeedLimit(t *testing.T) {
	t.Parallel()

	valid := map[string]uint64{
		"400M":   400000000,
		"1G":     1000000000,
		"1500Mi": 1572864000,
		"1.5G":   1500000000,
		"4e+08":  400000000,
		"8Ki":    8192,
		"0":      0,
		// the largest limit that reads back as what was typed
		"9223372036854775807": 9223372036854775807,
	}
	for raw, want := range valid {
		t.Run("valid_"+raw, func(t *testing.T) {
			t.Parallel()
			got, err := ParseRebuildSpeedLimit(raw)
			if err != nil {
				t.Fatalf("ParseRebuildSpeedLimit(%q) failed: %v", raw, err)
			}
			if got != want {
				t.Fatalf("ParseRebuildSpeedLimit(%q) = %d, want %d", raw, got, want)
			}
		})
	}

	// 400m is a valid quantity (0.4 bits per second) one key away from 400M.
	// 8191 is one bit per second under 1 KiB per second, the smallest speed md
	// counts. The last four are valid quantities past int64, one for each way
	// such a quantity reads back: as 0, as a negative number, wrapped to a small
	// number (this one to 8192), and capped at exactly the largest int64.
	invalid := []string{"", "abc", "400MB", "-400M", "-1", "400m", "0.5", "1Ki", "8191", "10E", "9223372036854775808", "18446744073709559808", "8Ei"}
	for _, raw := range invalid {
		t.Run("invalid_"+raw, func(t *testing.T) {
			t.Parallel()
			got, err := ParseRebuildSpeedLimit(raw)
			if err == nil {
				t.Fatalf("ParseRebuildSpeedLimit(%q) = %d, want an error", raw, got)
			}
		})
	}
}

func TestResolveRebuildSpeedLimit(t *testing.T) {
	t.Parallel()

	const clusterDefault uint64 = 400000000

	tests := []struct {
		name        string
		annotations map[string]string
		want        uint64
	}{
		{name: "nil_annotations_fall_back_to_default", annotations: nil, want: clusterDefault},
		{name: "annotation_absent_falls_back_to_default", annotations: map[string]string{"meshstor.io/relocation-reserve-percent": "30"}, want: clusterDefault},
		{name: "annotation_empty_string_falls_back_to_default", annotations: map[string]string{k8s.RebuildSpeedLimitAnnotationKey: ""}, want: clusterDefault},
		{name: "annotation_overrides_default", annotations: map[string]string{k8s.RebuildSpeedLimitAnnotationKey: "1G"}, want: 1000000000},
		{name: "annotation_zero_leaves_the_limit_to_md_for_this_node", annotations: map[string]string{k8s.RebuildSpeedLimitAnnotationKey: "0"}, want: 0},
		{name: "annotation_garbage_falls_back_to_default", annotations: map[string]string{k8s.RebuildSpeedLimitAnnotationKey: "abc"}, want: clusterDefault},
		{name: "annotation_negative_falls_back_to_default", annotations: map[string]string{k8s.RebuildSpeedLimitAnnotationKey: "-1"}, want: clusterDefault},
		{name: "annotation_milli_suffix_falls_back_to_default", annotations: map[string]string{k8s.RebuildSpeedLimitAnnotationKey: "400m"}, want: clusterDefault},
	}

	ctx := context.Background()

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := resolveRebuildSpeedLimit(ctx, tt.annotations, clusterDefault, "test-node")
			if got != tt.want {
				t.Fatalf("resolveRebuildSpeedLimit = %d, want %d", got, tt.want)
			}
		})
	}
}
