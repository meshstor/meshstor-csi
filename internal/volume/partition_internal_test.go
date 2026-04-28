// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume //nolint:testpackage // tests unexported helper

import (
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
)

//nolint:funlen // table-driven tests
func TestSortDevicesByFreeSpace(t *testing.T) {
	t.Parallel()

	makeDevice := func(name, free string) meshstorv1.MeshStorNodeDevice {
		return meshstorv1.MeshStorNodeDevice{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec:       meshstorv1.MeshStorNodeDeviceSpec{Device: name},
			Status:     meshstorv1.MeshStorNodeDeviceStatus{BiggestUsableFreeSpace: free},
		}
	}

	deviceNames := func(devices []meshstorv1.MeshStorNodeDevice) []string {
		out := make([]string, len(devices))
		for i, d := range devices {
			out[i] = d.Spec.Device
		}

		return out
	}

	tests := []struct {
		name  string
		input []meshstorv1.MeshStorNodeDevice
		want  []string
	}{
		{
			name: "biggest_free_first",
			input: []meshstorv1.MeshStorNodeDevice{
				makeDevice("nvme0n1", "300Gi"),
				makeDevice("nvme1n1", "100Gi"),
				makeDevice("nvme2n1", "500Gi"),
			},
			want: []string{"nvme2n1", "nvme0n1", "nvme1n1"},
		},
		{
			name: "tie_preserves_input_order",
			input: []meshstorv1.MeshStorNodeDevice{
				makeDevice("nvme0n1", "300Gi"),
				makeDevice("nvme1n1", "300Gi"),
				makeDevice("nvme2n1", "100Gi"),
			},
			want: []string{"nvme0n1", "nvme1n1", "nvme2n1"},
		},
		{
			name: "unparseable_sorts_last",
			input: []meshstorv1.MeshStorNodeDevice{
				makeDevice("nvme0n1", "garbage"),
				makeDevice("nvme1n1", "100Gi"),
				makeDevice("nvme2n1", "500Gi"),
			},
			want: []string{"nvme2n1", "nvme1n1", "nvme0n1"},
		},
		{
			name:  "empty_input",
			input: []meshstorv1.MeshStorNodeDevice{},
			want:  []string{},
		},
		{
			name: "single_device",
			input: []meshstorv1.MeshStorNodeDevice{
				makeDevice("nvme0n1", "100Gi"),
			},
			want: []string{"nvme0n1"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			devices := append([]meshstorv1.MeshStorNodeDevice(nil), tt.input...)
			sortDevicesByFreeSpace(devices)
			got := deviceNames(devices)
			if len(got) != len(tt.want) {
				t.Fatalf("len = %d, want %d (got %v)", len(got), len(tt.want), got)
			}
			for i := range got {
				if got[i] != tt.want[i] {
					t.Fatalf("order = %v, want %v", got, tt.want)
				}
			}
		})
	}
}
