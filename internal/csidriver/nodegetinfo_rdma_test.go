// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package csidriver //nolint:testpackage // it calls NodeGetInfo on the unexported nodeServer

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/container-storage-interface/spec/lib/go/csi"

	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/network"
	"github.com/meshstor/meshstor-csi/internal/nodeinfo"
	"github.com/meshstor/meshstor-csi/internal/nvmeof"
	"github.com/meshstor/meshstor-csi/pkg/csilog"
)

var errRDMAAddressRead = errors.New("route ip+net: no such network interface")

// TestNodeGetInfo_GoesOnWhenRDMAAddressesFail checks that a failed RDMA
// address read does not end NodeGetInfo, only logs a warning: the addresses
// only feed a log hint, and an error here would keep kubelet from registering
// the driver.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestNodeGetInfo_GoesOnWhenRDMAAddressesFail(t *testing.T) {
	localNodeRead := false
	var warnings []string
	patches := gomonkey.ApplyFunc(nvmeof.NVMeCoreTimeouts, func() (int, int, error) {
		return 2, 2, nil
	})
	patches.ApplyFunc(csilog.LogWarningS, func(_ context.Context, message string, _ ...any) {
		warnings = append(warnings, message)
	})
	patches.ApplyFunc(network.GetRDMAAddresses, func(context.Context) ([]string, error) {
		return nil, errRDMAAddressRead
	})
	// NodeGetInfo stops at the local node read, the step after the RDMA hint
	patches.ApplyFunc(nodeinfo.GetLocalNode, func(context.Context, *k8s.Client, string) (nodeinfo.NodeInfo, error) {
		localNodeRead = true

		return nodeinfo.NodeInfo{}, errStopNodeGetInfo
	})
	t.Cleanup(patches.Reset)

	server := &nodeServer{k8sClient: &k8s.Client{}, nodeID: "node-a"}
	_, err := server.NodeGetInfo(context.Background(), &csi.NodeGetInfoRequest{})

	if !localNodeRead {
		t.Fatalf("NodeGetInfo ended before the local node read: %v", err)
	}
	warned := slices.ContainsFunc(warnings, func(message string) bool {
		return strings.HasPrefix(message, "cannot read the RDMA addresses")
	})
	if !warned {
		t.Fatalf("no warning for the failed RDMA address read (warnings %q)", warnings)
	}
}
