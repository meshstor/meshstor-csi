// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package k8s

import "sigs.k8s.io/controller-runtime/pkg/client"

// Client wraps a controller-runtime client and provides typed Kubernetes operations
// for MeshStor CSI resources.
type Client struct {
	inner client.Client
}

// NewClient creates a new Client wrapping the given controller-runtime client.
func NewClient(k8sClient client.Client) *Client {
	return &Client{inner: k8sClient}
}

// Inner returns the underlying controller-runtime client for edge cases
// that are not covered by the typed methods.
func (c *Client) Inner() client.Client {
	return c.inner
}

// compile-time interface checks
var (
	_ Volumes     = (*Client)(nil)
	_ NodeDevices = (*Client)(nil)
	_ Nodes       = (*Client)(nil)
	_ Pods        = (*Client)(nil)
)
