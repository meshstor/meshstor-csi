// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package csidriver //nolint:testpackage // it calls NodeGetInfo on the unexported nodeServer

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/container-storage-interface/spec/lib/go/csi"

	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/mdraid"
	"github.com/meshstor/meshstor-csi/internal/network"
	"github.com/meshstor/meshstor-csi/internal/nodeinfo"
	"github.com/meshstor/meshstor-csi/pkg/csilog"
)

//nolint:paralleltest // gomonkey patches process-global state
func TestNodeGetInfo_ReportsWhenTheInitramfsAssemblesEveryArray(t *testing.T) {
	for name, assembles := range map[string]bool{"rd.auto on": true, "rd.auto off": false} {
		t.Run(name, func(t *testing.T) {
			var loggedErrors []string
			patches := gomonkey.ApplyFunc(mdraid.InitramfsAssemblesEveryArray, func() (bool, error) {
				return assembles, nil
			})
			patches.ApplyFunc(csilog.LogErrorS, func(_ context.Context, _ error, message string, _ ...any) {
				loggedErrors = append(loggedErrors, message)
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

			reported := slices.ContainsFunc(loggedErrors, func(message string) bool {
				return strings.Contains(message, "rd.auto")
			})
			if reported != assembles {
				t.Fatalf("initramfs assembles every array %v: reported %v (errors %q)", assembles, reported, loggedErrors)
			}
		})
	}
}
