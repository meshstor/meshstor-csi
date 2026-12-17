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

var errStopNodeGetInfo = errors.New("stop at the local node read")

// TestNodeGetInfo_WarnsOnNVMeCoreTimeoutsOutsideRange checks that NodeGetInfo
// warns only when io_timeout or admin_timeout is below 1 s or above 5 s.
//
//nolint:paralleltest // gomonkey patches process-global state
func TestNodeGetInfo_WarnsOnNVMeCoreTimeoutsOutsideRange(t *testing.T) {
	for name, test := range map[string]struct {
		ioTimeout, adminTimeout int
		wantWarning             bool
	}{
		"server-grade drives 1/1": {1, 1, false},
		"consumer drives 5/5":     {5, 5, false},
		"between 2/5":             {2, 5, false},
		"io_timeout below 1":      {0, 2, true},
		"admin_timeout above 5":   {5, 6, true},
		"kernel defaults 30/60":   {30, 60, true},
	} {
		t.Run(name, func(t *testing.T) {
			var warnings []string
			patches := gomonkey.ApplyFunc(nvmeof.NVMeCoreTimeouts, func() (int, int, error) {
				return test.ioTimeout, test.adminTimeout, nil
			})
			patches.ApplyFunc(csilog.LogWarningS, func(_ context.Context, message string, _ ...any) {
				warnings = append(warnings, message)
			})
			patches.ApplyFunc(network.GetRDMAAddresses, func(context.Context) ([]string, error) {
				return nil, nil
			})
			// NodeGetInfo stops at the local node read
			patches.ApplyFunc(nodeinfo.GetLocalNode, func(context.Context, *k8s.Client, string) (nodeinfo.NodeInfo, error) {
				return nodeinfo.NodeInfo{}, errStopNodeGetInfo
			})
			t.Cleanup(patches.Reset)

			server := &nodeServer{k8sClient: &k8s.Client{}, nodeID: "node-a"}
			_, _ = server.NodeGetInfo(context.Background(), &csi.NodeGetInfoRequest{})

			warned := slices.ContainsFunc(warnings, func(message string) bool {
				return strings.HasPrefix(message, "nvme_core timeouts")
			})
			if warned != test.wantWarning {
				t.Fatalf("io_timeout %d admin_timeout %d: warned %v, want %v (warnings %q)",
					test.ioTimeout, test.adminTimeout, warned, test.wantWarning, warnings)
			}
		})
	}
}
