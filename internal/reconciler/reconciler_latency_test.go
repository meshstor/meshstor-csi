// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package reconciler_test

import (
	"context"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/internal/nodeinfo"
	"github.com/meshstor/meshstor-csi/internal/reconciler"
	"github.com/meshstor/meshstor-csi/internal/volume"
	"github.com/meshstor/meshstor-csi/internal/volumelock"
)

//nolint:paralleltest // patches package functions
func TestReconcileNodeMeasuresNetworkLatency(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, meshstorv1.AddToScheme(scheme))
	k8sClient := k8s.NewClient(fake.NewClientBuilder().WithScheme(scheme).Build())

	nodes := map[string]nodeinfo.NodeInfo{"node-b": {NodeID: "node-b"}}
	patches := gomonkey.ApplyFunc(volume.StopMDDevices, func(context.Context, string, *k8s.Client, *volumelock.Map) error {
		return nil
	})
	defer patches.Reset()
	patches.ApplyFunc(nodeinfo.ListNodes, func(context.Context, *k8s.Client, string) (map[string]nodeinfo.NodeInfo, error) {
		return nodes, nil
	})
	var measuredNodes map[string]nodeinfo.NodeInfo
	patches.ApplyFunc(nodeinfo.MeasureNetworkLatency, func(_ context.Context, nodes map[string]nodeinfo.NodeInfo) {
		measuredNodes = nodes
	})
	// Ends the pass here: the rest of it works on the devices of the test host.
	patches.ApplyFunc(reconciler.ApplyRebuildThrottle, func(context.Context, nodeinfo.NodeInfo) {
		panic("end of the pass")
	})

	require.Panics(t, func() {
		reconciler.ReconcileNode(context.Background(), k8sClient, "node-a", &volumelock.Map{}, types.NamespacedName{})
	})
	require.Equal(t, nodes, measuredNodes)
}
