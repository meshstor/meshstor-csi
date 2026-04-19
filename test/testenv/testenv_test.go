// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package testenv_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/client"

	meshstorv1 "github.com/meshstor/meshstor-csi/api/v1"
	"github.com/meshstor/meshstor-csi/internal/k8s"
	"github.com/meshstor/meshstor-csi/test/testenv"
)

//nolint:paralleltest // envtest apiserver is shared per-process
func TestStart_ReturnsWorkingClient(t *testing.T) {
	cli := testenv.Start(t)

	testenv.SeedVolume(t, cli, "pvc-smoke")

	var got meshstorv1.MeshStorVolume
	err := cli.Get(context.Background(), client.ObjectKey{Name: "pvc-smoke"}, &got)
	require.NoError(t, err)
	assert.Equal(t, "pvc-smoke", got.Name)
	assert.Equal(t, 2, got.Spec.NumberOfCopies)
	assert.Equal(t, 1, got.Spec.DrivesPerCopy)
	assert.Equal(t, []uint32{1, 2}, got.Spec.NVMEoFNamespaceIDs)
}

//nolint:paralleltest // envtest apiserver is shared per-process
func TestApplyPartition_IntentWithForce(t *testing.T) {
	cli := testenv.Start(t)
	testenv.SeedVolume(t, cli, "pvc-apply")

	err := testenv.ApplyPartition(t, cli, "pvc-apply", k8s.FieldManagerIntent,
		meshstorv1.MeshStorVolumePartition{
			NodeID: "node-a", NVMEoFNamespaceID: 1, State: k8s.StateRequested,
		}, true)
	require.NoError(t, err)

	var got meshstorv1.MeshStorVolume
	err = cli.Get(context.Background(), client.ObjectKey{Name: "pvc-apply"}, &got)
	require.NoError(t, err)
	require.Len(t, got.Status.Partitions, 1)
	assert.Equal(t, k8s.StateRequested, got.Status.Partitions[0].State)
}
