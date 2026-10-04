// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package volume_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/agiledragon/gomonkey/v2"

	"github.com/meshstor/meshstor-csi/internal/network"
	"github.com/meshstor/meshstor-csi/internal/nvmeof"
	"github.com/meshstor/meshstor-csi/internal/volume"
	"github.com/meshstor/meshstor-csi/pkg/blkid"
)

// errRemoveNamespace stands in for a failed nvmet namespace removal.
var errRemoveNamespace = errors.New("configfs: permission denied")

// Every one of this node's partitions of the volume leaves the export set
// before the array is built on it, so a previous owner that still has one open
// over NVMe-oF cannot write into a member of the new array.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestUnexportLocalPartitions_RemovesEveryNamespace(t *testing.T) {
	removed := []string{}
	patches := gomonkey.ApplyFunc(nvmeof.RemoveNamespaceByPartitionUUID, func(partitionUUID string) (bool, error) {
		removed = append(removed, partitionUUID)

		return true, nil
	})
	t.Cleanup(patches.Reset)
	localPartitions := []blkid.DeviceInfo{
		{Name: "nvme0n1p1", PartitionUUID: "11111101-aaaa-44a4-9b2a-07d927c803a7"},
		{Name: "nvme1n1p1", PartitionUUID: "11111102-aaaa-44a4-9b2a-07d927c803a7"},
	}

	err := volume.UnexportLocalPartitions(context.Background(), localPartitions, "node-this")
	if err != nil {
		t.Fatalf("unexport failed: %v", err)
	}
	want := []string{localPartitions[0].PartitionUUID, localPartitions[1].PartitionUUID}
	if !slices.Equal(removed, want) {
		t.Fatalf("removed = %v, want %v", removed, want)
	}
}

// A removal that fails leaves a namespace possibly open on the previous owner;
// the error wraps the cause and names the partition so the Stage fails closed.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestUnexportLocalPartitions_FailsClosedAndNamesThePartition(t *testing.T) {
	patches := gomonkey.ApplyFunc(nvmeof.RemoveNamespaceByPartitionUUID, func(_ string) (bool, error) { return false, errRemoveNamespace })
	t.Cleanup(patches.Reset)
	localPartitions := []blkid.DeviceInfo{{Name: "nvme0n1p1", PartitionUUID: "11111101-aaaa-44a4-9b2a-07d927c803a7"}}

	err := volume.UnexportLocalPartitions(context.Background(), localPartitions, "node-this")
	if !errors.Is(err, errRemoveNamespace) {
		t.Fatalf("err = %v, want it to wrap the removal error", err)
	}
	if !strings.Contains(err.Error(), "11111101-aaaa-44a4-9b2a-07d927c803a7@node-this") {
		t.Fatalf("err = %q, want it to name the partition", err)
	}
}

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
