// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package k8s

// +kubebuilder:rbac:groups="",resources=nodes,verbs=get
// +kubebuilder:rbac:groups="",resources=nodes,verbs=list

import (
	"context"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"

	"github.com/meshstor/meshstor-csi/pkg/csilog"
)

// Nodes defines operations on Kubernetes Node objects.
type Nodes interface {
	GetNode(ctx context.Context, nodeID string) (corev1.Node, error)
	ListNodes(ctx context.Context) ([]corev1.Node, error)
}

// GetNode retrieves a Kubernetes Node by its ID.
// +kubebuilder:rbac:groups="",resources=nodes,verbs=get
func (c *Client) GetNode(ctx context.Context, nodeID string) (corev1.Node, error) {
	node := &corev1.Node{}
	err := c.inner.Get(ctx, types.NamespacedName{Name: nodeID}, node)
	if err != nil && !apierrors.IsNotFound(err) {
		return corev1.Node{}, err
	}
	if apierrors.IsNotFound(err) {
		csilog.LogWarningS(ctx, "K8s node not found", "node", nodeID)
		return corev1.Node{}, nil
	}

	return *node, nil
}

// ListNodes returns all Kubernetes Node objects in the cluster.
// +kubebuilder:rbac:groups="",resources=nodes,verbs=list
func (c *Client) ListNodes(ctx context.Context) ([]corev1.Node, error) {
	nodeList := &corev1.NodeList{}
	err := c.inner.List(ctx, nodeList)
	if err != nil {
		return []corev1.Node{}, err
	}

	return nodeList.Items, nil
}
