// Copyright 2026 Mykola Marzhan
// SPDX-License-Identifier: Apache-2.0

package k8s

import (
	"context"
	"errors"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/meshstor/meshstor-csi/internal/nvmeof"
	"github.com/meshstor/meshstor-csi/pkg/csilog"
)

// Secret access carries no kubebuilder RBAC markers on purpose: make manifests
// and hack/helm-sync.sh turn every marker into the cluster-wide node
// ClusterRole, while the authentication Secret must stay readable only through
// a namespaced Role restricted to its name, which the chart declares by hand.

// controllerComponent names the controller as the writer of the
// authentication Secret.
const controllerComponent = "meshstor-csi-controller"

// ErrMalformedAuthenticationSecret indicates an authentication Secret whose
// keys fail validation; nodes treat it like a missing Secret.
var ErrMalformedAuthenticationSecret = errors.New("malformed NVMe-oF authentication Secret")

// GetNVMeoFAuthenticationKeys GETs the Secret and parses both fields. A GET
// error is returned as-is (NotFound included); a parse error wraps
// ErrMalformedAuthenticationSecret and names the field, never the value.
func (c *Client) GetNVMeoFAuthenticationKeys(ctx context.Context, secretName types.NamespacedName) (nvmeof.AuthenticationKeys, error) {
	secret := &corev1.Secret{}
	err := c.inner.Get(ctx, secretName, secret)
	if err != nil {
		return nvmeof.AuthenticationKeys{}, err
	}

	keys, err := nvmeof.ParseAuthenticationKeys(secret.Data)
	if err != nil {
		return nvmeof.AuthenticationKeys{}, fmt.Errorf("%w %s: %w", ErrMalformedAuthenticationSecret, secretName, err)
	}

	return keys, nil
}

// EnsureNVMeoFAuthenticationSecret creates the Secret when absent and never
// modifies an existing one. Returns true when it created the Secret.
// Present and malformed: logs the condition and returns an
// ErrMalformedAuthenticationSecret-wrapped error.
// Create AlreadyExists is success (false, nil).
//
// An existing Secret is never repaired, so keys an admin supplied are never
// clobbered; deleting the Secret is how keys are rotated.
func (c *Client) EnsureNVMeoFAuthenticationSecret(ctx context.Context, secretName types.NamespacedName) (bool, error) {
	secret := &corev1.Secret{}
	err := c.inner.Get(ctx, secretName, secret)
	if err != nil && !apierrors.IsNotFound(err) {
		return false, err
	}

	if err == nil {
		_, parseErr := nvmeof.ParseAuthenticationKeys(secret.Data)
		if parseErr == nil {
			return false, nil
		}

		err = fmt.Errorf("%w %s: %w", ErrMalformedAuthenticationSecret, secretName, parseErr)
		csilog.LogErrorS(ctx, err, "NVMe-oF authentication Secret is malformed; nodes refuse new exports and connects until it is fixed or deleted", "secret", secretName.String())

		return false, err
	}

	hostKey, err := nvmeof.GenerateAuthenticationKey()
	if err != nil {
		return false, err
	}

	controllerKey, err := nvmeof.GenerateAuthenticationKey()
	if err != nil {
		return false, err
	}

	rotatedAt := time.Now().UTC().Format(time.RFC3339)
	secret = &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      secretName.Name,
			Namespace: secretName.Namespace,
			Labels: map[string]string{
				"app.kubernetes.io/name":       "meshstor-csi",
				"app.kubernetes.io/component":  "nvmeof-auth",
				"app.kubernetes.io/managed-by": controllerComponent,
			},
			Annotations: map[string]string{nvmeof.RotatedAtAnnotation: rotatedAt},
		},
		Type: corev1.SecretTypeOpaque,
		Data: map[string][]byte{
			nvmeof.SecretFieldHostKey:       []byte(hostKey),
			nvmeof.SecretFieldControllerKey: []byte(controllerKey),
		},
	}

	// AlreadyExists means an admin or a stale controller replica created the
	// Secret since the GET; its keys stand.
	err = c.inner.Create(ctx, secret)
	if apierrors.IsAlreadyExists(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}

	csilog.LogInfoS(ctx, "created NVMe-oF authentication Secret", "secret", secretName.String(), "rotatedAt", rotatedAt)

	return true, nil
}
