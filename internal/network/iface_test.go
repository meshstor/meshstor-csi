// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package network //nolint:testpackage // testing unexported parseRDMALinksJSON

import (
	"context"
	"encoding/json"
	"testing"
)

//nolint:funlen // table-driven test with embedded JSON structures
func TestParseRDMALinks(t *testing.T) {
	t.Parallel()

	type rdmaLink struct {
		State         string `json:"state"`
		PhysicalState string `json:"physical_state"` //nolint:tagliatelle // matching rdma JSON output
		NetDev        string `json:"netdev"`
	}

	tests := []struct {
		name           string
		jsonInput      string
		expectedIfaces []string
		wantErr        bool
	}{
		{
			name: "mixed_active_and_inactive",
			jsonInput: mustMarshal(t, []rdmaLink{
				{State: "ACTIVE", PhysicalState: "LINK_UP", NetDev: "eth0"},
				{State: "DOWN", PhysicalState: "LINK_UP", NetDev: "eth1"},
				{State: "ACTIVE", PhysicalState: "POLLING", NetDev: "eth2"},
				{State: "ACTIVE", PhysicalState: "LINK_UP", NetDev: "eth3"},
			}),
			expectedIfaces: []string{"eth0", "eth3"},
		},
		{
			// rdma prints no netdev for an InfiniBand port, an EFA device, or a
			// netdev in another network namespace; such a link has no addresses.
			name: "active_link_without_netdev",
			jsonInput: `[{"ifindex":0,"ifname":"mlx5_0","port":1,"subnet_prefix":"fe80:0000:0000:0000","lid":3,"sm_lid":1,"lmc":0,` +
				`"state":"ACTIVE","physical_state":"LINK_UP"},` +
				`{"ifindex":1,"ifname":"mlx5_1","port":1,"state":"ACTIVE","physical_state":"LINK_UP","netdev":"eth0","netdev_index":2}]`,
			expectedIfaces: []string{"eth0"},
		},
		{
			name:           "empty_list",
			jsonInput:      "[]",
			expectedIfaces: []string{},
		},
		{
			name:      "invalid_json",
			jsonInput: "{not valid json",
			wantErr:   true,
		},
		{
			name: "all_inactive",
			jsonInput: mustMarshal(t, []rdmaLink{
				{State: "DOWN", PhysicalState: "POLLING", NetDev: "ib0"},
			}),
			expectedIfaces: []string{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			ifaces, err := parseRDMALinksJSON([]byte(tt.jsonInput))
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected error, got nil")
				}

				return
			}

			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if len(ifaces) != len(tt.expectedIfaces) {
				t.Fatalf("got %d interfaces, want %d: %v", len(ifaces), len(tt.expectedIfaces), ifaces)
			}

			for i, iface := range ifaces {
				if iface != tt.expectedIfaces[i] {
					t.Fatalf("interface[%d] = %q, want %q", i, iface, tt.expectedIfaces[i])
				}
			}
		})
	}
}

func TestGetRDMAInterfacesIntegration(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	ifaces, err := GetRDMAInterfaces(ctx)
	if err != nil {
		t.Fatalf("GetRDMAInterfaces must not error when rdma is unavailable: %v", err)
	}
	if ifaces == nil {
		ifaces = []string{}
	}
	_ = ifaces
}

func mustMarshal(t *testing.T, v any) string {
	t.Helper()

	data, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}

	return string(data)
}
