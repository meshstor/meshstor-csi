// Copyright 2025, 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package k8s

// +kubebuilder:rbac:groups="",resources=nodes,verbs=get
// +kubebuilder:rbac:groups="",resources=nodes,verbs=get;patch
// +kubebuilder:rbac:groups="",resources=nodes,verbs=list

import (
	"context"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	corev1ac "k8s.io/client-go/applyconfigurations/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/meshstor/meshstor-csi/pkg/csilog"
)

// Nodes defines operations on Kubernetes Node objects.
type Nodes interface {
	GetNode(ctx context.Context, nodeID string) (corev1.Node, error)
	ListNodes(ctx context.Context) ([]corev1.Node, error)
	UpdateNodeAnnotation(ctx context.Context, nodeID string, rdmaAddresses []string) error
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

// UpdateNodeAnnotation sets the RDMA address annotation on the specified node.
// +kubebuilder:rbac:groups="",resources=nodes,verbs=get;patch
func (c *Client) UpdateNodeAnnotation(ctx context.Context, nodeID string, rdmaAddresses []string) error {
	node := &corev1.Node{}
	err := c.inner.Get(ctx, types.NamespacedName{Name: nodeID}, node)
	if err != nil && !apierrors.IsNotFound(err) {
		if apierrors.IsForbidden(err) {
			csilog.LogErrorS(ctx, err, "forbidden to get node, get and list permissions are mandatory", "node", nodeID)
		}

		return err
	}
	if apierrors.IsNotFound(err) {
		csilog.LogWarningS(ctx, "K8s node not found, please annotate node RDMA addresses manually", "node", nodeID)

		return nil
	}

	if node.Annotations == nil {
		node.Annotations = make(map[string]string)
	}
	foundAddresses, found := node.Annotations[AddressRDMALabelKey]
	if found {
		if foundAddresses != strings.Join(rdmaAddresses, ",") {
			csilog.LogWarningS(ctx, "node RDMA addresses found, but not matching expected addresses", "node", nodeID, AddressRDMALabelKey, foundAddresses)
		}

		return nil
	}

	patchNode := corev1ac.Node(nodeID).
		WithAnnotations(map[string]string{
			AddressRDMALabelKey: strings.Join(rdmaAddresses, ","),
		}).
		WithKind("Node").
		WithAPIVersion("v1")
	err = c.inner.Apply(ctx, patchNode, client.ForceOwnership, client.FieldOwner(nodeID))
	if err != nil && !apierrors.IsForbidden(err) {
		return err
	}
	if apierrors.IsForbidden(err) {
		csilog.LogWarningS(ctx, "forbidden to update node annotation, please annotate node RDMA addresses manually", "node", nodeID, AddressRDMALabelKey, strings.Join(rdmaAddresses, ","))
	}

	return nil
}
