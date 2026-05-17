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
