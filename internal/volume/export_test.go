// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume_test

import (
	"context"
	"testing"

	"github.com/meshstor/meshstor-csi/internal/network"
	"github.com/meshstor/meshstor-csi/internal/volume"
)

func TestConfigurePortsForTransport_EmptyAddresses(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	portIDs, nextPort := volume.ConfigurePortsForTransport(ctx, "", network.TransportTCP, map[string]string{}, 1)
	if len(portIDs) != 0 {
		t.Fatalf("expected 0 ports, got %d", len(portIDs))
	}
	if nextPort != 1 {
		t.Fatalf("nextPort=%d, want 1", nextPort)
	}
}

func TestConfigurePortsForTransport_ExistingPortReused(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	existing := map[string]string{
		"10.0.0.1:4420": "3",
		"10.0.0.2:4420": "4",
	}
	portIDs, nextPort := volume.ConfigurePortsForTransport(ctx, "10.0.0.1,10.0.0.2", network.TransportTCP, existing, 10)
	if len(portIDs) != 2 {
		t.Fatalf("expected 2 ports, got %d", len(portIDs))
	}
	if portIDs[0] != "3" || portIDs[1] != "4" {
		t.Fatalf("portIDs=%v, want [3, 4]", portIDs)
	}
	// No new ports were created, so nextPort should be unchanged
	if nextPort != 10 {
		t.Fatalf("nextPort=%d, want 10", nextPort)
	}
	// Existing ports should be consumed (deleted from map)
	if len(existing) != 0 {
		t.Fatalf("existing ports should be consumed, got %d remaining", len(existing))
	}
}

func TestConfigurePortsForTransport_RDMAExistingPortReused(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	existing := map[string]string{
		"192.168.1.1:4421": "7",
	}
	portIDs, nextPort := volume.ConfigurePortsForTransport(ctx, "192.168.1.1", network.TransportRDMA, existing, 10)
	if len(portIDs) != 1 {
		t.Fatalf("expected 1 port, got %d", len(portIDs))
	}
	if portIDs[0] != "7" {
		t.Fatalf("portID=%q, want %q", portIDs[0], "7")
	}
	if nextPort != 10 {
		t.Fatalf("nextPort=%d, want 10", nextPort)
	}
}

func TestConfigurePortsForTransport_CIDRStripped(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	existing := map[string]string{
		"10.0.0.1:4420": "5",
	}
	portIDs, _ := volume.ConfigurePortsForTransport(ctx, "10.0.0.1/24", network.TransportTCP, existing, 10)
	if len(portIDs) != 1 {
		t.Fatalf("expected 1 port, got %d", len(portIDs))
	}
	if portIDs[0] != "5" {
		t.Fatalf("portID=%q, want %q", portIDs[0], "5")
	}
}
