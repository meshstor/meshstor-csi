// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package k8s

import (
	"sync"

	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Client wraps a controller-runtime client and provides typed Kubernetes operations
// for MeshStor CSI resources.
type Client struct {
	inner client.Client
	// divergenceWarned dedups the mirror-column divergence alarm across observe
	// ticks: device.Name -> last-warned mirrorDivergence{Column, PartitionUUID}
	// (see collectMirrorDivergences). sync.Map because NodeGetVolumeStats runs
	// UpdateVolumePartitionStatesByMDName concurrently for different MDs.
	divergenceWarned sync.Map
	// createVolumeMutex serializes CreateVolume's List -> Create, so each new
	// msvol draws its NSIDs from a List that holds every msvol created before.
	createVolumeMutex sync.Mutex
}

// NewClient creates a new Client wrapping the given controller-runtime client.
func NewClient(k8sClient client.Client) *Client {
	return &Client{inner: k8sClient}
}

// compile-time interface checks.
var (
	_ Volumes     = (*Client)(nil)
	_ NodeDevices = (*Client)(nil)
	_ Nodes       = (*Client)(nil)
	_ Pods        = (*Client)(nil)
)
